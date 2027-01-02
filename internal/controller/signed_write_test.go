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
		updatedAt := rows[string(database.UID)].UpdatedAt

		// A second reconcile writes nothing: the row is already in sync.
		// Force a real rewrite instead, through the same RecordDatabase
		// path, with a changed field. The upsert's update branch must
		// store the new signed values under the same key.
		Expect(orm.RecordDatabase(server, testClusterID, orm.ManagedDatabase{
			Uuid: string(database.UID), Namespace: isolatedNamespace,
			Name: "signed-write-renamed", DatabaseName: "signed-write_db",
		}, 0, func(other string) bool { return other == "signed-write_db" })).To(Succeed())

		rows, err = orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		Expect(rows[string(database.UID)].Name).To(Equal("signed-write-renamed"))
		Expect(rows[string(database.UID)].Trusted).To(BeTrue(), rows[string(database.UID)].UntrustedReason)
		// A plain insert would have hit the primary key: the rewrite
		// landed under the same key and moved UpdatedAt forward.
		Expect(rows[string(database.UID)].UpdatedAt.Before(updatedAt)).To(BeFalse())
	})
})
