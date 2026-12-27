package controller

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var _ = Describe("Server lookup errors", func() {

	It("does not treat a failed database lookup as absence", func(ctx SpecContext) {
		database := isolatedDatabase("lookup-db", "lookupdb")
		cluster := newIsolatedCluster(database)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"lookupdb"}, []string{})

		failStatements(cluster.db, onTable("SCHEMATA"))
		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).To(MatchError(errInjected))
		Expect(databaseOnServer(server, "lookupdb")).To(BeFalse())

		// Creating still works once absence is confirmed.
		recoverStatements(cluster.db)
		_, err = cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())
		Expect(databaseOnServer(server, "lookupdb")).To(BeTrue())
	})

	It("does not decide database ownership when the ledger cannot be read", func(ctx SpecContext) {
		database := isolatedDatabase("ledger-db", "ledgerdb")
		cluster := newIsolatedCluster(database)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"ledgerdb"}, []string{})

		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())

		failStatements(cluster.db, onTable("managed_databases"))
		_, err = cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).To(MatchError(errInjected))
	})

	It("does not treat a failed user lookup as absence", func(ctx SpecContext) {
		user := isolatedUser("lookup-user")
		cluster := newIsolatedCluster(user)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"lookup-user"})

		failStatements(cluster.db, onTable("user"))
		_, err := cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).To(MatchError(errInjected))
		Expect(userOnServer(server, "lookup-user")).To(BeFalse())

		recoverStatements(cluster.db)
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(userOnServer(server, "lookup-user")).To(BeTrue())
	})

	DescribeTable("leaves grants as they are when a lookup fails",
		func(ctx SpecContext, name string, failure func(*gorm.Statement) bool) {
			databaseName, username := "grants"+name, "grants-"+name
			database := isolatedDatabase("grants-"+name, databaseName)
			user := isolatedUser(username, allOn(database.Name))
			cluster := newIsolatedCluster(database, user)
			server := serverDB()
			DeferCleanup(forgetOnServer, server, []string{databaseName, "stray" + name}, []string{username})

			_, err := cluster.databases.Reconcile(ctx, requestFor(database))
			Expect(err).ToNot(HaveOccurred())
			_, err = cluster.users.Reconcile(ctx, requestFor(user))
			Expect(err).ToNot(HaveOccurred())
			Expect(grantPatterns(server, username)).To(ConsistOf(databaseName))

			// Something that a healthy reconcile would remove.
			execSQL(server, "GRANT SELECT ON `stray"+name+"`.* TO '"+username+"'")

			failStatements(cluster.db, failure)
			_, err = cluster.users.Reconcile(ctx, requestFor(user))
			Expect(err).To(MatchError(errInjected))
			Expect(grantPatterns(server, username)).To(ConsistOf(databaseName, "stray"+name))

			recoverStatements(cluster.db)
			_, err = cluster.users.Reconcile(ctx, requestFor(user))
			Expect(err).ToNot(HaveOccurred())
			Expect(grantPatterns(server, username)).To(ConsistOf(databaseName))
		},
		Entry("of the database", "schema", onTable("SCHEMATA")),
		Entry("of the database ledger", "ledger", onTable("managed_databases")),
		Entry("of the server variables", "variables", withSQL("SHOW GLOBAL VARIABLES")),
		Entry("of the current grants", "current", withSQL("FROM mysql.db")),
	)

	It("returns a failed CREATE or ALTER DATABASE so that it is retried", func(ctx SpecContext) {
		database := isolatedDatabase("failing-db", "failingdb")
		cluster := newIsolatedCluster(database)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"failingdb"}, []string{})

		failStatements(cluster.db, withSQL("CREATE DATABASE `failingdb`"))
		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).To(MatchError(errInjected))

		recoverStatements(cluster.db)
		_, err = cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())

		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, database)).To(Succeed())
		database.Spec.CharacterSet = "latin1"
		database.Spec.Collate = "latin1_swedish_ci"
		Expect(cluster.client.Update(ctx, database)).To(Succeed())
		failStatements(cluster.db, withSQL("ALTER DATABASE"))
		_, err = cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).To(MatchError(errInjected))
	})

	It("keeps a password change pending until the server has it", func(ctx SpecContext) {
		user := isolatedUser("rotating-user")
		user.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{
			SecretRef: &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: "rotating"}, Key: "password",
			},
		}
		controller := true
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: "rotating", Namespace: isolatedNamespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: mysqlv2alpha1.GroupVersion.String(), Kind: "DatabaseUser",
					Name: user.Name, UID: user.UID, Controller: &controller,
				}},
			},
			Data: map[string][]byte{"password": []byte("first-password")},
		}
		cluster := newIsolatedCluster(user, secret)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"rotating-user"})

		_, err := cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())

		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		secret.Data["password"] = []byte(testPassword)
		Expect(cluster.client.Update(ctx, secret)).To(Succeed())

		failStatements(cluster.db, withSQL("ALTER USER"))
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).To(MatchError(errInjected))

		recoverStatements(cluster.db)
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(loginAs("rotating-user").Ping()).To(Succeed())
	})

	It("takes back a grant when the database goes while it is being granted", func(ctx SpecContext) {
		database := isolatedDatabase("vanishing-db", "vanishing")
		user := isolatedUser("vanishing-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"vanishing"}, []string{"vanishing-user"})

		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())

		// Someone else drops the database just as the grant lands.
		Expect(cluster.db.Callback().Raw().After("gorm:raw").Register("test:drop", func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "GRANT ") {
				execSQL(server, "DROP DATABASE vanishing")
			}
		})).To(Succeed())

		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).To(HaveOccurred())
		Expect(grantPatterns(server, "vanishing-user")).To(BeEmpty())
	})

	It("does not claim a user name when the user lookup fails", func(ctx SpecContext) {
		user := isolatedUser("claim-user")
		user.Status.Username = ""
		cluster := newIsolatedCluster(user)

		failStatements(cluster.db, onTable("user"))
		_, err := cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).To(MatchError(errInjected))

		Expect(cluster.client.Get(ctx, requestFor(user).NamespacedName, user)).To(Succeed())
		Expect(user.Status.Username).To(BeEmpty())
	})
})
