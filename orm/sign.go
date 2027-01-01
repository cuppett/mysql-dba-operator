package orm

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Ledger row signing (issue #217, chunk C1a).
//
// Every row the operator writes carries an algorithm-tagged envelope over a
// length-prefixed canonical payload, and every exported read verifies this
// cluster's rows and reports the result on the row itself. A row without a
// verifying signature is untrusted: it never authorizes and blocks the name.
// Foreign rows are not verified; the existing cluster scoping is unchanged.
//
// The signer and verifier are interfaces keyed by (algorithm, key id), with a
// per-algorithm adapter, so a later chunk can add ML-DSA without touching the
// payload or the schema. C1a writes and accepts ES256 only.

const (
	// AlgES256 is the only algorithm C1a signs or accepts.
	AlgES256 = "ES256"
	// MaxEnvelopeLength bounds the signature column's envelope. The
	// verifier rejects anything longer, before decoding it.
	MaxEnvelopeLength = 8192
	// envelopeVersion prefixes both the stored envelope and the canonical
	// payload. It is v2: the payload now carries the server identity (the
	// AdminConnection's UID), so rows written under v1 fail closed.
	envelopeVersion = "v2"
	// TableDatabases and TableUsers name the ledger tables in errors and
	// canonical payloads.
	TableDatabases = "managed_databases"
	TableUsers     = "managed_users"
)

var (
	// ErrUntrustedRow is wrapped by errors for a ledger row of this cluster
	// that does not verify. Callers must block the name, never treat the
	// row as absent.
	ErrUntrustedRow = errors.New("untrusted ledger row")
	// errNoSigner and errNoVerifier fail closed when the operator's key
	// material has not been loaded.
	errNoSigner   = errors.New("no ledger signer is configured")
	errNoVerifier = errors.New("no ledger verifier is configured")
)

// UntrustedRowError describes one untrusted row of this cluster: the table
// it was read from, its uuid, cluster id and name, and why it failed.
type UntrustedRowError struct {
	Table     string
	Uuid      string
	ClusterID string
	Name      string
	Reason    string
}

func (e *UntrustedRowError) Error() string {
	return fmt.Sprintf("untrusted ledger row %s %s (%s/%s): %s", e.Table, e.Uuid, e.ClusterID, e.Name, e.Reason)
}

func (e *UntrustedRowError) Unwrap() error { return ErrUntrustedRow }

// Signer signs a canonical payload and names the algorithm and key it used.
// Sign returns the raw signature; Envelope wraps it in the stored form.
type Signer interface {
	Algorithm() string
	KeyID() string
	Sign(payload []byte) ([]byte, error)
}

// Envelope returns the stored envelope for payload, or an error when the
// signer cannot sign it.
func Envelope(s Signer, payload []byte) (string, error) {
	if s == nil {
		return "", errNoSigner
	}
	signature, err := s.Sign(payload)
	if err != nil {
		return "", fmt.Errorf("signing a ledger row: %w", err)
	}
	return envelopeVersion + ":" + s.Algorithm() + ":" + s.KeyID() + ":" +
		base64.StdEncoding.EncodeToString(signature), nil
}

// Verifier checks a raw signature over a payload for one (algorithm, key id).
type Verifier interface {
	Verify(payload []byte, signature []byte) error
}

// VerifierSet is the set of public keys verification is allowed to trust,
// keyed by (algorithm, key id). It is loaded from a Secret of public keys
// only and verification is offline: no network call on the read path.
type VerifierSet struct {
	byKey map[[2]string]Verifier
}

func NewVerifierSet() *VerifierSet {
	return &VerifierSet{byKey: map[[2]string]Verifier{}}
}

// Add registers a public key, computing its key id from the DER SPKI.
func (s *VerifierSet) Add(pub crypto.PublicKey) error {
	keyID, err := KeyID(pub)
	if err != nil {
		return err
	}
	verifier, err := NewVerifier(pub)
	if err != nil {
		return err
	}
	s.byKey[[2]string{AlgorithmOf(pub), keyID}] = verifier
	return nil
}

// AddSPKIPEM registers one public key in SPKI PEM form, as held in the
// verifiers Secret under "<keyid>.pem".
func (s *VerifierSet) AddSPKIPEM(pemBytes []byte) error {
	pub, err := ParsePublicKeyPEM(pemBytes)
	if err != nil {
		return err
	}
	return s.Add(pub)
}

// Has reports whether an (algorithm, key id) pair is in the set.
func (s *VerifierSet) Has(alg, keyID string) bool {
	if s == nil {
		return false
	}
	_, ok := s.byKey[[2]string{alg, keyID}]
	return ok
}

// VerifyEnvelope parses an envelope strictly and checks its signature over
// payload. Version must be v1, the algorithm must be allowed, the key id
// must be in the set, the base64 must decode, and the envelope must fit the
// cap. Anything else is an error: untrusted, never a caller-swallowed false.
func (s *VerifierSet) VerifyEnvelope(payload []byte, envelope string) error {
	if len(envelope) > MaxEnvelopeLength {
		return fmt.Errorf("envelope is %d bytes, over the %d byte cap", len(envelope), MaxEnvelopeLength)
	}
	parts := strings.Split(envelope, ":")
	if len(parts) != 4 {
		return fmt.Errorf("envelope has %d fields, want 4", len(parts))
	}
	if parts[0] != envelopeVersion {
		return fmt.Errorf("envelope version %q, want %q", parts[0], envelopeVersion)
	}
	alg, keyID := parts[1], parts[2]
	if !AllowedAlgorithms()[alg] {
		return fmt.Errorf("algorithm %q is not allowed", alg)
	}
	if keyID == "" || parts[3] == "" {
		return errors.New("envelope has an empty key id or signature")
	}
	signature, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return fmt.Errorf("decoding the envelope signature: %w", err)
	}
	if len(signature) == 0 {
		return errors.New("envelope signature is empty")
	}
	if s == nil {
		return errNoVerifier
	}
	verifier, ok := s.byKey[[2]string{alg, keyID}]
	if !ok {
		return fmt.Errorf("key id %q for %s is not in the verifier set", keyID, alg)
	}
	if err := verifier.Verify(payload, signature); err != nil {
		return fmt.Errorf("verifying the %s signature: %w", alg, err)
	}
	return nil
}

// AllowedAlgorithms is the cluster's allowed set: ES256 only in C1a.
func AllowedAlgorithms() map[string]bool {
	return map[string]bool{AlgES256: true}
}

// AlgorithmOf names the algorithm a public key belongs to.
func AlgorithmOf(pub crypto.PublicKey) string {
	if _, ok := pub.(*ecdsa.PublicKey); ok {
		return AlgES256
	}
	return ""
}

// KeyID is the first 16 hex characters of SHA-256 over the DER SPKI.
func KeyID(pub crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("encoding the public key: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])[:16], nil
}

// NewES256Signer adapts an ECDSA P-256 private key: it signs SHA-256 of the
// payload with crypto.SHA256, DER-encoded, per crypto.Signer semantics.
func NewES256Signer(priv *ecdsa.PrivateKey) (Signer, error) {
	if priv == nil || priv.Curve != elliptic.P256() {
		return nil, errors.New("ES256 signer needs an ECDSA P-256 private key")
	}
	keyID, err := KeyID(&priv.PublicKey)
	if err != nil {
		return nil, err
	}
	return &es256Signer{key: priv, keyID: keyID}, nil
}

type es256Signer struct {
	key   crypto.Signer
	keyID string
}

func (s *es256Signer) Algorithm() string { return AlgES256 }
func (s *es256Signer) KeyID() string     { return s.keyID }

func (s *es256Signer) Sign(payload []byte) ([]byte, error) {
	digest := sha256.Sum256(payload)
	return s.key.Sign(rand.Reader, digest[:], crypto.SHA256)
}

// NewVerifier builds the per-algorithm verifier for a public key.
func NewVerifier(pub crypto.PublicKey) (Verifier, error) {
	if key, ok := pub.(*ecdsa.PublicKey); ok {
		if key.Curve != elliptic.P256() {
			return nil, errors.New("ES256 verifier needs an ECDSA P-256 public key")
		}
		return &es256Verifier{key: key}, nil
	}
	return nil, fmt.Errorf("no verifier for a %T key", pub)
}

type es256Verifier struct{ key *ecdsa.PublicKey }

func (v *es256Verifier) Verify(payload []byte, signature []byte) error {
	digest := sha256.Sum256(payload)
	if !ecdsa.VerifyASN1(v.key, digest[:], signature) {
		return errors.New("signature does not match the payload: the row was altered, or written for another cluster or server")
	}
	return nil
}

// GenerateLedgerKey makes a fresh ECDSA P-256 keypair.
func GenerateLedgerKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// MarshalPrivateKeyPEM encodes a private key as PKCS#8, so a future
// ML-DSA key parses unchanged with ParsePKCS8PrivateKey.
func MarshalPrivateKeyPEM(priv crypto.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("encoding the private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParsePrivateKeyPEM reads a PKCS#8 private key in PEM form.
func ParsePrivateKeyPEM(pemBytes []byte) (crypto.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block in the private key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing the private key: %w", err)
	}
	return key, nil
}

// MarshalPublicKeyPEM encodes a public key as SPKI PEM.
func MarshalPublicKeyPEM(pub crypto.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("encoding the public key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// ParsePublicKeyPEM reads an SPKI public key in PEM form.
func ParsePublicKeyPEM(pemBytes []byte) (crypto.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block in the public key")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing the public key: %w", err)
	}
	return pub, nil
}

// The server identity is the AdminConnection's UID. It travels in the
// context of every connection the operator opens, and is part of every row's
// signed payload, so a row copied from one server's ledger to another's
// fails verification.
type serverIdentityKey struct{}

// WithServerIdentity returns a context carrying the identity of the database
// server whose ledger the connection reads and writes.
func WithServerIdentity(ctx context.Context, serverID string) context.Context {
	return context.WithValue(ctx, serverIdentityKey{}, serverID)
}

// ServerIdentity returns the server identity a connection carries, or "".
func ServerIdentity(gormDB *gorm.DB) string {
	if gormDB == nil || gormDB.Statement == nil || gormDB.Statement.Context == nil {
		return ""
	}
	id, _ := gormDB.Statement.Context.Value(serverIdentityKey{}).(string)
	return id
}

// requireServerIdentity is ServerIdentity for callers that would otherwise
// sign with no server identity: fail closed rather than sign a row no
// server would verify.
func requireServerIdentity(gormDB *gorm.DB) (string, error) {
	serverID := ServerIdentity(gormDB)
	if serverID == "" {
		return "", errors.New("no server identity is configured for this connection")
	}
	return serverID, nil
}

// The process-wide signer and verifier set, loaded once at startup from the
// ledger-key Secrets (see cmd). Reads and writes go through these, so no
// caller can read a row without verification or write one without a
// signature. A nil signer fails every write; a nil verifier marks every
// own-cluster row untrusted.
var (
	ledgerMu       sync.RWMutex
	ledgerSigner   Signer
	ledgerVerifier *VerifierSet
)

// SetLedgerSigner installs the signer used by every ledger write.
func SetLedgerSigner(s Signer) {
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	ledgerSigner = s
}

// SetLedgerVerifier installs the verifier set used by every ledger read.
func SetLedgerVerifier(v *VerifierSet) {
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	ledgerVerifier = v
}

// LedgerSigner returns the installed signer, or nil.
func LedgerSigner() Signer {
	ledgerMu.RLock()
	defer ledgerMu.RUnlock()
	return ledgerSigner
}

// LedgerVerifier returns the installed verifier set, or nil.
func LedgerVerifier() *VerifierSet {
	ledgerMu.RLock()
	defer ledgerMu.RUnlock()
	return ledgerVerifier
}

// AdminSweepResignDatabaseRow signs the stored database row again, under the
// current signer and for the connection's server identity. It exists for the
// C3 rotation re-sign sweep, run by an administrator over rows the operator
// itself wrote; it signs whatever row it finds, so a reconcile path must
// never call it — that would launder any untrusted row into a trusted one.
func AdminSweepResignDatabaseRow(gormDB *gorm.DB, clusterID string, uuid string) error {
	serverID, err := requireServerIdentity(gormDB)
	if err != nil {
		return err
	}
	var row ManagedDatabase
	if err := gormDB.First(&row, "cluster_id = BINARY ? AND uuid = ?", clusterID, uuid).Error; err != nil {
		return fmt.Errorf("reading the row to resign: %w", err)
	}
	if err := signDatabaseRow(&row, serverID); err != nil {
		return err
	}
	return gormDB.Exec("UPDATE "+DatabaseName+".managed_databases SET signature = ? WHERE cluster_id = BINARY ? AND uuid = ?",
		row.Signature, clusterID, uuid).Error
}

// AdminSweepResignUserRow is AdminSweepResignDatabaseRow for a user row.
func AdminSweepResignUserRow(gormDB *gorm.DB, clusterID string, uuid string) error {
	serverID, err := requireServerIdentity(gormDB)
	if err != nil {
		return err
	}
	var row ManagedUser
	if err := gormDB.First(&row, "cluster_id = BINARY ? AND uuid = ?", clusterID, uuid).Error; err != nil {
		return fmt.Errorf("reading the row to resign: %w", err)
	}
	if err := signUserRow(&row, serverID); err != nil {
		return err
	}
	return gormDB.Exec("UPDATE "+DatabaseName+".managed_users SET signature = ? WHERE cluster_id = BINARY ? AND uuid = ?",
		row.Signature, clusterID, uuid).Error
}

func signDatabaseRow(row *ManagedDatabase, serverID string) error {
	if serverID == "" {
		return errors.New("no server identity is configured for this connection")
	}
	envelope, err := Envelope(LedgerSigner(), []byte(DatabasePayload(*row, serverID)))
	if err != nil {
		return err
	}
	row.Signature = envelope
	return nil
}

func signUserRow(row *ManagedUser, serverID string) error {
	if serverID == "" {
		return errors.New("no server identity is configured for this connection")
	}
	envelope, err := Envelope(LedgerSigner(), []byte(UserPayload(*row, serverID)))
	if err != nil {
		return err
	}
	row.Signature = envelope
	return nil
}

// DatabasePayload is the canonical payload signed for a database row:
// v2|<table>| followed by <len>:<value> fields joined with |, in a fixed
// order. The length prefix is what makes cluster_id="a/b" unambiguous.
// serverID is the AdminConnection's UID: the identity of the server whose
// ledger holds the row. One process-wide key signs every AdminConnection, so
// without serverID a row copied from one server's ledger to another's would
// still verify; with it, a row written for another server fails verification.
func DatabasePayload(row ManagedDatabase, serverID string) string {
	return payload(TableDatabases,
		row.Uuid, row.ClusterId, serverID, row.Namespace, row.Name, row.DatabaseName,
		formatTime(row.CreatedAt), formatTime(row.UpdatedAt),
		row.GrantUid, formatLease(row.LeaseUntil))
}

// UserPayload is DatabasePayload for a user row.
func UserPayload(row ManagedUser, serverID string) string {
	return payload(TableUsers,
		row.Uuid, row.ClusterId, serverID, row.Namespace, row.Name, row.Username, row.Host,
		formatTime(row.CreatedAt), formatTime(row.UpdatedAt),
		row.GrantUid, formatLease(row.LeaseUntil))
}

func payload(table string, fields ...string) string {
	var b strings.Builder
	b.WriteString(envelopeVersion)
	b.WriteByte('|')
	b.WriteString(table)
	for _, field := range fields {
		b.WriteByte('|')
		b.WriteString(strconv.Itoa(len(field)))
		b.WriteByte(':')
		b.WriteString(field)
	}
	return b.String()
}

func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// formatLease writes a lease as empty when it is zero or the epoch
// sentinel, and as a timestamp otherwise.
func formatLease(t time.Time) string {
	if t.IsZero() || t.Equal(epochTime()) {
		return ""
	}
	return formatTime(t)
}

func epochTime() time.Time {
	return time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
}

// VerifyDatabaseRow checks one row against the verifier set for the given
// server identity (the AdminConnection's UID): structural invariants first,
// then the envelope. It sets Trusted and UntrustedReason. The row's own
// ClusterId and the serverID are both part of the payload, so a row written
// for another cluster or another server fails verification.
func VerifyDatabaseRow(row *ManagedDatabase, serverID string) {
	verifyRow(row, DatabasePayload(*row, serverID), row.Signature, func() string { return databaseShape(*row) })
}

// VerifyUserRow is VerifyDatabaseRow for a user row.
func VerifyUserRow(row *ManagedUser, serverID string) {
	verifyRow(row, UserPayload(*row, serverID), row.Signature, func() string { return userShape(*row) })
}

func verifyRow(row any, payloadText, envelope string, shape func() string) {
	if reason := shape(); reason != "" {
		setTrust(row, false, reason)
		return
	}
	if reason := envelopeReason(envelope, payloadText); reason != "" {
		setTrust(row, false, reason)
		return
	}
	setTrust(row, true, "")
}

func envelopeReason(envelope, payloadText string) string {
	if envelope == "" {
		return "signature is empty"
	}
	set := LedgerVerifier()
	if set == nil {
		return "no ledger verifier is configured"
	}
	if err := set.VerifyEnvelope([]byte(payloadText), envelope); err != nil {
		return err.Error()
	}
	return ""
}

func setTrust(row any, trusted bool, reason string) {
	switch r := row.(type) {
	case *ManagedDatabase:
		r.Trusted, r.UntrustedReason = trusted, reason
	case *ManagedUser:
		r.Trusted, r.UntrustedReason = trusted, reason
	}
}

// databaseShape enforces R5 for a database row, before any signature check.
func databaseShape(row ManagedDatabase) string {
	switch {
	case IsTombstoneKey(row.Uuid):
		if row.Uuid != TombstoneKey(row.ClusterId, row.DatabaseName) {
			return fmt.Sprintf("tombstone uuid %q is not TombstoneKey(%q, %q)", row.Uuid, row.ClusterId, row.DatabaseName)
		}
	case IsCreateKey(row.Uuid):
		if !intentShape(row.Uuid, "cr:") {
			return fmt.Sprintf("create key %q is not CreateKey of a UID-shaped tail", row.Uuid)
		}
	case strings.HasPrefix(row.Uuid, "rn:"):
		if !intentShape(row.Uuid, "rn:") {
			return fmt.Sprintf("rename key %q is not RenameKey of a UID-shaped tail", row.Uuid)
		}
	}
	return ""
}

// userShape enforces R5 for a user row, before any signature check.
func userShape(row ManagedUser) string {
	switch {
	case IsTombstoneKey(row.Uuid):
		if row.Uuid != TombstoneUserKey(row.ClusterId, row.Username, row.Host) {
			return fmt.Sprintf("tombstone uuid %q is not TombstoneUserKey(%q, %q, %q)", row.Uuid, row.ClusterId, row.Username, row.Host)
		}
	case IsCreateKey(row.Uuid):
		if !intentShape(row.Uuid, "cr:") {
			return fmt.Sprintf("create key %q is not CreateKey of a UID-shaped tail", row.Uuid)
		}
	case strings.HasPrefix(row.Uuid, "rn:"):
		if !intentShape(row.Uuid, "rn:") {
			return fmt.Sprintf("rename key %q is not RenameKey of a UID-shaped tail", row.Uuid)
		}
	}
	return ""
}

// intentShape reports whether key could be one intentKey builds: the
// prefix plus a non-empty, dash-free tail (intentKey strips dashes), with
// the total length inside the uuid column's 36-character size. It does not
// demand hex: intentKey imposes no such rule, and the operator's own
// fixtures and callers use UID strings of any shape. The tombstone check
// is the security-critical one; this only rejects keys no CreateKey or
// RenameKey call could ever produce.
func intentShape(key, prefix string) bool {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || rest == "" || len(key) > 36 {
		return false
	}
	return !strings.Contains(rest, "-")
}
