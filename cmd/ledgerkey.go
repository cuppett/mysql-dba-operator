package main

import (
	"context"
	"crypto/ecdsa"
	"fmt"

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
func ensureLedgerKeys(ctx context.Context, c client.Client, namespace string) error {
	key := types.NamespacedName{Namespace: namespace, Name: ledgerKeySecret}
	secret := &v1.Secret{}
	err := c.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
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
	// The verifier set holds the current key and any verify-only predecessors.
	verifiers := orm.NewVerifierSet()
	if err := verifiers.AddSPKIPEM(pubPEM); err != nil {
		return fmt.Errorf("loading the ledger public key: %w", err)
	}
	if err := ensureVerifiersSecret(ctx, c, namespace, signer.KeyID(), pubPEM); err != nil {
		return err
	}
	orm.SetLedgerSigner(signer)
	orm.SetLedgerVerifier(verifiers)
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
		if err := c.Create(ctx, secret); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			// A concurrent start created it; fall through to the read
			// below and add this key if it is not there.
			if err := c.Get(ctx, key, secret); err != nil {
				return fmt.Errorf("reading the ledger verifiers Secret after a concurrent create: %w", err)
			}
		} else {
			return nil
		}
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
