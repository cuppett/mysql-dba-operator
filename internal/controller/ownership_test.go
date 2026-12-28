package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

var _ = Describe("Password Secret ownership", func() {

	// An owner reference added by an earlier version, or by anyone else, stays
	// as it is.
	DescribeTable("leaves a supplied Secret that refers to the DatabaseUser as it was",
		func(ctx SpecContext, username string, controller *bool) {
			user, secret := isolatedUserWithPassword(username, testPassword)
			secret.OwnerReferences[0].Controller = controller
			cluster := newIsolatedCluster(user, secret)
			server := serverDB()
			DeferCleanup(forgetOnServer, server, []string{}, []string{username})
			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			given := secret.DeepCopy()

			for range 2 {
				_, err := cluster.users.Reconcile(ctx, requestFor(user))
				Expect(err).ToNot(HaveOccurred())
			}

			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			Expect(secret).To(Equal(given))
			Expect(userOnServer(server, username)).To(BeTrue())
			Expect(canLogIn(username, testPassword)).To(Succeed())
		},
		Entry("without a controller field", "referred-user", nil),
		Entry("with controller false", "unclaimed-user", new(bool)),
	)
})

var _ = Describe("Ownership records", func() {

	It("keep a database name for its owner while it exists, then pass it on", func(ctx SpecContext) {
		first := isolatedDatabase("first-owner", "handover")
		second := isolatedDatabase("second-owner", "handover")
		cluster := newIsolatedCluster(first, second)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"handover"}, []string{})

		_, err := cluster.databases.Reconcile(ctx, requestFor(first))
		Expect(err).ToNot(HaveOccurred())
		execSQL(server, "DROP DATABASE handover")
		_, err = cluster.databases.Reconcile(ctx, requestFor(second))
		Expect(err).ToNot(HaveOccurred())

		Expect(databaseOnServer(server, "handover")).To(BeFalse())
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, first)).To(BeTrue())
		Expect(cluster.client.Get(ctx, requestFor(second).NamespacedName, second)).To(Succeed())
		Expect(second.Status.Message).To(Equal("No permission to this database."))

		cluster.deleteResource(first)
		Expect(cluster.reconcile(first)).To(Succeed())
		Expect(cluster.gone(first)).To(BeTrue())
		_, err = cluster.databases.Reconcile(ctx, requestFor(second))
		Expect(err).ToNot(HaveOccurred())

		Expect(databaseOnServer(server, "handover")).To(BeTrue())
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, second)).To(BeTrue())
		Expect(orm.DatabaseRecords(server, testClusterID, "handover")).To(HaveLen(1))
	})

	It("keep a user name for its owner while it exists, then pass it on", func(ctx SpecContext) {
		first := isolatedUser("handover-user")
		second := isolatedUser("handover-user")
		second.ObjectMeta = metav1.ObjectMeta{
			Name: "second-handover-user", Namespace: isolatedNamespace,
			UID: "user-second", Finalizers: []string{userFinalizer},
		}
		cluster := newIsolatedCluster(first, second)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"handover-user"})

		_, err := cluster.users.Reconcile(ctx, requestFor(first))
		Expect(err).ToNot(HaveOccurred())
		execSQL(server, "DROP USER 'handover-user'")
		_, err = cluster.users.Reconcile(ctx, requestFor(second))
		Expect(err).ToNot(HaveOccurred())

		Expect(userOnServer(server, "handover-user")).To(BeFalse())
		Expect(cluster.adminConnection.UserRecorded(server, testClusterID, first, "handover-user")).To(BeTrue())
		Expect(cluster.fetch(second).Status.Message).To(Equal("Ownership failed. Unable to update user."))

		cluster.deleteResource(cluster.fetch(first))
		Expect(cluster.reconcile(first)).To(Succeed())
		Expect(cluster.gone(first)).To(BeTrue())
		_, err = cluster.users.Reconcile(ctx, requestFor(second))
		Expect(err).ToNot(HaveOccurred())

		Expect(userOnServer(server, "handover-user")).To(BeTrue())
		Expect(cluster.adminConnection.UserRecorded(server, testClusterID, second, "handover-user")).To(BeTrue())
		Expect(orm.UserRecords(server, testClusterID, "handover-user", "%")).To(HaveLen(1))
	})

	It("are written, or the new database is dropped again", func(ctx SpecContext) {
		database := isolatedDatabase("unrecorded-db", "unrecorded")
		cluster := newIsolatedCluster(database)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"unrecorded"}, []string{})

		cluster.failRecord(string(database.UID))
		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).To(MatchError(errInjected))
		Expect(databaseOnServer(server, "unrecorded")).To(BeFalse())

		cluster.restart()
		_, err = cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())
		Expect(cluster.adminConnection.DatabaseRecorded(server, testClusterID, database)).To(BeTrue())
	})

	It("are written, or the new user is dropped again", func(ctx SpecContext) {
		user := isolatedUser("unrecorded-user")
		cluster := newIsolatedCluster(user)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"unrecorded-user"})

		cluster.failRecord(string(user.UID))
		_, err := cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).To(MatchError(errInjected))
		Expect(userOnServer(server, "unrecorded-user")).To(BeFalse())

		cluster.restart()
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(cluster.adminConnection.UserRecorded(server, testClusterID, user, "unrecorded-user")).To(BeTrue())
	})

	It("are written, or a rename is undone", func(ctx SpecContext) {
		user := isolatedUser("before-rename")
		cluster := newIsolatedCluster(user)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"before-rename", "after-rename"})

		_, err := cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())

		Expect(cluster.client.Get(ctx, requestFor(user).NamespacedName, user)).To(Succeed())
		user.Spec.Username = "after-rename"
		Expect(cluster.client.Update(ctx, user)).To(Succeed())

		cluster.failRecord(string(user.UID))
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).To(MatchError(errInjected))
		Expect(userOnServer(server, "before-rename")).To(BeTrue())
		Expect(userOnServer(server, "after-rename")).To(BeFalse())

		cluster.restart()
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(userOnServer(server, "after-rename")).To(BeTrue())
		Expect(cluster.adminConnection.UserRecorded(server, testClusterID, user, "after-rename")).To(BeTrue())
	})

	It("name the user that was created", func(ctx SpecContext) {
		// The spec was renamed while the user was missing from the server.
		user := isolatedUser("created-name")
		user.Spec = mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: user.Spec.AdminConnection, Username: "later-name",
			Authentication: user.Spec.Authentication,
		}
		cluster := newIsolatedCluster(user)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{"created-name", "later-name"})

		_, err := cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(userOnServer(server, "later-name")).To(BeTrue())
		Expect(userOnServer(server, "created-name")).To(BeFalse())
	})
})
