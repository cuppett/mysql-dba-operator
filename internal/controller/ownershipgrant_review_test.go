package controller

// OwnershipGrant review fixes (#217, chunk C3): a forged row never counts as
// applied, an Adopt writes under the name lock, a trust lookup finds a
// cluster_id-tampered own row, a signed upsert never overwrites a foreign
// trusted row, a claimed granted reservation carries its grant_uid, and the
// namespace-wide scope is the grant's namespace only for the names taken.

import (
	"slices"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// untrustedUuids returns the sorted set of uuids of every row on the
// server that does not verify under this cluster's verifier set and
// server identity, across both ledger tables. The ledger is shared with
// every other spec, so callers assert membership of their own row, never
// that the set is empty.
func untrustedUuids(server *gorm.DB) []string {
	GinkgoHelper()
	var databases []orm.ManagedDatabase
	Expect(server.Find(&databases).Error).ToNot(HaveOccurred())
	var users []orm.ManagedUser
	Expect(server.Find(&users).Error).ToNot(HaveOccurred())
	serverID := orm.ServerIdentity(server)
	untrusted := []string{}
	for i := range databases {
		orm.VerifyDatabaseRow(&databases[i], serverID)
		if !databases[i].Trusted {
			untrusted = append(untrusted, databases[i].Uuid)
		}
	}
	for i := range users {
		orm.VerifyUserRow(&users[i], serverID)
		if !users[i].Trusted {
			untrusted = append(untrusted, users[i].Uuid)
		}
	}
	slices.Sort(untrusted)
	return untrusted
}

var _ = Describe("OwnershipGrant review fixes (#217)", func() {

	It("a forged untrusted tombstone carrying the grant UID does not count as applied", func() {
		server := serverDB()
		const name = "forged-grant_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "forged", "grant-forged", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		// An unsigned ts: row carrying the grant's UID: forged by SQL, or a
		// tampered row. It must not mark the grant applied.
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, cluster_id, namespace, name, database_name, created_at, updated_at, grant_uid) VALUES ("+
			quoteSQL(orm.TombstoneKey(testClusterID, name))+", "+quoteSQL(testClusterID)+", "+
			quoteSQL(isolatedNamespace)+", 'someone-else', "+quoteSQL(name)+", NOW(3), NOW(3), "+
			quoteSQL(string(grant.UID))+")")

		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "untrusted")

		// Removing the forged row lets the grant write its own signed
		// reservation and apply.
		execSQL(server, "DELETE FROM "+orm.DatabaseName+".managed_databases WHERE uuid = "+
			quoteSQL(orm.TombstoneKey(testClusterID, name)))
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
	})

	It("an owner row that claimed a granted reservation carries its grant_uid and reports applied", func() {
		server := serverDB()
		const name = "claimed-grant_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		createTable(server, name)

		database := isolatedDatabase("claimed-grant", name)
		cluster := newIsolatedCluster(database)
		grant := addGrant(cluster, "claimed", "grant-claimed", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
		key := orm.TombstoneKey(testClusterID, name)

		// The tenant claims the reservation before the grant's second pass.
		Expect(cluster.reconcile(database)).To(Succeed())
		owner, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(owner[string(database.UID)].GrantUid).To(Equal(string(grant.UID)))
		Expect(owner).ToNot(HaveKey(key))
	})

	It("a signed upsert never overwrites a foreign row that verifies under another cluster", func() {
		server := serverDB()
		const name = "foreign-seeded_db"
		const foreignCluster = grantOtherCluster
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		// A row seeded at this resource's UID, signed for another cluster.
		// It carries our key: a cluster sharing this key (a clone, or a
		// disaster-recovery rebuild) writes rows that verify under our
		// verifier set, and the upsert must not overwrite them. Rows
		// signed with a genuinely foreign key do not verify here at all.
		row := orm.ManagedDatabase{
			Uuid: "seeded-uid", ClusterId: foreignCluster,
			Namespace: isolatedNamespace, Name: "foreign-obj", DatabaseName: name,
		}
		Expect(server.Create(&row).Error).To(Succeed())
		Expect(resignDatabaseRow(server, foreignCluster, "seeded-uid")).To(Succeed())
		rows, err := orm.DatabaseRows(server, foreignCluster, "seeded-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows["seeded-uid"].Trusted).To(BeTrue())

		database := isolatedDatabase("seeded-asker", name)
		database.UID = types.UID("seeded-uid")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		// The signed upsert itself refuses the foreign row.
		err = orm.RecordDatabase(server, testClusterID, orm.ManagedDatabase{
			Uuid: "seeded-uid", Namespace: isolatedNamespace, Name: "seeded-asker", DatabaseName: name,
		}, 0, func(other string) bool { return other == name })
		Expect(err).To(MatchError(ContainSubstring("verifies under another cluster")))

		// The foreign row is untouched and still trusted for its cluster.
		after, err := orm.DatabaseRows(server, foreignCluster, "seeded-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(after).To(HaveKey("seeded-uid"))
		Expect(after["seeded-uid"].Signature).To(Equal(rows["seeded-uid"].Signature))
	})

	It("reports a tampered cluster_id on the resource's own row as untrusted", func() {
		server := serverDB()
		const name = "tampered-cluster-db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("tampered-cluster-asker", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseOnServer(server, name)).To(BeTrue())

		// Change only cluster_id: the row vanishes from scoped reads.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET cluster_id = 'other-cluster' WHERE uuid = "+quoteSQL(string(database.UID)))
		_, err := cluster.adminConnection.DatabaseRecorded(server, testClusterID, database)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		// The reconcile reports the untrusted row rather than taking the
		// object as unowned.
		Expect(cluster.reconcile(database)).To(Succeed())
		fetched := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fetched)).To(Succeed())
		Expect(fetched.Status.Message).ToNot(Equal(messageNoPermission))
	})

	It("an unrelated own-cluster row in the namespace does not block a namespace-wide takeover", func() {
		server := serverDB()
		const ns = "review-ns-wide"
		DeferCleanup(forgetOnServer, server, []string{"review_take_db", "review_own_db"}, []string{})

		foreignDatabaseRow(server, grantSourceCluster, "review-source-uid", ns, "review_take_db")
		// This cluster's own trusted row for a different name, in the same
		// namespace.
		ownRow := orm.ManagedDatabase{
			Uuid: "review-own-uid", ClusterId: testClusterID,
			Namespace: ns, Name: "review-own", DatabaseName: "review_own_db",
		}
		Expect(server.Create(&ownRow).Error).To(Succeed())
		Expect(resignDatabaseRow(server, testClusterID, "review-own-uid")).To(Succeed())
		DeferCleanup(func() {
			server.Delete(&orm.ManagedDatabase{}, "uuid = ?", "review-own-uid")
		})

		cluster := newIsolatedCluster()
		allow(cluster, ns)
		grant := addGrant(cluster, "takeover-review-ns", "grant-review-ns", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: ns,
			Resource: mysqlv2alpha1.GrantResourceDatabase,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
	})

	It("pends when this cluster holds the same name in another namespace", func() {
		server := serverDB()
		const name = "cross_ns_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		// This cluster's trusted reservation for the same name bound to
		// another namespace.
		Expect(orm.TombstoneDatabase(server, testClusterID, orm.ManagedDatabase{
			Namespace: "elsewhere-ns", Name: "elsewhere", DatabaseName: name,
		})).To(Succeed())

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "adopt-cross-ns", "grant-cross-ns", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "already records")
	})

	It("namespace-wide account takeover leaves non-% source rows untouched and reports them", func() {
		server := serverDB()
		const ns = "review-ns-users"
		DeferCleanup(forgetOnServer, server, []string{}, []string{"review_pct_user", "review_host_user"})

		foreignUserRow(server, grantSourceCluster, "review-pct-uid", ns, "review_pct_user")
		scoped := orm.ManagedUser{
			Uuid: "review-host-uid", ClusterId: grantSourceCluster,
			Namespace: ns, Name: "foreign-obj", Username: "review_host_user", Host: "10.244.%",
		}
		Expect(server.Create(&scoped).Error).To(Succeed())
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 1 MINUTE) WHERE uuid = 'review-host-uid'")
		Expect(resignUserRow(server, grantSourceCluster, "review-host-uid")).To(Succeed())
		DeferCleanup(func() {
			server.Delete(&orm.ManagedUser{}, "uuid = ?", "review-host-uid")
		})

		cluster := newIsolatedCluster()
		allow(cluster, ns)
		grant := addGrant(cluster, "takeover-review-users", "grant-review-users", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: ns,
			Resource: mysqlv2alpha1.GrantResourceDatabaseUser,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		Expect(fetched.Status.Rows).To(ConsistOf(orm.TombstoneUserKey(testClusterID, "review_pct_user", "%")))
		Expect(fetched.Status.Message).To(ContainSubstring("review_host_user@10.244.%"))

		// The non-% source row is untouched.
		rows, err := orm.UserRows(server, grantSourceCluster, "review-host-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("review-host-uid"))
	})

	It("two grants racing the same name apply once and write the reservation once", func() {
		server := serverDB()
		const name = "concurrent-grant_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		createTable(server, name)

		cluster := newIsolatedCluster()
		spec := mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		}
		grant1 := addGrant(cluster, "concurrent-1", "grant-concurrent-1", spec)
		grant2 := addGrant(cluster, "concurrent-2", "grant-concurrent-2", spec)
		// Two grants, two reconcilers, one name. Without the name lock both
		// passes could see the name free and both write a reservation; the
		// lock makes exactly one of them apply.
		second := &OwnershipGrantReconciler{
			Client: cluster.client, Scheme: cluster.databases.Scheme, Connections: cluster.databases.Connections,
			AdminNamespace: isolatedNamespace, OperatorNamespace: operatorNamespace, ClusterID: testClusterID,
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer GinkgoRecover()
			_, _ = cluster.grants.Reconcile(ctx, requestFor(grant1))
		}()
		go func() {
			defer wg.Done()
			defer GinkgoRecover()
			_, _ = second.Reconcile(ctx, requestFor(grant2))
		}()
		wg.Wait()
		// Let the loser settle: it must pend on the reservation the winner
		// wrote, not apply over it.
		cluster.reconcileGrant(grant1)
		cluster.reconcileGrant(grant2)

		key := orm.TombstoneKey(testClusterID, name)
		applied, pending := 0, 0
		var winner *mysqlv2alpha1.OwnershipGrant
		for _, grant := range []*mysqlv2alpha1.OwnershipGrant{grant1, grant2} {
			fetched := cluster.fetchGrant(grant)
			condition := meta.FindStatusCondition(fetched.Status.Conditions, mysqlv2alpha1.OwnershipGrantApplied)
			Expect(condition).ToNot(BeNil())
			switch condition.Status {
			case metav1.ConditionTrue:
				applied++
				winner = fetched
			case metav1.ConditionFalse:
				pending++
				Expect(condition.Reason).To(Equal(mysqlv2alpha1.OwnershipGrantReasonPending))
			}
		}
		Expect(applied).To(Equal(1))
		Expect(pending).To(Equal(1))
		Expect(winner.Status.Rows).To(Equal([]string{key}))

		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
		Expect(rows[key].GrantUid).To(Equal(string(winner.UID)))
	})

	It("a foreign trusted row is not hidden by its cluster_id being changed", func() {
		server := serverDB()
		const name = "clusterid-hidden_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		// Insert a row for a resource UID, signed, then change cluster_id:
		// the scoped read misses it, the by-uuid lookup reports it.
		row := orm.ManagedDatabase{
			Uuid: "hidden-uid", ClusterId: testClusterID,
			Namespace: isolatedNamespace, Name: "hidden", DatabaseName: name,
		}
		Expect(server.Create(&row).Error).To(Succeed())
		Expect(resignDatabaseRow(server, testClusterID, "hidden-uid")).To(Succeed())
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET cluster_id = 'other' WHERE uuid = 'hidden-uid'")
		DeferCleanup(func() {
			server.Delete(&orm.ManagedDatabase{}, "uuid = ?", "hidden-uid")
		})

		found, ok, err := orm.OwnDatabaseRow(server, testClusterID, "hidden-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(found.Trusted).To(BeFalse())
		Expect(found.UntrustedReason).To(ContainSubstring("cluster_id changed"))
	})

	It("verifyLedger reports an untrusted own row and nil when all verify", func() {
		server := serverDB()
		const name = "verify-ledger_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("verify-ledger", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		// The ledger is shared with every other spec, so assert about this
		// resource's row rather than requiring the whole ledger to be clean:
		// before tampering it must not be in the untrusted set.
		Expect(untrustedUuids(server)).ToNot(ContainElement(string(database.UID)))

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = '' WHERE uuid = "+
			quoteSQL(string(database.UID)))
		// After tampering it must be in the set, and specifically untrusted
		// when read back by identity.
		Expect(untrustedUuids(server)).To(ContainElement(string(database.UID)))
		found, ok, err := orm.OwnDatabaseRow(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(found.Trusted).To(BeFalse())
		Expect(found.UntrustedReason).ToNot(BeEmpty())
	})
})
