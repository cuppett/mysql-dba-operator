package controller

import (
	"time"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"gorm.io/gorm"
)

// leaseTimeoutFor resolves the leaseTimeout an AdminConnection stamps on
// owner rows. A nil connection is unreachable in the write paths (they
// only run once a connection is resolved); the default is returned
// rather than failing a write for a caller that cannot happen.
func leaseTimeoutFor(adminConnection *mysqlv2alpha1.AdminConnection) (time.Duration, error) {
	if adminConnection == nil {
		return mysqlv2alpha1.DefaultLeaseTimeout, nil
	}
	return adminConnection.LeaseTimeout()
}

// leaseAwareInterval is the requeue interval for a resource: the
// reconciler's interval capped at a quarter of the AdminConnection's
// leaseTimeout, so a short lease is renewed before it can lapse between
// passes. A zero base means the default recheckInterval. An
// unresolvable timeout leaves the base alone: the AdminConnection
// reconciler reports the invalid value.
func leaseAwareInterval(base time.Duration, adminConnection *mysqlv2alpha1.AdminConnection) time.Duration {
	if base == 0 {
		base = recheckInterval
	}
	if adminConnection == nil {
		return base
	}
	timeout, err := adminConnection.LeaseTimeout()
	if err != nil {
		return base
	}
	return min(base, timeout/4)
}

// renewDatabaseLeases renews every due owner row of the resource — its
// UID row and any cr:/rn: intent row — for the AdminConnection's
// leaseTimeout. Rows that are not due cost a ServerNow read and no
// write, so with the default 24h lease a settled resource is written
// roughly twice a day, not on every pass.
func renewDatabaseLeases(db *gorm.DB, clusterID, uid string, leaseTimeout time.Duration) error {
	rows, err := orm.DatabaseRows(db, clusterID, uid, orm.CreateKey(uid), orm.RenameKey(uid))
	if err != nil {
		return err
	}
	for _, key := range []string{uid, orm.CreateKey(uid), orm.RenameKey(uid)} {
		row, ok := rows[key]
		if !ok {
			continue
		}
		if _, err := orm.RenewDatabaseLease(db, clusterID, row, leaseTimeout); err != nil {
			return err
		}
	}
	return nil
}

// renewUserLeases is renewDatabaseLeases for an account.
func renewUserLeases(db *gorm.DB, clusterID, uid string, leaseTimeout time.Duration) error {
	rows, err := orm.UserRows(db, clusterID, uid, orm.CreateKey(uid), orm.RenameKey(uid))
	if err != nil {
		return err
	}
	for _, key := range []string{uid, orm.CreateKey(uid), orm.RenameKey(uid)} {
		row, ok := rows[key]
		if !ok {
			continue
		}
		if _, err := orm.RenewUserLease(db, clusterID, row, leaseTimeout); err != nil {
			return err
		}
	}
	return nil
}
