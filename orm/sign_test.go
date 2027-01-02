package orm

import (
	"context"
	"crypto/ecdsa"
	"strings"
	"testing"
	"time"
)

// testServerID is the server identity unit tests sign and verify rows with.
const testServerID = "server-a-uid"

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
	envelope, err := Envelope(signer, []byte(DatabasePayload(row, testServerID)))
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	if err := set.VerifyEnvelope([]byte(DatabasePayload(row, testServerID)), envelope); err != nil {
		t.Fatalf("verifying a fresh envelope: %v", err)
	}
	if !strings.HasPrefix(envelope, "v2:ES256:"+signer.KeyID()+":") {
		t.Errorf("envelope %q does not name v2/ES256/keyid", envelope)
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
		if err := set.VerifyEnvelope([]byte(DatabasePayload(changed, testServerID)), envelope); err == nil {
			t.Errorf("tampering %s still verifies", tc.name)
		}
	}
	// The server identity is covered: a row written for one server does not
	// verify under another's identity.
	if err := set.VerifyEnvelope([]byte(DatabasePayload(row, "server-b-uid")), envelope); err == nil {
		t.Error("the payload verifies for a different server identity")
	}
	// The payload version prefix is v2; a v1 envelope fails closed.
	if !strings.HasPrefix(DatabasePayload(row, testServerID), "v2|"+TableDatabases+"|") {
		t.Errorf("payload %q does not start with v2|<table>|", DatabasePayload(row, testServerID))
	}
}

// T1: unknown alg, malformed envelope, empty signature, over-cap, bad
// version, and unknown key id all fail closed.
func TestT1EnvelopeRejectsMalformed(t *testing.T) {
	signer, set := testSignerAndVerifier(t)
	payload := []byte(DatabasePayload(sampleDatabaseRow(), testServerID))
	good, err := Envelope(signer, payload)
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	sig := strings.Split(good, ":")[3]
	bad := map[string]string{
		"unknown alg":     "v2:MLDSA65:" + signer.KeyID() + ":" + sig,
		"old version":     "v1:ES256:" + signer.KeyID() + ":" + sig,
		"bad version":     "v3:ES256:" + signer.KeyID() + ":" + sig,
		"unknown key id":  "v2:ES256:0000000000000000:" + sig,
		"empty signature": "v2:ES256:" + signer.KeyID() + ":",
		"empty key id":    "v2:ES256::" + sig,
		"bad base64":      "v2:ES256:" + signer.KeyID() + ":%%%not-base64%%%",
		"too few fields":  "v2:ES256:" + signer.KeyID(),
		"too many fields": good + ":extra",
		"over cap":        "v2:ES256:" + signer.KeyID() + ":" + strings.Repeat("A", MaxEnvelopeLength),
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
	if DatabasePayload(left, testServerID) == DatabasePayload(right, testServerID) {
		t.Fatal("payloads collide across the cluster_id/namespace boundary")
	}
	// The same boundary between cluster_id and the server identity: moving a
	// "/" from one field to the other must not collide.
	leftID := sampleDatabaseRow()
	leftID.ClusterId, leftID.Namespace = "a/b", "c"
	rightID := sampleDatabaseRow()
	rightID.ClusterId, rightID.Namespace = "a", "b/c"
	if DatabasePayload(leftID, "srv") == DatabasePayload(rightID, "srv") {
		t.Fatal("payloads collide across the server identity boundary")
	}
	envelope, err := Envelope(signer, []byte(DatabasePayload(left, testServerID)))
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	if err := set.VerifyEnvelope([]byte(DatabasePayload(right, testServerID)), envelope); err == nil {
		t.Error("signature verifies across a shifted boundary")
	}

	userEnvelope, err := Envelope(signer, []byte(UserPayload(sampleUserRow(), testServerID)))
	if err != nil {
		t.Fatalf("signing user row: %v", err)
	}
	if err := set.VerifyEnvelope([]byte(DatabasePayload(sampleDatabaseRow(), testServerID)), userEnvelope); err == nil {
		t.Error("user-row signature verifies on a database row")
	}
	if err := set.VerifyEnvelope([]byte(UserPayload(sampleUserRow(), testServerID)), userEnvelope); err != nil {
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
	if err := signDatabaseRow(&row, testServerID); err != nil {
		t.Fatalf("signing: %v", err)
	}
	VerifyDatabaseRow(&row, testServerID)
	if row.Trusted {
		t.Error("tombstone with mismatched uuid is trusted")
	}
	if !strings.Contains(row.UntrustedReason, "tombstone") {
		t.Errorf("reason %q does not name the structural failure", row.UntrustedReason)
	}

	good := sampleDatabaseRow()
	good.Uuid = TombstoneKey(good.ClusterId, good.DatabaseName)
	if err := signDatabaseRow(&good, testServerID); err != nil {
		t.Fatalf("signing good tombstone: %v", err)
	}
	VerifyDatabaseRow(&good, testServerID)
	if !good.Trusted {
		t.Errorf("correct tombstone is untrusted: %s", good.UntrustedReason)
	}

	for _, uuid := range []string{"cr:", "rn:two-parts", "cr:" + strings.Repeat("0", 34)} {
		bad := sampleDatabaseRow()
		bad.Uuid = uuid
		if err := signDatabaseRow(&bad, testServerID); err != nil {
			t.Fatalf("signing %q: %v", uuid, err)
		}
		VerifyDatabaseRow(&bad, testServerID)
		if bad.Trusted {
			t.Errorf("malformed intent key %q is trusted", uuid)
		}
	}
	// Any tail intentKey can produce is well-formed, hex or not: the
	// structural check mirrors intentKey, it does not impose UUID shape.
	for _, uuid := range []string{CreateKey("11111111-2222-3333-4444-555555555555"), RenameKey("11111111-2222-3333-4444-555555555555"), CreateKey("xyz")} {
		ok := sampleDatabaseRow()
		ok.Uuid = uuid
		if err := signDatabaseRow(&ok, testServerID); err != nil {
			t.Fatalf("signing %q: %v", uuid, err)
		}
		VerifyDatabaseRow(&ok, testServerID)
		if !ok.Trusted {
			t.Errorf("well-formed intent key %q is untrusted: %s", uuid, ok.UntrustedReason)
		}
	}

	user := sampleUserRow()
	user.Uuid = TombstoneKey(user.ClusterId, user.Username) // database variant, not user variant
	if err := signUserRow(&user, testServerID); err != nil {
		t.Fatalf("signing user row: %v", err)
	}
	VerifyUserRow(&user, testServerID)
	if user.Trusted {
		t.Error("user tombstone with the database key is trusted")
	}
}

// A: a row signed for one server identity fails verification under another
// (the signature covers the server identity), with a reason naming the
// payload mismatch.
func TestServerIdentityIsCovered(t *testing.T) {
	signer, set := testSignerAndVerifier(t)
	SetLedgerSigner(signer)
	SetLedgerVerifier(set)
	t.Cleanup(func() { SetLedgerSigner(nil); SetLedgerVerifier(nil) })

	row := sampleDatabaseRow()
	if err := signDatabaseRow(&row, testServerID); err != nil {
		t.Fatalf("signing: %v", err)
	}
	VerifyDatabaseRow(&row, testServerID)
	if !row.Trusted {
		t.Fatalf("row signed for its own server is untrusted: %s", row.UntrustedReason)
	}
	VerifyDatabaseRow(&row, "server-b-uid")
	if row.Trusted {
		t.Error("row signed for server A verifies for server B")
	}
	if !strings.Contains(row.UntrustedReason, "another cluster or server") {
		t.Errorf("reason %q does not explain that the row was written for another server", row.UntrustedReason)
	}
	user := sampleUserRow()
	if err := signUserRow(&user, testServerID); err != nil {
		t.Fatalf("signing user row: %v", err)
	}
	VerifyUserRow(&user, "server-b-uid")
	if user.Trusted {
		t.Error("user row signed for server A verifies for server B")
	}
	if err := signDatabaseRow(&row, ""); err == nil {
		t.Error("signing with no server identity succeeded")
	}
}

func TestZeroLeaseWritesEmptyPayloadField(t *testing.T) {
	row := sampleDatabaseRow()
	if !strings.HasSuffix(DatabasePayload(row, testServerID), "|0:") {
		t.Errorf("zero lease not written empty: %s", DatabasePayload(row, testServerID))
	}
	if !strings.HasSuffix(UserPayload(sampleUserRow(), testServerID), "|0:") {
		t.Error("zero lease not written empty for user payload")
	}
	// A live lease is written as a timestamp.
	row.LeaseUntil = time.Date(2026, 1, 3, 4, 5, 6, 123000000, time.UTC)
	if !strings.HasSuffix(DatabasePayload(row, testServerID), "2026-01-03T04:05:06.123Z") {
		t.Errorf("lease not formatted: %s", DatabasePayload(row, testServerID))
	}
}

func TestServerIdentityRoundTrip(t *testing.T) {
	if ServerIdentity(nil) != "" {
		t.Error("nil connection has a server identity")
	}
	ctx := WithServerIdentity(context.Background(), "server-a-uid")
	if got := ctx.Value(serverIdentityKey{}); got != "server-a-uid" {
		t.Errorf("server identity in context = %v, want server-a-uid", got)
	}
	if got := context.Background().Value(serverIdentityKey{}); got != nil {
		t.Errorf("context without an identity has one: %v", got)
	}
}
