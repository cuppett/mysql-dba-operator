package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cuppett/mysql-dba-operator/orm"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The ledger-key Secrets hold the operator's only signer and the verifier
// set. The manager reads them on every start and never regenerates a key
// that exists: key loss is fail-closed, and recovery is restoring the key.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch

const (
	// ledgerKeySecret holds key.pem (PKCS#8 private key) and pub.pem (SPKI).
	ledgerKeySecret = "mysql-dba-operator-ledger-key"
	// ledgerVerifiersSecret holds one "<keyid>.pem" SPKI public key per
	// verifier, including the current key.
	ledgerVerifiersSecret = "mysql-dba-operator-ledger-verifiers"
)

// ensureLedgerKeys loads the operator's ledger signer and verifier set from
// the operator namespace, creating the Secrets on first start if absent.
// On every later start it reads the existing key and never regenerates it.
// A fresh key is generated only when neither Secret exists: a missing key
// Secret beside an existing verifiers Secret refuses to start until an
// administrator deletes the verifiers Secret to consent to a new trust state.
func ensureLedgerKeys(ctx context.Context, c client.Client, namespace string) error {
	key := types.NamespacedName{Namespace: namespace, Name: ledgerKeySecret}
	secret := &v1.Secret{}
	err := c.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
		// A missing key Secret with the verifiers Secret still present means
		// key loss, not a fresh install: generating a new key would orphan
		// every row the old key signed while the verifiers Secret still
		// advertised the old trust state. Refuse until an administrator
		// deletes the verifiers Secret to consent.
		verifiersExists, existsErr := secretExists(ctx, c, namespace, ledgerVerifiersSecret)
		if existsErr != nil {
			return existsErr
		}
		if verifiersExists {
			return fmt.Errorf("the ledger key Secret %s/%s is missing but the verifiers Secret %s still exists: "+
				"delete %s to consent to a fresh trust state, or restore the key Secret",
				namespace, ledgerKeySecret, ledgerVerifiersSecret, ledgerVerifiersSecret)
		}
		priv, err := orm.GenerateLedgerKey()
		if err != nil {
			return fmt.Errorf("generating the ledger key: %w", err)
		}
		privPEM, err := orm.MarshalPrivateKeyPEM(priv)
		if err != nil {
			return err
		}
		pubPEM, err := orm.MarshalPublicKeyPEM(&priv.PublicKey)
		if err != nil {
			return err
		}
		secret = &v1.Secret{}
		secret.Name = ledgerKeySecret
		secret.Namespace = namespace
		secret.Type = v1.SecretTypeOpaque
		secret.Data = map[string][]byte{"key.pem": privPEM, "pub.pem": pubPEM}
		if err := c.Create(ctx, secret); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("creating the ledger key Secret: %w", err)
			}
			// Two replicas starting at once: the other one created it.
			// Read it back and use it; never regenerate over it.
			if err := c.Get(ctx, key, secret); err != nil {
				return fmt.Errorf("reading the ledger key Secret after a concurrent create: %w", err)
			}
		}
	} else if err != nil {
		return fmt.Errorf("reading the ledger key Secret: %w", err)
	}

	privAny, err := orm.ParsePrivateKeyPEM(secret.Data["key.pem"])
	if err != nil {
		return fmt.Errorf("parsing the ledger private key: %w", err)
	}
	priv, ok := privAny.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("ledger private key is a %T, not an ECDSA key", privAny)
	}
	signer, err := orm.NewES256Signer(priv)
	if err != nil {
		return err
	}
	pubPEM, ok := secret.Data["pub.pem"]
	if !ok {
		return fmt.Errorf("ledger key Secret has no pub.pem")
	}
	pub, err := orm.ParsePublicKeyPEM(pubPEM)
	if err != nil {
		return fmt.Errorf("loading the ledger public key: %w", err)
	}
	// pub.pem must be the public half of key.pem. A mismatch would make the
	// operator sign with one key while its own verifier set holds another:
	// every row written would fail to verify.
	if err := samePublicKey(pub, &priv.PublicKey); err != nil {
		return err
	}

	// The verifier set holds the current key and every predecessor the
	// verifiers Secret carries. The current key must be in it: a verifiers
	// Secret that has lost it cannot verify the rows this signer writes.
	if err := ensureVerifiersSecret(ctx, c, namespace, signer.KeyID(), pubPEM); err != nil {
		return err
	}
	// Loaded after the ensure so the set includes the current key whether it
	// was already there or this start just added it.
	verifiers, err := loadVerifiers(ctx, c, namespace)
	if err != nil {
		return err
	}
	if !verifiers.Has(orm.AlgES256, signer.KeyID()) {
		return fmt.Errorf("the ledger verifiers Secret %s/%s does not hold the signing key %s; "+
			"restore %q or delete the verifiers Secret and the key Secret together to start a fresh trust state",
			namespace, ledgerVerifiersSecret, signer.KeyID(), signer.KeyID()+".pem")
	}
	orm.SetLedgerSigner(signer)
	orm.SetLedgerVerifier(verifiers)
	return nil
}

// secretExists reports whether a Secret exists in the namespace; a read error
// other than NotFound is returned.
func secretExists(ctx context.Context, c client.Client, namespace, name string) (bool, error) {
	secret := &v1.Secret{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret)
	if err == nil {
		return true, nil
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("reading Secret %s/%s: %w", namespace, name, err)
}

// loadVerifiers builds the verifier set from every "*.pem" entry of the
// verifiers Secret: the current key and any admin-provided verify-only
// predecessors. An absent Secret is an empty set.
func loadVerifiers(ctx context.Context, c client.Client, namespace string) (*orm.VerifierSet, error) {
	secret := &v1.Secret{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ledgerVerifiersSecret}, secret)
	if apierrors.IsNotFound(err) {
		return orm.NewVerifierSet(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the ledger verifiers Secret: %w", err)
	}
	set := orm.NewVerifierSet()
	// Deterministic order, so a malformed entry reports the same way each start.
	for _, name := range sortedKeys(secret.Data) {
		if !strings.HasSuffix(name, ".pem") {
			continue
		}
		if err := set.AddSPKIPEM(secret.Data[name]); err != nil {
			return nil, fmt.Errorf("loading ledger verifier %q from %s/%s: %w", name, namespace, ledgerVerifiersSecret, err)
		}
	}
	return set, nil
}

func sortedKeys(data map[string][]byte) []string {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// samePublicKey refuses a pub.pem that is not the public half of key.pem.
// Both are compared as DER-encoded SPKI, as the key id is computed.
func samePublicKey(pub any, want *ecdsa.PublicKey) error {
	got, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return fmt.Errorf("ledger public key is a %T, not an ECDSA key", pub)
	}
	if got.Curve != elliptic.P256() || want.Curve != elliptic.P256() {
		return errors.New("the ledger key is not an ECDSA P-256 key")
	}
	gotDER, err := x509.MarshalPKIXPublicKey(got)
	if err != nil {
		return fmt.Errorf("encoding the ledger public key: %w", err)
	}
	wantDER, err := x509.MarshalPKIXPublicKey(want)
	if err != nil {
		return fmt.Errorf("encoding the signing public key: %w", err)
	}
	if !bytes.Equal(gotDER, wantDER) {
		return errors.New("the ledger key Secret's pub.pem is not the public key of its key.pem")
	}
	return nil
}

// ensureVerifiersSecret makes sure the verifiers Secret exists and holds
// the current key under "<keyid>.pem". Existing entries are never removed.
func ensureVerifiersSecret(ctx context.Context, c client.Client, namespace, keyID string, pubPEM []byte) error {
	key := types.NamespacedName{Namespace: namespace, Name: ledgerVerifiersSecret}
	secret := &v1.Secret{}
	err := c.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
		secret = &v1.Secret{}
		secret.Name = ledgerVerifiersSecret
		secret.Namespace = namespace
		secret.Type = v1.SecretTypeOpaque
		secret.Data = map[string][]byte{keyID + ".pem": pubPEM}
		createErr := c.Create(ctx, secret)
		if createErr == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(createErr) {
			return createErr
		}
		// A concurrent start created it; read it and add this key if it is
		// not there. Assign to the outer err so the read's result is what
		// the checks below see, not the original NotFound.
		secret = &v1.Secret{}
		err = c.Get(ctx, key, secret)
	}
	if err != nil {
		return fmt.Errorf("reading the ledger verifiers Secret: %w", err)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	if _, present := secret.Data[keyID+".pem"]; present {
		return nil
	}
	secret.Data[keyID+".pem"] = pubPEM
	return c.Update(ctx, secret)
}
