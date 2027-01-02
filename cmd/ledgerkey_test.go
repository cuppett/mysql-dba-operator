package main

import (
	"context"
	"crypto/ecdsa"
	"strings"
	"testing"

	"github.com/cuppett/mysql-dba-operator/orm"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const keyNamespace = "operator-ns"

func testScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	return scheme
}

func makeKeySecret(t *testing.T, name string, priv *ecdsa.PrivateKey, pubOverride []byte) *v1.Secret {
	t.Helper()
	privPEM, err := orm.MarshalPrivateKeyPEM(priv)
	if err != nil {
		t.Fatalf("encoding private key: %v", err)
	}
	pubPEM, err := orm.MarshalPublicKeyPEM(&priv.PublicKey)
	if err != nil {
		t.Fatalf("encoding public key: %v", err)
	}
	if pubOverride != nil {
		pubPEM = pubOverride
	}
	secret := &v1.Secret{
		Type: v1.SecretTypeOpaque,
		Data: map[string][]byte{"key.pem": privPEM, "pub.pem": pubPEM},
	}
	secret.Namespace, secret.Name = keyNamespace, name
	return secret
}

func fakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objects...).Build()
}

func clearLedgerKeys(t *testing.T) {
	t.Helper()
	savedSigner, savedVerifier := orm.LedgerSigner(), orm.LedgerVerifier()
	t.Cleanup(func() {
		orm.SetLedgerSigner(savedSigner)
		orm.SetLedgerVerifier(savedVerifier)
	})
	orm.SetLedgerSigner(nil)
	orm.SetLedgerVerifier(nil)
}

// A fresh install generates and installs the signer and verifier set.
func TestEnsureLedgerKeysFirstStartCreatesBothSecrets(t *testing.T) {
	clearLedgerKeys(t)
	c := fakeClient(t)
	if err := ensureLedgerKeys(context.Background(), c, keyNamespace); err != nil {
		t.Fatalf("ensureLedgerKeys: %v", err)
	}
	if orm.LedgerSigner() == nil || orm.LedgerVerifier() == nil {
		t.Fatal("signer or verifier not installed")
	}
	row := &v1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: keyNamespace, Name: ledgerVerifiersSecret}, row); err != nil {
		t.Fatalf("verifiers Secret not created: %v", err)
	}
	signer := orm.LedgerSigner()
	if _, ok := row.Data[signer.KeyID()+".pem"]; !ok {
		t.Errorf("verifiers Secret lacks the current key %s.pem: %v", signer.KeyID(), row.Data)
	}
}

// C2: a pub.pem that is not the public half of key.pem refuses startup.
func TestEnsureLedgerKeysRefusesMismatchedPublicKey(t *testing.T) {
	clearLedgerKeys(t)
	priv, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	other, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating other key: %v", err)
	}
	otherPub, err := orm.MarshalPublicKeyPEM(&other.PublicKey)
	if err != nil {
		t.Fatalf("encoding other key: %v", err)
	}
	c := fakeClient(t, makeKeySecret(t, ledgerKeySecret, priv, otherPub))
	err = ensureLedgerKeys(context.Background(), c, keyNamespace)
	if err == nil {
		t.Fatal("ensureLedgerKeys accepted a pub.pem that is not the private key's public half")
	}
	if !strings.Contains(err.Error(), "pub.pem") {
		t.Errorf("error %q does not name pub.pem", err)
	}
	if orm.LedgerSigner() != nil {
		t.Error("a signer was installed despite the mismatch")
	}
}

// C3: a verifier Secret's predecessor entry verifies rows signed by that key.
func TestEnsureLedgerKeysLoadsPredecessorKeys(t *testing.T) {
	clearLedgerKeys(t)
	current, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	predecessor, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating predecessor: %v", err)
	}
	predSigner, err := orm.NewES256Signer(predecessor)
	if err != nil {
		t.Fatalf("predecessor signer: %v", err)
	}
	predPub, err := orm.MarshalPublicKeyPEM(&predecessor.PublicKey)
	if err != nil {
		t.Fatalf("encoding predecessor: %v", err)
	}
	verifiers := &v1.Secret{
		Type: v1.SecretTypeOpaque,
		Data: map[string][]byte{predSigner.KeyID() + ".pem": predPub},
	}
	verifiers.Namespace, verifiers.Name = keyNamespace, ledgerVerifiersSecret
	c := fakeClient(t, makeKeySecret(t, ledgerKeySecret, current, nil), verifiers)
	if err := ensureLedgerKeys(context.Background(), c, keyNamespace); err != nil {
		t.Fatalf("ensureLedgerKeys: %v", err)
	}
	payload := []byte("the payload a predecessor signed")
	envelope, err := orm.Envelope(predSigner, payload)
	if err != nil {
		t.Fatalf("signing with predecessor: %v", err)
	}
	if err := orm.LedgerVerifier().VerifyEnvelope(payload, envelope); err != nil {
		t.Errorf("predecessor key entry does not verify its row: %v", err)
	}
	if !orm.LedgerVerifier().Has(orm.AlgES256, orm.LedgerSigner().KeyID()) {
		t.Error("the current signing key was not added to the verifier set")
	}
}

// C4: a missing key Secret beside an existing verifiers Secret refuses to
// start rather than silently generating a fresh key.
func TestEnsureLedgerKeysRefusesRegenerationWithVerifiersPresent(t *testing.T) {
	clearLedgerKeys(t)
	current, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	pub, err := orm.MarshalPublicKeyPEM(&current.PublicKey)
	if err != nil {
		t.Fatalf("encoding public key: %v", err)
	}
	verifiers := &v1.Secret{
		Type: v1.SecretTypeOpaque,
		Data: map[string][]byte{"0123456789abcdef.pem": pub},
	}
	verifiers.Namespace, verifiers.Name = keyNamespace, ledgerVerifiersSecret
	c := fakeClient(t, verifiers)
	err = ensureLedgerKeys(context.Background(), c, keyNamespace)
	if err == nil {
		t.Fatal("ensureLedgerKeys generated a fresh key while the verifiers Secret still existed")
	}
	if !strings.Contains(err.Error(), ledgerVerifiersSecret) {
		t.Errorf("error %q does not name the verifiers Secret", err)
	}
	key := &v1.Secret{}
	if getErr := c.Get(context.Background(), types.NamespacedName{Namespace: keyNamespace, Name: ledgerKeySecret}, key); !apierrors.IsNotFound(getErr) {
		t.Errorf("a key Secret was created: %v", getErr)
	}
}

// C1: the concurrent-create path in ensureVerifiersSecret reads the Secret the
// other replica created instead of failing on the original NotFound.
func TestEnsureVerifiersSecretConcurrentCreateShadow(t *testing.T) {
	clearLedgerKeys(t)
	current, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	other, err := orm.GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating other key: %v", err)
	}
	otherPub, err := orm.MarshalPublicKeyPEM(&other.PublicKey)
	if err != nil {
		t.Fatalf("encoding other key: %v", err)
	}
	signer, err := orm.NewES256Signer(current)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	pubPEM, err := orm.MarshalPublicKeyPEM(&current.PublicKey)
	if err != nil {
		t.Fatalf("encoding public key: %v", err)
	}
	// The other replica created the verifiers Secret first, holding its own key.
	existing := &v1.Secret{
		Type: v1.SecretTypeOpaque,
		Data: map[string][]byte{"otherreplica0000.pem": otherPub},
	}
	existing.Namespace, existing.Name = keyNamespace, ledgerVerifiersSecret
	gets := 0
	c := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(existing).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if key.Name == ledgerVerifiersSecret {
					gets++
					if gets == 1 {
						// The first read sees the Secret as absent, as the
						// racing start did; the concurrent create then won.
						return apierrors.NewNotFound(v1.Resource("secrets"), key.Name)
					}
				}
				return inner.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, inner client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				if obj.GetName() == ledgerVerifiersSecret {
					return apierrors.NewAlreadyExists(v1.Resource("secrets"), obj.GetName())
				}
				return inner.Create(ctx, obj, opts...)
			},
		}).
		Build()
	if err := ensureVerifiersSecret(context.Background(), c, keyNamespace, signer.KeyID(), pubPEM); err != nil {
		t.Fatalf("ensureVerifiersSecret: %v", err)
	}
	stored := &v1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: keyNamespace, Name: ledgerVerifiersSecret}, stored); err != nil {
		t.Fatalf("reading verifiers Secret: %v", err)
	}
	if _, ok := stored.Data[signer.KeyID()+".pem"]; !ok {
		t.Errorf("the racing replica's key was not added: %v", stored.Data)
	}
	if _, ok := stored.Data["otherreplica0000.pem"]; !ok {
		t.Error("the other replica's key was lost")
	}
}
