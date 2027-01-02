/*
Copyright 2022.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package orm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const DatabaseName = "zz_dba_operator"

type ManagedDatabase struct {
	Uuid string `gorm:"primaryKey;size:36"`
	// ClusterId is the cluster whose operator wrote the row. Rows of another
	// cluster are invisible: never matched, never blocking a name, never
	// removed. Every query compares it with BINARY, so ids differing only in
	// case are different clusters even under a case-insensitive column
	// collation. The index is for lookup speed only; the column's collation may
	// ignore case, so case-insensitive name comparison stays in Go.
	ClusterId    string `gorm:"size:36;not null;default:'';index:idx_cluster_database,priority:1"`
	Namespace    string `gorm:"size:64"`
	Name         string `gorm:"size:64"`
	DatabaseName string `gorm:"size:64;index:idx_cluster_database,priority:2"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// Signature is the signing envelope over the canonical payload (see
	// sign.go). NOT NULL, '' means untrusted. No NULL is ever a meaning.
	Signature string `gorm:"type:varbinary(8192);not null;default:''"`
	// LeaseUntil is the ownership lease; the epoch stands for no lease.
	// Signed. NOT NULL.
	LeaseUntil time.Time `gorm:"type:datetime(3);not null;default:'1970-01-01 00:00:00.000'"`
	// GrantUid names the OwnershipGrant this row was written under, or ''
	// when it was not. Signed. NOT NULL.
	GrantUid string `gorm:"type:char(36);not null;default:''"`
	// Trusted and UntrustedReason are set on read by verification of
	// this cluster's rows; they are never persisted.
	Trusted         bool   `gorm:"-"`
	UntrustedReason string `gorm:"-"`
}

func (ManagedDatabase) TableName() string {
	return DatabaseName + ".managed_databases"
}

type ManagedUser struct {
	Uuid string `gorm:"primaryKey;size:36"`
	// ClusterId is as ManagedDatabase.ClusterId.
	ClusterId string `gorm:"size:36;not null;default:'';index:idx_cluster_user,priority:1"`
	Namespace string `gorm:"size:64"`
	Name      string `gorm:"size:64"`
	Username  string `gorm:"size:32;index:idx_cluster_user,priority:2"`
	// Host is the host part of the account, as in 'username'@'host'.
	// The pair (Username, Host) is the account's identity; '%' is the
	// default, and legacy rows (written before this column existed) all
	// were '%' accounts, so MigrateLedger backfills them with it.
	Host      string `gorm:"size:255;not null;default:'%';index:idx_cluster_user,priority:3"`
	CreatedAt time.Time
	UpdatedAt time.Time
	// Signature, LeaseUntil, GrantUid, Trusted and UntrustedReason are as
	// on ManagedDatabase.
	Signature       string    `gorm:"type:varbinary(8192);not null;default:''"`
	LeaseUntil      time.Time `gorm:"type:datetime(3);not null;default:'1970-01-01 00:00:00.000'"`
	GrantUid        string    `gorm:"type:char(36);not null;default:''"`
	Trusted         bool      `gorm:"-"`
	UntrustedReason string    `gorm:"-"`
}

func (ManagedUser) TableName() string {
	return DatabaseName + ".managed_users"
}

type DatabaseSchema struct {
	SchemaName          string `gorm:"size:64;column:SCHEMA_NAME"`
	DefaultCharacterSet string `gorm:"size:64;column:DEFAULT_CHARACTER_SET_NAME"`
	DefaultCollation    string `gorm:"size:64;column:DEFAULT_COLLATION_NAME"`
}

func (DatabaseSchema) TableName() string {
	return "INFORMATION_SCHEMA.SCHEMATA"
}

type MySqlUser struct {
	Host   string `gorm:"primaryKey;size:255;column:Host"`
	User   string `gorm:"primaryKey;size:32;column:User"`
	Plugin string `gorm:"size:64;column:plugin"`
}

func (MySqlUser) TableName() string {
	return "mysql.user"
}

type MySqlDb struct {
	Host string `gorm:"primaryKey;size:255;column:Host"`
	User string `gorm:"primaryKey;size:32;column:User"`
	Db   string `gorm:"size:64;column:Db"`
}

func (MySqlDb) TableName() string {
	return "mysql.db"
}

// GrantOptionColumn is the mysql.db column for WITH GRANT OPTION. Every other
// privilege column is set by GRANT ALL.
const GrantOptionColumn = "Grant_priv"

// DatabaseGrant is a database-level grant: one row of mysql.db.
type DatabaseGrant struct {
	Host string
	User string
	// Db is the stored pattern.
	Db string
	// Columns holds each privilege column of the row and whether it is set.
	// The columns differ between servers and versions.
	Columns map[string]bool
}

// AccountDatabaseGrants returns the database-level grants held by the account.
func AccountDatabaseGrants(gormDB *gorm.DB, user string, host string) ([]DatabaseGrant, error) {
	grants, err := databaseGrants(gormDB, "SELECT * FROM mysql.db WHERE User = ? AND Host = ?", user, host)
	if err != nil {
		return nil, fmt.Errorf("reading the database grants of %q: %w", user, err)
	}
	return grants, nil
}

// DatabaseGrantsOn returns the database-level grants, of every account, whose
// stored pattern is one of those given.
func DatabaseGrantsOn(gormDB *gorm.DB, patterns []string) ([]DatabaseGrant, error) {
	grants, err := databaseGrants(gormDB, "SELECT * FROM mysql.db WHERE Db IN ?", patterns)
	if err != nil {
		return nil, fmt.Errorf("reading the grants on %q: %w", patterns, err)
	}
	return grants, nil
}

func databaseGrants(gormDB *gorm.DB, query string, args ...any) ([]DatabaseGrant, error) {
	var rows []map[string]any
	if err := gormDB.Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}

	text := func(value any) string {
		if raw, ok := value.([]byte); ok {
			return string(raw)
		}
		return fmt.Sprint(value)
	}

	grants := make([]DatabaseGrant, 0, len(rows))
	for _, row := range rows {
		grant := DatabaseGrant{Columns: map[string]bool{}}
		for column, value := range row {
			switch {
			case column == "Host":
				grant.Host = text(value)
			case column == "User":
				grant.User = text(value)
			case column == "Db":
				grant.Db = text(value)
			case strings.HasSuffix(column, "_priv"):
				grant.Columns[column] = text(value) == "Y"
			}
		}
		grants = append(grants, grant)
	}
	return grants, nil
}

// GrantNaming describes how the server reads database names in grants.
type GrantNaming struct {
	// PartialRevokes is MySQL's partial_revokes: names in grants are literal.
	PartialRevokes bool
	// LowerCaseNames means the server does not keep the case of names.
	LowerCaseNames bool
}

// SameName reports whether two database names or patterns are the same one to
// the server.
func (in GrantNaming) SameName(a string, b string) bool {
	if in.LowerCaseNames {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// ReadGrantNaming asks the server how it reads database names in grants.
// Servers without a variable (MariaDB has no partial_revokes) report it unset.
func ReadGrantNaming(gormDB *gorm.DB) (GrantNaming, error) {
	var naming GrantNaming
	var variables []struct {
		Name  string `gorm:"column:Variable_name"`
		Value string `gorm:"column:Value"`
	}

	query := "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('partial_revokes', 'lower_case_table_names')"
	if err := gormDB.Raw(query).Scan(&variables).Error; err != nil {
		return naming, fmt.Errorf("reading server variables: %w", err)
	}

	for _, variable := range variables {
		switch variable.Name {
		case "partial_revokes":
			naming.PartialRevokes = variable.Value == "ON"
		case "lower_case_table_names":
			naming.LowerCaseNames = variable.Value != "0"
		}
	}
	return naming, nil
}

// DatabaseRowGone reports whether the Kubernetes resource recorded by a ledger
// row is gone or has been replaced, so a resource of the row's own namespace
// may resume the name. An error means that could not be determined.
type DatabaseRowGone func(ManagedDatabase) (bool, error)

// UserRowGone is DatabaseRowGone for a user ledger row.
type UserRowGone func(ManagedUser) (bool, error)

// DatabaseRecords returns this cluster's ledger rows for a database name. The
// SQL prefilter is LOWER(database_name) = LOWER(?), at least as broad as
// GrantNaming.SameName whatever the column's collation is (a binary collation
// would otherwise miss the row a case-insensitive server folds onto); SameName
// remains the exact post-filter in Go. The tables are tiny, so losing the index
// on this predicate is acceptable.
func DatabaseRecords(gormDB *gorm.DB, clusterID string, name string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "cluster_id = BINARY ? AND LOWER(database_name) = LOWER(?)", clusterID, name).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	for i := range records {
		VerifyDatabaseRow(&records[i], ServerIdentity(gormDB))
	}
	return records, nil
}

// UserRecords returns this cluster's ledger rows for one account: a user
// name at one host. As DatabaseRecords: the LOWER prefilter is broad
// whatever the column collation, and the exact Username comparison stays
// in Go. The host prefilter is LOWER too, as host matching is
// case-insensitive on the server.
func UserRecords(gormDB *gorm.DB, clusterID string, name string, host string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "cluster_id = BINARY ? AND LOWER(username) = LOWER(?) AND LOWER(host) = LOWER(?)", clusterID, name, host).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	for i := range records {
		VerifyUserRow(&records[i], ServerIdentity(gormDB))
	}
	return records, nil
}

// DatabaseTombstoneClaims returns every tombstone row for a database name,
// from every cluster. Unlike DatabaseRecords it is not scoped by cluster_id:
// a tombstone is a reservation of the name itself, so a cluster must see
// another cluster's tombstone to refuse the name. The caller decides which
// tombstones block it: only its own cluster's tombstone for its own
// namespace is claimable. Owner and intent rows are not returned. Only
// rows of clusterID are verified; foreign rows are not verified.
func DatabaseTombstoneClaims(gormDB *gorm.DB, clusterID string, name string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "LOWER(database_name) = LOWER(?)", name).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	claims := records[:0]
	for _, record := range records {
		if IsTombstoneKey(record.Uuid) {
			if record.ClusterId == clusterID {
				VerifyDatabaseRow(&record, ServerIdentity(gormDB))
			}
			claims = append(claims, record)
		}
	}
	return claims, nil
}

// UserTombstoneClaims returns every tombstone row for one account, from
// every cluster. As DatabaseTombstoneClaims, it is not scoped by cluster_id.
// Only rows of clusterID are verified; foreign rows are not verified.
func UserTombstoneClaims(gormDB *gorm.DB, clusterID string, name string, host string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "LOWER(username) = LOWER(?) AND LOWER(host) = LOWER(?)", name, host).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	claims := records[:0]
	for _, record := range records {
		if IsTombstoneKey(record.Uuid) && strings.EqualFold(record.Username, name) &&
			strings.EqualFold(record.Host, host) {
			if record.ClusterId == clusterID {
				VerifyUserRow(&record, ServerIdentity(gormDB))
			}
			claims = append(claims, record)
		}
	}
	return claims, nil
}

// A resource's ledger row, keyed by its UID, says what belongs to it. Before
// creating or renaming anything it also writes a row under one of these keys,
// naming what is about to exist, so that an interrupted step can be finished.
// No UID has this form.

// CreateKey is the key of the row noting that a resource is about to create
// what it names.
func CreateKey(uid string) string { return intentKey("cr:", uid) }

// IsCreateKey reports whether the key is one CreateKey gives.
func IsCreateKey(key string) bool { return strings.HasPrefix(key, "cr:") }

// RenameKey is the key of the row noting that a resource is about to rename its
// account to the one it names.
func RenameKey(uid string) string { return intentKey("rn:", uid) }

// TombstoneKey is the key of the row that keeps a name for the namespace whose
// resource owned it, after that resource was deleted. It is deterministic per
// (cluster, name), so the primary key itself guarantees at most one tombstone
// per name. No UID has this form.
func TombstoneKey(clusterID, name string) string {
	sum := sha256.Sum256([]byte(clusterID + "/" + name))
	// The size of the uuid column: "ts:" and 33 hex characters.
	return "ts:" + hex.EncodeToString(sum[:])[:33]
}

// TombstoneUserKey is the tombstone key for one account: the username at
// one host. Two hosts of the same username have different tombstones, and
// a user tombstone never collides with a database tombstone.
func TombstoneUserKey(clusterID, name string, host string) string {
	sum := sha256.Sum256([]byte(clusterID + "/" + name + "@" + host))
	return "ts:" + hex.EncodeToString(sum[:])[:33]
}

// IsTombstoneKey reports whether the key is one TombstoneKey gives.
func IsTombstoneKey(key string) bool { return strings.HasPrefix(key, "ts:") }

func intentKey(prefix string, uid string) string {
	key := prefix + strings.ReplaceAll(uid, "-", "")
	// The size of the uuid column.
	if len(key) > 36 {
		key = key[:36]
	}
	return key
}

// DatabaseRows returns this cluster's ledger rows with any of the keys, by key.
func DatabaseRows(gormDB *gorm.DB, clusterID string, keys ...string) (map[string]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "cluster_id = BINARY ? AND uuid IN ?", clusterID, keys).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	rows := map[string]ManagedDatabase{}
	for _, record := range records {
		VerifyDatabaseRow(&record, ServerIdentity(gormDB))
		rows[record.Uuid] = record
	}
	return rows, nil
}

// UserRows returns this cluster's ledger rows with any of the keys, by key.
func UserRows(gormDB *gorm.DB, clusterID string, keys ...string) (map[string]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "cluster_id = BINARY ? AND uuid IN ?", clusterID, keys).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	rows := map[string]ManagedUser{}
	for _, record := range records {
		VerifyUserRow(&record, ServerIdentity(gormDB))
		rows[record.Uuid] = record
	}
	return rows, nil
}

// DeleteDatabaseRows removes this cluster's ledger rows with any of the keys.
func DeleteDatabaseRows(gormDB *gorm.DB, clusterID string, keys ...string) error {
	if err := gormDB.Delete(&ManagedDatabase{}, "cluster_id = BINARY ? AND uuid IN ?", clusterID, keys).Error; err != nil {
		return fmt.Errorf("removing database ownership records: %w", err)
	}
	return nil
}

// DeleteUserRows removes this cluster's ledger rows with any of the keys.
func DeleteUserRows(gormDB *gorm.DB, clusterID string, keys ...string) error {
	if err := gormDB.Delete(&ManagedUser{}, "cluster_id = BINARY ? AND uuid IN ?", clusterID, keys).Error; err != nil {
		return fmt.Errorf("removing user ownership records: %w", err)
	}
	return nil
}

// DatabaseRowsByName returns every cluster's ledger rows for a database
// name, of every kind (owner, intent and tombstone). Only this cluster's
// rows are verified; foreign rows carry no trust verdict — the caller
// distinguishes them by ClusterId. Grant eligibility is the only reader:
// it must see a foreign row to refuse or to take it over, and no other
// path may delete one.
func DatabaseRowsByName(gormDB *gorm.DB, clusterID string, name string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "LOWER(database_name) = LOWER(?)", name).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	for i := range records {
		if records[i].ClusterId == clusterID {
			VerifyDatabaseRow(&records[i], ServerIdentity(gormDB))
		}
	}
	return records, nil
}

// UserRowsByName is DatabaseRowsByName for one account: a user name at one
// host.
func UserRowsByName(gormDB *gorm.DB, clusterID string, name string, host string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "LOWER(username) = LOWER(?) AND LOWER(host) = LOWER(?)", name, host).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	for i := range records {
		if records[i].ClusterId == clusterID {
			VerifyUserRow(&records[i], ServerIdentity(gormDB))
		}
	}
	return records, nil
}

// DatabaseRowsInNamespace returns every cluster's ledger rows bound to a
// namespace, of every kind. Only this cluster's rows are verified, as in
// DatabaseRowsByName. A namespace-wide grant enumerates this way.
func DatabaseRowsInNamespace(gormDB *gorm.DB, clusterID string, namespace string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "namespace = ?", namespace).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	for i := range records {
		if records[i].Namespace == namespace && records[i].ClusterId == clusterID {
			VerifyDatabaseRow(&records[i], ServerIdentity(gormDB))
		}
	}
	return records, nil
}

// UserRowsInNamespace is DatabaseRowsInNamespace for accounts.
func UserRowsInNamespace(gormDB *gorm.DB, clusterID string, namespace string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "namespace = ?", namespace).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	for i := range records {
		if records[i].Namespace == namespace && records[i].ClusterId == clusterID {
			VerifyUserRow(&records[i], ServerIdentity(gormDB))
		}
	}
	return records, nil
}

// DatabaseRowsForCluster returns every database ledger row this cluster owns,
// of every kind, verified. It is the whole-ledger read the AdminConnection
// reconciler runs to decide LedgerVerifiable. Foreign rows are not returned.
func DatabaseRowsForCluster(gormDB *gorm.DB, clusterID string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "cluster_id = BINARY ?", clusterID).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	for i := range records {
		VerifyDatabaseRow(&records[i], ServerIdentity(gormDB))
	}
	return records, nil
}

// UserRowsForCluster is DatabaseRowsForCluster for the accounts table.
func UserRowsForCluster(gormDB *gorm.DB, clusterID string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "cluster_id = BINARY ?", clusterID).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	for i := range records {
		VerifyUserRow(&records[i], ServerIdentity(gormDB))
	}
	return records, nil
}

// OwnDatabaseRow returns this cluster's ledger row with the given uuid,
// looked up by uuid alone — regardless of the row's cluster_id. It is for the
// own-resource trust checks: a SQL writer who changes only cluster_id on a
// resource's own row must still surface as an untrusted row of this resource
// (reason "cluster_id changed"), not vanish from both lookups. A row that
// verifies for another cluster is still returned, marked untrusted with the
// cluster_id reason; a row that verifies for this cluster is trusted.
func OwnDatabaseRow(gormDB *gorm.DB, clusterID, uuid string) (ManagedDatabase, bool, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "uuid = ?", uuid).Error; err != nil {
		return ManagedDatabase{}, false, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	if len(records) == 0 {
		return ManagedDatabase{}, false, nil
	}
	row := records[0]
	if row.ClusterId != clusterID {
		row.Trusted = false
		row.UntrustedReason = "cluster_id changed: row carries cluster_id " + row.ClusterId +
			", not this cluster's " + clusterID
		return row, true, nil
	}
	VerifyDatabaseRow(&row, ServerIdentity(gormDB))
	return row, true, nil
}

// OwnUserRow is OwnDatabaseRow for an account row.
func OwnUserRow(gormDB *gorm.DB, clusterID, uuid string) (ManagedUser, bool, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "uuid = ?", uuid).Error; err != nil {
		return ManagedUser{}, false, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	if len(records) == 0 {
		return ManagedUser{}, false, nil
	}
	row := records[0]
	if row.ClusterId != clusterID {
		row.Trusted = false
		row.UntrustedReason = "cluster_id changed: row carries cluster_id " + row.ClusterId +
			", not this cluster's " + clusterID
		return row, true, nil
	}
	VerifyUserRow(&row, ServerIdentity(gormDB))
	return row, true, nil
}

// lockStrength is SELECT ... FOR UPDATE for the grant reconciler's row locks.
const lockStrength = "UPDATE"

// LockDatabaseRowsForName locks and returns every ledger row for a database
// name, from every cluster, with SELECT ... FOR UPDATE. Own-cluster rows are
// verified. It is the one-transaction eligibility read the grant reconciler
// takes before writing or replacing a reservation, so a reconcile cannot
// claim the name between the check and the write. The ledger tables are InnoDB
// (MigrateLedger makes them so), so the row locks hold.
func LockDatabaseRowsForName(tx *gorm.DB, clusterID string, name string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := tx.Clauses(clause.Locking{Strength: lockStrength}).
		Find(&records, "LOWER(database_name) = LOWER(?)", name).Error; err != nil {
		return nil, fmt.Errorf("locking the database ownership ledger rows for %q: %w", name, err)
	}
	for i := range records {
		if records[i].ClusterId == clusterID {
			VerifyDatabaseRow(&records[i], ServerIdentity(tx))
		}
	}
	return records, nil
}

// LockUserRowsByName is LockDatabaseRowsForName for one account name at one
// host.
func LockUserRowsByName(tx *gorm.DB, clusterID string, name string, host string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := tx.Clauses(clause.Locking{Strength: lockStrength}).
		Find(&records, "LOWER(username) = LOWER(?) AND LOWER(host) = LOWER(?)", name, host).Error; err != nil {
		return nil, fmt.Errorf("locking the user ownership ledger rows for %q: %w", name, err)
	}
	for i := range records {
		if records[i].ClusterId == clusterID {
			VerifyUserRow(&records[i], ServerIdentity(tx))
		}
	}
	return records, nil
}

// LockDatabaseRowsInNamespace locks and returns every ledger row bound to a
// namespace, of every kind and cluster, with SELECT ... FOR UPDATE. Own-cluster
// rows are verified.
func LockDatabaseRowsInNamespace(tx *gorm.DB, clusterID string, namespace string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := tx.Clauses(clause.Locking{Strength: lockStrength}).
		Find(&records, "namespace = ?", namespace).Error; err != nil {
		return nil, fmt.Errorf("locking the database ownership ledger rows in namespace %q: %w", namespace, err)
	}
	for i := range records {
		if records[i].Namespace == namespace && records[i].ClusterId == clusterID {
			VerifyDatabaseRow(&records[i], ServerIdentity(tx))
		}
	}
	return records, nil
}

// LockUserRowsInNamespace is LockDatabaseRowsInNamespace for accounts.
func LockUserRowsInNamespace(tx *gorm.DB, clusterID string, namespace string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := tx.Clauses(clause.Locking{Strength: lockStrength}).
		Find(&records, "namespace = ?", namespace).Error; err != nil {
		return nil, fmt.Errorf("locking the user ownership ledger rows in namespace %q: %w", namespace, err)
	}
	for i := range records {
		if records[i].Namespace == namespace && records[i].ClusterId == clusterID {
			VerifyUserRow(&records[i], ServerIdentity(tx))
		}
	}
	return records, nil
}

// ServerNow reads the server's clock, NOW(3). Lease decisions compare a
// row's lease_until against the server's time, never a cluster clock.
func ServerNow(gormDB *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := gormDB.Raw("SELECT NOW(3)").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("reading the server clock: %w", err)
	}
	return now, nil
}

// LeaseExpired reports whether a lease has lapsed as of the given server
// time. A zero or epoch lease (tombstones) reads as expired. The takeover
// lease guard does not rely on this alone for owner rows: an owner row
// carrying no lease is not takeable, only pending (see the grant
// reconciler), so the epoch sentinel never makes a live foreign owner row
// takeable.
func LeaseExpired(leaseUntil, now time.Time) bool {
	return leaseUntil.IsZero() || leaseUntil.Equal(epochTime()) || !leaseUntil.After(now)
}

// HasLease reports whether a lease_until is a real lease: neither zero nor
// the epoch sentinel, which stands for no lease at all (tombstones).
func HasLease(leaseUntil time.Time) bool {
	return !leaseUntil.IsZero() && !leaseUntil.Equal(epochTime())
}

// LeaseDue reports whether an owner row should be renewed at server time
// now: when its lease is less than half the timeout away, or when it
// carries no lease at all, so rows written before leases existed are
// stamped on their first renewal pass.
func LeaseDue(leaseUntil, now time.Time, leaseTimeout time.Duration) bool {
	return !HasLease(leaseUntil) || leaseUntil.Sub(now) < leaseTimeout/2
}

// WriteGrantedDatabaseTombstone writes this cluster's signed ts:
// reservation for databaseName in namespace under an OwnershipGrant, with
// the grant's UID in the payload. The tenant's Database then adopts
// through the ordinary *Adoptable path. It is the only way a grant
// admits a name; the reservation is claimed by RecordDatabase as any
// other tombstone is.
func WriteGrantedDatabaseTombstone(gormDB *gorm.DB, clusterID, grantUID, namespace, databaseName string) (string, error) {
	now := time.Now()
	key := TombstoneKey(clusterID, databaseName)
	tombstone := ManagedDatabase{
		Uuid: key, ClusterId: clusterID, Namespace: namespace, Name: databaseName,
		DatabaseName: databaseName, CreatedAt: now, UpdatedAt: now, GrantUid: grantUID,
	}
	if err := writeSignedDatabaseRow(gormDB, clusterID, tombstone, 0); err != nil {
		return "", fmt.Errorf("writing the granted database tombstone: %w", err)
	}
	return key, nil
}

// WriteGrantedUserTombstone is WriteGrantedDatabaseTombstone for an
// account: username at host.
func WriteGrantedUserTombstone(gormDB *gorm.DB, clusterID, grantUID, namespace, username, host string) (string, error) {
	if host == "" {
		host = "%"
	}
	now := time.Now()
	key := TombstoneUserKey(clusterID, username, host)
	tombstone := ManagedUser{
		Uuid: key, ClusterId: clusterID, Namespace: namespace, Name: username,
		Username: username, Host: host, CreatedAt: now, UpdatedAt: now, GrantUid: grantUID,
	}
	if err := writeSignedUserRow(gormDB, clusterID, tombstone, 0); err != nil {
		return "", fmt.Errorf("writing the granted user tombstone: %w", err)
	}
	return key, nil
}

// writeSignedDatabaseRow writes record in one statement, signed before the
// write. The upsert names every column, so the row stores exactly the
// signed values: Save would restamp UpdatedAt, and Omitting it would
// leave the column at its default. The row is then read back once and
// must verify, or the write is an error. GrantUid is taken as given:
// "" unless the row is written under an OwnershipGrant.
//
// Owner rows (a resource UID, or a cr:/rn: intent key) carry a real
// lease, stamped from the server clock: ServerNow(db) + leaseTimeout,
// inside the signature. Tombstone rows keep the epoch sentinel: a
// reservation is permanent until claimed or superseded, so it never
// carries a lease. A non-positive leaseTimeout stamps the epoch too,
// for callers that resolved no timeout.
func writeSignedDatabaseRow(gormDB *gorm.DB, clusterID string, record ManagedDatabase, leaseTimeout time.Duration) error {
	record.ClusterId = clusterID
	serverID, err := requireServerIdentity(gormDB)
	if err != nil {
		return err
	}
	if err := checkDatabaseNotAnotherClusters(gormDB, clusterID, record.Uuid); err != nil {
		return err
	}
	lease, err := stampLease(gormDB, record.Uuid, leaseTimeout)
	if err != nil {
		return err
	}
	record.LeaseUntil = lease
	// DATETIME(3) stores milliseconds and rounds on write; sign the
	// truncated values so the payload matches what the row reads back.
	record.CreatedAt = record.CreatedAt.Truncate(time.Millisecond)
	record.UpdatedAt = record.UpdatedAt.Truncate(time.Millisecond)
	if err := signDatabaseRow(&record, serverID); err != nil {
		return fmt.Errorf("signing the database ledger row: %w", err)
	}
	if err := gormDB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "uuid"}},
		DoUpdates: databaseRowUpdates(record),
	}).Create(&record).Error; err != nil {
		return fmt.Errorf("recording database ownership: %w", err)
	}
	rows, err := DatabaseRows(gormDB, clusterID, record.Uuid)
	if err != nil {
		return err
	}
	if row, ok := rows[record.Uuid]; !ok || !row.Trusted {
		reason := "row is missing after writing it"
		if ok {
			reason = row.UntrustedReason
		}
		return fmt.Errorf("database ledger row %s did not verify after writing: %s", record.Uuid, reason)
	}
	return nil
}

// stampLease returns the lease_until a row of the given uuid should
// carry: the epoch sentinel for tombstones and for a non-positive
// timeout, and otherwise the server clock plus leaseTimeout, truncated
// to the millisecond DATETIME(3) stores, so the signed payload matches
// what the row reads back.
func stampLease(gormDB *gorm.DB, uuid string, leaseTimeout time.Duration) (time.Time, error) {
	if IsTombstoneKey(uuid) || leaseTimeout <= 0 {
		return epochTime(), nil
	}
	now, err := ServerNow(gormDB)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the server clock for the lease: %w", err)
	}
	return now.Add(leaseTimeout).Truncate(time.Millisecond), nil
}

// writeSignedUserRow is writeSignedDatabaseRow for a user row.
func writeSignedUserRow(gormDB *gorm.DB, clusterID string, record ManagedUser, leaseTimeout time.Duration) error {
	record.ClusterId = clusterID
	serverID, err := requireServerIdentity(gormDB)
	if err != nil {
		return err
	}
	if err := checkUserNotAnotherClusters(gormDB, clusterID, record.Uuid); err != nil {
		return err
	}
	lease, err := stampLease(gormDB, record.Uuid, leaseTimeout)
	if err != nil {
		return err
	}
	record.LeaseUntil = lease
	record.CreatedAt = record.CreatedAt.Truncate(time.Millisecond)
	record.UpdatedAt = record.UpdatedAt.Truncate(time.Millisecond)
	if err := signUserRow(&record, serverID); err != nil {
		return fmt.Errorf("signing the user ledger row: %w", err)
	}
	if err := gormDB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "uuid"}},
		DoUpdates: userRowUpdates(record),
	}).Create(&record).Error; err != nil {
		return fmt.Errorf("recording user ownership: %w", err)
	}
	rows, err := UserRows(gormDB, clusterID, record.Uuid)
	if err != nil {
		return err
	}
	if row, ok := rows[record.Uuid]; !ok || !row.Trusted {
		reason := "row is missing after writing it"
		if ok {
			reason = row.UntrustedReason
		}
		return fmt.Errorf("user ledger row %s did not verify after writing: %s", record.Uuid, reason)
	}
	return nil
}

// checkDatabaseNotAnotherClusters refuses an upsert that would overwrite a
// row which verifies under another cluster_id. The primary key is uuid alone,
// so a foreign row seeded at this resource's UID (or at a name reservation's
// key) would otherwise be silently rewritten — a takeover, not a reconcile. A
// foreign row that fails to verify cannot be shown to belong to anyone, so
// the signed upsert of the owning cluster replaces it.
func checkDatabaseNotAnotherClusters(gormDB *gorm.DB, clusterID, uuid string) error {
	var foreign []ManagedDatabase
	if err := gormDB.Find(&foreign, "uuid = ? AND cluster_id <> BINARY ?", uuid, clusterID).Error; err != nil {
		return fmt.Errorf("reading the ledger row before writing it: %w", err)
	}
	for i := range foreign {
		VerifyDatabaseRow(&foreign[i], ServerIdentity(gormDB))
		if foreign[i].Trusted {
			return fmt.Errorf("refusing to overwrite database ledger row %s: it verifies under another cluster %q",
				uuid, foreign[i].ClusterId)
		}
	}
	return nil
}

// checkUserNotAnotherClusters is checkDatabaseNotAnotherClusters for an
// account row.
func checkUserNotAnotherClusters(gormDB *gorm.DB, clusterID, uuid string) error {
	var foreign []ManagedUser
	if err := gormDB.Find(&foreign, "uuid = ? AND cluster_id <> BINARY ?", uuid, clusterID).Error; err != nil {
		return fmt.Errorf("reading the ledger row before writing it: %w", err)
	}
	for i := range foreign {
		VerifyUserRow(&foreign[i], ServerIdentity(gormDB))
		if foreign[i].Trusted {
			return fmt.Errorf("refusing to overwrite user ledger row %s: it verifies under another cluster %q",
				uuid, foreign[i].ClusterId)
		}
	}
	return nil
}

// row: every column but the uuid key, so a rewrite stores exactly the
// signed values rather than restamping any of them.
func databaseRowUpdates(record ManagedDatabase) clause.Set {
	return clause.Assignments(map[string]any{
		"cluster_id": record.ClusterId, "namespace": record.Namespace,
		"name": record.Name, "database_name": record.DatabaseName,
		"created_at": record.CreatedAt, "updated_at": record.UpdatedAt,
		"signature": record.Signature, "lease_until": record.LeaseUntil,
		"grant_uid": record.GrantUid,
	})
}

// userRowUpdates is databaseRowUpdates for a user row.
func userRowUpdates(record ManagedUser) clause.Set {
	return clause.Assignments(map[string]any{
		"cluster_id": record.ClusterId, "namespace": record.Namespace,
		"name": record.Name, "username": record.Username, "host": record.Host,
		"created_at": record.CreatedAt, "updated_at": record.UpdatedAt,
		"signature": record.Signature, "lease_until": record.LeaseUntil,
		"grant_uid": record.GrantUid,
	})
}

// RecordDatabase writes record and removes every other claim on its database
// name that nameFree has let go: a same-namespace row whose resource is gone or
// replaced (including a tombstone, which is claimed), and this resource's own
// earlier keys. A row of another namespace is never claimed, replaced or
// removed — regardless of whether its Kubernetes object still exists — because
// a leftover row binds the name to the namespace recorded in it. Call it only
// when the name is proven free: just after creating the database, or while it
// does not exist. sameName reports whether a recorded name is this database.
// own lists further keys of the same resource, whose rows are kept.
// leaseTimeout is the AdminConnection's leaseTimeout: owner rows are
// stamped ServerNow(db) + leaseTimeout, inside the signature.
func RecordDatabase(gormDB *gorm.DB, clusterID string, record ManagedDatabase, leaseTimeout time.Duration,
	sameName func(string) bool, own ...string) error {
	others, err := DatabaseRecords(gormDB, clusterID, record.DatabaseName)
	if err != nil {
		return err
	}
	record.ClusterId = clusterID

	// The claim: a tombstone or stale row of this namespace is taken over. Its
	// created_at carries to the row written now; when that row is an intent
	// note, the owner row written after it inherits the note's in turn.
	var claimed, stale []string
	createdAt := time.Time{}
	inherit := func(row ManagedDatabase) {
		if !row.CreatedAt.IsZero() && (createdAt.IsZero() || row.CreatedAt.Before(createdAt)) {
			createdAt = row.CreatedAt
		}
	}
	for _, other := range others {
		if other.Uuid == record.Uuid || !sameName(other.DatabaseName) {
			continue
		}
		if !other.Trusted {
			return &UntrustedRowError{Table: TableDatabases, Uuid: other.Uuid, ClusterID: other.ClusterId,
				Name: other.DatabaseName, Reason: other.UntrustedReason}
		}
		if other.Namespace != record.Namespace {
			// Another namespace's row keeps the name for its namespace.
			continue
		}
		if IsTombstoneKey(other.Uuid) {
			claimed = append(claimed, other.Uuid)
			if record.GrantUid == "" && other.GrantUid != "" {
				// Carrying the reservation's grant_uid into the owner row
				// keeps its provenance: a tenant claiming a granted
				// reservation before the grant's status write lands leaves
				// the grant recognisable as applied.
				record.GrantUid = other.GrantUid
			}
			inherit(other)
			continue
		}
		if slices.Contains(own, other.Uuid) {
			inherit(other)
			continue
		}
		stale = append(stale, other.Uuid)
		inherit(other)
	}

	// Real timestamps: Save() updates first, and MySQL 9.x strict mode rejects
	// a zero date, which also prevents the insert that would follow.
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	record.CreatedAt, record.UpdatedAt = createdAt, time.Now()
	// Save, not Create: the record is still there when an object dropped
	// outside the operator is created again. The write is signed and
	// self-verified by writeSignedDatabaseRow.
	if err := writeSignedDatabaseRow(gormDB, clusterID, record, leaseTimeout); err != nil {
		return err
	}
	// Only once the new row is in: a failed write must not release the name.
	for _, key := range append(stale, claimed...) {
		if err := gormDB.Delete(&ManagedDatabase{}, "cluster_id = BINARY ? AND uuid = ?", clusterID, key).Error; err != nil {
			return fmt.Errorf("removing a stale database ownership record: %w", err)
		}
	}
	return nil
}

// RecordUser writes record and removes every other claim on its user name that
// nameFree has let go, as RecordDatabase: only this resource's own keys and
// same-namespace rows (tombstone or stale owner row) are removed; a row of
// another namespace is never touched. Call it only when the name is proven
// free: just after creating or renaming the user, or while it does not exist.
// own lists further keys of the same resource, whose rows are kept.
// leaseTimeout is as for RecordDatabase.
func RecordUser(gormDB *gorm.DB, clusterID string, record ManagedUser, leaseTimeout time.Duration, own ...string) error {
	if record.Host == "" {
		record.Host = "%"
	}
	others, err := UserRecords(gormDB, clusterID, record.Username, record.Host)
	if err != nil {
		return err
	}
	record.ClusterId = clusterID

	var claimed, stale []string
	createdAt := time.Time{}
	inherit := func(row ManagedUser) {
		if !row.CreatedAt.IsZero() && (createdAt.IsZero() || row.CreatedAt.Before(createdAt)) {
			createdAt = row.CreatedAt
		}
	}
	for _, other := range others {
		if other.Uuid == record.Uuid || other.Username != record.Username || !strings.EqualFold(other.Host, record.Host) {
			continue
		}
		if !other.Trusted {
			return &UntrustedRowError{Table: TableUsers, Uuid: other.Uuid, ClusterID: other.ClusterId,
				Name: other.Username, Reason: other.UntrustedReason}
		}
		if other.Namespace != record.Namespace {
			// Another namespace's row keeps the account for its namespace.
			continue
		}
		if IsTombstoneKey(other.Uuid) {
			claimed = append(claimed, other.Uuid)
			if record.GrantUid == "" && other.GrantUid != "" {
				record.GrantUid = other.GrantUid
			}
			inherit(other)
			continue
		}
		if slices.Contains(own, other.Uuid) {
			inherit(other)
			continue
		}
		stale = append(stale, other.Uuid)
		inherit(other)
	}

	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	record.CreatedAt, record.UpdatedAt = createdAt, time.Now()
	if err := writeSignedUserRow(gormDB, clusterID, record, leaseTimeout); err != nil {
		return err
	}
	for _, key := range append(stale, claimed...) {
		if err := gormDB.Delete(&ManagedUser{}, "cluster_id = BINARY ? AND uuid = ?", clusterID, key).Error; err != nil {
			return fmt.Errorf("removing a stale user ownership record: %w", err)
		}
	}
	return nil
}

// TombstoneDatabase writes the tombstone that keeps record's database name for
// its namespace, then removes the owner row. The owner row's CreatedAt is kept
// (now when zero, unless a tombstone already holds one). It is idempotent: a
// repeated call writes the same tombstone again.
func TombstoneDatabase(gormDB *gorm.DB, clusterID string, record ManagedDatabase) error {
	key := TombstoneKey(clusterID, record.DatabaseName)
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		rows, err := DatabaseRows(gormDB, clusterID, key)
		if err != nil {
			return err
		}
		if existing, ok := rows[key]; ok {
			createdAt = existing.CreatedAt
		}
	}
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	tombstone := ManagedDatabase{
		Uuid:         key,
		ClusterId:    clusterID,
		Namespace:    record.Namespace,
		Name:         record.Name,
		DatabaseName: record.DatabaseName,
		CreatedAt:    createdAt,
		UpdatedAt:    time.Now(),
	}
	if err := writeSignedDatabaseRow(gormDB, clusterID, tombstone, 0); err != nil {
		return fmt.Errorf("writing the database tombstone: %w", err)
	}
	return DeleteDatabaseRows(gormDB, clusterID, record.Uuid)
}

// TombstoneUser is TombstoneDatabase for an account name.
func TombstoneUser(gormDB *gorm.DB, clusterID string, record ManagedUser) error {
	if record.Host == "" {
		record.Host = "%"
	}
	key := TombstoneUserKey(clusterID, record.Username, record.Host)
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		rows, err := UserRows(gormDB, clusterID, key)
		if err != nil {
			return err
		}
		if existing, ok := rows[key]; ok {
			createdAt = existing.CreatedAt
		}
	}
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	tombstone := ManagedUser{
		Uuid:      key,
		ClusterId: clusterID,
		Namespace: record.Namespace,
		Name:      record.Name,
		Username:  record.Username,
		Host:      record.Host,
		CreatedAt: createdAt,
		UpdatedAt: time.Now(),
	}
	if err := writeSignedUserRow(gormDB, clusterID, tombstone, 0); err != nil {
		return fmt.Errorf("writing the user tombstone: %w", err)
	}
	return DeleteUserRows(gormDB, clusterID, record.Uuid)
}

// MigrateLedger brings the ownership ledger up to date and stamps the local
// cluster id on every row that has none. Legacy rows carry no cluster
// information, so they all become this cluster's; on a server shared by several
// operators, the others' rows must be reassigned before those upgrade (see the
// README). It is idempotent, and only adds columns: the primary key is unchanged.
func MigrateLedger(gormDB *gorm.DB, clusterID string) error {
	if err := gormDB.AutoMigrate(&ManagedDatabase{}, &ManagedUser{}); err != nil {
		return fmt.Errorf("migrating the ownership ledger: %w", err)
	}
	for _, table := range []string{"managed_databases", "managed_users"} {
		query := "UPDATE " + DatabaseName + "." + table + " SET cluster_id = ? WHERE cluster_id = ''"
		if err := gormDB.Exec(query, clusterID).Error; err != nil {
			return fmt.Errorf("stamping the cluster id on %s: %w", table, err)
		}
	}
	// The ledger's grant reconciler locks rows for one transaction, which
	// needs the row locks to hold: make both ledger tables InnoDB. On a
	// server whose default engine is already InnoDB this changes nothing.
	for _, table := range []string{"managed_databases", "managed_users"} {
		var engine string
		if err := gormDB.Raw("SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?",
			DatabaseName, table).Scan(&engine).Error; err != nil {
			return fmt.Errorf("reading the engine of %s: %w", table, err)
		}
		if !strings.EqualFold(engine, "InnoDB") {
			if err := gormDB.Exec("ALTER TABLE " + DatabaseName + "." + table + " ENGINE=InnoDB").Error; err != nil {
				return fmt.Errorf("making %s InnoDB: %w", table, err)
			}
		}
	}
	// Rows written before the host column existed were all '%' accounts:
	// every statement was emitted without a host part.
	if err := gormDB.Exec("UPDATE " + DatabaseName + ".managed_users SET host = '%' WHERE host = '' OR host IS NULL").Error; err != nil {
		return fmt.Errorf("backfilling the host on managed_users: %w", err)
	}
	return nil
}

// DatabaseExists looks up a database on the server. It returns the schema when
// found, (nil, nil) when the server confirms it is absent, and an error when
// the server could not be asked.
func DatabaseExists(gormDB *gorm.DB, name string) (*DatabaseSchema, error) {
	var schema DatabaseSchema
	if err := gormDB.Limit(1).Find(&schema, "SCHEMA_NAME = ?", name).Error; err != nil {
		return nil, fmt.Errorf("looking up database %q: %w", name, err)
	}

	if schema.SchemaName == "" {
		return nil, nil
	}
	return &schema, nil
}

// DatabaseEmpty reports whether the database holds no tables, views, routines
// or events.
func DatabaseEmpty(gormDB *gorm.DB, name string) (bool, error) {
	var objects int64
	query := "SELECT (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?) + " +
		"(SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?) + " +
		"(SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ?)"
	if err := gormDB.Raw(query, name, name, name).Scan(&objects).Error; err != nil {
		return false, fmt.Errorf("looking into database %q: %w", name, err)
	}
	return objects == 0, nil
}

// UserExists looks up one account on the server: a user name at one host.
// It returns the account when found, (nil, nil) when the server confirms
// it is absent, and an error when the server could not be asked.
func UserExists(gormDB *gorm.DB, name string, host string) (*MySqlUser, error) {
	var user MySqlUser
	if err := gormDB.Limit(1).Find(&user, "user = ? AND host = ?", name, host).Error; err != nil {
		return nil, fmt.Errorf("looking up user %q: %w", name, err)
	}

	if user.User == "" {
		return nil, nil
	}
	return &user, nil
}
