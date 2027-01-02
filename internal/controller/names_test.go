package controller

// A name stays with the resource it is recorded for while that resource exists,
// even when the database or account is gone from the server. In each spec the
// other resource is checked first.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

const otherTenant = "other-tenant"

// contested is a resource which owns a name, and another which asks for it.
type contested struct {
	cluster      *isolatedCluster
	server       *gorm.DB
	name         string
	owner, other client.Object
}

func (c *contested) exists() bool {
	GinkgoHelper()
	if _, ok := c.owner.(*mysqlv2alpha1.Database); ok {
		return databaseOnServer(c.server, c.name)
	}
	return userOnServer(c.server, c.name)
}

func (c *contested) recorded(object client.Object) bool {
	GinkgoHelper()
	var recorded bool
	var err error
	switch resource := object.(type) {
	case *mysqlv2alpha1.Database:
		recorded, err = c.cluster.adminConnection.DatabaseRecorded(c.server, testClusterID, resource)
	case *mysqlv2alpha1.DatabaseUser:
		recorded, err = c.cluster.adminConnection.UserRecorded(c.server, testClusterID, resource, c.name)
	}
	Expect(err).ToNot(HaveOccurred())
	return recorded
}

func (c *contested) drop() {
	GinkgoHelper()
	if _, ok := c.owner.(*mysqlv2alpha1.Database); ok {
		execSQL(c.server, "DROP DATABASE "+mysqlv2alpha1.QuoteIdentifier(c.name))
		return
	}
	execSQL(c.server, "DROP USER '"+c.name+"'")
}

// tombstoneNamespace returns the namespace the name's tombstone is bound to, or
// "" when there is no tombstone.
func (c *contested) tombstoneNamespace() string {
	GinkgoHelper()
	if _, ok := c.owner.(*mysqlv2alpha1.Database); ok {
		key := orm.TombstoneKey(testClusterID, c.name)
		rows, err := orm.DatabaseRows(c.server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		return rows[key].Namespace
	}
	key := orm.TombstoneUserKey(testClusterID, c.name, "%")
	rows, err := orm.UserRows(c.server, testClusterID, key)
	Expect(err).ToNot(HaveOccurred())
	return rows[key].Namespace
}

// refused checks the other one, and expects nothing to be made and its status
// to say so without saying whose the name is.
func (c *contested) refused(message string) {
	GinkgoHelper()
	Expect(c.cluster.reconcile(c.other)).To(Succeed())
	Expect(c.exists()).To(BeFalse())
	Expect(c.cluster.client.Get(ctx, client.ObjectKeyFromObject(c.other), c.other)).To(Succeed())
	Expect(c.said()).To(Equal(message))
}

// refusedKeeps checks the other one is refused, nothing is made, and its status
// names the namespace whose leftover row keeps the name.
func (c *contested) refusedKeeps(namespace string) {
	GinkgoHelper()
	Expect(c.cluster.reconcile(c.other)).To(Succeed())
	Expect(c.exists()).To(BeFalse())
	said := c.said()
	Expect(said).To(ContainSubstring(namespace))
	Expect(said).To(ContainSubstring("ownership ledger"))
}

func (c *contested) said() string {
	GinkgoHelper()
	Expect(c.cluster.client.Get(ctx, client.ObjectKeyFromObject(c.other), c.other)).To(Succeed())
	switch resource := c.other.(type) {
	case *mysqlv2alpha1.Database:
		return resource.Status.Message
	case *mysqlv2alpha1.DatabaseUser:
		return resource.Status.Message
	}
	return ""
}

// takes checks the other one, and expects the name to be its own.
func (c *contested) takes() {
	GinkgoHelper()
	// A user without the name yet claims it in one pass and is made in another.
	for range 3 {
		Expect(c.cluster.reconcile(c.other)).To(Succeed())
	}
	Expect(c.exists()).To(BeTrue())
	Expect(c.recorded(c.other)).To(BeTrue())
}

// contestedName sets up the owner, with its database or account made and then
// dropped on the server. The other one is in the namespace given. claimed
// means the other user already has the name in its status.
func contestedName(kind string, namespace string, claimed bool) *contested {
	GinkgoHelper()
	c := &contested{server: serverDB(), name: "contested_" + kind}
	ref := mysqlv2alpha1.AdminConnectionRef{Namespace: isolatedNamespace, Name: "server"}
	place := func(object client.Object, name string, namespace string) {
		object.SetName(name)
		object.SetNamespace(namespace)
		object.SetUID(types.UID(kind + "-" + name))
	}
	if kind == "database" {
		owner := isolatedDatabase("owner", c.name)
		other := isolatedDatabase("other", c.name)
		place(owner, "owner-resource", isolatedNamespace)
		place(other, "other-resource", namespace)
		other.Spec.AdminConnection = ref
		c.owner, c.other = owner, other
		DeferCleanup(forgetOnServer, c.server, []string{c.name}, []string{})
	} else {
		owner := isolatedUser(c.name)
		other := isolatedUser(c.name)
		place(owner, "owner-resource", isolatedNamespace)
		place(other, "other-resource", namespace)
		other.Spec.AdminConnection = ref
		if !claimed {
			other.Status.Username = ""
		}
		c.owner, c.other = owner, other
		DeferCleanup(forgetOnServer, c.server, []string{}, []string{c.name})
	}

	// The owner's deletion leaves a tombstone: binding Retain.
	switch o := c.owner.(type) {
	case *mysqlv2alpha1.Database:
		o.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
	case *mysqlv2alpha1.DatabaseUser:
		o.Spec.ReclaimPolicy = mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
	}

	c.cluster = newIsolatedCluster(c.owner)
	changeAdminConnection(c.cluster, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
		spec.AllowedNamespaces = []string{otherTenant}
	})
	Expect(c.cluster.reconcile(c.owner)).To(Succeed())
	Expect(c.exists()).To(BeTrue())
	// Arrives afterwards.
	status := c.other.DeepCopyObject().(client.Object)
	Expect(c.cluster.client.Create(ctx, c.other)).To(Succeed())
	if user, ok := status.(*mysqlv2alpha1.DatabaseUser); ok && user.Status.Username != "" {
		Expect(c.cluster.client.Get(ctx, client.ObjectKeyFromObject(c.other), c.other)).To(Succeed())
		c.other.(*mysqlv2alpha1.DatabaseUser).Status.Username = user.Status.Username
		Expect(c.cluster.client.Status().Update(ctx, c.other)).To(Succeed())
	}
	c.drop()
	return c
}

var contestedKinds = []TableEntry{
	Entry("a database, in the same namespace", "database", isolatedNamespace, false,
		"No permission to this database."),
	Entry("a database, in another namespace", "database", otherTenant, false,
		"No permission to this database."),
	Entry("a user, in the same namespace", "user", isolatedNamespace, false,
		"Invalid username specified."),
	Entry("a user, in another namespace", "user", otherTenant, false,
		"Invalid username specified."),
	Entry("a user that had the name in its status, in the same namespace", "user", isolatedNamespace, true,
		"Ownership failed. Unable to update user."),
	Entry("a user that had the name in its status, in another namespace", "user", otherTenant, true,
		"Ownership failed. Unable to update user."),
}

var _ = Describe("A recorded name", func() {

	DescribeTable("stays with its owner, which makes it again",
		func(kind string, namespace string, claimed bool, message string) {
			c := contestedName(kind, namespace, claimed)

			c.refused(message)
			// Asked again, as by the periodic check.
			c.refused(message)

			Expect(c.cluster.reconcile(c.owner)).To(Succeed())
			Expect(c.exists()).To(BeTrue())
			Expect(c.recorded(c.owner)).To(BeTrue())
			Expect(c.cluster.reconcile(c.other)).To(Succeed())
			Expect(c.recorded(c.owner)).To(BeTrue())
		},
		contestedKinds)

	DescribeTable("stays with an owner that is being deleted, until it is gone",
		func(kind string, namespace string, claimed bool, message string) {
			c := contestedName(kind, namespace, claimed)
			c.cluster.deleteResource(c.owner)

			c.refused(message)

			Expect(c.cluster.reconcile(c.owner)).To(Succeed())
			Expect(c.cluster.gone(c.owner)).To(BeTrue())

			if namespace == isolatedNamespace {
				// The tombstone is bound to this namespace, so a resource here
				// claims the name and makes it again.
				Expect(c.tombstoneNamespace()).To(Equal(isolatedNamespace))
				c.takes()
				return
			}
			// The tombstone keeps the name for the owner's namespace for good:
			// a resource in another namespace is refused, and the tombstone is
			// untouched. This is the cross-namespace claim hole, closed.
			Expect(c.tombstoneNamespace()).To(Equal(isolatedNamespace))
			c.refused(message)
			Expect(c.exists()).To(BeFalse())
			Expect(c.tombstoneNamespace()).To(Equal(isolatedNamespace))
		},
		contestedKinds)

	// release removes the owner without its finalizer running, which leaves its
	// ledger row behind.
	release := func(c *contested) {
		GinkgoHelper()
		Expect(c.cluster.client.Get(ctx, client.ObjectKeyFromObject(c.owner), c.owner)).To(Succeed())
		for _, finalizer := range []string{dbFinalizer, userFinalizer} {
			controllerutil.RemoveFinalizer(c.owner, finalizer)
		}
		Expect(c.cluster.client.Update(ctx, c.owner)).To(Succeed())
		c.cluster.deleteResource(c.owner)
		Expect(c.cluster.gone(c.owner)).To(BeTrue())
	}

	DescribeTable("stays with the namespace of a leftover row once its resource is gone",
		func(kind string, namespace string, claimed bool, _ string) {
			c := contestedName(kind, namespace, claimed)
			release(c)
			if namespace == isolatedNamespace {
				// Same namespace: the leftover row is the same-namespace resume.
				c.takes()
				return
			}
			// Another namespace's resource is refused; the leftover row binds
			// the name to the owner's namespace until an administrator releases it.
			c.refusedKeeps(isolatedNamespace)
			c.refusedKeeps(isolatedNamespace)
		},
		contestedKinds)

	DescribeTable("stays with the namespace of a leftover row once its namespace and name belong to another object",
		func(kind string, namespace string, claimed bool, _ string) {
			c := contestedName(kind, namespace, claimed)
			release(c)
			successor := c.owner.DeepCopyObject().(client.Object)
			successor.SetResourceVersion("")
			successor.SetUID("made-again")
			Expect(c.cluster.client.Create(ctx, successor)).To(Succeed())
			if namespace == isolatedNamespace {
				c.takes()
				return
			}
			c.refusedKeeps(isolatedNamespace)
		},
		contestedKinds)

	It("cannot be taken by renaming to it", func() {
		server := serverDB()
		owner := isolatedUser("held-name")
		renaming := isolatedUser("wanting-name")
		cluster := newIsolatedCluster(owner, renaming)
		DeferCleanup(forgetOnServer, server, []string{}, []string{"held-name", "wanting-name"})
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.reconcile(renaming)).To(Succeed())
		execSQL(server, "DROP USER 'held-name'")
		cluster.rename(renaming, "held-name")

		Expect(cluster.reconcile(renaming)).To(Succeed())

		Expect(userOnServer(server, "held-name")).To(BeFalse())
		Expect(userOnServer(server, "wanting-name")).To(BeTrue())
		Expect(cluster.fetch(renaming).Status.Username).To(Equal("wanting-name"))
		Expect(renaming.Status.Message).To(Equal("Ownership failed. Unable to update user."))
		Expect(userLedgerRows(server, renaming)).To(Equal(map[string]string{string(renaming.UID): "wanting-name"}))

		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(userOnServer(server, "held-name")).To(BeTrue())
		Expect(cluster.adminConnection.UserRecorded(server, testClusterID, owner, "held-name")).To(BeTrue())
	})

	// A rename cut short leaves both names noted. With the account gone, it
	// cannot be told which it had, so both are kept.
	DescribeTable("is kept, old and new, for an account dropped in the middle of a rename",
		func(wanted string, interrupted string) {
			cluster, server, user := userToMove()
			cluster.rename(user, "move-b")
			cluster.stopBefore(interrupted)
			Expect(cluster.reconcile(user)).To(MatchError(errInjected))
			cluster.restart()
			execSQL(server, "DROP USER 'move-a'")

			other := isolatedUser("other-asker")
			other.Spec.Username, other.Status.Username = wanted, ""
			Expect(cluster.client.Create(ctx, other)).To(Succeed())
			for range 3 {
				Expect(cluster.reconcile(other)).To(Succeed())
			}

			Expect(userOnServer(server, wanted)).To(BeFalse())
			Expect(cluster.fetch(other).Status.Message).To(Equal("Invalid username specified."))
		},
		Entry("the old name", "move-a", "RENAME USER"),
		Entry("the new name", "move-b", "RENAME USER"),
	)

	It("is not taken, and says why, while its owner cannot be looked up", func() {
		const admin, hidden, visible = "names-admin", "names-hidden", "names-visible"
		cluster := onSeparateCluster()
		server := serverDB()
		for _, namespace := range []string{admin, hidden, visible} {
			createNamespace(namespace)
		}
		DeferCleanup(forgetOnServer, server, []string{"names_unseen"}, []string{"names-unseen"})
		everything := managerSetup{adminNamespace: admin, leftRunning: true}
		var manager *runningManager
		// Stopped after everything the spec creates has been cleaned up.
		DeferCleanup(func() { manager.stop() })
		manager = cluster.start(everything)
		central := createAdminConnection(admin, "central", hidden, visible)
		createDatabase(hidden, "owner", "names_unseen", refTo(central))
		createUser(hidden, "names-unseen", refTo(central))
		Eventually(func() bool { return userOnServer(server, "names-unseen") }, waitFor, pollEvery).
			Should(BeTrue())
		manager.stop()
		execSQL(server, "DROP DATABASE names_unseen")
		execSQL(server, "DROP USER 'names-unseen'")

		limited := everything
		limited.watchNamespaces = []string{visible}
		manager = cluster.start(limited)
		// And one that sees everything again for the cleanup.
		DeferCleanup(func() {
			manager.stop()
			manager = cluster.start(everything)
		})
		database := newDatabase(visible, "asking", "names_unseen", refTo(central))
		user := &mysqlv2alpha1.DatabaseUser{
			Namespace: visible, Name: "asking",
			Spec: mysqlv2alpha1.DatabaseUserSpec{AdminConnection: refTo(central), Username: "names-unseen"},
		}
		user.Spec.Authentication = generatedPassword("asking-password")
		Expect(k8sClient.Create(ctx, user)).To(Succeed())
		DeferCleanup(deleteAndWait, &v1.Secret{
			Namespace: visible, Name: "asking-password",
		})
		DeferCleanup(deleteAndWait, user)

		waitForDatabase(database, messageDatabaseNameUnknown)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			g.Expect(user.Status.Message).To(Equal(messageUsernameUnknown))
		}, waitFor, pollEvery).Should(Succeed())
		Expect(databaseOnServer(server, "names_unseen")).To(BeFalse())
		Expect(userOnServer(server, "names-unseen")).To(BeFalse())
		for _, message := range []string{database.Status.Message, user.Status.Message} {
			Expect(message).ToNot(ContainSubstring(hidden))
		}
	})
})

var _ = Describe("accountMayBe with an untrusted rename row", func() {
	It("refuses another user when the victim's rn: row is untrusted", func() {
		server := serverDB()
		const victim, existing = "maybe-victim", "maybe-existing"
		DeferCleanup(forgetOnServer, server, []string{}, []string{victim, existing})

		victimUser := isolatedUser(victim)
		existingUser := isolatedUser(existing)
		asker := isolatedUser(victim)
		asker.Name = "maybe-asker"
		asker.UID = types.UID("user-maybe-asker")
		asker.Spec.Authentication = generatedPassword("maybe-asker")
		cluster := newIsolatedCluster(victimUser, existingUser, asker)

		for range 3 {
			Expect(cluster.reconcile(victimUser)).To(Succeed())
		}
		Expect(userOnServer(server, victim)).To(BeTrue())
		for range 3 {
			Expect(cluster.reconcile(existingUser)).To(Succeed())
		}
		Expect(userOnServer(server, existing)).To(BeTrue())

		// A forged, unsigned rn: row for the victim's UID naming the existing
		// account, then the victim's account is dropped: accountMayBe would
		// read the rename as done and free the name for another user.
		execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_users "+
			"(uuid, cluster_id, namespace, name, username, host, created_at, updated_at) VALUES ("+
			quoteSQL(orm.RenameKey(string(victimUser.UID)))+", "+quoteSQL(testClusterID)+", "+
			quoteSQL(isolatedNamespace)+", "+quoteSQL(victim)+", "+quoteSQL(existing)+", '%', NOW(3), NOW(3))")
		execSQL(server, "DROP USER '"+victim+"'@'%'")

		// The name check itself reports the untrusted row.
		loop := &UserLoopContext{instance: asker, db: server, clusterID: testClusterID,
			username: victim, host: "%"}
		Expect(cluster.users.nameFree(ctx, loop, victim)).To(MatchError(orm.ErrUntrustedRow))

		// A full reconcile refuses: no account is made, no owner row is
		// written for the asker, and the victim's trusted row is intact.
		Expect(cluster.reconcile(asker)).To(Succeed())
		Expect(userOnServer(server, victim)).To(BeFalse())
		rows, err := orm.UserRows(server, testClusterID, string(asker.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(BeEmpty())
		victimRows, err := orm.UserRows(server, testClusterID, string(victimUser.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(victimRows).To(HaveKey(string(victimUser.UID)))
		Expect(victimRows[string(victimUser.UID)].Trusted).To(BeTrue(),
			victimRows[string(victimUser.UID)].UntrustedReason)
	})
})
