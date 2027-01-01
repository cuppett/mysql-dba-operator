package orm

import (
	"crypto/ecdsa"
	"strings"
	"testing"
	"time"
)

func testSignerAndVerifier(t *testing.T) (Signer, *VerifierSet) {
	t.Helper()
	priv, err := GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	signer, err := NewES256Signer(priv)
	if err != nil {
		t.Fatalf("making signer: %v", err)
	}
	set := NewVerifierSet()
	if err := set.Add(&priv.PublicKey); err != nil {
		t.Fatalf("adding verifier: %v", err)
	}
	return signer, set
}

func sampleDatabaseRow() ManagedDatabase {
	return ManagedDatabase{
		Uuid: "11111111-2222-3333-4444-555555555555", ClusterId: "cluster-a",
		Namespace: "team-a", Name: "db-one", DatabaseName: "app_db",
		CreatedAt:  time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		UpdatedAt:  time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC),
		LeaseUntil: epochTime(), GrantUid: "",
	}
}

func sampleUserRow() ManagedUser {
	return ManagedUser{
		Uuid: "11111111-2222-3333-4444-555555555555", ClusterId: "cluster-a",
		Namespace: "team-a", Name: "user-one", Username: "svc", Host: "%",
		CreatedAt:  time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		UpdatedAt:  time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC),
		LeaseUntil: epochTime(), GrantUid: "",
	}
}

// T1: envelope round-trip; tampering each covered field fails.
func TestT1EnvelopeRoundTripAndTampering(t *testing.T) {
	signer, set := testSignerAndVerifier(t)
	row := sampleDatabaseRow()
	envelope, err := Envelope(signer, []byte(DatabasePayload(row)))
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	if err := set.VerifyEnvelope([]byte(DatabasePayload(row)), envelope); err != nil {
		t.Fatalf("verifying a fresh envelope: %v", err)
	}
	if !strings.HasPrefix(envelope, "v1:ES256:"+signer.KeyID()+":") {
		t.Errorf("envelope %q does not name v1/ES256/keyid", envelope)
	}
	tampered := []struct {
		name string
		edit func(*ManagedDatabase)
	}{
		{"uuid", func(r *ManagedDatabase) { r.Uuid = "22222222-2222-3333-4444-555555555555" }},
		{"cluster_id", func(r *ManagedDatabase) { r.ClusterId = "cluster-b" }},
		{"namespace", func(r *ManagedDatabase) { r.Namespace = "team-b" }},
		{"name", func(r *ManagedDatabase) { r.Name = "db-two" }},
		{"database_name", func(r *ManagedDatabase) { r.DatabaseName = "other_db" }},
		{"created_at", func(r *ManagedDatabase) { r.CreatedAt = r.CreatedAt.Add(time.Hour) }},
		{"updated_at", func(r *ManagedDatabase) { r.UpdatedAt = r.UpdatedAt.Add(time.Hour) }},
		{"grant_uid", func(r *ManagedDatabase) { r.GrantUid = "11111111-2222-3333-4444-555555555555" }},
		{"lease_until", func(r *ManagedDatabase) { r.LeaseUntil = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC) }},
	}
	for _, tc := range tampered {
		changed := row
		tc.edit(&changed)
		if err := set.VerifyEnvelope([]byte(DatabasePayload(changed)), envelope); err == nil {
			t.Errorf("tampering %s still verifies", tc.name)
		}
	}
}

// T1: unknown alg, malformed envelope, empty signature, over-cap, bad
// version, and unknown key id all fail closed.
func TestT1EnvelopeRejectsMalformed(t *testing.T) {
	signer, set := testSignerAndVerifier(t)
	payload := []byte(DatabasePayload(sampleDatabaseRow()))
	good, err := Envelope(signer, payload)
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	sig := strings.Split(good, ":")[3]
	bad := map[string]string{
		"unknown alg":     "v1:MLDSA65:" + signer.KeyID() + ":" + sig,
		"bad version":     "v2:ES256:" + signer.KeyID() + ":" + sig,
		"unknown key id":  "v1:ES256:0000000000000000:" + sig,
		"empty signature": "v1:ES256:" + signer.KeyID() + ":",
		"empty key id":    "v1:ES256::" + sig,
		"bad base64":      "v1:ES256:" + signer.KeyID() + ":%%%not-base64%%%",
		"too few fields":  "v1:ES256:" + signer.KeyID(),
		"too many fields": good + ":extra",
		"over cap":        "v1:ES256:" + signer.KeyID() + ":" + strings.Repeat("A", MaxEnvelopeLength),
	}
	for name, envelope := range bad {
		if err := set.VerifyEnvelope(payload, envelope); err == nil {
			t.Errorf("%s: envelope accepted", name)
		}
	}
	// A well-formed signature from another key is not in the set.
	other, _ := testSignerAndVerifier(t)
	otherEnvelope, err := Envelope(other, payload)
	if err != nil {
		t.Fatalf("signing with other key: %v", err)
	}
	if err := set.VerifyEnvelope(payload, otherEnvelope); err == nil {
		t.Error("envelope signed by an unknown key verified")
	}
}

// T1: the length prefix keeps field boundaries unambiguous, and a user
// row's signature is invalid on a database row.
func TestT1PayloadBoundariesAndTableSeparation(t *testing.T) {
	signer, set := testSignerAndVerifier(t)
	left := sampleDatabaseRow()
	left.ClusterId, left.Namespace = "a/b", "c"
	right := sampleDatabaseRow()
	right.ClusterId, right.Namespace = "a", "b/c"
	if DatabasePayload(left) == DatabasePayload(right) {
		t.Fatal("payloads collide across the cluster_id/namespace boundary")
	}
	envelope, err := Envelope(signer, []byte(DatabasePayload(left)))
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	if err := set.VerifyEnvelope([]byte(DatabasePayload(right)), envelope); err == nil {
		t.Error("signature verifies across a shifted boundary")
	}

	userEnvelope, err := Envelope(signer, []byte(UserPayload(sampleUserRow())))
	if err != nil {
		t.Fatalf("signing user row: %v", err)
	}
	if err := set.VerifyEnvelope([]byte(DatabasePayload(sampleDatabaseRow())), userEnvelope); err == nil {
		t.Error("user-row signature verifies on a database row")
	}
	if err := set.VerifyEnvelope([]byte(UserPayload(sampleUserRow())), userEnvelope); err != nil {
		t.Errorf("user-row signature does not verify on a user row: %v", err)
	}
}

// T1: key id is the SPKI fingerprint and stable across parse round-trips.
func TestT1KeyIDAndPEMRoundTrip(t *testing.T) {
	priv, err := GenerateLedgerKey()
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	keyID, err := KeyID(&priv.PublicKey)
	if err != nil || len(keyID) != 16 {
		t.Fatalf("KeyID = %q, %v", keyID, err)
	}
	pubPEM, err := MarshalPublicKeyPEM(&priv.PublicKey)
	if err != nil {
		t.Fatalf("encoding public key: %v", err)
	}
	pub, err := ParsePublicKeyPEM(pubPEM)
	if err != nil {
		t.Fatalf("parsing public key: %v", err)
	}
	again, err := KeyID(pub)
	if err != nil || again != keyID {
		t.Errorf("key id changed across PEM round-trip: %q then %q (%v)", keyID, again, err)
	}
	privPEM, err := MarshalPrivateKeyPEM(priv)
	if err != nil {
		t.Fatalf("encoding private key: %v", err)
	}
	parsed, err := ParsePrivateKeyPEM(privPEM)
	if err != nil {
		t.Fatalf("parsing private key: %v", err)
	}
	privParsed, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatalf("parsed private key is a %T", parsed)
	}
	signer, err := NewES256Signer(privParsed)
	if err != nil {
		t.Fatalf("signer from parsed key: %v", err)
	}
	if signer.KeyID() != keyID {
		t.Errorf("signer key id %q, want %q", signer.KeyID(), keyID)
	}
}

// T2: a ts: uuid that is not the TombstoneKey is untrusted before any
// signature check; cr:/rn: shape is checked the same way.
func TestT2StructuralInvariants(t *testing.T) {
	signer, set := testSignerAndVerifier(t)
	SetLedgerSigner(signer)
	SetLedgerVerifier(set)
	t.Cleanup(func() { SetLedgerSigner(nil); SetLedgerVerifier(nil) })

	row := sampleDatabaseRow()
	row.Uuid = TombstoneKey(row.ClusterId, "some_other_db")
	if err := signDatabaseRow(&row); err != nil {
		t.Fatalf("signing: %v", err)
	}
	VerifyDatabaseRow(&row, row.ClusterId)
	if row.Trusted {
		t.Error("tombstone with mismatched uuid is trusted")
	}
	if !strings.Contains(row.UntrustedReason, "tombstone") {
		t.Errorf("reason %q does not name the structural failure", row.UntrustedReason)
	}

	good := sampleDatabaseRow()
	good.Uuid = TombstoneKey(good.ClusterId, good.DatabaseName)
	if err := signDatabaseRow(&good); err != nil {
		t.Fatalf("signing good tombstone: %v", err)
	}
	VerifyDatabaseRow(&good, good.ClusterId)
	if !good.Trusted {
		t.Errorf("correct tombstone is untrusted: %s", good.UntrustedReason)
	}

	for _, uuid := range []string{"cr:", "rn:two-parts", "cr:" + strings.Repeat("0", 34)} {
		bad := sampleDatabaseRow()
		bad.Uuid = uuid
		if err := signDatabaseRow(&bad); err != nil {
			t.Fatalf("signing %q: %v", uuid, err)
		}
		VerifyDatabaseRow(&bad, bad.ClusterId)
		if bad.Trusted {
			t.Errorf("malformed intent key %q is trusted", uuid)
		}
	}
	// Any tail intentKey can produce is well-formed, hex or not: the
	// structural check mirrors intentKey, it does not impose UUID shape.
	for _, uuid := range []string{CreateKey("11111111-2222-3333-4444-555555555555"), RenameKey("11111111-2222-3333-4444-555555555555"), CreateKey("xyz")} {
		ok := sampleDatabaseRow()
		ok.Uuid = uuid
		if err := signDatabaseRow(&ok); err != nil {
			t.Fatalf("signing %q: %v", uuid, err)
		}
		VerifyDatabaseRow(&ok, ok.ClusterId)
		if !ok.Trusted {
			t.Errorf("well-formed intent key %q is untrusted: %s", uuid, ok.UntrustedReason)
		}
	}

	user := sampleUserRow()
	user.Uuid = TombstoneKey(user.ClusterId, user.Username) // database variant, not user variant
	if err := signUserRow(&user); err != nil {
		t.Fatalf("signing user row: %v", err)
	}
	VerifyUserRow(&user, user.ClusterId)
	if user.Trusted {
		t.Error("user tombstone with the database key is trusted")
	}
}

func TestZeroLeaseWritesEmptyPayloadField(t *testing.T) {
	row := sampleDatabaseRow()
	if !strings.HasSuffix(DatabasePayload(row), "|0:") {
		t.Errorf("zero lease not written empty: %s", DatabasePayload(row))
	}
	if !strings.HasSuffix(UserPayload(sampleUserRow()), "|0:") {
		t.Error("zero lease not written empty for user payload")
	}
	// A live lease is written as a timestamp.
	row.LeaseUntil = time.Date(2026, 1, 3, 4, 5, 6, 123000000, time.UTC)
	if !strings.HasSuffix(DatabasePayload(row), "2026-01-03T04:05:06.123Z") {
		t.Errorf("lease not formatted: %s", DatabasePayload(row))
	}
}
