package controller

// OwnershipGrant execution (#217, chunk C1b): the grant is the only
// authorization to admit a brownfield name or to replace another cluster's
// row. These specs exercise T6 (Adopt), T11 (untrusted rows block) and T17
// (Takeover), plus the refusal paths which leave the grant armed.

import (
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// Foreign cluster ids for the takeover specs: neither this cluster nor
// each other.
const (
	grantSourceCluster = "aaaaaaaa-0000-0000-0000-000000000001"
	grantThirdCluster  = "bbbbbbbb-0000-0000-0000-000000000002"
	grantOtherCluster  = "cccccccc-0000-0000-0000-000000000003"
)

// grantServerRef names the AdminConnection the isolated clusters carry.
func grantServerRef() mysqlv2alpha1.AdminConnectionRef {
	return mysqlv2alpha1.AdminConnectionRef{Namespace: adminNamespace, Name: "test"}
}

// addGrant creates an OwnershipGrant in the cluster's fake API.
func addGrant(c *isolatedCluster, name, uid string, spec mysqlv2alpha1.OwnershipGrantSpec) *mysqlv2alpha1.OwnershipGrant {
	GinkgoHelper()
	grant := &mysqlv2alpha1.OwnershipGrant{Spec: spec}
	grant.Name = name
	grant.UID = types.UID(uid)
	Expect(c.client.Create(ctx, grant)).To(Succeed())
	return grant
}

// reconcileGrant runs one pass of the grant reconciler; pending is a
// normal outcome, not an error.
func (c *isolatedCluster) reconcileGrant(grant *mysqlv2alpha1.OwnershipGrant) {
	GinkgoHelper()
	_, err := c.grants.Reconcile(ctx, requestFor(grant))
	Expect(err).ToNot(HaveOccurred())
}

// fetchGrant returns the grant as the fake API now holds it.
func (c *isolatedCluster) fetchGrant(grant *mysqlv2alpha1.OwnershipGrant) *mysqlv2alpha1.OwnershipGrant {
	GinkgoHelper()
	fresh := &mysqlv2alpha1.OwnershipGrant{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(grant), fresh)).To(Succeed())
	return fresh
}

// expectApplied asserts the grant's Applied condition is True and it
// recorded when it wrote.
func expectApplied(grant *mysqlv2alpha1.OwnershipGrant) {
	GinkgoHelper()
	condition := meta.FindStatusCondition(grant.Status.Conditions, mysqlv2alpha1.OwnershipGrantApplied)
	Expect(condition).ToNot(BeNil())
	Expect(condition.Status).To(Equal(metav1.ConditionTrue))
	Expect(condition.Reason).To(Equal(mysqlv2alpha1.OwnershipGrantReasonApplied))
	Expect(grant.Status.AppliedAt).ToNot(BeNil())
}

// expectPending asserts the grant stayed armed with the given reason.
func expectPending(grant *mysqlv2alpha1.OwnershipGrant, messageSubstr string) {
	GinkgoHelper()
	condition := meta.FindStatusCondition(grant.Status.Conditions, mysqlv2alpha1.OwnershipGrantApplied)
	Expect(condition).ToNot(BeNil())
	Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	Expect(condition.Reason).To(Equal(mysqlv2alpha1.OwnershipGrantReasonPending))
	Expect(condition.Message).To(ContainSubstring(messageSubstr))
	Expect(grant.Status.Message).To(ContainSubstring(messageSubstr))
}

// foreignDatabaseRow writes a signed owner row of another cluster, with a
// real lease already expired: the C2 lease guard only takes over owner
// rows whose lease has lapsed, so fixtures for takeable rows must carry
// one. The lease is set by SQL and the row re-signed over it. The row is
// signed with a foreign keypair, as the other cluster's operator would
// have: it never verifies under this cluster's verifier set.
func foreignDatabaseRow(server *gorm.DB, clusterID, uid, namespace, name string) {
	GinkgoHelper()
	row := orm.ManagedDatabase{
		Uuid: uid, ClusterId: clusterID,
		Namespace: namespace, Name: "foreign-obj", DatabaseName: name,
	}
	Expect(server.Create(&row).Error).To(Succeed())
	execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
		"SET lease_until = DATE_SUB(NOW(3), INTERVAL 1 MINUTE) WHERE uuid = "+quoteSQL(uid))
	Expect(resignDatabaseRowWith(server, clusterID, uid, foreignLedgerSigner())).To(Succeed())
}

// foreignDatabaseTombstone writes a signed tombstone of another cluster,
// signed with a foreign keypair as foreignDatabaseRow.
func foreignDatabaseTombstone(server *gorm.DB, clusterID, namespace, name string) {
	GinkgoHelper()
	row := orm.ManagedDatabase{
		Uuid: orm.TombstoneKey(clusterID, name), ClusterId: clusterID,
		Namespace: namespace, Name: "foreign-obj", DatabaseName: name,
	}
	Expect(server.Create(&row).Error).To(Succeed())
	Expect(resignDatabaseRowWith(server, clusterID, row.Uuid, foreignLedgerSigner())).To(Succeed())
}

// foreignUserRow writes a signed owner row of another cluster for an
// account, with a real lease already expired, as foreignDatabaseRow.
func foreignUserRow(server *gorm.DB, clusterID, uid, namespace, name string) {
	GinkgoHelper()
	row := orm.ManagedUser{
		Uuid: uid, ClusterId: clusterID,
		Namespace: namespace, Name: "foreign-obj", Username: name, Host: "%",
	}
	Expect(server.Create(&row).Error).To(Succeed())
	execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users "+
		"SET lease_until = DATE_SUB(NOW(3), INTERVAL 1 MINUTE) WHERE uuid = "+quoteSQL(uid))
	Expect(resignUserRowWith(server, clusterID, uid, foreignLedgerSigner())).To(Succeed())
}

var _ = Describe("Ownership grants (#217)", func() {

	It("T6: Adopt grants a brownfield database and the tenant adopts it", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"grant-adopt_db"}, []string{})
		createTable(server, "grant-adopt_db")

		database := isolatedDatabase("grant-adopt-asker", "grant-adopt_db")
		cluster := newIsolatedCluster(database)
		grant := addGrant(cluster, "adopt-db", "grant-adopt-db", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "grant-adopt_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)

		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		key := orm.TombstoneKey(testClusterID, "grant-adopt_db")
		Expect(fetched.Status.Rows).To(Equal([]string{key}))
		Expect(fetched.Status.AppliedAt).ToNot(BeNil())

		// The reservation is this cluster's signed ts: row, naming the grant.
		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(key))
		Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
		Expect(rows[key].GrantUid).To(Equal(string(grant.UID)))

		// The tenant adopts through the ordinary path, observing the schema
		// as it stands: no CREATE, no ALTER.
		Expect(cluster.reconcile(database)).To(Succeed())
		fresh := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
		Expect(fresh.Status.Adopted).To(BeTrue())
		Expect(fresh.Status.Message).To(Equal("Adopted database"))
		Expect(tableCount(server, "grant-adopt_db")).To(Equal(int64(1)))
		owner, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(owner).To(HaveKey(string(database.UID)))
		Expect(owner[string(database.UID)].Trusted).To(BeTrue())
	})

	It("T6: Adopt grants a brownfield account and the tenant adopts it", func() {
		server := serverDB()
		const name = "grant-adopt-user"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})
		execSQL(server, "CREATE USER '"+mysqlv2alpha1.Escape(name)+"'@'%' IDENTIFIED BY '"+testPassword+"'")

		user, secret := isolatedUserWithPassword(name, testPassword)
		cluster := newIsolatedCluster(user, secret)
		grant := addGrant(cluster, "adopt-user", "grant-adopt-user", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabaseUser, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)

		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		key := orm.TombstoneUserKey(testClusterID, name, "%")
		Expect(fetched.Status.Rows).To(Equal([]string{key}))
		rows, err := orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(key))
		Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
		Expect(rows[key].GrantUid).To(Equal(string(grant.UID)))

		reconcileAll(cluster, 2, user)
		fresh := &mysqlv2alpha1.DatabaseUser{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
		Expect(fresh.Status.Adopted).To(BeTrue())
		Expect(fresh.Status.Message).To(Equal("Adopted user"))
		owner, err := orm.UserRows(server, testClusterID, string(user.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(owner).To(HaveKey(string(user.UID)))
		Expect(owner[string(user.UID)].Trusted).To(BeTrue())
	})

	It("T6: an applied grant never fires again", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"once_db"}, []string{})

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "once", "grant-once", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "once_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		applied := cluster.fetchGrant(grant)
		expectApplied(applied)

		cluster.reconcileGrant(grant)
		again := cluster.fetchGrant(grant)
		Expect(again.Status).To(Equal(applied.Status))
	})

	It("records a reservation written before the status write, without rewriting it", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"crash_db"}, []string{})

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "crash", "grant-crash", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "crash_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		// The reservation landed; the status write did not.
		key, err := orm.WriteGrantedDatabaseTombstone(server, testClusterID, string(grant.UID),
			isolatedNamespace, "crash_db")
		Expect(err).ToNot(HaveOccurred())
		before, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())

		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		Expect(fetched.Status.Rows).To(Equal([]string{key}))

		after, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(after[key].CreatedAt).To(Equal(before[key].CreatedAt))
		Expect(after[key].UpdatedAt).To(Equal(before[key].UpdatedAt))
	})

	It("T11: an unsigned row blocks Adopt until it is removed", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"t11_db"}, []string{})
		createTable(server, "t11_db")
		// An unsigned ts: row of this cluster: tampered or hand-inserted.
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, cluster_id, namespace, name, database_name, created_at, updated_at) VALUES ("+
			quoteSQL(orm.TombstoneKey(testClusterID, "t11_db"))+", "+quoteSQL(testClusterID)+", "+
			quoteSQL(isolatedNamespace)+", 'someone-else', 't11_db', NOW(3), NOW(3))")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "adopt-t11", "grant-t11", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "t11_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "untrusted")

		// Removing the unsigned row lets the grant fire; the tenant adopts.
		execSQL(server, "DELETE FROM "+orm.DatabaseName+".managed_databases WHERE uuid = "+
			quoteSQL(orm.TombstoneKey(testClusterID, "t11_db")))
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))

		database := isolatedDatabase("t11-asker", "t11_db")
		cluster = newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		fresh := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
		Expect(fresh.Status.Adopted).To(BeTrue())
	})

	It("T17: a named Takeover pends when the source row is bound to another namespace", func() {
		server := serverDB()
		const name = "bound-ns_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		foreignDatabaseRow(server, grantSourceCluster, "bound-ns-uid", "other-ns", name)

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-bound-ns", "grant-bound-ns", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "bound to namespace")

		// Nothing was taken: the source row is intact and no reservation
		// was written for this cluster.
		rows, err := orm.DatabaseRows(server, grantSourceCluster, "bound-ns-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("bound-ns-uid"))
		ours, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, name))
		Expect(err).ToNot(HaveOccurred())
		Expect(ours).To(BeEmpty())
	})

	It("T17: a namespace-wide Takeover pends when this cluster's row for a taken name is bound elsewhere", func() {
		server := serverDB()
		const ns = "ns-bound"
		const name = "ns-bound_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		foreignDatabaseRow(server, grantSourceCluster, "ns-bound-source", ns, name)
		// This cluster's reservation for the same name, bound to another
		// namespace: a reservation key carries no namespace, so writing
		// one for ns would silently move it.
		Expect(orm.TombstoneDatabase(server, testClusterID, orm.ManagedDatabase{
			Namespace: "elsewhere-ns", Name: "elsewhere", DatabaseName: name,
		})).To(Succeed())

		cluster := newIsolatedCluster()
		allow(cluster, ns)
		grant := addGrant(cluster, "takeover-ns-bound", "grant-ns-bound", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: ns,
			Resource: mysqlv2alpha1.GrantResourceDatabase,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "bound to namespace")

		// Nothing was taken: the source row and this cluster's row are
		// both intact.
		source, err := orm.DatabaseRows(server, grantSourceCluster, "ns-bound-source")
		Expect(err).ToNot(HaveOccurred())
		Expect(source).To(HaveKey("ns-bound-source"))
		ours, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, name))
		Expect(err).ToNot(HaveOccurred())
		Expect(ours).To(HaveKey(orm.TombstoneKey(testClusterID, name)))
	})

	It("T17: Takeover replaces the source cluster's owner row only", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"takeover_db"}, []string{})
		createTable(server, "takeover_db")

		foreignDatabaseRow(server, grantSourceCluster, "source-owner-uid", isolatedNamespace, "takeover_db")
		foreignDatabaseRow(server, grantOtherCluster, "other-owner-uid", isolatedNamespace, "takeover_db")
		foreignDatabaseTombstone(server, grantThirdCluster, isolatedNamespace, "takeover_db")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-db", "grant-takeover-db", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "takeover_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		key := orm.TombstoneKey(testClusterID, "takeover_db")
		Expect(fetched.Status.Rows).To(Equal([]string{key}))

		// The source cluster's row is gone; the other cluster's row and
		// the third cluster's tombstone are untouched.
		gone, err := orm.DatabaseRows(server, grantSourceCluster, "source-owner-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
		still, err := orm.DatabaseRows(server, grantOtherCluster, "other-owner-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(still).To(HaveKey("other-owner-uid"))
		third, err := orm.DatabaseRows(server, grantThirdCluster,
			orm.TombstoneKey(grantThirdCluster, "takeover_db"))
		Expect(err).ToNot(HaveOccurred())
		Expect(third).To(HaveKey(orm.TombstoneKey(grantThirdCluster, "takeover_db")))

		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
		Expect(rows[key].GrantUid).To(Equal(string(grant.UID)))

		// The third cluster's tombstone still keeps the name, so the
		// tenant is refused until a grant against that cluster too.
		database := isolatedDatabase("takeover-asker", "takeover_db")
		cluster = newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseSays(cluster, database)).To(Equal(messageNoPermission))
		// The reservation stays, but no owner row was written for the
		// refused tenant.
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, database)).To(BeFalse())
	})

	It("T17: Takeover refuses to touch another cluster's owner row", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"b_db"}, []string{})

		// B holds the name; the grant names a different source cluster.
		foreignDatabaseRow(server, grantOtherCluster, "b-owner-uid", isolatedNamespace, "b_db")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-b", "grant-takeover-b", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "b_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		// No source-cluster row holds the name, so the grant stays armed;
		// B's row is not a substitute and is left alone.
		expectPending(cluster.fetchGrant(grant), grantSourceCluster)

		rows, err := orm.DatabaseRows(server, grantOtherCluster, "b-owner-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("b-owner-uid"))
	})

	It("T17: namespace-wide Takeover supersedes only the source cluster's rows", func() {
		server := serverDB()
		// A namespace of its own: the grant enumerates the whole
		// namespace, so rows another spec left in "isolated" must not
		// pend it.
		const ns = "ns-wide-db"
		DeferCleanup(forgetOnServer, server, []string{"ns_take_db1", "ns_take_db2", "ns_keep_db", "other_ns_db"}, []string{})

		foreignDatabaseRow(server, grantSourceCluster, "ns-source-1", ns, "ns_take_db1")
		foreignDatabaseTombstone(server, grantSourceCluster, ns, "ns_take_db2")
		foreignDatabaseRow(server, grantOtherCluster, "ns-other-uid", ns, "ns_keep_db")
		foreignDatabaseRow(server, grantSourceCluster, "ns-source-elsewhere", "other-ns", "other_ns_db")

		cluster := newIsolatedCluster()
		allow(cluster, ns)
		grant := addGrant(cluster, "takeover-ns", "grant-takeover-ns", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: ns,
			Resource: mysqlv2alpha1.GrantResourceDatabase,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		Expect(fetched.Status.Rows).To(Equal([]string{
			orm.TombstoneKey(testClusterID, "ns_take_db1"),
			orm.TombstoneKey(testClusterID, "ns_take_db2"),
		}))

		// Both source rows in the namespace are gone, with a reservation
		// each; the other cluster's row and the source row in another
		// namespace are untouched.
		for _, uid := range []string{"ns-source-1", orm.TombstoneKey(grantSourceCluster, "ns_take_db2")} {
			rows, err := orm.DatabaseRows(server, grantSourceCluster, uid)
			Expect(err).ToNot(HaveOccurred())
			Expect(rows).To(BeEmpty(), uid)
		}
		rows, err := orm.DatabaseRows(server, grantOtherCluster, "ns-other-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("ns-other-uid"))
		rows, err = orm.DatabaseRows(server, grantSourceCluster, "ns-source-elsewhere")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("ns-source-elsewhere"))
		for _, name := range []string{"ns_take_db1", "ns_take_db2"} {
			key := orm.TombstoneKey(testClusterID, name)
			rows, err := orm.DatabaseRows(server, testClusterID, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
			Expect(rows[key].GrantUid).To(Equal(string(grant.UID)))
		}
	})

	It("T17: Takeover grants a brownfield account", func() {
		server := serverDB()
		const name = "takeover-user"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})
		execSQL(server, "CREATE USER '"+mysqlv2alpha1.Escape(name)+"'@'%' IDENTIFIED BY '"+testPassword+"'")
		foreignUserRow(server, grantSourceCluster, "source-user-uid", isolatedNamespace, name)

		user, secret := isolatedUserWithPassword(name, testPassword)
		cluster := newIsolatedCluster(user, secret)
		grant := addGrant(cluster, "takeover-user", "grant-takeover-user", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabaseUser, Name: name,
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		key := orm.TombstoneUserKey(testClusterID, name, "%")
		Expect(fetched.Status.Rows).To(Equal([]string{key}))

		gone, err := orm.UserRows(server, grantSourceCluster, "source-user-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
		rows, err := orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Trusted).To(BeTrue(), rows[key].UntrustedReason)
		Expect(rows[key].GrantUid).To(Equal(string(grant.UID)))

		reconcileAll(cluster, 2, user)
		fresh := &mysqlv2alpha1.DatabaseUser{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
		Expect(fresh.Status.Adopted).To(BeTrue())
	})

	It("T17: namespace-wide Takeover grants accounts", func() {
		server := serverDB()
		const ns = "ns-wide-user"
		DeferCleanup(forgetOnServer, server, []string{}, []string{"ns_take_user", "ns_keep_user"})

		foreignUserRow(server, grantSourceCluster, "ns-source-user", ns, "ns_take_user")
		foreignUserRow(server, grantOtherCluster, "ns-other-user", ns, "ns_keep_user")

		cluster := newIsolatedCluster()
		allow(cluster, ns)
		grant := addGrant(cluster, "takeover-users", "grant-takeover-users", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: ns,
			Resource: mysqlv2alpha1.GrantResourceDatabaseUser,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		fetched := cluster.fetchGrant(grant)
		expectApplied(fetched)
		Expect(fetched.Status.Rows).To(Equal([]string{
			orm.TombstoneUserKey(testClusterID, "ns_take_user", "%"),
		}))

		gone, err := orm.UserRows(server, grantSourceCluster, "ns-source-user")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
		rows, err := orm.UserRows(server, grantOtherCluster, "ns-other-user")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("ns-other-user"))
	})

	It("Adopt is refused on a trusted row of this cluster", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"own_db"}, []string{})

		database := isolatedDatabase("own-asker", "own_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		grant := addGrant(cluster, "adopt-own", "grant-adopt-own", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "own_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "already records")

		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(database.UID)))
	})

	It("Adopt is refused on a row of another cluster", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"foreign_db"}, []string{})
		foreignDatabaseRow(server, grantOtherCluster, "foreign-adopt-uid", isolatedNamespace, "foreign_db")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "adopt-foreign", "grant-adopt-foreign", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "foreign_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "another cluster holds")

		rows, err := orm.DatabaseRows(server, grantOtherCluster, "foreign-adopt-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("foreign-adopt-uid"))
	})

	It("Takeover is refused on a trusted row of this cluster", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"own-take_db"}, []string{})

		database := isolatedDatabase("own-take-asker", "own-take_db")
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		grant := addGrant(cluster, "takeover-own", "grant-takeover-own", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "own-take_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "never replaced")

		rows, err := orm.DatabaseRows(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(database.UID)))
	})

	It("Takeover with an unexpired lease stays armed until the lease lapses", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"leased_db"}, []string{})
		foreignDatabaseRow(server, grantSourceCluster, "leased-uid", isolatedNamespace, "leased_db")
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_ADD(NOW(3), INTERVAL 1 HOUR) WHERE uuid = 'leased-uid'")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-leased", "grant-takeover-leased", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "leased_db",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "lease")

		rows, err := orm.DatabaseRows(server, grantSourceCluster, "leased-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey("leased-uid"))

		// Once the lease lapses the same grant fires. The lapsed lease
		// is a real one: an epoch lease now pends as predating leases
		// (T19), so set it in the past by SQL.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET lease_until = DATE_SUB(NOW(3), INTERVAL 1 MINUTE) WHERE uuid = 'leased-uid'")
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
		gone, err := orm.DatabaseRows(server, grantSourceCluster, "leased-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
	})

	It("a grant for a namespace the AdminConnection does not allow stays armed", func() {
		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "unallowed", "grant-unallowed", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: "unallowed-ns",
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "unallowed_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectPending(cluster.fetchGrant(grant), "not allowed")
	})

	It("apply caps status.rows at 256 and carries the total in the message", func() {
		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "many-rows", "grant-many-rows", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "many_db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		rows := make([]string, 0, 257)
		for i := range 257 {
			rows = append(rows, fmt.Sprintf("row-%d", i))
		}
		_, err := cluster.grants.apply(ctx, grant, rows, "")
		Expect(err).ToNot(HaveOccurred())
		stored := cluster.fetchGrant(grant)
		expectApplied(stored)
		Expect(stored.Status.Rows).To(HaveLen(maxGrantStatusRows))
		Expect(stored.Status.Rows).To(Equal(rows[:maxGrantStatusRows]))
		Expect(stored.Status.Message).To(ContainSubstring("listing 256 of 257 reservations"))
	})

	It("grant Events carry a non-empty action", func() {
		server := serverDB()
		const name = "grant-action_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "grant-action", "grant-action-uid", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(grant)
		expectApplied(cluster.fetchGrant(grant))
		expectEventAction(cluster.grants.Recorder.(*events.FakeRecorder),
			"Normal", "GrantApplied", "GrantApplied")

		// A second grant over the same name pends on the reservation.
		second := addGrant(cluster, "grant-action-2", "grant-action-2-uid", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: name,
			Action: mysqlv2alpha1.GrantActionAdopt,
		})
		cluster.reconcileGrant(second)
		expectPending(cluster.fetchGrant(second), "already records")
		expectEventAction(cluster.grants.Recorder.(*events.FakeRecorder),
			"Warning", "GrantPending", "GrantPending")
	})

	It("a named Takeover takes only the same-case name on a case-sensitive server", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"Shop", "shop"}, []string{})
		naming, err := orm.ReadGrantNaming(server)
		Expect(err).ToNot(HaveOccurred())
		if naming.LowerCaseNames {
			Skip("the server folds database name case")
		}

		// Two distinct databases on this server: Shop and shop.
		foreignDatabaseRow(server, grantSourceCluster, "shop-upper-uid", isolatedNamespace, "Shop")
		foreignDatabaseRow(server, grantSourceCluster, "shop-lower-uid", isolatedNamespace, "shop")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-shop", "grant-shop", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "shop",
			Action: mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		applied := cluster.fetchGrant(grant)
		expectApplied(applied)
		Expect(applied.Status.Rows).To(Equal([]string{orm.TombstoneKey(testClusterID, "shop")}))

		// The granted name's source row is gone; the other case survives
		// untouched and got no reservation.
		gone, err := orm.DatabaseRows(server, grantSourceCluster, "shop-lower-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
		upper, err := orm.DatabaseRows(server, grantSourceCluster, "shop-upper-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(upper).To(HaveKey("shop-upper-uid"))
		ours, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, "Shop"))
		Expect(err).ToNot(HaveOccurred())
		Expect(ours).To(BeEmpty())
	})

	It("a namespace-wide Takeover matches names by the server's case rules", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"Shop", "shop"}, []string{})
		naming, err := orm.ReadGrantNaming(server)
		Expect(err).ToNot(HaveOccurred())
		if naming.LowerCaseNames {
			Skip("the server folds database name case")
		}

		// This cluster's own trusted row for shop is a different
		// database than the source cluster's Shop on a case-sensitive
		// server, so it must not block the namespace-wide takeover.
		own := orm.ManagedDatabase{
			Uuid: "ns-shop-own-uid", ClusterId: testClusterID,
			Namespace: isolatedNamespace, Name: "ns-shop-own", DatabaseName: "shop",
		}
		Expect(server.Create(&own).Error).To(Succeed())
		Expect(resignDatabaseRow(server, testClusterID, "ns-shop-own-uid")).To(Succeed())
		DeferCleanup(func() {
			server.Delete(&orm.ManagedDatabase{}, "uuid = ?", "ns-shop-own-uid")
		})
		foreignDatabaseRow(server, grantSourceCluster, "ns-shop-upper-uid", isolatedNamespace, "Shop")

		cluster := newIsolatedCluster()
		grant := addGrant(cluster, "takeover-ns-shop", "grant-ns-shop", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: isolatedNamespace,
			Resource: mysqlv2alpha1.GrantResourceDatabase,
			Action:   mysqlv2alpha1.GrantActionTakeover, SourceCluster: grantSourceCluster,
		})
		cluster.reconcileGrant(grant)
		applied := cluster.fetchGrant(grant)
		expectApplied(applied)
		Expect(applied.Status.Rows).To(Equal([]string{orm.TombstoneKey(testClusterID, "Shop")}))

		// The source row is gone and our own shop row is untouched.
		gone, err := orm.DatabaseRows(server, grantSourceCluster, "ns-shop-upper-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).To(BeEmpty())
		kept, err := orm.DatabaseRows(server, testClusterID, "ns-shop-own-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(kept).To(HaveKey("ns-shop-own-uid"))
	})
})

var _ = Describe("OwnershipGrant admission (#217)", func() {

	DescribeTable("shapes rejected by CEL",
		func(spec mysqlv2alpha1.OwnershipGrantSpec) {
			grant := &mysqlv2alpha1.OwnershipGrant{Spec: spec}
			grant.Name = "bad-grant"
			Expect(k8sClient.Create(ctx, grant, client.DryRunAll)).To(HaveOccurred())
		},
		Entry("Adopt without a name", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: "tenant-a",
			Resource: mysqlv2alpha1.GrantResourceDatabase, Action: mysqlv2alpha1.GrantActionAdopt,
		}),
		Entry("Takeover without a sourceCluster", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: "tenant-a",
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "db",
			Action: mysqlv2alpha1.GrantActionTakeover,
		}),
		Entry("unknown kind", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: "tenant-a",
			Resource: "Schema", Name: "db", Action: mysqlv2alpha1.GrantActionAdopt,
		}),
		Entry("unknown action", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: "tenant-a",
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "db", Action: "Revoke",
		}),
		Entry("serverRef without namespace", mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
			Namespace: "tenant-a",
			Resource:  mysqlv2alpha1.GrantResourceDatabase, Name: "db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		}),
	)

	It("accepts a valid grant and rejects changing its spec", func() {
		grant := &mysqlv2alpha1.OwnershipGrant{Spec: mysqlv2alpha1.OwnershipGrantSpec{
			ServerRef: grantServerRef(), Namespace: "tenant-a",
			Resource: mysqlv2alpha1.GrantResourceDatabase, Name: "db",
			Action: mysqlv2alpha1.GrantActionAdopt,
		}}
		grant.Name = "good-grant"
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(grant) })

		fresh := &mysqlv2alpha1.OwnershipGrant{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(grant), fresh)).To(Succeed())
		fresh.Spec.Name = "other_db"
		Expect(k8sClient.Update(ctx, fresh)).To(HaveOccurred())
	})
})

// blockingOwnDatabase matches by the server's case rules: on a folding
// server our Shop blocks a source shop; on a case-sensitive server our
// shop does not block a different database Shop.
func TestBlockingOwnDatabaseSameName(t *testing.T) {
	r := &OwnershipGrantReconciler{ClusterID: testClusterID}
	rows := []orm.ManagedDatabase{{Uuid: "own-shop", ClusterId: testClusterID,
		Namespace: isolatedNamespace, DatabaseName: "Shop", Trusted: true}}
	folding := orm.GrantNaming{LowerCaseNames: true}
	if got := r.blockingOwnDatabase(rows, []string{"shop"}, folding, isolatedNamespace); got == "" {
		t.Error("folding server: own Shop should block source shop")
	}
	if got := r.blockingOwnDatabase(rows, []string{"shop"}, orm.GrantNaming{}, isolatedNamespace); got != "" {
		t.Errorf("case-sensitive server: own Shop should not block source shop, got %q", got)
	}
	rows[0].DatabaseName = "shop"
	if got := r.blockingOwnDatabase(rows, []string{"Shop"}, orm.GrantNaming{}, isolatedNamespace); got != "" {
		t.Errorf("case-sensitive server: own shop should not block source Shop, got %q", got)
	}
	if got := r.blockingOwnDatabase(rows, []string{"shop"}, orm.GrantNaming{}, isolatedNamespace); got == "" {
		t.Error("case-sensitive server: own shop should block source shop")
	}
}

func TestTruncateStatusMessage(t *testing.T) {
	if got := truncateStatusMessage("short"); got != "short" {
		t.Errorf("short message changed: %q", got)
	}
	exact := strings.Repeat("x", 256)
	if got := truncateStatusMessage(exact); got != exact {
		t.Errorf("256-rune message changed: %d runes", len([]rune(got)))
	}
	got := truncateStatusMessage(strings.Repeat("x", 300))
	if len([]rune(got)) != 256 || !strings.HasSuffix(got, "...") {
		t.Errorf("long message: got %d runes ending %q, want 256 ending ...", len([]rune(got)), got[len(got)-3:])
	}
	// A multi-byte rune at the cut is kept whole.
	got = truncateStatusMessage(strings.Repeat("é", 300))
	if len([]rune(got)) != 256 || !strings.HasSuffix(got, "...") {
		t.Errorf("multi-byte message: got %d runes ending %q, want 256 ending ...", len([]rune(got)), got[len(got)-3:])
	}
}
