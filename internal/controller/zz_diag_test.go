package controller

// Regression test for the single-statement signed write: the upsert
// must store the signed values exactly, on insert and on rewrite, or
// the read-back verification in writeSigned*Row fails.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/cuppett/mysql-dba-operator/orm"
)

var _ = Describe("Signed ledger writes", func() {

	It("round-trips through insert and rewrite", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"signed-write_db"}, []string{})

		database := isolatedDatabase("signed-write-asker", "signed-write_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(database.UID)))
		Expect(rows[string(database.UID)].Trusted).To(BeTrue(), rows[string(database.UID)].UntrustedReason)
		Expect(rows[string(database.UID)].UpdatedAt).ToNot(BeZero())

		// A second reconcile rewrites the owner row through the upsert's
		// update branch; it must verify again.
		Expect(cluster.reconcile(database)).To(Succeed())
		rows, err = orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(database.UID)))
		Expect(rows[string(database.UID)].Trusted).To(BeTrue(), rows[string(database.UID)].UntrustedReason)
	})
})
