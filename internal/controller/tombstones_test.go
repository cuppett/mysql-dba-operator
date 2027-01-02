package controller

// The ownership lifecycle this chunk adds: deletion leaves a tombstone bound to
// the owning namespace, only that namespace may take the name again, rows of
// another cluster are invisible, and a legacy ledger migrates in place.

import (
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// databaseSays fetches the Database and returns its status message.
func databaseSays(c *isolatedCluster, database *mysqlv2alpha1.Database) string {
	GinkgoHelper()
	got := &mysqlv2alpha1.Database{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(database), got)).To(Succeed())
	return got.Status.Message
}

// userSays fetches the DatabaseUser and returns its status message.
func userSays(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) string {
	GinkgoHelper()
	got := &mysqlv2alpha1.DatabaseUser{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(user), got)).To(Succeed())
	return got.Status.Message
}

// addDatabase creates a Database in the cluster's fake API, in the given
// namespace, pointing at the cluster's AdminConnection.
func addDatabase(c *isolatedCluster, namespace, resourceName, uid, dbName string) *mysqlv2alpha1.Database {
	GinkgoHelper()
	database := isolatedDatabase(resourceName, dbName)
	database.Namespace = namespace
	database.UID = types.UID(uid)
	database.Spec.AdminConnection = mysqlv2alpha1.AdminConnectionRef{Namespace: adminNamespace, Name: "test"}
	Expect(c.client.Create(ctx, database)).To(Succeed())
	return database
}

// addUser creates a DatabaseUser in the cluster's fake API, in the given
// namespace, with no name in its status yet (so it asks to claim one).
func addUser(c *isolatedCluster, namespace, resourceName, uid, username string) *mysqlv2alpha1.DatabaseUser {
	GinkgoHelper()
	user := isolatedUser(username)
	user.Namespace = namespace
	user.UID = types.UID(uid)
	user.Status.Username = ""
	user.Spec.AdminConnection = mysqlv2alpha1.AdminConnectionRef{Namespace: adminNamespace, Name: "test"}
	Expect(c.client.Create(ctx, user)).To(Succeed())
	return user
}

// allow lets the cluster's AdminConnection be used from the namespaces
// given, in addition to the ones already allowed.
func allow(c *isolatedCluster, namespaces ...string) {
	GinkgoHelper()
	changeAdminConnection(c, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
		spec.AllowedNamespaces = append(spec.AllowedNamespaces, namespaces...)
	})
}

// legacyLedger drops the ledger tables and recreates them in the pre-cluster-id
// shape, returning a cleanup that restores the current shape for later specs.
func legacyLedger(server *gorm.DB) {
	GinkgoHelper()
	execSQL(server, "DROP TABLE IF EXISTS "+orm.DatabaseName+".managed_databases")
	execSQL(server, "DROP TABLE IF EXISTS "+orm.DatabaseName+".managed_users")
	execSQL(server, "CREATE TABLE "+orm.DatabaseName+".managed_databases ("+
		"uuid varchar(36) NOT NULL, namespace varchar(64), name varchar(64), database_name varchar(64), "+
		"created_at datetime(3), updated_at datetime(3), PRIMARY KEY (uuid))")
	execSQL(server, "CREATE TABLE "+orm.DatabaseName+".managed_users ("+
		"uuid varchar(36) NOT NULL, namespace varchar(64), name varchar(64), username varchar(32), "+
		"created_at datetime(3), updated_at datetime(3), PRIMARY KEY (uuid))")
	DeferCleanup(func() {
		execSQL(server, "DROP TABLE IF EXISTS "+orm.DatabaseName+".managed_databases")
		execSQL(server, "DROP TABLE IF EXISTS "+orm.DatabaseName+".managed_users")
		Expect(orm.MigrateLedger(server, testClusterID)).To(Succeed())
	})
}

// binaryLedgerNames puts the ledger name columns under a case-sensitive
// collation, as a control database with a binary collation would, and restores
// each column's length and collation afterwards.
func binaryLedgerNames(server *gorm.DB) {
	GinkgoHelper()
	for _, column := range []struct{ table, name string }{
		{"managed_databases", "database_name"},
		{"managed_users", "username"},
	} {
		var meta struct {
			Length  int    `gorm:"column:CHARACTER_MAXIMUM_LENGTH"`
			Collate string `gorm:"column:COLLATION_NAME"`
		}
		Expect(server.Raw("SELECT CHARACTER_MAXIMUM_LENGTH, COLLATION_NAME FROM information_schema.COLUMNS "+
			"WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?",
			orm.DatabaseName, column.table, column.name).Scan(&meta).Error).To(Succeed())
		Expect(meta.Collate).ToNot(BeEmpty())
		table := orm.DatabaseName + "." + column.table
		if err := server.Exec("ALTER TABLE " + table + " MODIFY " + column.name +
			" VARCHAR(" + strconv.Itoa(meta.Length) + ") COLLATE utf8mb4_bin").Error; err != nil {
			Skip("server refused the binary-collation ALTER on the test image: " + err.Error())
		}
		DeferCleanup(func() {
			execSQL(server, "ALTER TABLE "+table+" MODIFY "+column.name+
				" VARCHAR("+strconv.Itoa(meta.Length)+") COLLATE "+meta.Collate)
		})
	}
}

var _ = Describe("Tombstones and cluster identity", func() {

	It("T1: refuses an existing database with no row for this cluster", func() {
		server := serverDB()
		const name = "unclaimed_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		// A database made outside the operator, with no ledger row.
		createTable(server, name)

		database := isolatedDatabase("asker", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseSays(cluster, database)).To(Equal(messageNoPermission))
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(orm.DatabaseRecords(server, testClusterID, name)).To(BeEmpty())
	})

	It("T2: a deleted database's name is kept for its namespace against another", func() {
		server := serverDB()
		const name = "tombstoned_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		owner := isolatedDatabase("ts-owner", name)
		owner.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
		cluster := newIsolatedCluster(owner)
		allow(cluster, otherTenant)
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(databaseOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(owner)
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(databaseOnServer(server, name)).To(BeFalse())

		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(isolatedNamespace))
		Expect(rows[key].Name).To(Equal("ts-owner"))

		// Another namespace asks for the same name: refused, nothing made, the
		// tombstone untouched.
		other := addDatabase(cluster, otherTenant, "ts-other", "database-ts-other", name)
		Expect(cluster.reconcile(other)).To(Succeed())
		Expect(databaseSays(cluster, other)).To(Equal(messageNoPermission))
		Expect(databaseOnServer(server, name)).To(BeFalse())
		after, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(after[key].Namespace).To(Equal(isolatedNamespace))
		Expect(after[key].Uuid).To(Equal(key))
	})

	It("T2: a deleted user's name is kept for its namespace against another", func() {
		server := serverDB()
		const name = "tombstoned-user"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		owner := isolatedUser(name)
		owner.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
		cluster := newIsolatedCluster(owner)
		allow(cluster, otherTenant)
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(userOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(cluster.fetch(owner))
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeFalse())

		key := orm.TombstoneUserKey(testClusterID, name, "%")
		rows, err := orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(isolatedNamespace))

		other := addUser(cluster, otherTenant, "ts-other-user", "user-ts-other", name)
		Expect(cluster.reconcile(other)).To(Succeed())
		Expect(userSays(cluster, other)).To(Equal(messageInvalidUsername))
		Expect(userOnServer(server, name)).To(BeFalse())
		after, err := orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(after[key].Namespace).To(Equal(isolatedNamespace))
	})

	It("T3: recreating in the same namespace claims the tombstone, keeping created_at", func() {
		server := serverDB()
		const name = "resumed_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		first := isolatedDatabase("resume-obj", name)
		first.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
		cluster := newIsolatedCluster(first)
		Expect(cluster.reconcile(first)).To(Succeed())
		firstRows, err := orm.DatabaseRows(server, testClusterID, string(first.UID))
		Expect(err).ToNot(HaveOccurred())
		firstCreated := firstRows[string(first.UID)].CreatedAt

		cluster.deleteResource(first)
		Expect(cluster.reconcile(first)).To(Succeed())
		key := orm.TombstoneKey(testClusterID, name)
		tsRows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(tsRows[key].CreatedAt).To(BeTemporally("~", firstCreated, time.Second))

		// A new object, same namespace and name, new UID.
		second := addDatabase(cluster, isolatedNamespace, "resume-obj", "database-resume-second", name)
		Expect(cluster.reconcile(second)).To(Succeed())
		Expect(cluster.reconcile(second)).To(Succeed())
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(databaseSays(cluster, second)).To(Equal(messageInSync))

		// The tombstone is gone; the new owner row carries the new UID, the
		// local cluster id, and the tombstone's created_at.
		gone, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(gone).ToNot(HaveKey(key))
		ownerRows, err := orm.DatabaseRows(server, testClusterID, string(second.UID))
		Expect(err).ToNot(HaveOccurred())
		owner := ownerRows[string(second.UID)]
		Expect(owner.ClusterId).To(Equal(testClusterID))
		Expect(owner.Namespace).To(Equal(isolatedNamespace))
		Expect(owner.CreatedAt).To(BeTemporally("~", firstCreated, time.Second))
	})

	It("T6: rows of another cluster are invisible, never blocking or removed", func() {
		server := serverDB()
		const name = "shared_cluster_db"
		const otherCluster = "99999999-8888-7777-6666-555555555555"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		// A row written by another cluster, for a resource of that cluster.
		foreign := orm.ManagedDatabase{
			Uuid: "foreign-uid", ClusterId: otherCluster,
			Namespace: isolatedNamespace, Name: "foreign-obj", DatabaseName: name,
		}
		Expect(server.Create(&foreign).Error).To(Succeed())
		// Signed, as the other cluster's operator would have written it.
		Expect(resignDatabaseRow(server, otherCluster, "foreign-uid")).To(Succeed())

		// This operator's resource takes the name: the foreign row neither
		// blocks it nor is removed by recording.
		local := isolatedDatabase("local-obj", name)
		cluster := newIsolatedCluster(local)
		Expect(cluster.reconcile(local)).To(Succeed())
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, local)).To(BeTrue())
		still, err := orm.DatabaseRows(server, otherCluster, "foreign-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(still).To(HaveKey("foreign-uid"))

		// The inverse: a reconciler of the other cluster sees its own row as
		// ownership of the surviving database, and not this cluster's row.
		foreignObj := addDatabase(cluster, isolatedNamespace, "foreign-obj", "foreign-uid", name)
		other := &DatabaseReconciler{
			Client: cluster.client, Scheme: cluster.databases.Scheme, Connections: cluster.databases.Connections,
			AdminNamespace: adminNamespace, OperatorNamespace: operatorNamespace, ClusterID: otherCluster,
		}
		Expect(cluster.adminConnection.DatabaseRecorded(server, otherCluster, foreignObj)).To(BeTrue())
		Expect(cluster.adminConnection.DatabaseRecorded(server, otherCluster, local)).To(BeFalse())
		_, err = other.Reconcile(ctx, requestFor(foreignObj))
		Expect(err).ToNot(HaveOccurred())
		Expect(databaseSays(cluster, foreignObj)).To(Equal(messageInSync))
		// And this cluster still owns its own row, not the foreign one.
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, local)).To(BeTrue())
	})

	It("T8: a tombstone of another cluster keeps the name, in any namespace", func() {
		server := serverDB()
		const name = "foreign-tombstoned_db"
		const otherCluster = "99999999-8888-7777-6666-555555555555"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		// Another cluster deleted Foo: its tombstone names this
		// cluster's namespace, but it is another cluster's tombstone.
		foreign := orm.ManagedDatabase{
			Uuid: orm.TombstoneKey(otherCluster, name), ClusterId: otherCluster,
			Namespace: isolatedNamespace, Name: "foreign-obj", DatabaseName: name,
		}
		Expect(server.Create(&foreign).Error).To(Succeed())

		// Absent on the server: refused, nothing made or recorded.
		local := isolatedDatabase("foreign-ts-asker", name)
		cluster := newIsolatedCluster(local)
		Expect(cluster.reconcile(local)).To(Succeed())
		Expect(databaseSays(cluster, local)).To(Equal(messageNoPermission))
		Expect(databaseOnServer(server, name)).To(BeFalse())
		Expect(orm.DatabaseRecords(server, testClusterID, name)).To(BeEmpty())

		// Present on the server (retained by the other cluster):
		// refused as well, not adopted.
		createTable(server, name)
		Expect(cluster.reconcile(local)).To(Succeed())
		Expect(databaseSays(cluster, local)).To(Equal(messageNoPermission))
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, local)).To(BeFalse())
	})

	It("T9: a tombstone of another cluster keeps a user's name", func() {
		server := serverDB()
		const name = "foreign-tombstoned-user"
		const otherCluster = "99999999-8888-7777-6666-555555555555"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		foreign := orm.ManagedUser{
			Uuid: orm.TombstoneUserKey(otherCluster, name, "%"), ClusterId: otherCluster,
			Namespace: isolatedNamespace, Name: "foreign-obj", Username: name, Host: "%",
		}
		Expect(server.Create(&foreign).Error).To(Succeed())

		cluster := newIsolatedCluster()
		local := addUser(cluster, isolatedNamespace, name, "user-"+name, name)
		Expect(cluster.reconcile(local)).To(Succeed())
		Expect(userSays(cluster, local)).To(Equal(messageInvalidUsername))
		Expect(userOnServer(server, name)).To(BeFalse())
		Expect(orm.UserRecords(server, testClusterID, name, "%")).To(BeEmpty())
	})

	It("T7: migrates a legacy ledger in place, stamps the cluster id, and is idempotent", func() {
		server := serverDB()
		const name = "legacy_db"
		legacyLedger(server)
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, namespace, name, database_name, created_at, updated_at) VALUES "+
			"('legacy-uid', '"+isolatedNamespace+"', 'legacy-obj', '"+name+"', NOW(3), NOW(3))")
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_users "+
			"(uuid, namespace, name, username, created_at, updated_at) VALUES "+
			"('legacy-user-uid', '"+isolatedNamespace+"', 'legacy-user', 'legacy-user', NOW(3), NOW(3))")

		Expect(orm.MigrateLedger(server, "A")).To(Succeed())

		// The column exists and every legacy row carries A.
		dbRows, err := orm.DatabaseRows(server, "A", "legacy-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(dbRows["legacy-uid"].ClusterId).To(Equal("A"))
		userRows, err := orm.UserRows(server, "A", "legacy-user-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(userRows["legacy-user-uid"].ClusterId).To(Equal("A"))

		// The rows carry no signature, so they are untrusted (R13: no
		// migration, no legacy trust): the object whose row matches is
		// blocked, not owned. Stamping the cluster id does not sign them.
		Expect(dbRows["legacy-uid"].Trusted).To(BeFalse())
		createTable(server, name)
		cluster := newIsolatedCluster()
		cluster.databases.ClusterID = "A"
		database := addDatabase(cluster, isolatedNamespace, "legacy-obj", "legacy-uid", name)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseSays(cluster, database)).ToNot(Equal(messageInSync))
		recorded, err := cluster.adminConnection.DatabaseRecorded(server, "A", database)
		Expect(err).To(HaveOccurred())
		Expect(recorded).To(BeFalse())
		Expect(databaseOnServer(server, name)).To(BeTrue())

		// A second run changes nothing.
		Expect(orm.MigrateLedger(server, "A")).To(Succeed())
		again, err := orm.DatabaseRows(server, "A", "legacy-uid")
		Expect(err).ToNot(HaveOccurred())
		Expect(again["legacy-uid"].ClusterId).To(Equal("A"))
		Expect(orm.DatabaseRecords(server, "A", name)).To(HaveLen(1))
	})

	It("T7b: a shared legacy server is partitioned by reassignment", func() {
		server := serverDB()
		const shared, owned = "shared_db", "a_db"
		legacyLedger(server)
		DeferCleanup(forgetOnServer, server, []string{shared, owned}, []string{})
		// Legacy rows: cluster B owns shared_db (team-b), cluster A owns a_db (team-a).
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, namespace, name, database_name, created_at, updated_at) VALUES "+
			"('b-uid', 'team-b', 'b-obj', '"+shared+"', NOW(3), NOW(3))")
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
			"(uuid, namespace, name, database_name, created_at, updated_at) VALUES "+
			"('a-uid', 'team-a', 'a-obj', '"+owned+"', NOW(3), NOW(3))")
		createTable(server, shared)
		createTable(server, owned)

		// Cluster A upgrades first: every legacy row becomes A's.
		Expect(orm.MigrateLedger(server, "A")).To(Succeed())
		Expect(orm.DatabaseRecords(server, "A", shared)).To(HaveLen(1))
		Expect(orm.DatabaseRecords(server, "B", shared)).To(BeEmpty())

		clusterA := newIsolatedCluster()
		clusterA.databases.ClusterID = "A"
		allow(clusterA, "team-a")
		clusterB := newIsolatedCluster()
		clusterB.databases.ClusterID = "B"
		allow(clusterB, "team-b")

		// B's Database over its surviving database is refused; nothing dropped.
		// The row at B's resource UID carries cluster_id A (reassignment of a
		// legacy row), so the own-resource trust check reports it untrusted
		// with cluster_id changed rather than ignoring it.
		bObj := addDatabase(clusterB, "team-b", "b-obj", "b-uid", shared)
		Expect(clusterB.reconcile(bObj)).To(Succeed())
		Expect(databaseSays(clusterB, bObj)).ToNot(Equal(messageInSync))
		_, err := clusterB.adminConnection.DatabaseRecorded(server, "B", bObj)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		Expect(databaseOnServer(server, shared)).To(BeTrue())

		// B's finalizer drops nothing, and the untrusted row keeps the
		// finalizer in place so the deletion is retried rather than skipped.
		clusterB.deleteResource(bObj)
		Expect(clusterB.reconcile(bObj)).To(MatchError(orm.ErrUntrustedRow))
		Expect(clusterB.gone(bObj)).To(BeFalse())
		Expect(databaseOnServer(server, shared)).To(BeTrue())
		bTs, err := orm.DatabaseRows(server, "B", orm.TombstoneKey("B", shared))
		Expect(err).ToNot(HaveOccurred())
		Expect(bTs).To(BeEmpty())

		// A cannot adopt B's database either: the row it sees is untrusted.
		asker := addDatabase(clusterA, "team-a", "a-asker", "a-asker-uid", shared)
		Expect(clusterA.reconcile(asker)).To(Succeed())
		Expect(databaseSays(clusterA, asker)).ToNot(Equal(messageInSync))
		Expect(databaseOnServer(server, shared)).To(BeTrue())

		// An unsigned leftover row blocks the name for good (R2): with the
		// database gone, another resource in A does not take it.
		execSQL(server, "DROP DATABASE "+owned)
		taker := addDatabase(clusterA, "team-a", "a-taker", "a-taker-uid", owned)
		Expect(clusterA.reconcile(taker)).To(Succeed())
		Expect(databaseOnServer(server, owned)).To(BeFalse())

		// Reassignment alone does not restore trust: the row is still
		// unsigned, so B stays blocked too.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET cluster_id = 'B' WHERE namespace IN ('team-b')")
		bAgain := addDatabase(clusterB, "team-b", "b-again", "b-uid", shared)
		Expect(clusterB.reconcile(bAgain)).To(Succeed())
		Expect(databaseSays(clusterB, bAgain)).ToNot(Equal(messageInSync))
		Expect(databaseOnServer(server, shared)).To(BeTrue())
	})

	It("T10: cluster ids differing only in case are different clusters", func() {
		server := serverDB()
		const dbName = "case_cluster_db"
		const username = "case-cluster-user"
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})

		// Rows written by cluster "A" directly, in another namespace.
		dbRow := orm.ManagedDatabase{
			Uuid: "case-cluster-db-uid", ClusterId: "A", Namespace: otherTenant,
			Name: "case-cluster-db", DatabaseName: dbName,
		}
		Expect(server.Create(&dbRow).Error).To(Succeed())
		userRow := orm.ManagedUser{
			Uuid: "case-cluster-user-uid", ClusterId: "A", Namespace: otherTenant,
			Name: "case-cluster-user", Username: username,
		}
		Expect(server.Create(&userRow).Error).To(Succeed())
		// Cluster A's rows are operator-written, hence signed; the case
		// sensitivity being tested is unaffected.
		Expect(resignDatabaseRow(server, "A", dbRow.Uuid)).To(Succeed())
		Expect(resignUserRow(server, "A", userRow.Uuid)).To(Succeed())
		DeferCleanup(func() {
			server.Delete(&orm.ManagedDatabase{}, "uuid = ?", dbRow.Uuid)
			server.Delete(&orm.ManagedUser{}, "uuid = ?", userRow.Uuid)
		})

		// Cluster "a" does not see A's rows.
		Expect(orm.DatabaseRecords(server, "a", dbName)).To(BeEmpty())
		Expect(orm.UserRecords(server, "a", username, "%")).To(BeEmpty())
		Expect(orm.DatabaseRows(server, "a", dbRow.Uuid)).To(BeEmpty())
		Expect(orm.UserRows(server, "a", userRow.Uuid)).To(BeEmpty())

		// "a" takes the names, and neither recording nor deleting its rows
		// touches A's.
		lower := newIsolatedCluster()
		lower.databases.ClusterID = "a"
		lower.users.ClusterID = "a"
		allow(lower, otherTenant)
		lowerDB := addDatabase(lower, otherTenant, "case-db-lower", "uid-case-db-lower", dbName)
		lowerUser := addUser(lower, otherTenant, "case-user-lower", "uid-case-user-lower", username)
		reconcileAll(lower, 3, lowerDB, lowerUser)
		Expect(databaseOnServer(server, dbName)).To(BeTrue())
		Expect(userOnServer(server, username)).To(BeTrue())
		stillDB, err := orm.DatabaseRows(server, "A", dbRow.Uuid)
		Expect(err).ToNot(HaveOccurred())
		Expect(stillDB).To(HaveKey(dbRow.Uuid))
		stillUser, err := orm.UserRows(server, "A", userRow.Uuid)
		Expect(err).ToNot(HaveOccurred())
		Expect(stillUser).To(HaveKey(userRow.Uuid))
		Expect(orm.DeleteDatabaseRows(server, "a", dbRow.Uuid)).To(Succeed())
		Expect(orm.DeleteUserRows(server, "a", userRow.Uuid)).To(Succeed())
		stillDB, err = orm.DatabaseRows(server, "A", dbRow.Uuid)
		Expect(err).ToNot(HaveOccurred())
		Expect(stillDB).To(HaveKey(dbRow.Uuid))
		stillUser, err = orm.UserRows(server, "A", userRow.Uuid)
		Expect(err).ToNot(HaveOccurred())
		Expect(stillUser).To(HaveKey(userRow.Uuid))

		// Cluster "A" sees its own rows and matches its recorded resources.
		Expect(orm.DatabaseRecords(server, "A", dbName)).To(ContainElement(stillDB[dbRow.Uuid]))
		Expect(orm.UserRecords(server, "A", username, "%")).To(HaveLen(1))
		upper := newIsolatedCluster()
		upper.databases.ClusterID = "A"
		upper.users.ClusterID = "A"
		allow(upper, otherTenant)
		upperDB := addDatabase(upper, otherTenant, "case-cluster-db", dbRow.Uuid, dbName)
		Expect(upper.adminConnection.DatabaseRecorded(server, "A", upperDB)).To(BeTrue())
		reconcileAll(upper, 2, upperDB)
		Expect(databaseSays(upper, upperDB)).To(Equal(messageInSync))
		upperUser := addUser(upper, otherTenant, "case-cluster-user", userRow.Uuid, username)
		Expect(upper.adminConnection.UserRecorded(server, "A", upperUser, username)).To(BeTrue())
		reconcileAll(upper, 3, upperUser)
		Expect(userOnServer(server, username)).To(BeTrue())
	})

	It("T11: a binary ledger collation does not hide a name the server folds", func() {
		server := serverDB()
		binaryLedgerNames(server)
		const dbName = "Folded_DB"
		const username = "Folded-User"
		const nsA, nsB = "fold-a", "fold-b"
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		cluster := newIsolatedCluster()
		allow(cluster, nsA, nsB)
		insertReservation(cluster, nsA, dbName, false)
		insertReservation(cluster, nsA, username, true)

		// The LOWER prefilter finds the rows written for another case even
		// though the column collation is binary.
		Expect(orm.DatabaseRecords(server, testClusterID, "folded_db")).To(HaveLen(1))
		Expect(orm.UserRecords(server, testClusterID, "folded-user", "%")).To(HaveLen(1))

		naming, err := orm.ReadGrantNaming(server)
		Expect(err).ToNot(HaveOccurred())
		if naming.LowerCaseNames {
			asker := addDatabase(cluster, nsB, "fold-db-asker", "uid-fold-db-asker", "folded_db")
			reconcileAll(cluster, 2, asker)
			Expect(databaseSays(cluster, asker)).To(Equal(messageNoPermission))
			Expect(databaseOnServer(server, "folded_db")).To(BeFalse())
		} else {
			// This server keeps the case of database names; only the same-case
			// request is refused, but the SQL prefilter above still had to find
			// the row written for another case.
			asker := addDatabase(cluster, nsB, "fold-db-asker", "uid-fold-db-asker", dbName)
			reconcileAll(cluster, 2, asker)
			Expect(databaseSays(cluster, asker)).To(Equal(messageNoPermission))
			Expect(databaseOnServer(server, dbName)).To(BeFalse())
		}
		// Usernames are compared exactly; the same-case name is kept for nsA.
		userAsker := addUser(cluster, nsB, "fold-user-asker", "uid-fold-user-asker", username)
		reconcileAll(cluster, 3, userAsker)
		Expect(userSays(cluster, userAsker)).To(Equal(messageInvalidUsername))
		Expect(userOnServer(server, username)).To(BeFalse())
	})

	It("T9a: an abandoned database row keeps the name for its namespace after the object is gone", func() {
		server := serverDB()
		const name = "abandoned_db"
		const nsA, nsB = "keep-db-a", "keep-db-b"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		allow(cluster, nsA, nsB)
		owner := addDatabase(cluster, nsA, "abandoned-db-owner", "uid-abandoned-db-owner", name)
		reconcileAll(cluster, 2, owner)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		ownerRows, err := orm.DatabaseRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		created := ownerRows[string(owner.UID)].CreatedAt
		Expect(created.IsZero()).To(BeFalse())

		// A's AdminConnection is removed, then A is deleted: the abandon branch
		// releases the finalizer without dropping the schema or tombstoning,
		// leaving A's owner row behind.
		adminConnectionMissing(cluster, owner)
		freshOwner := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(owner), freshOwner)).To(Succeed())
		cluster.deleteResource(freshOwner)
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(databaseOnServer(server, name)).To(BeTrue())
		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, string(owner.UID), key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(owner.UID)))
		Expect(rows).ToNot(HaveKey(key))

		// Dropped on the server directly: the leftover row still keeps the name.
		execSQL(server, "DROP DATABASE `"+name+"`")
		askerCluster := newIsolatedCluster()
		allow(askerCluster, nsA, nsB)
		asker := addDatabase(askerCluster, nsB, "abandoned-db-asker", "uid-abandoned-db-asker", name)
		reconcileAll(askerCluster, 2, asker)
		Expect(databaseSays(askerCluster, asker)).To(ContainSubstring(nsA))
		Expect(databaseSays(askerCluster, asker)).To(ContainSubstring("ownership ledger"))
		Expect(databaseOnServer(server, name)).To(BeFalse())
		Expect(askerCluster.adminConnection.DatabaseRecorded(server, testClusterID, asker)).To(BeFalse())
		rows, err = orm.DatabaseRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(owner.UID)))
		Expect(rows[string(owner.UID)].Namespace).To(Equal(nsA))

		// A new resource in A's namespace resumes the name, carrying created_at.
		resumer := addDatabase(askerCluster, nsA, "abandoned-db-resume", "uid-abandoned-db-resume", name)
		reconcileAll(askerCluster, 2, resumer)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(askerCluster.adminConnection.DatabaseRecorded(server, testClusterID, resumer)).To(BeTrue())
		got, err := orm.DatabaseRows(server, testClusterID, string(resumer.UID), string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(HaveKey(string(resumer.UID)))
		Expect(got).ToNot(HaveKey(string(owner.UID)))
		Expect(got[string(resumer.UID)].CreatedAt).To(BeTemporally("~", created, time.Second))
	})

	It("T9a: an abandoned user row keeps the name for its namespace after the account is gone", func() {
		server := serverDB()
		const name = "abandoned-user"
		const nsA, nsB = "keep-user-a", "keep-user-b"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		cluster := newIsolatedCluster()
		allow(cluster, nsA, nsB)
		owner := addUser(cluster, nsA, "abandoned-user-owner", "uid-abandoned-user-owner", name)
		reconcileAll(cluster, 3, owner)
		Expect(userOnServer(server, name)).To(BeTrue())
		ownerRows, err := orm.UserRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		created := ownerRows[string(owner.UID)].CreatedAt
		Expect(created.IsZero()).To(BeFalse())

		adminConnectionMissing(cluster, cluster.fetch(owner))
		cluster.deleteResource(cluster.fetch(owner))
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeTrue())
		key := orm.TombstoneUserKey(testClusterID, name, "%")
		rows, err := orm.UserRows(server, testClusterID, string(owner.UID), key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(owner.UID)))
		Expect(rows).ToNot(HaveKey(key))

		execSQL(server, "DROP USER '"+name+"'")
		askerCluster := newIsolatedCluster()
		allow(askerCluster, nsA, nsB)
		asker := addUser(askerCluster, nsB, "abandoned-user-asker", "uid-abandoned-user-asker", name)
		reconcileAll(askerCluster, 3, asker)
		Expect(userSays(askerCluster, asker)).To(ContainSubstring(nsA))
		Expect(userSays(askerCluster, asker)).To(ContainSubstring("ownership ledger"))
		Expect(userOnServer(server, name)).To(BeFalse())
		Expect(askerCluster.adminConnection.UserRecorded(server, testClusterID, asker, name)).To(BeFalse())
		rows, err = orm.UserRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(owner.UID)))
		Expect(rows[string(owner.UID)].Namespace).To(Equal(nsA))

		resumer := addUser(askerCluster, nsA, "abandoned-user-resume", "uid-abandoned-user-resume", name)
		reconcileAll(askerCluster, 3, resumer)
		Expect(userOnServer(server, name)).To(BeTrue())
		Expect(askerCluster.adminConnection.UserRecorded(server, testClusterID, resumer, name)).To(BeTrue())
		got, err := orm.UserRows(server, testClusterID, string(resumer.UID), string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(HaveKey(string(resumer.UID)))
		Expect(got).ToNot(HaveKey(string(owner.UID)))
		Expect(got[string(resumer.UID)].CreatedAt).To(BeTemporally("~", created, time.Second))
	})

	It("T9b: an abandoned database row keeps the name while the schema survives", func() {
		server := serverDB()
		const name = "abandoned_survives_db"
		const nsA, nsB = "survive-db-a", "survive-db-b"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		allow(cluster, nsA, nsB)
		owner := addDatabase(cluster, nsA, "survive-db-owner", "uid-survive-db-owner", name)
		reconcileAll(cluster, 2, owner)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		execSQL(server, "CREATE TABLE `"+name+"`.kept (v int)")
		execSQL(server, "INSERT INTO `"+name+"`.kept VALUES (9)")
		ownerRows, err := orm.DatabaseRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		created := ownerRows[string(owner.UID)].CreatedAt

		adminConnectionMissing(cluster, owner)
		freshOwner := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(owner), freshOwner)).To(Succeed())
		cluster.deleteResource(freshOwner)
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(databaseOnServer(server, name)).To(BeTrue())
		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, string(owner.UID), key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(owner.UID)))
		Expect(rows).ToNot(HaveKey(key))

		askerCluster := newIsolatedCluster()
		allow(askerCluster, nsA, nsB)
		// B is refused: the existing schema is not B's.
		inB := addDatabase(askerCluster, nsB, "survive-db-asker", "uid-survive-db-asker", name)
		reconcileAll(askerCluster, 2, inB)
		freshB := &mysqlv2alpha1.Database{}
		Expect(askerCluster.client.Get(ctx, client.ObjectKeyFromObject(inB), freshB)).To(Succeed())
		Expect(freshB.Status.Adopted).To(BeFalse())
		Expect(freshB.Status.Message).To(Equal(messageNoPermission))
		Expect(askerCluster.adminConnection.DatabaseRecorded(server, testClusterID, inB)).To(BeFalse())
		Expect(tableCount(server, name)).To(Equal(int64(1)))

		// A resource in A's namespace adopts it per C2's rules.
		inA := addDatabase(askerCluster, nsA, "survive-db-adopt", "uid-survive-db-adopt", name)
		reconcileAll(askerCluster, 3, inA, inB)
		freshA := &mysqlv2alpha1.Database{}
		Expect(askerCluster.client.Get(ctx, client.ObjectKeyFromObject(inA), freshA)).To(Succeed())
		Expect(freshA.Status.Adopted).To(BeTrue())
		Expect(tableCount(server, name)).To(Equal(int64(1)))
		var value int
		Expect(server.Raw("SELECT v FROM `" + name + "`.kept").Scan(&value).Error).To(Succeed())
		Expect(value).To(Equal(9))
		got, err := orm.DatabaseRows(server, testClusterID, string(inA.UID), string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(HaveKey(string(inA.UID)))
		Expect(got).ToNot(HaveKey(string(owner.UID)))
		Expect(got[string(inA.UID)].CreatedAt).To(BeTemporally("~", created, time.Second))
	})

	It("T9b: an abandoned user row keeps the name while the account survives", func() {
		server := serverDB()
		const name = "abandoned-survives-user"
		const nsA, nsB = "survive-user-a", "survive-user-b"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		cluster := newIsolatedCluster()
		allow(cluster, nsA, nsB)
		owner := addUser(cluster, nsA, "survive-user-owner", "uid-survive-user-owner", name)
		reconcileAll(cluster, 3, owner)
		Expect(userOnServer(server, name)).To(BeTrue())
		ownerRows, err := orm.UserRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		created := ownerRows[string(owner.UID)].CreatedAt

		adminConnectionMissing(cluster, cluster.fetch(owner))
		cluster.deleteResource(cluster.fetch(owner))
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeTrue())
		key := orm.TombstoneUserKey(testClusterID, name, "%")
		rows, err := orm.UserRows(server, testClusterID, string(owner.UID), key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(string(owner.UID)))
		Expect(rows).ToNot(HaveKey(key))

		askerCluster := newIsolatedCluster()
		allow(askerCluster, nsA, nsB)
		secretB := secretIn(askerCluster, nsB, "survive-user-b-secret", "Passw0rd-B-1")
		inB := addUserWithSecret(askerCluster, nsB, "survive-user-asker", "uid-survive-user-asker", name, secretB)
		reconcileAll(askerCluster, 3, inB)
		freshB := askerCluster.fetch(inB)
		Expect(freshB.Status.Adopted).To(BeFalse())
		Expect(freshB.Status.Message).To(Equal(messageInvalidUsername))
		Expect(askerCluster.adminConnection.UserRecorded(server, testClusterID, inB, name)).To(BeFalse())
		Expect(userOnServer(server, name)).To(BeTrue())

		secretA := secretIn(askerCluster, nsA, "survive-user-a-secret", "Passw0rd-A-1")
		inA := addUserWithSecret(askerCluster, nsA, "survive-user-adopt", "uid-survive-user-adopt", name, secretA)
		reconcileAll(askerCluster, 5, inA, inB)
		freshA := askerCluster.fetch(inA)
		Expect(freshA.Status.Adopted).To(BeTrue())
		Expect(askerCluster.adminConnection.UserRecorded(server, testClusterID, inA, name)).To(BeTrue())
		got, err := orm.UserRows(server, testClusterID, string(inA.UID), string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(HaveKey(string(inA.UID)))
		Expect(got).ToNot(HaveKey(string(owner.UID)))
		Expect(got[string(inA.UID)].CreatedAt).To(BeTemporally("~", created, time.Second))
	})
})
