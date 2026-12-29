package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// Generated names: a Database or DatabaseUser with spec.baseName gets
// baseName + "-" + a suffix derived from its UID, reported in status.

func createGeneratedDatabase(namespace, name, baseName string, ref mysqlv2alpha1.AdminConnectionRef) *mysqlv2alpha1.Database {
	GinkgoHelper()
	database := &mysqlv2alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       mysqlv2alpha1.DatabaseSpec{AdminConnection: ref, BaseName: baseName},
	}
	Expect(k8sClient.Create(ctx, database)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(database) })
	waitForDatabase(database, messageInSync)
	return database
}

func createGeneratedUser(namespace, name, baseName string, ref mysqlv2alpha1.AdminConnectionRef,
	permissions ...mysqlv2alpha1.DatabasePermission) *mysqlv2alpha1.DatabaseUser {
	GinkgoHelper()
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-password"},
		Data:       map[string][]byte{"password": []byte(testPassword)},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(secret) })
	user := &mysqlv2alpha1.DatabaseUser{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: ref,
			BaseName:        baseName,
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
				SecretRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: secret.Name},
					Key:                  "password",
				},
			},
			DatabasePermissions: permissions,
		},
	}
	Expect(k8sClient.Create(ctx, user)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(user) })
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		g.Expect(user.Status.Username).To(HavePrefix(baseName + "-"))
		g.Expect(user.Status.Username).To(HaveLen(len(baseName) + 11))
	}, waitFor, pollEvery).Should(Succeed())
	return user
}

var _ = Describe("Generated names from baseName", func() {
	It("rejects neither, both, a baseName change, and switching forms", func(ctx SpecContext) {
		const namespace = "gen-admission"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")

		neither := &mysqlv2alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "neither"},
			Spec:       mysqlv2alpha1.DatabaseSpec{AdminConnection: refTo(admin)},
		}
		Expect(k8sClient.Create(ctx, neither)).ToNot(Succeed())

		both := &mysqlv2alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "both"},
			Spec:       mysqlv2alpha1.DatabaseSpec{AdminConnection: refTo(admin), Name: "explicit", BaseName: "orders"},
		}
		Expect(k8sClient.Create(ctx, both)).ToNot(Succeed())

		userNeither := &mysqlv2alpha1.DatabaseUser{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "user-neither"},
			Spec:       mysqlv2alpha1.DatabaseUserSpec{AdminConnection: refTo(admin)},
		}
		Expect(k8sClient.Create(ctx, userNeither)).ToNot(Succeed())

		// A generated Database: baseName is immutable and cannot become an
		// explicit name.
		database := createGeneratedDatabase(namespace, "orders", "orders", refTo(admin))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
		database.Spec.BaseName = "billing"
		Expect(k8sClient.Update(ctx, database)).ToNot(Succeed())
		database.Spec.BaseName, database.Spec.Name = "", "orders"
		Expect(k8sClient.Update(ctx, database)).ToNot(Succeed())
	}, NodeTimeout(60*time.Second))

	It("gives two Databases with the same baseName different names", func(ctx SpecContext) {
		createNamespace("gen-db-a")
		createNamespace("gen-db-b")
		adminA := createAdminConnection("gen-db-a", "server")
		adminB := createAdminConnection("gen-db-b", "server")
		server := serverDB()

		first := createGeneratedDatabase("gen-db-a", "orders", "orders", refTo(adminA))
		second := createGeneratedDatabase("gen-db-b", "orders", "orders", refTo(adminB))
		DeferCleanup(forgetOnServer, server, []string{first.Status.Name, second.Status.Name}, []string{})

		Expect(first.Status.Name).To(HavePrefix("orders-"))
		Expect(second.Status.Name).To(HavePrefix("orders-"))
		Expect(first.Status.Name).ToNot(Equal(second.Status.Name))
		Expect(databaseOnServer(server, first.Status.Name)).To(BeTrue())
		Expect(databaseOnServer(server, second.Status.Name)).To(BeTrue())

		configMap := outputConfigMap("gen-db-a", "orders")
		Expect(configMap.Data).To(HaveKeyWithValue("database", first.Status.Name))
	}, NodeTimeout(60*time.Second))

	It("keeps the generated name when the status is cleared", func(ctx SpecContext) {
		const namespace = "gen-stable"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		server := serverDB()
		database := createGeneratedDatabase(namespace, "orders", "orders", refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{database.Status.Name}, []string{})
		name := database.Status.Name

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
		database.Status.Name = ""
		Expect(k8sClient.Status().Update(ctx, database)).To(Succeed())
		trigger(database)

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
			g.Expect(database.Status.Name).To(Equal(name))
			g.Expect(database.Status.Message).To(Equal(messageInSync))
		}, waitFor, pollEvery).Should(Succeed())
		Expect(databaseOnServer(server, name)).To(BeTrue())
	}, NodeTimeout(60*time.Second))

	It("grants a generated user on a generated database", func(ctx SpecContext) {
		const namespace = "gen-grants"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		server := serverDB()
		database := createGeneratedDatabase(namespace, "orders", "orders", refTo(admin))
		user := createGeneratedUser(namespace, "app", "app", refTo(admin), allOn("orders"))
		DeferCleanup(forgetOnServer, server, []string{database.Status.Name}, []string{user.Status.Username})

		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		Expect(userOnServer(server, user.Status.Username)).To(BeTrue())
		Expect(grantPatterns(server, user.Status.Username)).To(ConsistOf(mysqlv2alpha1.DatabaseGrantPattern(database.Status.Name, false)))
	}, NodeTimeout(60*time.Second))

	It("drops a generated database on delete and retains one asked to", func(ctx SpecContext) {
		const namespace = "gen-delete"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		server := serverDB()

		dropped := createGeneratedDatabase(namespace, "dropped", "dropped", refTo(admin))
		name := dropped.Status.Name
		Expect(k8sClient.Delete(ctx, dropped)).To(Succeed())
		Eventually(func() bool {
			return !databaseOnServer(server, name)
		}, waitFor, pollEvery).Should(BeTrue())
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		retained := &mysqlv2alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "retained"},
			Spec: mysqlv2alpha1.DatabaseSpec{
				AdminConnection: refTo(admin), BaseName: "retained",
				ReclaimPolicy: &mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimRetain, Binding: mysqlv2alpha1.ReclaimRetain},
			},
		}
		Expect(k8sClient.Create(ctx, retained)).To(Succeed())
		waitForDatabase(retained, messageInSync)
		Expect(k8sClient.Delete(ctx, retained)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(retained), retained)
			return errors.IsNotFound(err)
		}, waitFor, pollEvery).Should(BeTrue())
		Expect(databaseOnServer(server, retained.Status.Name)).To(BeTrue())
		DeferCleanup(forgetOnServer, server, []string{retained.Status.Name}, []string{})
	}, NodeTimeout(60*time.Second))
})

// A generated name already taken by something the operator does not own is
// refused, and the existing object is left alone.
var _ = Describe("A generated name already taken", func() {
	It("refuses a Database whose generated name exists on the server", func() {
		server := serverDB()
		database := isolatedDatabase("gen-taken", "")
		database.Spec = mysqlv2alpha1.DatabaseSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
			BaseName:        "taken",
		}
		generated := mysqlv2alpha1.GeneratedDatabaseName("taken", string(database.UID))
		execSQL(server, "CREATE DATABASE `"+generated+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
		DeferCleanup(forgetOnServer, server, []string{generated}, []string{})

		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		fetched := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, fetched)).To(Succeed())
		Expect(fetched.Status.Name).To(Equal(generated))
		Expect(fetched.Status.Message).To(Equal("No permission to this database."))
		// The pre-existing database was neither dropped nor altered.
		var charset string
		Expect(server.Raw("SELECT DEFAULT_CHARACTER_SET_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?",
			generated).Scan(&charset).Error).To(Succeed())
		Expect(charset).To(Equal("utf8mb4"))
		var rows []orm.ManagedDatabase
		Expect(server.Where("database_name = ?", generated).Find(&rows).Error).To(Succeed())
		Expect(rows).To(BeEmpty())
	})

	It("refuses a DatabaseUser whose generated name exists on the server", func() {
		server := serverDB()
		user := isolatedUser("gen-taken-user")
		user.UID = types.UID("user-gen-taken")
		user.Name = "gen-taken-user"
		user.Spec = mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
			BaseName:        "taken",
			Authentication:  generatedPassword("gen-taken-user"),
		}
		user.Status = mysqlv2alpha1.DatabaseUserStatus{}
		generated := mysqlv2alpha1.GeneratedUsername("taken", string(user.UID))
		execSQL(server, "CREATE USER '"+mysqlv2alpha1.Escape(generated)+"'@'%' IDENTIFIED BY 'keep-me'")
		DeferCleanup(forgetOnServer, server, []string{}, []string{generated})

		cluster := newIsolatedCluster(user)
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())
		fetched := &mysqlv2alpha1.DatabaseUser{}
		Expect(cluster.client.Get(ctx, requestFor(user).NamespacedName, fetched)).To(Succeed())
		// The taken account is not claimed: no status name is set and the
		// account is left alone.
		Expect(fetched.Status.Username).To(BeEmpty())
		Expect(fetched.Status.Message).To(Equal("Invalid username specified."))
		Expect(userOnServer(server, generated)).To(BeTrue())
		var rows []orm.ManagedUser
		Expect(server.Where("username = ?", generated).Find(&rows).Error).To(Succeed())
		Expect(rows).To(BeEmpty())
	})
})
