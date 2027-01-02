package controller

// Test support for re-signing a stored ledger row again, under the current
// signer and for the connection's server identity. Production code must
// never call this: it signs whatever row it finds, so a reconcile path
// using it would launder any untrusted row into a trusted one. It exists so
// specs can set a row up (a backdated lease, a foreign row) and then sign it
// the way the operator would have.

import (
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"

	"github.com/cuppett/mysql-dba-operator/orm"
)

// resignDatabaseRow signs the stored database row again, as the operator
// would have written it.
func resignDatabaseRow(gormDB *gorm.DB, clusterID, uuid string) error {
	return resignDatabaseRowWith(gormDB, clusterID, uuid, orm.LedgerSigner())
}

// resignUserRow is resignDatabaseRow for a user row.
func resignUserRow(gormDB *gorm.DB, clusterID, uuid string) error {
	return resignUserRowWith(gormDB, clusterID, uuid, orm.LedgerSigner())
}

// resignDatabaseRowWith is resignDatabaseRow with a given signer: a
// foreign cluster's operator signs with its own key, never this cluster's.
func resignDatabaseRowWith(gormDB *gorm.DB, clusterID, uuid string, signer orm.Signer) error {
	serverID := orm.ServerIdentity(gormDB)
	if serverID == "" {
		return errors.New("no server identity is configured for this connection")
	}
	var row orm.ManagedDatabase
	if err := gormDB.First(&row, "cluster_id = BINARY ? AND uuid = ?", clusterID, uuid).Error; err != nil {
		return fmt.Errorf("reading the row to resign: %w", err)
	}
	envelope, err := orm.Envelope(signer, []byte(orm.DatabasePayload(row, serverID)))
	if err != nil {
		return err
	}
	return gormDB.Exec("UPDATE "+orm.DatabaseName+".managed_databases SET signature = ? "+
		"WHERE cluster_id = BINARY ? AND uuid = ?", envelope, clusterID, uuid).Error
}

// resignUserRowWith is resignDatabaseRowWith for a user row.
func resignUserRowWith(gormDB *gorm.DB, clusterID, uuid string, signer orm.Signer) error {
	serverID := orm.ServerIdentity(gormDB)
	if serverID == "" {
		return errors.New("no server identity is configured for this connection")
	}
	var row orm.ManagedUser
	if err := gormDB.First(&row, "cluster_id = BINARY ? AND uuid = ?", clusterID, uuid).Error; err != nil {
		return fmt.Errorf("reading the row to resign: %w", err)
	}
	envelope, err := orm.Envelope(signer, []byte(orm.UserPayload(row, serverID)))
	if err != nil {
		return err
	}
	return gormDB.Exec("UPDATE "+orm.DatabaseName+".managed_users SET signature = ? "+
		"WHERE cluster_id = BINARY ? AND uuid = ?", envelope, clusterID, uuid).Error
}

// foreignLedgerSigner returns a signer for a keypair this cluster does not
// hold: the operator of another cluster signs its rows with its own key,
// so its rows never verify under this cluster's verifier set.
func foreignLedgerSigner() orm.Signer {
	GinkgoHelper()
	priv, err := orm.GenerateLedgerKey()
	Expect(err).ToNot(HaveOccurred())
	signer, err := orm.NewES256Signer(priv)
	Expect(err).ToNot(HaveOccurred())
	return signer
}
