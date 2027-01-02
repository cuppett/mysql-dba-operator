package orm

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// RenewDatabaseLease renews the lease of one database owner row when it is
// due: less than half the timeout away, or carrying no lease at all.
// Renewal changes only lease_until and signature — lease_until becomes
// ServerNow(db) + leaseTimeout, re-signed — as a compare-and-swap on the
// old signature, so a write by anyone else between the read and this
// statement makes it affect no rows. On a lost CAS the row is re-read and
// the pass defers: the caller must not clobber the other writer's row.
// A renewal whose read-back does not verify is an error, not a success.
// It reports whether the lease was renewed. Tombstones never carry a
// lease and are never renewed.
func RenewDatabaseLease(gormDB *gorm.DB, clusterID string, row ManagedDatabase, leaseTimeout time.Duration) (bool, error) {
	if IsTombstoneKey(row.Uuid) {
		return false, nil
	}
	if !row.Trusted {
		return false, &UntrustedRowError{Table: TableDatabases, Uuid: row.Uuid, ClusterID: row.ClusterId,
			Name: row.DatabaseName, Reason: row.UntrustedReason}
	}
	if leaseTimeout <= 0 {
		return false, fmt.Errorf("renewing the lease of database row %s: lease timeout must be positive", row.Uuid)
	}
	now, err := ServerNow(gormDB)
	if err != nil {
		return false, err
	}
	if !LeaseDue(row.LeaseUntil, now, leaseTimeout) {
		return false, nil
	}
	renewed := row
	renewed.LeaseUntil = now.Add(leaseTimeout).Truncate(time.Millisecond)
	serverID, err := requireServerIdentity(gormDB)
	if err != nil {
		return false, err
	}
	if err := signDatabaseRow(&renewed, serverID); err != nil {
		return false, fmt.Errorf("signing the renewed database lease: %w", err)
	}
	result := gormDB.Exec("UPDATE "+DatabaseName+".managed_databases SET lease_until = ?, signature = ? "+
		"WHERE uuid = ? AND cluster_id = BINARY ? AND signature = ?",
		renewed.LeaseUntil, renewed.Signature, row.Uuid, clusterID, row.Signature)
	if result.Error != nil {
		return false, fmt.Errorf("renewing the lease of database row %s: %w", row.Uuid, result.Error)
	}
	if result.RowsAffected == 0 {
		return false, reregardDatabaseLease(gormDB, clusterID, row)
	}
	if err := verifyRenewedDatabaseRow(gormDB, clusterID, renewed); err != nil {
		return false, err
	}
	return true, nil
}

// reregardDatabaseLease decides after a lost CAS: re-read the row once,
// and never write over what is there now. A trusted row whose lease is
// fresh again was renewed by someone else; a row still due is left for
// the next pass, with its signature as the other writer left it; an
// untrusted row is an error. A missing row needs no renewal.
func reregardDatabaseLease(gormDB *gorm.DB, clusterID string, row ManagedDatabase) error {

	rows, err := DatabaseRows(gormDB, clusterID, row.Uuid)
	if err != nil {
		return err
	}
	current, ok := rows[row.Uuid]
	if !ok {
		return nil
	}
	if !current.Trusted {
		return &UntrustedRowError{Table: TableDatabases, Uuid: current.Uuid, ClusterID: current.ClusterId,
			Name: current.DatabaseName, Reason: current.UntrustedReason}
	}
	return nil
}

// verifyRenewedDatabaseRow reads the row back after a renewal and requires
// it to verify with the new lease_until stored.
func verifyRenewedDatabaseRow(gormDB *gorm.DB, clusterID string, renewed ManagedDatabase) error {
	rows, err := DatabaseRows(gormDB, clusterID, renewed.Uuid)
	if err != nil {
		return err
	}
	row, ok := rows[renewed.Uuid]
	if !ok || !row.Trusted {
		reason := "row is missing after renewing its lease"
		if ok {
			reason = row.UntrustedReason
		}
		return fmt.Errorf("database ledger row %s did not verify after renewing its lease: %s", renewed.Uuid, reason)
	}
	if !row.LeaseUntil.Equal(renewed.LeaseUntil) {
		return fmt.Errorf("database ledger row %s lease_until %s did not match the renewed %s",
			renewed.Uuid, row.LeaseUntil, renewed.LeaseUntil)
	}
	return nil
}

// RenewUserLease is RenewDatabaseLease for an account row.
func RenewUserLease(gormDB *gorm.DB, clusterID string, row ManagedUser, leaseTimeout time.Duration) (bool, error) {
	if IsTombstoneKey(row.Uuid) {
		return false, nil
	}
	if !row.Trusted {
		return false, &UntrustedRowError{Table: TableUsers, Uuid: row.Uuid, ClusterID: row.ClusterId,
			Name: row.Username, Reason: row.UntrustedReason}
	}
	if leaseTimeout <= 0 {
		return false, fmt.Errorf("renewing the lease of user row %s: lease timeout must be positive", row.Uuid)
	}
	now, err := ServerNow(gormDB)
	if err != nil {
		return false, err
	}
	if !LeaseDue(row.LeaseUntil, now, leaseTimeout) {
		return false, nil
	}
	renewed := row
	renewed.LeaseUntil = now.Add(leaseTimeout).Truncate(time.Millisecond)
	serverID, err := requireServerIdentity(gormDB)
	if err != nil {
		return false, err
	}
	if err := signUserRow(&renewed, serverID); err != nil {
		return false, fmt.Errorf("signing the renewed user lease: %w", err)
	}
	result := gormDB.Exec("UPDATE "+DatabaseName+".managed_users SET lease_until = ?, signature = ? "+
		"WHERE uuid = ? AND cluster_id = BINARY ? AND signature = ?",
		renewed.LeaseUntil, renewed.Signature, row.Uuid, clusterID, row.Signature)
	if result.Error != nil {
		return false, fmt.Errorf("renewing the lease of user row %s: %w", row.Uuid, result.Error)
	}
	if result.RowsAffected == 0 {
		return false, reregardUserLease(gormDB, clusterID, row)
	}
	if err := verifyRenewedUserRow(gormDB, clusterID, renewed); err != nil {
		return false, err
	}
	return true, nil
}

// reregardUserLease is reregardDatabaseLease for an account row.
func reregardUserLease(gormDB *gorm.DB, clusterID string, row ManagedUser) error {
	rows, err := UserRows(gormDB, clusterID, row.Uuid)
	if err != nil {
		return err
	}
	current, ok := rows[row.Uuid]
	if !ok {
		return nil
	}
	if !current.Trusted {
		return &UntrustedRowError{Table: TableUsers, Uuid: current.Uuid, ClusterID: current.ClusterId,
			Name: current.Username, Reason: current.UntrustedReason}
	}
	return nil
}

// verifyRenewedUserRow is verifyRenewedDatabaseRow for an account row.
func verifyRenewedUserRow(gormDB *gorm.DB, clusterID string, renewed ManagedUser) error {
	rows, err := UserRows(gormDB, clusterID, renewed.Uuid)
	if err != nil {
		return err
	}
	row, ok := rows[renewed.Uuid]
	if !ok || !row.Trusted {
		reason := "row is missing after renewing its lease"
		if ok {
			reason = row.UntrustedReason
		}
		return fmt.Errorf("user ledger row %s did not verify after renewing its lease: %s", renewed.Uuid, reason)
	}
	if !row.LeaseUntil.Equal(renewed.LeaseUntil) {
		return fmt.Errorf("user ledger row %s lease_until %s did not match the renewed %s",
			renewed.Uuid, row.LeaseUntil, renewed.LeaseUntil)
	}
	return nil
}
