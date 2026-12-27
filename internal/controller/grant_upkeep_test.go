package controller

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// update changes the object, retrying while the operator is also writing it.
func update[T client.Object](object T, change func(T)) {
	GinkgoHelper()
	Eventually(func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			return err
		}
		change(object)
		return k8sClient.Update(ctx, object)
	}, waitFor, pollEvery).Should(Succeed())
}

// letTheManagerSee gives the manager's cache time to receive a change, so that
// what happens next is reconciled with it in place.
func letTheManagerSee() {
	time.Sleep(2 * time.Second)
}

// settledUser is a user holding exactly the grant its spec calls for, with the
// AdminConnection and server pattern involved.
type settledUser struct {
	server          *gorm.DB
	adminConnection *mysqlv2alpha1.AdminConnection
	user            *mysqlv2alpha1.DatabaseUser
	pattern         string
}

func settle(namespace string, username string) *settledUser {
	GinkgoHelper()
	server := serverDB()
	databaseName := strings.ReplaceAll(username, "-", "_")

	createNamespace(namespace)
	admin := createAdminConnection(namespace, "server")
	createDatabase(namespace, "kept", databaseName, refTo(admin))
	DeferCleanup(forgetOnServer, server, []string{}, []string{username})
	user := createUser(namespace, username, refTo(admin), allOn("kept"))
	waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

	settled := &settledUser{
		server:          server,
		adminConnection: admin,
		user:            user,
		pattern:         mysqlv2alpha1.DatabaseGrantPattern(databaseName, false),
	}
	Expect(grantPatterns(server, username)).To(ConsistOf(settled.pattern))
	return settled
}

// expectGrantsKept adds a grant the spec does not call for and expects the
// operator to remove it, and to report what it found.
func (s *settledUser) expectGrantsKept() {
	GinkgoHelper()
	username := s.user.Status.Username
	execSQL(s.server, "GRANT SELECT ON `unlisted`.* TO '"+username+"'")

	// Asking for a database that does not exist triggers a reconcile and gives
	// the status something new to say.
	update(s.user, func(user *mysqlv2alpha1.DatabaseUser) {
		user.Spec.DatabasePermissions = []mysqlv2alpha1.DatabasePermission{allOn("kept"), allOn("later")}
	})

	Eventually(func() []string {
		return grantPatterns(s.server, username)
	}, waitFor, pollEvery).Should(ConsistOf(s.pattern))
	waitForPermissions(s.user, mysqlv2alpha1.DatabaseUserReasonDatabaseNotFound)
}

var _ = Describe("Grants of an existing user", func() {

	It("are kept right when another object controls the password Secret", func() {
		settled := settle("upkeep-owner", "upkeep-owner-user")

		secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: "upkeep-owner", Name: "upkeep-owner-user-password"}}
		update(secret, func(secret *v1.Secret) {
			controller := true
			secret.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: "another-owner",
				UID: "another-owner", Controller: &controller,
			}}
		})
		letTheManagerSee()

		settled.expectGrantsKept()
	})

	It("are kept right when the password Secret cannot be read or created", func() {
		settled := settle("upkeep-secret", "upkeep-secret-user")

		// No Secret can have this name.
		update(settled.user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.Authentication.SecretRef.Name = "Not_A_Secret_Name"
		})
		letTheManagerSee()

		settled.expectGrantsKept()
	})

	It("are kept right when the Secret lacks the key", func() {
		settled := settle("upkeep-key", "upkeep-key-user")

		update(settled.user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.Authentication.SecretRef.Key = "no-such-key"
		})
		letTheManagerSee()

		settled.expectGrantsKept()
	})

	It("are kept right when the server rejects a rename", func() {
		settled := settle("upkeep-rename", "upkeep-rename-user")
		server := settled.server
		const limited = "'upkeep-admin'@'%'"
		DeferCleanup(forgetOnServer, server, []string{}, []string{"upkeep-renamed"})

		// An administrator that can manage these grants but not rename users.
		execSQL(server, "CREATE USER "+limited+" IDENTIFIED BY '"+testPassword+"'")
		DeferCleanup(execSQL, server, "DROP USER "+limited)
		execSQL(server, "GRANT SELECT ON *.* TO "+limited)
		for _, name := range []string{"zz_dba_operator", "upkeep_rename_user", "unlisted"} {
			execSQL(server, "GRANT ALL ON "+
				mysqlv2alpha1.QuoteIdentifier(mysqlv2alpha1.DatabaseGrantPattern(name, false))+
				".* TO "+limited+" WITH GRANT OPTION")
		}
		credentials := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "upkeep-rename", Name: "limited-admin"},
			Data:       map[string][]byte{"user": []byte("upkeep-admin"), "password": []byte(testPassword)},
		}
		Expect(k8sClient.Create(ctx, credentials)).To(Succeed())
		DeferCleanup(deleteAndWait, credentials)

		key := func(name string) mysqlv2alpha1.SecretKeySource {
			return mysqlv2alpha1.SecretKeySource{SecretKeyRef: &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: credentials.Name}, Key: name,
			}}
		}
		update(settled.adminConnection, func(adminConnection *mysqlv2alpha1.AdminConnection) {
			adminConnection.Spec.AdminUser = key("user")
			adminConnection.Spec.AdminPassword = key("password")
		})
		// Back to the full administrator before anything is cleaned up.
		DeferCleanup(func() {
			update(settled.adminConnection, func(adminConnection *mysqlv2alpha1.AdminConnection) {
				adminConnection.Spec.AdminUser = mysqlv2alpha1.SecretKeySource{}
				adminConnection.Spec.AdminPassword = mysqlv2alpha1.SecretKeySource{}
			})
			letTheManagerSee()
		})
		letTheManagerSee()

		update(settled.user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.Username = "upkeep-renamed"
		})
		letTheManagerSee()

		settled.expectGrantsKept()
		Expect(userOnServer(server, "upkeep-rename-user")).To(BeTrue())
		Expect(userOnServer(server, "upkeep-renamed")).To(BeFalse())
	})

	It("are kept right while a deletion cannot drop the account", func() {
		server := serverDB()
		database := isolatedDatabase("undroppable-db", "undroppable")
		user := isolatedUser("undroppable-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"undroppable"}, []string{"undroppable-user"})
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())
		execSQL(server, "GRANT SELECT ON `unlisted`.* TO 'undroppable-user'")

		cluster.deleteResource(user)
		failStatements(cluster.db, withSQL("DROP USER"))
		Expect(cluster.reconcile(user)).To(MatchError(errInjected))
		Expect(cluster.gone(user)).To(BeFalse())
		Expect(grantPatterns(server, "undroppable-user")).To(ConsistOf("undroppable"))
	})

	It("do not hold back a password change when they cannot be synced", func() {
		server := serverDB()
		user, secret := isolatedUserWithPassword("unsynced-user", "first-password")
		cluster := newIsolatedCluster(user, secret)
		DeferCleanup(forgetOnServer, server, []string{}, []string{"unsynced-user"})
		Expect(cluster.reconcile(user)).To(Succeed())

		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		secret.Data["password"] = []byte(testPassword)
		Expect(cluster.client.Update(ctx, secret)).To(Succeed())

		failStatements(cluster.db, withSQL("FROM mysql.db"))
		Expect(cluster.reconcile(user)).To(MatchError(errInjected))
		Expect(loginAs("unsynced-user").Ping()).To(Succeed())
	})

	It("are synced once in a pass", func() {
		server := serverDB()
		database := isolatedDatabase("once-db", "oncedb")
		user := isolatedUser("once-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"oncedb"}, []string{"once-user"})
		Expect(cluster.reconcile(database)).To(Succeed())

		reads := 0
		Expect(cluster.db.Callback().Row().After("gorm:row").Register("test:count", func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "FROM mysql.db WHERE User") {
				reads++
			}
		})).To(Succeed())

		// The pass that creates the user, then one that finds it there.
		for _, pass := range []int{1, 2} {
			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(reads).To(Equal(pass))
		}
	})
})
