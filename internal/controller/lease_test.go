package controller

// Leases (#217, chunk C2): owner rows are stamped from the server
// clock, renewed at half-life as a compare-and-swap on the recheck
// loop, and a Takeover may replace a foreign owner row only once its
// real lease has expired. These specs cover T7, T8, T9, T10, T13
// and T19.

import (
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// setLeaseTimeout sets the isolated cluster's AdminConnection
// leaseTimeout, in the fake API and on the cluster's copy, so the
// reconcilers and direct calls resolve the same value.
func setLeaseTimeout(c *isolatedCluster, value string) {
	GinkgoHelper()
	changeAdminConnection(c, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
		spec.LeaseTimeout = value
	})
	c.adminConnection.Spec.LeaseTimeout = value
}

// databaseLease returns the stored lease_until of one database row.
func databaseLease(server *gorm.DB, clusterID, uid string) time.Time {
	GinkgoHelper()
	rows, err := orm.DatabaseRows(server, clusterID, uid)
	Expect(err).ToNot(HaveOccurred())
	Expect(rows).To(HaveKey(uid))
	return rows[uid].LeaseUntil
}

// userLease returns the stored lease_until of one user row.
func userLease(server *gorm.DB, clusterID, uid string) time.Time {
	GinkgoHelper()
	rows, err := orm.UserRows(server, clusterID, uid)
	Expect(err).ToNot(HaveOccurred())
	Expect(rows).To(HaveKey(uid))
	return rows[uid].LeaseUntil
}

var _ = Describe("Leases (#217)", func() {

	It("T7: Takeover refuses a foreign row whose lease is still running", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t7_db"}, []string{})
		foreignDatabaseRow(server, grantSourceCluster, "t7-uid", isolatedNamespace, "t7_db")
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_ADD(NOW(3), INTERVAL 1 HOUR) WHERE uuid = 't7-uid'")

		cluster := newIsolatedCluster()
		setLeaseTimeout(cluster, "60s")
		grant := addGrant(cluster, "takeover-t7", "grant-t7", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "t7_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "has not expired")

		// Nothing changed: the foreign row is intact, no reservation written.
		rows, err := orm.DatabaseRows(server, grantSourceCluster, "t7-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("t7-uid"))
		ours, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, "t7_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(ours).To(BeEmpty())
	})

	It("T7: Takeover refuses a foreign account whose lease is still running", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"t7-user"})
		foreignUserRow(server, grantSourceCluster, "t7-user-uid", isolatedNamespace, "t7-user")
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users "+
			"SET lease_until = DATE_ADD(NOW(3), INTERVAL 1 HOUR) WHERE uuid = 't7-user-uid'")

		cluster := newIsolatedCluster()
		setLeaseTimeout(cluster, "60s")
		grant := addGrant(cluster, "takeover-t7-user", "grant-t7-user", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabaseUser, Name: "t7-user",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "has not expired")

		rows, err := orm.UserRows(server, grantSourceCluster, "t7-user-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("t7-user-uid"))
	})

	It("T8: an expired lease lets Takeover fire once, and only once", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t8_db"}, []string{})
		createTable(server, "t8_db")
		foreignDatabaseRow(server, grantSourceCluster, "t8-uid", isolatedNamespace, "t8_db")

		cluster := newIsolatedCluster()
		setLeaseTimeout(cluster, "60s")
		grant := addGrant(cluster, "takeover-t8", "grant-t8", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "t8_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		applied := cluster.fetchGrant(grant)
		expectApplied(applied)

		// The foreign row is replaced by this cluster's signed reservation,
		// carrying the grant's UID and no lease.
		gone, err := orm.DatabaseRows(server, grantSourceCluster, "t8-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
		key := orm.TombstoneKey(testClusterID, "t8_db")
		Expect(applied.Status.Rows).To(Equal([]string{key}))
		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
		Expect(rows[key].GrantUid).To(Equal(string(grant.UID)))
		Expect(orm.HasLease(rows[key].LeaseUntil)).To(BeFalse())

		// The object itself is untouched by adoption: it still exists on
		// the server and no owner row was written for any tenant yet.
		Expect(databaseOnServer(server, "t8_db")).To(BeTrue())
		owner, err := orm.DatabaseRows(server, testClusterID, "database-t8-asker")
		Expect(err).ToNot(HaveOccurred())
		Expect(owner).To(BeEmpty())

		// A second pass re-fires nothing.
		cluster.reconcileGrant(grant)
		Expect(cluster.fetchGrant(grant).Status).To(Equal(applied.Status))
	})

	It("T9: renewal moves lease_until forward on recheck, only when due", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t9_db"}, []string{})
		database := isolatedDatabase("t9-db", "t9_db")
		cluster := newIsolatedCluster(database)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())

		uid := string(database.UID)
		before, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		Expect(before[uid].Trusted).To(BeTrue(), before[uid].UntrustedReason)
		Expect(orm.HasLease(before[uid].LeaseUntil)).To(BeTrue())
		now, err := orm.ServerNow(server)
		Expect(err).ToNot(HaveOccurred())
		Expect(before[uid].LeaseUntil.Sub(now)).To(BeNumerically(">", 30*time.Second))
		Expect(before[uid].LeaseUntil.Sub(now)).To(BeNumerically("<=", 61*time.Second))

		// A fresh lease is not renewed: the pass writes nothing to the row.
		Expect(cluster.reconcile(database)).To(Succeed())
		fresh, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		Expect(fresh[uid].LeaseUntil).To(Equal(before[uid].LeaseUntil))
		Expect(fresh[uid].Signature).To(Equal(before[uid].Signature))

		// Past half-life (here, already past) the next pass renews: only
		// lease_until and signature change.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 5 MINUTE) WHERE uuid = '"+uid+"'")
		Expect(resignDatabaseRow(server, testClusterID, uid)).To(Succeed())
		due, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		Expect(due[uid].Trusted).To(BeTrue(), due[uid].UntrustedReason)

		result, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())
		renewed, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		Expect(renewed[uid].Trusted).To(BeTrue(), renewed[uid].UntrustedReason)
		Expect(renewed[uid].LeaseUntil.After(due[uid].LeaseUntil)).To(BeTrue())
		now, err = orm.ServerNow(server)
		Expect(err).ToNot(HaveOccurred())
		Expect(renewed[uid].LeaseUntil.Sub(now)).To(BeNumerically(">", 30*time.Second))
		Expect(renewed[uid].LeaseUntil.Sub(now)).To(BeNumerically("<=", 61*time.Second))
		Expect(renewed[uid].Signature).ToNot(Equal(due[uid].Signature))
		Expect(renewed[uid].CreatedAt).To(Equal(due[uid].CreatedAt))
		Expect(renewed[uid].UpdatedAt).To(Equal(due[uid].UpdatedAt))
		Expect(renewed[uid].Namespace).To(Equal(due[uid].Namespace))
		Expect(renewed[uid].Name).To(Equal(due[uid].Name))
		Expect(renewed[uid].DatabaseName).To(Equal(due[uid].DatabaseName))
		Expect(renewed[uid].GrantUid).To(Equal(due[uid].GrantUid))

		// The requeue is min(recheck, leaseTimeout/4): 15s, ±10% spread.
		Expect(result.RequeueAfter).To(BeNumerically(">=", 13500*time.Millisecond))
		Expect(result.RequeueAfter).To(BeNumerically("<=", 16500*time.Millisecond))
	})

	It("a failing pass whose renewal succeeded requeues within leaseTimeout/4", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t9-cap_db"}, []string{})
		database := isolatedDatabase("t9-cap-db", "t9-cap_db")
		database.Spec.CharacterSet = "utf8mb4"
		cluster := newIsolatedCluster(database)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())

		fetched := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, fetched)).To(Succeed())
		fetched.Spec.CharacterSet = "latin1"
		Expect(cluster.client.Update(ctx, fetched)).To(Succeed())
		failStatements(cluster.db, withSQL("ALTER DATABASE"))
		result, err := cluster.databases.Reconcile(ctx, requestFor(fetched))
		Expect(err).To(MatchError(errInjected))
		// Renewal ran, so the requeue is capped at leaseTimeout/4 (15s)
		// rather than the exponential backoff.
		Expect(result.RequeueAfter).To(BeNumerically(">=", time.Second))
		Expect(result.RequeueAfter).To(BeNumerically("<=", 15*time.Second))
	})

	It("T9: a due lease is renewed even when the pass fails on ALTER DATABASE", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t9-fail_db"}, []string{})
		database := isolatedDatabase("t9-fail-db", "t9-fail_db")
		database.Spec.CharacterSet = "utf8mb4"
		cluster := newIsolatedCluster(database)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())

		uid := string(database.UID)
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 5 MINUTE) WHERE uuid = '"+uid+"'")
		Expect(resignDatabaseRow(server, testClusterID, uid)).To(Succeed())
		due := databaseLease(server, testClusterID, uid)

		// A charset change makes the next pass run ALTER DATABASE; make it
		// fail persistently, and the lease must still move forward.
		fetched := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, fetched)).To(Succeed())
		fetched.Spec.CharacterSet = "latin1"
		Expect(cluster.client.Update(ctx, fetched)).To(Succeed())
		failStatements(cluster.db, withSQL("ALTER DATABASE"))
		Expect(cluster.reconcile(fetched)).To(MatchError(errInjected))

		renewed := databaseLease(server, testClusterID, uid)
		Expect(renewed.After(due)).To(BeTrue())
		now, err := orm.ServerNow(server)
		Expect(err).ToNot(HaveOccurred())
		Expect(renewed.Sub(now)).To(BeNumerically(">", 30*time.Second))
		Expect(renewed.Sub(now)).To(BeNumerically("<=", 61*time.Second))
	})

	It("a failing ALTER is not hidden by a planted untrusted rn: row", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"n3-rn_db"}, []string{})
		database := isolatedDatabase("n3-rn-db", "n3-rn_db")
		database.Spec.CharacterSet = "utf8mb4"
		cluster := newIsolatedCluster(database)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())

		// An unsigned rn: note planted by SQL, under a name the pass
		// never looks up: renewal reads it by key and reports it
		// untrusted, joined to the pass error, while the pass itself
		// reaches the ALTER. A matching name would block the pass
		// before the ALTER instead.
		uid := string(database.UID)
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, cluster_id, namespace, name, database_name, created_at, updated_at) VALUES ("+
			quoteSQL(orm.RenameKey(uid))+", "+quoteSQL(testClusterID)+", "+quoteSQL(isolatedNamespace)+", "+
			quoteSQL(database.Name)+", "+quoteSQL("n3-rn-other_db")+", NOW(3), NOW(3))")

		fetched := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, fetched)).To(Succeed())
		fetched.Spec.CharacterSet = "latin1"
		Expect(cluster.client.Update(ctx, fetched)).To(Succeed())
		failStatements(cluster.db, withSQL("ALTER DATABASE"))
		// The ALTER failure must survive: clearing the joined error
		// because one part was an untrusted row would lose the backoff.
		Expect(cluster.reconcile(fetched)).To(MatchError(errInjected))
	})

	It("T9: a due user lease is renewed on a passing pass", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t9-user_db"}, []string{"t9-user"})
		database := isolatedDatabase("t9-user-db", "t9-user_db")
		user := isolatedUser("t9-user")
		cluster := newIsolatedCluster(database, user)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())

		uid := string(user.UID)
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 5 MINUTE) WHERE uuid = '"+uid+"'")
		Expect(resignUserRow(server, testClusterID, uid)).To(Succeed())
		due := userLease(server, testClusterID, uid)

		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(userLease(server, testClusterID, uid).After(due)).To(BeTrue())
	})

	It("T9: a due user lease is renewed even when the pass fails on ALTER USER", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t9-fail-user_db"}, []string{"t9-fail-user"})
		database := isolatedDatabase("t9-fail-user-db", "t9-fail-user_db")
		user := isolatedUser("t9-fail-user")
		cluster := newIsolatedCluster(database, user)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())

		uid := string(user.UID)
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 5 MINUTE) WHERE uuid = '"+uid+"'")
		Expect(resignUserRow(server, testClusterID, uid)).To(Succeed())
		due := userLease(server, testClusterID, uid)

		// Requiring TLS makes the next pass run ALTER USER; make it fail
		// persistently, and the lease must still move forward.
		fetched := cluster.fetch(user)
		fetched.Spec.TlsOptions = &mysqlv2alpha1.TlsOptions{Required: mysqlv2alpha1.TlsRequired}
		Expect(cluster.client.Update(ctx, fetched)).To(Succeed())
		failStatements(cluster.db, withSQL("ALTER USER"))
		Expect(cluster.reconcile(fetched)).To(MatchError(errInjected))

		renewed := userLease(server, testClusterID, uid)
		Expect(renewed.After(due)).To(BeTrue())
		now, err := orm.ServerNow(server)
		Expect(err).ToNot(HaveOccurred())
		Expect(renewed.Sub(now)).To(BeNumerically(">", 30*time.Second))
		Expect(renewed.Sub(now)).To(BeNumerically("<=", 61*time.Second))
	})

	It("T9: a lost compare-and-swap re-reads and never clobbers", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t9-cas_db"}, []string{})
		database := isolatedDatabase("t9-cas-db", "t9-cas_db")
		cluster := newIsolatedCluster(database)
		setLeaseTimeout(cluster, "60s")
		Expect(cluster.reconcile(database)).To(Succeed())
		uid := string(database.UID)

		// Make the stored row due, then take a stale snapshot of it.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 5 MINUTE) WHERE uuid = '"+uid+"'")
		Expect(resignDatabaseRow(server, testClusterID, uid)).To(Succeed())
		rows, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		stale := rows[uid]
		Expect(stale.Trusted).To(BeTrue(), stale.UntrustedReason)

		// A concurrent writer renews the lease underneath the snapshot.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_ADD(NOW(3), INTERVAL 1 HOUR) WHERE uuid = '"+uid+"'")
		Expect(resignDatabaseRow(server, testClusterID, uid)).To(Succeed())
		concurrent, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())

		renewed, err := orm.RenewDatabaseLease(server, testClusterID, stale, 60*time.Second)
		Expect(err).ToNot(HaveOccurred())
		Expect(renewed).To(BeFalse())

		// The concurrent writer's row is exactly as it left it.
		after, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		Expect(after[uid].LeaseUntil).To(Equal(concurrent[uid].LeaseUntil))
		Expect(after[uid].Signature).To(Equal(concurrent[uid].Signature))

		// A concurrent write that breaks the signature is reported,
		// not overwritten.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = 'tampered' WHERE uuid = '"+uid+"'")
		renewed, err = orm.RenewDatabaseLease(server, testClusterID, stale, 60*time.Second)
		Expect(renewed).To(BeFalse())
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		Expect(databaseLease(server, testClusterID, uid)).To(Equal(concurrent[uid].LeaseUntil))
	})

	It("T10: namespace-wide Takeover supersedes only the source cluster's rows", func() {
		server := serverDB()
		const ns = "ns-lease-wide"
		DeferCleanup(forgetOnServer, server, []string{"ns_take1_db", "ns_take2_db", "ns_blocked_db"}, []string{})

		foreignDatabaseRow(server, grantSourceCluster, "ns-take1", ns, "ns_take1_db")
		foreignDatabaseTombstone(server, grantSourceCluster, ns, "ns_take2_db")
		// A third cluster's tombstone in the same namespace is not the
		// grant's to remove, and still binds its name.
		foreignDatabaseTombstone(server, grantThirdCluster, ns, "ns_blocked_db")

		cluster := newIsolatedCluster()
		allow(cluster, ns)
		grant := addGrant(cluster, "takeover-ns-lease", "grant-ns-lease", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: ns,
			Resource: mysqlv2alpha1.GrantResourceDatabase,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		Expect(fetched.Status.Rows).To(Equal([]string{
			orm.TombstoneKey(testClusterID, "ns_take1_db"),
			orm.TombstoneKey(testClusterID, "ns_take2_db"),
		}))

		for _, uid := range []string{"ns-take1", orm.TombstoneKey(grantSourceCluster, "ns_take2_db")} {
			rows, err := orm.DatabaseRows(server, grantSourceCluster, uid)
			Expect(err).ToNot(HaveOccurred())
			Expect(rows).To(BeEmpty(), uid)
		}
		blocked, err := orm.DatabaseRows(server, grantThirdCluster,
			orm.TombstoneKey(grantThirdCluster, "ns_blocked_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(blocked).To(HaveKey(orm.TombstoneKey(grantThirdCluster, "ns_blocked_db")))

		// The third cluster's tombstone still refuses its tenant.
		createTable(server, "ns_blocked_db")
		database := isolatedDatabase("ns-blocked-asker", "ns_blocked_db")
		database.Namespace = ns
		database.Spec.AdminConnection = grantServerRef()
		cluster = newIsolatedCluster(database)
		allow(cluster, ns)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseSays(cluster, database)).To(Equal(messageNoPermission))
	})

	It("T13: a rebuilt cluster with the same key owns restored rows with no grant", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t13_db"}, []string{})
		database := isolatedDatabase("t13-db", "t13_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseOnServer(server, "t13_db")).To(BeTrue())

		// Rebuilt: a genuinely new AdminConnection (a new UID, the same
		// namespace/name and key) sees the row as its own, with no
		// grant. The server identity is namespace/name, so the UID
		// change does not orphan the row.
		rebuiltConnection := *cluster.adminConnection
		rebuiltConnection.UID = types.UID("rebuilt-adminconnection")
		rebuilt := newIsolatedClusterWithAdminConnection(&rebuiltConnection, database)
		recorded, err := rebuilt.adminConnection.DatabaseRecorded(rebuilt.db, testClusterID, database)
		Expect(err).ToNot(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(rebuilt.reconcile(database)).To(Succeed())
		Expect(databaseOnServer(server, "t13_db")).To(BeTrue())

		// An AdminConnection with a different namespace/name is a
		// different server: the same row does not verify for it.
		otherConnection := *cluster.adminConnection
		otherConnection.Name = "other-server"
		other := newIsolatedClusterWithAdminConnection(&otherConnection, database)
		_, err = other.adminConnection.DatabaseRecorded(other.db, testClusterID, database)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
	})

	It("T13: a rebuilt cluster with a different key must delete and Adopt", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t13-lost_db"}, []string{})
		database := isolatedDatabase("t13-lost-db", "t13-lost_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		uid := string(database.UID)
		Expect(orm.HasLease(databaseLease(server, testClusterID, uid))).To(BeTrue())

		// A different key: the restored row no longer verifies under a
		// verifier set built from the new key alone. Check that against
		// an isolated set rather than swapping the process-wide signer
		// and verifier, which the suite's live manager also reads.
		priv, err := orm.GenerateLedgerKey()
		Expect(err).ToNot(HaveOccurred())
		foreign := orm.NewVerifierSet()
		Expect(foreign.Add(&priv.PublicKey)).To(Succeed())
		rows, err := orm.DatabaseRows(server, testClusterID, uid)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(uid))
		row := rows[uid]
		payload := orm.DatabasePayload(row, orm.ServerIdentity(server))
		Expect(foreign.VerifyEnvelope([]byte(payload), row.Signature)).ToNot(Succeed(),
			"the row was signed with the original key, not the new one")
		// Under this cluster's own verifier set the row still verifies:
		// it is intact, just not for a rebuilt cluster that lost the key.
		Expect(orm.LedgerVerifier().VerifyEnvelope([]byte(payload), row.Signature)).To(Succeed())

		// Delete the row: the fresh Adopt applies at once, whatever
		// lease the deleted row had carried.
		execSQL(server, "DELETE FROM "+orm.DatabaseName+".managed_databases WHERE uuid = '"+uid+"' AND cluster_id = '"+testClusterID+"'")

		restored := newIsolatedCluster(database)
		grant := addGrant(restored, "adopt-t13", "grant-t13", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "t13-lost_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		restored.reconcileGrant(grant)
		expectApplied(restored.fetchGrant(grant))
		Expect(restored.reconcile(database)).To(Succeed())
		fresh := &mysqlv2alpha1.Database{}
		Expect(restored.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
		Expect(fresh.Status.Adopted).To(BeTrue())
	})

	It("T19: a foreign owner row with no lease pends as predating leases", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t19_db"}, []string{})
		// An owner row with the epoch lease, as written before leases.
		row := orm.ManagedDatabase{
			Uuid: "t19-uid", ClusterId: grantSourceCluster,
			Namespace: isolatedNamespace, Name: "foreign-obj", DatabaseName: "t19_db",
		}
		Expect(server.Create(&row).Error).To(Succeed())
		Expect(resignDatabaseRow(server, grantSourceCluster, "t19-uid")).To(Succeed())
		Expect(orm.HasLease(databaseLease(server, grantSourceCluster, "t19-uid"))).To(BeFalse())

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-t19", "grant-t19", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "t19_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "predates leases")

		// The row is untouched and no reservation was written.
		rows, err := orm.DatabaseRows(server, grantSourceCluster, "t19-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("t19-uid"))
		ours, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, "t19_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(ours).To(BeEmpty())

		// The same row with a real, expired lease is taken over.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 1 MINUTE) WHERE uuid = 't19-uid'")
		Expect(resignDatabaseRow(server, grantSourceCluster, "t19-uid")).To(Succeed())
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
		gone, err := orm.DatabaseRows(server, grantSourceCluster, "t19-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
	})

	It("T19: a foreign account with no lease pends as predating leases", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"t19-user"})
		row := orm.ManagedUser{
			Uuid: "t19-user-uid", ClusterId: grantSourceCluster,
			Namespace: isolatedNamespace, Name: "foreign-obj", Username: "t19-user", Host: "%",
		}
		Expect(server.Create(&row).Error).To(Succeed())
		Expect(resignUserRow(server, grantSourceCluster, "t19-user-uid")).To(Succeed())

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-t19-user", "grant-t19-user", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabaseUser, Name: "t19-user",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "predates leases")

		rows, err := orm.UserRows(server, grantSourceCluster, "t19-user-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("t19-user-uid"))
	})

	It("T19: a foreign ts: row with no lease is still takeable", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t19-ts_db"}, []string{})
		foreignDatabaseTombstone(server, grantSourceCluster, isolatedNamespace, "t19-ts_db")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-t19-ts", "grant-t19-ts", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "t19-ts_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
		gone, err := orm.DatabaseRows(server, grantSourceCluster,
			orm.TombstoneKey(grantSourceCluster, "t19-ts_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
	})

	It("ServerNow ignores the session time zone", func() {
		server := serverDB()
		sqlDB, err := server.DB()
		Expect(err).ToNot(HaveOccurred())
		// One pooled connection, so the session time zone set here is the
		// one ServerNow reads through. NOW(3) is five and a half hours
		// ahead of UTC on this session, so a NOW-based ServerNow would be
		// off by that much.
		sqlDB.SetMaxOpenConns(1)
		execSQL(server, "SET time_zone = '+05:30'")

		var local, utc time.Time
		Expect(server.Raw("SELECT NOW(3)").Scan(&local).Error).To(Succeed())
		Expect(server.Raw("SELECT UTC_TIMESTAMP(3)").Scan(&utc).Error).To(Succeed())
		Expect(local.Sub(utc)).To(BeNumerically(">", 5*time.Hour))

		now, err := orm.ServerNow(server)
		Expect(err).ToNot(HaveOccurred())
		Expect(now.Sub(utc)).To(BeNumerically("~", 0, 2*time.Second))
	})

	It("owner rows carry a real lease and tombstones never do", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"lease-shape_db"}, []string{})
		database := isolatedDatabase("lease-shape-db", "lease-shape_db")
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(orm.HasLease(databaseLease(server, testClusterID, string(database.UID)))).To(BeTrue())

		cluster = newIsolatedCluster(database)
		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		rows, err := orm.DatabaseRows(server, testClusterID,
			orm.TombstoneKey(testClusterID, "lease-shape_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(orm.TombstoneKey(testClusterID, "lease-shape_db")))
		Expect(orm.HasLease(rows[orm.TombstoneKey(testClusterID, "lease-shape_db")].LeaseUntil)).To(BeFalse())
	})

	It("user owner rows carry a real lease", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"lease-shape-user"})
		user := isolatedUser("lease-shape-user")
		cluster := newIsolatedCluster(user)
		for range 3 {
			Expect(cluster.reconcile(user)).To(Succeed())
		}
		rows, err := orm.UserRows(server, testClusterID, string(user.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[string(user.UID)].Trusted).To(BeTrue(), rows[string(user.UID)].UntrustedReason)
		Expect(orm.HasLease(rows[string(user.UID)].LeaseUntil)).To(BeTrue())
	})
})

// T9: the requeue is min(recheckInterval, leaseTimeout/4), keeping the
// existing spread. Unit-level: the interval handed to recheck.
func TestLeaseAwareInterval(t *testing.T) {
	withTimeout := func(value string) *mysqlv2alpha1.AdminConnection {
		return &mysqlv2alpha1.AdminConnection{
			Spec: mysqlv2alpha1.AdminConnectionSpec{LeaseTimeout: value},
		}
	}
	if got := leaseAwareInterval(10*time.Minute, withTimeout("60s")); got != 15*time.Second {
		t.Errorf("10m base, 60s lease: got %v, want 15s", got)
	}
	if got := leaseAwareInterval(0, withTimeout("60s")); got != 15*time.Second {
		t.Errorf("zero base, 60s lease: got %v, want 15s", got)
	}
	if got := leaseAwareInterval(10*time.Minute, withTimeout("")); got != 10*time.Minute {
		t.Errorf("10m base, default 24h lease: got %v, want 10m", got)
	}
	if got := leaseAwareInterval(10*time.Minute, withTimeout("1m")); got != 15*time.Second {
		t.Errorf("10m base, 1m lease: got %v, want 15s (quarter of 1m)", got)
	}
	if got := leaseAwareInterval(5*time.Second, withTimeout("60s")); got != 5*time.Second {
		t.Errorf("5s base, 60s lease: got %v, want 5s", got)
	}
	if got := leaseAwareInterval(10*time.Minute, withTimeout("5s")); got != 10*time.Minute {
		t.Errorf("10m base, invalid leaseTimeout: got %v, want 10m", got)
	}
	if got := leaseAwareInterval(10*time.Minute, nil); got != 10*time.Minute {
		t.Errorf("10m base, no connection: got %v, want 10m", got)
	}
	if got := leaseAwareInterval(0, nil); got != recheckInterval {
		t.Errorf("zero base, no connection: got %v, want %v", got, recheckInterval)
	}
}

func TestLeaseGuard(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	epoch := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := leaseGuard("uid", true, epoch, now); got != "" {
		t.Errorf("tombstone with no lease: got %q, want takeable", got)
	}
	if got := leaseGuard("uid", false, epoch, now); got == "" || !contains(got, "predates leases") {
		t.Errorf("owner row with epoch lease: got %q, want predates-leases pending", got)
	}
	if got := leaseGuard("uid", false, time.Time{}, now); got == "" || !contains(got, "predates leases") {
		t.Errorf("owner row with zero lease: got %q, want predates-leases pending", got)
	}
	if got := leaseGuard("uid", false, now.Add(time.Hour), now); got == "" || !contains(got, "has not expired") {
		t.Errorf("owner row with live lease: got %q, want not-expired pending", got)
	}
	if got := leaseGuard("uid", false, now.Add(-time.Minute), now); got != "" {
		t.Errorf("owner row with expired real lease: got %q, want takeable", got)
	}
}

func contains(s, substr string) bool { return strings.Contains(s, substr) }
