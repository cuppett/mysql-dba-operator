package controller

// An AdminConnection follows the Secrets its credentials come from.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const messagePinged = "Successfully pinged database"

// serverAdministrator creates an account on the test server that can do all the
// operator does.
func serverAdministrator(server *gorm.DB, name string, password string) {
	GinkgoHelper()
	account := "'" + name + "'@'%'"
	execSQL(server, "CREATE USER "+account+" IDENTIFIED BY '"+password+"'")
	DeferCleanup(execSQL, server, "DROP USER "+account)
	execSQL(server, "GRANT ALL PRIVILEGES ON *.* TO "+account+" WITH GRANT OPTION")
}

// sessionsOf returns the ids of the account's sessions on the server.
func sessionsOf(server *gorm.DB, username string) []int64 {
	GinkgoHelper()
	var ids []int64
	Expect(server.Raw("SELECT ID FROM information_schema.PROCESSLIST WHERE USER = ?", username).
		Scan(&ids).Error).To(Succeed())
	return ids
}

// credentialsFrom creates an AdminConnection taking its administrator from a
// Secret of its own.
func credentialsFrom(namespace string, username string,
	password string) (*mysqlv2alpha1.AdminConnection, *v1.Secret) {
	GinkgoHelper()
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "administrator"},
		Data:       map[string][]byte{"username": []byte(username), "password": []byte(password)},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	DeferCleanup(deleteAndWait, secret)

	key := func(name string) mysqlv2alpha1.SecretKeySource {
		return mysqlv2alpha1.SecretKeySource{SecretKeyRef: &v1.SecretKeySelector{
			LocalObjectReference: v1.LocalObjectReference{Name: secret.Name}, Key: name,
		}}
	}
	adminConnection := &mysqlv2alpha1.AdminConnection{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "server"},
		Spec: mysqlv2alpha1.AdminConnectionSpec{
			Host:          ServerAdminConnection.Spec.Host,
			Port:          ServerAdminConnection.Spec.Port,
			AdminUser:     key("username"),
			AdminPassword: key("password"),
		},
	}
	Expect(k8sClient.Create(ctx, adminConnection)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(adminConnection) })
	return adminConnection, secret
}

func waitForMessage(adminConnection *mysqlv2alpha1.AdminConnection, message string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(adminConnection), adminConnection)).To(Succeed())
		g.Expect(adminConnection.Status.Message).To(Equal(message))
	}, waitFor, pollEvery).Should(Succeed())
}

var _ = Describe("Administrator credentials", func() {

	It("are used again as soon as they are rotated", func() {
		const namespace = "admin-rotate"
		const username = "rotating-admin"
		server := serverDB()
		createNamespace(namespace)
		serverAdministrator(server, username, testPassword)
		adminConnection, secret := credentialsFrom(namespace, username, testPassword)
		waitForMessage(adminConnection, messagePinged)
		letTheManagerSee()
		old := sessionsOf(server, username)
		Expect(old).ToNot(BeEmpty())
		generation := adminConnection.Generation

		const rotated = "Rotated-Passw0rd-9"
		execSQL(server, "ALTER USER '"+username+"'@'%' IDENTIFIED BY '"+rotated+"'")
		update(secret, func(secret *v1.Secret) { secret.Data["password"] = []byte(rotated) })

		// The sessions made with the old password are closed and replaced.
		Eventually(func(g Gomega) {
			current := sessionsOf(server, username)
			g.Expect(current).ToNot(BeEmpty())
			for _, id := range old {
				g.Expect(current).ToNot(ContainElement(id))
			}
		}, waitFor, pollEvery).Should(Succeed())
		waitForMessage(adminConnection, messagePinged)
		Expect(adminConnection.Generation).To(Equal(generation))
	})

	It("bring back everything that waited for them once they are right", func() {
		const namespace = "admin-wrong"
		const username = "corrected-admin"
		server := serverDB()
		cluster := onSeparateCluster()
		createNamespace(namespace)
		serverAdministrator(server, username, testPassword)
		DeferCleanup(forgetOnServer, server, []string{"admin_wrong"}, []string{"waiting-user"})
		// Retries are put off, so only events can bring anything back.
		cluster.start(managerSetup{adminNamespace: namespace, rateLimiter: noRetrySoon()})

		adminConnection, secret := credentialsFrom(namespace, username, "not-the-password")
		waitForMessage(adminConnection, "Failed to connect or ping database")
		database := newDatabase(namespace, "waiting", "admin_wrong", refTo(adminConnection))
		user := createUser(namespace, "waiting-user", refTo(adminConnection), allOn("waiting"))
		waitForDatabase(database, "Failed to further reconcile against current admin connection.")
		letTheManagerSee()

		update(secret, func(secret *v1.Secret) { secret.Data["password"] = []byte(testPassword) })

		waitForMessage(adminConnection, messagePinged)
		waitForDatabase(database, messageInSync)
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
	})

	It("concern only the AdminConnections of their namespace that name them", func() {
		source := func(name string) mysqlv2alpha1.SecretKeySource {
			return mysqlv2alpha1.SecretKeySource{SecretKeyRef: &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: "value",
			}}
		}
		connection := func(namespace string, name string, user string, password string) *mysqlv2alpha1.AdminConnection {
			return &mysqlv2alpha1.AdminConnection{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Spec: mysqlv2alpha1.AdminConnectionSpec{
					Host: "server", AdminUser: source(user), AdminPassword: source(password),
				},
			}
		}
		reconciler := &AdminConnectionReconciler{Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(
				connection("one", "both", "user", "password"),
				connection("one", "shared", "other-user", "password"),
				&mysqlv2alpha1.AdminConnection{ObjectMeta: metav1.ObjectMeta{Namespace: "one", Name: "none"}},
			).Build()}
		about := func(namespace string, name string) []reconcile.Request {
			return reconciler.findObjectsForSecret(context.Background(),
				&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
		}
		request := func(name string) reconcile.Request {
			return reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "one", Name: name}}
		}

		Expect(about("one", "user")).To(ConsistOf(request("both")))
		Expect(about("one", "password")).To(ConsistOf(request("both"), request("shared")))
		Expect(about("one", "unrelated")).To(BeEmpty())
		Expect(about("two", "password")).To(BeEmpty())
	})

	It("do not reconcile anything when another Secret changes", func() {
		const namespace = "admin-other"
		const elsewhere = "admin-other-elsewhere"
		const username = "undisturbed-admin"
		server := serverDB()
		cluster := onSeparateCluster()
		createNamespace(namespace)
		createNamespace(elsewhere)
		serverAdministrator(server, username, testPassword)
		counted := &countedGets{}
		cluster.start(managerSetup{adminNamespace: namespace, client: counted.wrap})

		adminConnection, secret := credentialsFrom(namespace, username, testPassword)
		waitForMessage(adminConnection, messagePinged)
		unrelated := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "unrelated"}}
		namesake := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: elsewhere, Name: secret.Name}}
		for _, other := range []*v1.Secret{unrelated, namesake} {
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			DeferCleanup(deleteAndWait, other)
		}
		letTheManagerSee()
		settled := counted.of(adminConnection)

		for _, other := range []*v1.Secret{unrelated, namesake} {
			update(other, func(other *v1.Secret) { other.StringData = map[string]string{"new": "value"} })
		}
		Consistently(func() int { return counted.of(adminConnection) }, 3*time.Second, pollEvery).
			Should(Equal(settled))

		// The same count does move for the Secret it names.
		update(secret, func(secret *v1.Secret) { secret.StringData = map[string]string{"note": "seen"} })
		Eventually(func() int { return counted.of(adminConnection) }, waitFor, pollEvery).
			Should(BeNumerically(">", settled))
	})
})
