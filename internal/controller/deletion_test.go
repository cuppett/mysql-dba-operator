package controller

import (
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// deleteResource asks for the object to be deleted; its finalizer holds it
// until a reconcile lets go.
func (c *isolatedCluster) deleteResource(object client.Object) {
	GinkgoHelper()
	Expect(c.client.Delete(ctx, object)).To(Succeed())
}

// gone reports whether the object has been released and removed.
func (c *isolatedCluster) gone(object client.Object) bool {
	GinkgoHelper()
	err := c.client.Get(ctx, client.ObjectKeyFromObject(object), object)
	if apierrors.IsNotFound(err) {
		return true
	}
	Expect(err).ToNot(HaveOccurred())
	return false
}

func (c *isolatedCluster) reconcile(object client.Object) error {
	var err error
	if _, ok := object.(*mysqlv2alpha1.Database); ok {
		_, err = c.databases.Reconcile(ctx, requestFor(object))
	} else {
		_, err = c.users.Reconcile(ctx, requestFor(object))
	}
	return err
}

// The ways an AdminConnection can stop being usable by a resource.

func adminConnectionMissing(c *isolatedCluster, _ client.Object) {
	GinkgoHelper()
	Expect(c.client.Delete(ctx, c.adminConnection.DeepCopy())).To(Succeed())
}

func adminConnectionNotPermitted(c *isolatedCluster, object client.Object) {
	GinkgoHelper()
	closed := &mysqlv2alpha1.AdminConnection{
		Name: "closed", Namespace: "elsewhere", UID: "isolated-closed",
		Spec: *c.adminConnection.Spec.DeepCopy(),
	}
	Expect(c.client.Create(ctx, closed)).To(Succeed())
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
	ref := refTo(closed)
	switch resource := object.(type) {
	case *mysqlv2alpha1.Database:
		resource.Spec.AdminConnection = ref
	case *mysqlv2alpha1.DatabaseUser:
		resource.Spec.AdminConnection = ref
	}
	Expect(c.client.Update(ctx, object)).To(Succeed())
}

func changeAdminConnection(c *isolatedCluster, change func(*mysqlv2alpha1.AdminConnectionSpec)) {
	GinkgoHelper()
	adminConnection := &mysqlv2alpha1.AdminConnection{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(c.adminConnection), adminConnection)).To(Succeed())
	change(&adminConnection.Spec)
	Expect(c.client.Update(ctx, adminConnection)).To(Succeed())
}

func serverUnreachable(c *isolatedCluster, _ client.Object) {
	GinkgoHelper()
	changeAdminConnection(c, func(spec *mysqlv2alpha1.AdminConnectionSpec) { spec.Port = 1 })
}

func credentialsMissing(c *isolatedCluster, _ client.Object) {
	GinkgoHelper()
	changeAdminConnection(c, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
		spec.AdminPassword.SecretKeyRef = &v1.SecretKeySelector{
			Name: "no-such-secret", Key: "password",
		}
	})
}

// provisioned creates a Database or a DatabaseUser through a working
// AdminConnection, and returns how to tell whether its server object remains.
func provisioned(kind string, name string) (*isolatedCluster, client.Object, func() bool) {
	GinkgoHelper()
	server := serverDB()
	var object client.Object
	var remains func() bool
	if kind == "database" {
		databaseName := strings.ReplaceAll(name, "-", "_")
		object = isolatedDatabase(name, databaseName)
		remains = func() bool { return databaseOnServer(server, databaseName) }
		DeferCleanup(forgetOnServer, server, []string{databaseName}, []string{})
	} else {
		object = isolatedUser(name)
		remains = func() bool { return userOnServer(server, name) }
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})
	}
	// Tombstone-bearing deletion: binding Retain (data Delete).
	switch o := object.(type) {
	case *mysqlv2alpha1.Database:
		o.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
	case *mysqlv2alpha1.DatabaseUser:
		o.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
	}
	cluster := newIsolatedCluster(object)
	Expect(cluster.reconcile(object)).To(Succeed())
	Expect(remains()).To(BeTrue())
	return cluster, object, remains
}

var _ = Describe("Deleting resources", func() {

	DescribeTable("lets go, without dropping, of what it may no longer reach",
		func(kind string, name string, breakConnection func(*isolatedCluster, client.Object)) {
			cluster, object, remains := provisioned(kind, name)
			breakConnection(cluster, object)
			cluster.deleteResource(object)

			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
			Expect(remains()).To(BeTrue())
		},
		Entry("a Database whose AdminConnection is gone", "database", "rm-db-missing", adminConnectionMissing),
		Entry("a Database not permitted to use its AdminConnection", "database", "rm-db-closed", adminConnectionNotPermitted),
		Entry("a DatabaseUser whose AdminConnection is gone", "user", "rm-user-missing", adminConnectionMissing),
		Entry("a DatabaseUser not permitted to use its AdminConnection", "user", "rm-user-closed", adminConnectionNotPermitted),
	)

	DescribeTable("keeps the finalizer while the server cannot be used, until the AdminConnection is deleted",
		func(kind string, name string, breakConnection func(*isolatedCluster, client.Object)) {
			cluster, object, remains := provisioned(kind, name)
			breakConnection(cluster, object)
			cluster.deleteResource(object)

			for range 2 {
				Expect(cluster.reconcile(object)).ToNot(Succeed())
				Expect(cluster.gone(object)).To(BeFalse())
				Expect(object.GetFinalizers()).ToNot(BeEmpty())
			}
			Expect(remains()).To(BeTrue())

			adminConnectionMissing(cluster, object)
			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
			Expect(remains()).To(BeTrue())
		},
		Entry("a Database, server unreachable", "database", "rm-db-unreachable", serverUnreachable),
		Entry("a Database, credential Secret missing", "database", "rm-db-nosecret", credentialsMissing),
		Entry("a DatabaseUser, server unreachable", "user", "rm-user-unreachable", serverUnreachable),
		Entry("a DatabaseUser, credential Secret missing", "user", "rm-user-nosecret", credentialsMissing),
	)

	DescribeTable("retries until the drop has happened",
		func(kind string, name string, failure func(*gorm.Statement) bool) {
			cluster, object, remains := provisioned(kind, name)
			cluster.deleteResource(object)

			failStatements(cluster.db, failure)
			Expect(cluster.reconcile(object)).To(MatchError(errInjected))
			Expect(cluster.gone(object)).To(BeFalse())
			Expect(remains()).To(BeTrue())

			// The ownership record stays, so the retry knows what to drop.
			recoverStatements(cluster.db)
			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
			Expect(remains()).To(BeFalse())
		},
		Entry("a failed DROP DATABASE", "database", "retry-db-drop", withSQL("DROP DATABASE")),
		Entry("unreadable server variables", "database", "retry-db-variables", withSQL("SHOW GLOBAL VARIABLES")),
		Entry("an unreadable database ledger", "database", "retry-db-ledger", onTable("managed_databases")),
		Entry("unreadable grants", "database", "retry-db-grants", withSQL("FROM mysql.db")),
		Entry("a failed DROP USER", "user", "retry-user-drop", withSQL("DROP USER")),
		Entry("a failed user lookup", "user", "retry-user-lookup", onTable("user")),
		Entry("an unreadable user ledger", "user", "retry-user-ledger", onTable("managed_users")),
	)

	DescribeTable("leaves alone what something else owns",
		func(kind string, name string) {
			cluster, object, remains := provisioned(kind, name)
			var ledger any = &orm.ManagedUser{}
			if kind == "database" {
				ledger = &orm.ManagedDatabase{}
			}
			Expect(cluster.db.Model(ledger).Where("uuid = ?", string(object.GetUID())).
				Update("uuid", "another-owner").Error).To(Succeed())
			server := serverDB()
			// The re-keyed row still verifies under its new key: it is
			// another owner's signed row, not a tampered one.
			if kind == "database" {
				Expect(resignDatabaseRow(server, testClusterID, "another-owner")).To(Succeed())
			} else {
				Expect(resignUserRow(server, testClusterID, "another-owner")).To(Succeed())
			}
			DeferCleanup(func() {
				Expect(server.Where("uuid = ?", "another-owner").Delete(ledger).Error).To(Succeed())
			})
			cluster.deleteResource(object)

			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
			Expect(remains()).To(BeTrue())
		},
		Entry("a database", "database", "foreign-db"),
		Entry("a user", "user", "foreign-user"),
	)

	It("keeps the finalizer when the AdminConnection cannot be read", func() {
		unavailable := errors.New("the API server is unavailable")
		Expect(abandonable(nil, unavailable)).To(BeFalse())
		Expect(abandonable(nil, nil)).To(BeTrue())
	})

	It("removes the grants on a dropped database before the name is used again", func() {
		server := serverDB()
		database := isolatedDatabase("gone-db", "gone_db")
		user := isolatedUser("gone-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"gone_db", "goneXdb"}, []string{"gone-user"})
		accounts := []string{"'gone-other'@'%'", "'gone-neighbor'@'%'"}
		for _, account := range accounts {
			execSQL(server, "CREATE USER "+account+" IDENTIFIED BY '"+testPassword+"'")
			DeferCleanup(execSQL, server, "DROP USER "+account)
		}
		execSQL(server, "CREATE ROLE 'gone-role'")
		DeferCleanup(execSQL, server, "DROP ROLE 'gone-role'")

		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())
		createTable(server, "goneXdb")

		// Grants made outside the operator, in each form the server stores.
		execSQL(server, "GRANT SELECT ON `gone_db`.* TO 'gone-other'@'%' WITH GRANT OPTION")
		execSQL(server, "GRANT SELECT ON `gone\\_db`.* TO 'gone-role'")
		execSQL(server, "GRANT SELECT ON `goneXdb`.* TO 'gone-neighbor'@'%'")
		patterns := []string{"gone_db", `gone\_db`}
		public := strings.Contains(serverVersion(server), "MariaDB")
		if public {
			execSQL(server, "GRANT INSERT ON `gone_db`.* TO PUBLIC")
		}
		held, err := orm.DatabaseGrantsOn(server, patterns)
		Expect(err).ToNot(HaveOccurred())
		Expect(len(held)).To(BeNumerically(">=", 3))

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		Expect(databaseOnServer(server, "gone_db")).To(BeFalse())
		Expect(orm.DatabaseGrantsOn(server, patterns)).To(BeEmpty())
		Expect(grantPatterns(server, "gone-neighbor")).To(ConsistOf("goneXdb"))

		// A later database of the same name starts with no access to it.
		createTable(server, "gone_db")
		expectDenied(loginAs("gone-other"), "gone_db")
		Expect(grantPatterns(server, "gone-user")).To(BeEmpty())
		expectCanRead(loginAs("gone-neighbor"), "goneXdb")
	})

	// Both controllers may revoke the same grant.
	It("treats revoking a grant that is already gone as done", func() {
		server := serverDB()
		grant := orm.DatabaseGrant{Db: "no_such_grant"}
		Expect(revokeDatabaseGrant(server, "'no-such-account'@'%'", grant)).To(Succeed())
	})

	It("removes the grants on a database that was already dropped", func() {
		server := serverDB()
		database := isolatedDatabase("absent-db", "absentdb")
		database.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
		user := isolatedUser("absent-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"absentdb"}, []string{"absent-user"})
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())
		execSQL(server, "DROP DATABASE absentdb")

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		Expect(grantPatterns(server, "absent-user")).To(BeEmpty())
		Expect(orm.DatabaseRecords(server, testClusterID, "absentdb")).To(HaveLen(1))
		rows, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, "absentdb"))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(orm.TombstoneKey(testClusterID, "absentdb")))
	})

	It("does not drop a database while its grants cannot be revoked", func() {
		server := serverDB()
		database := isolatedDatabase("stuck-db", "stuckdb")
		user := isolatedUser("stuck-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"stuckdb"}, []string{"stuck-user"})
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())

		cluster.deleteResource(database)
		failStatements(cluster.db, withSQL("REVOKE "))
		Expect(cluster.reconcile(database)).To(MatchError(errInjected))
		Expect(cluster.gone(database)).To(BeFalse())
		Expect(databaseOnServer(server, "stuckdb")).To(BeTrue())

		recoverStatements(cluster.db)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		Expect(grantPatterns(server, "stuck-user")).To(BeEmpty())
	})

	It("removes a grant made while the database was being dropped", func() {
		server := serverDB()
		database := isolatedDatabase("late-db", "latedb")
		user := isolatedUser("late-user")
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"latedb"}, []string{"late-user"})
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())

		Expect(cluster.db.Callback().Raw().After("gorm:raw").Register("test:grant", func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "DROP DATABASE") {
				execSQL(server, "GRANT SELECT ON latedb.* TO 'late-user'")
			}
		})).To(Succeed())

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(grantPatterns(server, "late-user")).To(BeEmpty())
	})

	It("drops the account a user is using after a refused rename", func() {
		server := serverDB()
		user := isolatedUser("renaming-from")
		cluster := newIsolatedCluster(user)
		DeferCleanup(forgetOnServer, server, []string{}, []string{"renaming-from", "renaming-to"})
		Expect(cluster.reconcile(user)).To(Succeed())
		execSQL(server, "CREATE USER 'renaming-to'")

		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		user.Spec.Username = "renaming-to"
		Expect(cluster.client.Update(ctx, user)).To(Succeed())
		_ = cluster.reconcile(user)

		cluster.deleteResource(user)
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(cluster.gone(user)).To(BeTrue())
		Expect(userOnServer(server, "renaming-from")).To(BeFalse())
		Expect(userOnServer(server, "renaming-to")).To(BeTrue())
	})

	It("drops nothing for a user that never had an account", func() {
		user := isolatedUser("never-created")
		user.Status.Username = ""
		cluster := newIsolatedCluster(user)
		var drops []string
		Expect(cluster.db.Callback().Raw().After("gorm:raw").Register("test:watch", func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "DROP ") {
				drops = append(drops, tx.Statement.SQL.String())
			}
		})).To(Succeed())

		cluster.deleteResource(user)
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(cluster.gone(user)).To(BeTrue())
		Expect(drops).To(BeEmpty())
	})

	It("tells every resource of an AdminConnection about it, however it is referenced", func() {
		// The implicit reference omits the namespace: it resolves to the
		// resource's own namespace, which for this fixture is the
		// AdminConnection's namespace, so it matches too.
		implicit := isolatedDatabase("implicit-db", "implicitdb")
		implicit.Namespace = adminNamespace
		implicit.Spec.AdminConnection.Namespace = ""
		explicit := isolatedDatabase("explicit-db", "explicitdb")
		explicit.Spec.AdminConnection.Namespace = adminNamespace
		implicitUser := isolatedUser("implicit-user")
		explicitUser := isolatedUser("explicit-user")
		explicitUser.Spec.AdminConnection.Namespace = adminNamespace
		other := isolatedUser("other-user")
		other.Spec.AdminConnection.Namespace = "elsewhere"
		cluster := newIsolatedCluster(implicit, explicit, implicitUser, explicitUser, other)

		Expect(cluster.databases.findObjectsForAdminConnection(ctx, cluster.adminConnection)).To(
			ConsistOf(requestFor(implicit), requestFor(explicit)))
		Expect(cluster.users.findObjectsForAdminConnection(ctx, cluster.adminConnection)).To(
			ConsistOf(requestFor(implicitUser), requestFor(explicitUser)))
	})

	// ledgerNameFor returns the server name a provisioned resource uses.
	ledgerNameFor := func(kind, name string) string {
		if kind == "database" {
			return strings.ReplaceAll(name, "-", "_")
		}
		return name
	}
	// tombstoneAndOwner reads the tombstone and owner rows for a resource.
	tombstoneAndOwner := func(server *gorm.DB, kind string, object client.Object, key string) (bool, bool) {
		GinkgoHelper()
		uid := string(object.GetUID())
		if kind == "database" {
			rows, err := orm.DatabaseRows(server, testClusterID, key, uid)
			Expect(err).ToNot(HaveOccurred())
			_, ts := rows[key]
			_, owner := rows[uid]
			return ts, owner
		}
		rows, err := orm.UserRows(server, testClusterID, key, uid)
		Expect(err).ToNot(HaveOccurred())
		_, ts := rows[key]
		_, owner := rows[uid]
		return ts, owner
	}

	DescribeTable("keeps the finalizer when the tombstone cannot be written, then converges",
		func(kind string) {
			name := "tomb-fail-" + kind
			cluster, object, remains := provisioned(kind, name)
			server := serverDB()
			key := orm.TombstoneKey(testClusterID, ledgerNameFor(kind, name))
			if kind == "user" {
				key = orm.TombstoneUserKey(testClusterID, ledgerNameFor(kind, name), "%")
			}
			cluster.deleteResource(object)

			cluster.failRecord(key)
			Expect(cluster.reconcile(object)).To(MatchError(errInjected))
			Expect(cluster.gone(object)).To(BeFalse())
			ts, owner := tombstoneAndOwner(server, kind, object, key)
			Expect(ts).To(BeFalse())
			Expect(owner).To(BeTrue())

			cluster.restart()
			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
			Expect(remains()).To(BeFalse())
			ts, owner = tombstoneAndOwner(server, kind, object, key)
			Expect(ts).To(BeTrue())
			Expect(owner).To(BeFalse())
		},
		Entry("database", "database"),
		Entry("user", "user"),
	)

	DescribeTable("retries from a crash between the drop and the tombstone write",
		func(kind string) {
			name := "crash-tomb-" + kind
			cluster, object, remains := provisioned(kind, name)
			server := serverDB()
			key := orm.TombstoneKey(testClusterID, ledgerNameFor(kind, name))
			if kind == "user" {
				key = orm.TombstoneUserKey(testClusterID, ledgerNameFor(kind, name), "%")
			}
			cluster.deleteResource(object)

			// Stop as the tombstone row is about to be written, after the drop.
			cluster.stops(func(statement *gorm.Statement) bool {
				return strings.HasPrefix(rowKey(statement), "ts:")
			})
			Expect(cluster.reconcile(object)).To(MatchError(errInjected))
			Expect(cluster.gone(object)).To(BeFalse())
			Expect(remains()).To(BeFalse())
			ts, owner := tombstoneAndOwner(server, kind, object, key)
			Expect(ts).To(BeFalse())
			Expect(owner).To(BeTrue())

			cluster.restart()
			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
			Expect(remains()).To(BeFalse())
			ts, owner = tombstoneAndOwner(server, kind, object, key)
			Expect(ts).To(BeTrue())
			Expect(owner).To(BeFalse())
		},
		Entry("database", "database"),
		Entry("user", "user"),
	)
})
