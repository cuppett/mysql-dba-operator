package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

var _ = Describe("Ledger signing", func() {

	// T4: Record*/tombstone writes produce verifying rows, and the
	// read-back self-verify passes on both tables.
	It("T4: database and user writes verify, and a tombstone verifies", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"signing_db"}, []string{"signing-user"})

		database := isolatedDatabase("signing-db", "signing_db")
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[string(database.UID)].Trusted).To(BeTrue(), rows[string(database.UID)].UntrustedReason)
		Expect(rows[string(database.UID)].Signature).ToNot(BeEmpty())

		user := isolatedUser("signing-user")
		cluster = newIsolatedCluster(user)
		for range 3 {
			Expect(cluster.reconcile(user)).To(Succeed())
		}
		urovs, err := orm.UserRows(server, testClusterID, string(user.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(urovs[string(user.UID)].Trusted).To(BeTrue(), urovs[string(user.UID)].UntrustedReason)

		// Deleting the database leaves a signed tombstone.
		cluster = newIsolatedCluster(database)
		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		tombstones, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, "signing_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(tombstones[orm.TombstoneKey(testClusterID, "signing_db")].Trusted).To(BeTrue())
	})

	// T5: tampering a row in SQL blocks reconcile: no DROP/ALTER, the
	// existing object is untouched, and the condition and Event are set.
	DescribeTable("T5: a tampered own row blocks",
		func(tamper func(server *gorm.DB, uid string)) {
			server := serverDB()
			DeferCleanup(forgetOnServer, server, []string{"tampered_db"}, []string{})
			// The "edited database_name" entry leaves the row behind
			// forgetOnServer's name-based delete, so remove it by uuid:
			// a leftover untrusted row would poison every later
			// whole-ledger check in the shared server.
			DeferCleanup(func() {
				server.Delete(&orm.ManagedDatabase{}, "uuid = ?", "database-tampered-db")
			})
			database := isolatedDatabase("tampered-db", "tampered_db")
			cluster := newIsolatedCluster(database)
			Expect(cluster.reconcile(database)).To(Succeed())
			Expect(databaseOnServer(server, "tampered_db")).To(BeTrue())
			tamper(server, string(database.UID))
			// Look the row up by its key: a tampered database_name hides
			// it from the name-based records lookup, which is the point.
			records, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
			Expect(err).ToNot(HaveOccurred())
			Expect(records).To(HaveKey(string(database.UID)))
			Expect(records[string(database.UID)].Trusted).To(BeFalse())

			before := &mysqlv2alpha1.AdminConnection{}
			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(cluster.adminConnection), before)).To(Succeed())

			Expect(cluster.reconcile(database)).To(Succeed())
			Expect(databaseOnServer(server, "tampered_db")).To(BeTrue())
			fetched := &mysqlv2alpha1.Database{}
			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fetched)).To(Succeed())
			Expect(fetched.Status.Message).ToNot(Equal(messageInSync))

			// The LedgerVerifiable condition is the AdminConnection
			// reconciler's alone: a resource reconcile reports the row by
			// Event and leaves the AdminConnection status untouched.
			after := &mysqlv2alpha1.AdminConnection{}
			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(cluster.adminConnection), after)).To(Succeed())
			Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
			Expect(after.Status).To(Equal(before.Status))
			recorder, ok := cluster.databases.Recorder.(*events.FakeRecorder)
			Expect(ok).To(BeTrue())
			Eventually(recorder.Events).Should(Receive(ContainSubstring("UntrustedLedgerRow")))
		},
		Entry("blank signature", func(server *gorm.DB, uid string) {
			execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = '' WHERE uuid = '"+uid+"'")
		}),
		Entry("edited namespace", func(server *gorm.DB, uid string) {
			execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET namespace = 'other-ns' WHERE uuid = '"+uid+"'")
		}),
		Entry("edited database_name", func(server *gorm.DB, uid string) {
			execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET database_name = 'renamed_db' WHERE uuid = '"+uid+"'")
		}),
	)

	// The fix bites: an admin-inserted unsigned ts: row no longer
	// authorizes adoption, while an operator-written tombstone does.
	It("unsigned hand-inserted ts: row does not authorize adoption", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"brownfield_db"}, []string{})
		createTable(server, "brownfield_db")
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, cluster_id, namespace, name, database_name, created_at, updated_at) VALUES ("+
			quoteSQL(orm.TombstoneKey(testClusterID, "brownfield_db"))+", "+quoteSQL(testClusterID)+", "+
			quoteSQL(isolatedNamespace)+", 'someone-else', 'brownfield_db', NOW(3), NOW(3))")
		database := isolatedDatabase("brownfield-asker", "brownfield_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		adoptable, err := cluster.adminConnection.DatabaseAdoptable(server, testClusterID, database)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		Expect(adoptable).To(BeFalse())
		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(BeEmpty())
	})

	It("operator-written tombstone still authorizes adoption", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"brownfield2_db"}, []string{})
		createTable(server, "brownfield2_db")
		Expect(orm.TombstoneDatabase(server, testClusterID, orm.ManagedDatabase{
			Namespace: isolatedNamespace, Name: "someone-else", DatabaseName: "brownfield2_db",
		})).To(Succeed())
		database := isolatedDatabase("brownfield2-asker", "brownfield2_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		adoptable, err := cluster.adminConnection.DatabaseAdoptable(server, testClusterID, database)
		Expect(err).ToNot(HaveOccurred())
		Expect(adoptable).To(BeFalse()) // already recorded after adoption
		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[string(database.UID)].Trusted).To(BeTrue())
	})

	// T14: mutating a row's signature makes every exported read path
	// report it untrusted.
	It("T14: a mutated signature is untrusted on every read path", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"chokepoint_db"}, []string{"chokepoint-user"})
		database := isolatedDatabase("chokepoint-db", "chokepoint_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		user := isolatedUser("chokepoint-user")
		cluster = newIsolatedCluster(user)
		for range 3 {
			Expect(cluster.reconcile(user)).To(Succeed())
		}
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = 'v1:ES256:0000000000000000:AAAA' WHERE uuid = '"+string(database.UID)+"'")
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users SET signature = 'v1:ES256:0000000000000000:AAAA' WHERE uuid = '"+string(user.UID)+"'")

		_, err := cluster.adminConnection.DatabaseRecorded(server, testClusterID, database)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		_, err = cluster.adminConnection.DatabaseMine(server, testClusterID, database)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		_, err = cluster.adminConnection.DatabaseAdoptable(server, testClusterID, database)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		_, err = cluster.adminConnection.UserRecorded(server, testClusterID, user, "chokepoint-user")
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		_, err = cluster.adminConnection.UserMine(server, testClusterID, user)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		_, err = cluster.adminConnection.UserAdoptable(server, testClusterID, user, "chokepoint-user")
		Expect(err).To(MatchError(orm.ErrUntrustedRow))

		// nameFree and keptByAnother.
		cluster = newIsolatedCluster(database)
		fetched := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fetched)).To(Succeed())
		loop := &DatabaseLoopContext{instance: fetched, db: server, clusterID: testClusterID, name: "chokepoint_db"}
		err = cluster.databases.nameFree(ctx, loop)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		err = keptByAnother(ctx, cluster.client, isolatedNamespace,
			[]ledgerRow{{key: string(database.UID), namespace: isolatedNamespace, name: "chokepoint-db",
				table: "managed_databases", clusterID: testClusterID, trusted: false, reason: "mutated"}},
			func() client.Object { return &mysqlv2alpha1.Database{} },
			func(row ledgerRow, uid string) (bool, error) { return row.key == uid, nil })
		Expect(err).To(MatchError(orm.ErrUntrustedRow))

		// ownDatabase and couldBeOwn.
		loop.adminConnection = cluster.adminConnection
		_, err = cluster.databases.ownDatabase(loop)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		uloop := &UserLoopContext{instance: user, db: server, clusterID: testClusterID, username: "chokepoint-user", host: "%"}
		_, err = couldBeOwn(uloop, "chokepoint-user")
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
	})

	It("MigrateLedger converts a MyISAM ledger table to InnoDB", func() {
		server := serverDB()
		DeferCleanup(func() { Expect(orm.MigrateLedger(server, testClusterID)).To(Succeed()) })

		engineOf := func(table string) string {
			GinkgoHelper()
			var engine string
			Expect(server.Raw("SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?",
				orm.DatabaseName, table).Scan(&engine).Error).To(Succeed())
			return engine
		}

		execSQL(server, "ALTER TABLE "+orm.DatabaseName+".managed_databases ENGINE=MyISAM")
		Expect(engineOf("managed_databases")).To(Equal("MyISAM"))

		Expect(orm.MigrateLedger(server, testClusterID)).To(Succeed())
		Expect(engineOf("managed_databases")).To(Equal("InnoDB"))
	})

	It("a row transplanted to another server identity does not verify", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"transplant_db"}, []string{})

		database := isolatedDatabase("transplant-db", "transplant_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[string(database.UID)].Trusted).To(BeTrue(), rows[string(database.UID)].UntrustedReason)

		// The same physical row read through a connection carrying a
		// different server identity: as if copied into another
		// AdminConnection's ledger. The payload pins the server identity,
		// so it fails verification there.
		other := server.Session(&gorm.Session{Context: orm.WithServerIdentity(ctx, "other-server")})
		Expect(orm.ServerIdentity(other)).To(Equal("other-server"))
		rows, err = orm.DatabaseRows(other, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(database.UID)))
		Expect(rows[string(database.UID)].Trusted).To(BeFalse())
		Expect(rows[string(database.UID)].UntrustedReason).ToNot(BeEmpty())
	})
})
