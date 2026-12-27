package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
