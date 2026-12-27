package controller

// An account is made only with a way to authenticate: a password, or a plugin
// which needs none held by the server.

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const bareUser = "unauthenticated"

// authenticationMissing checks that the user reports it has no way to
// authenticate, and returns the condition's message.
func authenticationMissing(cluster *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) string {
	GinkgoHelper()
	status := cluster.fetch(user).Status
	condition := meta.FindStatusCondition(status.Conditions, mysqlv2alpha1.DatabaseUserValid)
	Expect(condition).ToNot(BeNil())
	Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	Expect(condition.Reason).To(Equal(mysqlv2alpha1.DatabaseUserReasonAuthenticationMissing))
	Expect(status.Message).To(Equal(messageAuthenticationMissing))
	return condition.Message
}

// canCreateWith reports whether the server makes an account naming the plugin
// alone, and leaves it there.
func canCreateWith(server *gorm.DB, plugin string) bool {
	GinkgoHelper()
	forgetOnServer(server, []string{}, []string{bareUser})
	DeferCleanup(forgetOnServer, server, []string{}, []string{bareUser})
	return server.Exec("CREATE USER '"+bareUser+"' IDENTIFIED WITH '"+plugin+"'").Error == nil
}

var _ = Describe("An account without a way to authenticate", func() {

	// What the rule is for.
	It("would take a login with no password, as a plain CREATE USER leaves it", func() {
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{bareUser})
		execSQL(server, "CREATE USER '"+bareUser+"'")
		Expect(canLogIn(bareUser, "")).To(Succeed())
	})

	DescribeTable("is not made, until the spec gives one",
		func(authentication func(server *gorm.DB) *mysqlv2alpha1.DatabaseUserAuthentication, says string) {
			server := serverDB()
			DeferCleanup(forgetOnServer, server, []string{}, []string{bareUser})
			user := isolatedUser(bareUser)
			user.Spec.Authentication = authentication(server)
			user.Status.Username = ""
			cluster := newIsolatedCluster(user)

			for range 3 {
				Expect(cluster.reconcile(user)).To(Succeed())
			}

			Expect(userOnServer(server, bareUser)).To(BeFalse())
			Expect(authenticationMissing(cluster, user)).To(ContainSubstring(says))

			if cluster.fetch(user).Spec.Authentication == nil {
				user.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{}
			}
			user.Spec.Authentication.SecretRef = generatedPassword(bareUser).SecretRef
			Expect(cluster.client.Update(ctx, user)).To(Succeed())
			Expect(cluster.reconcile(user)).To(Succeed())

			secret := &v1.Secret{}
			Expect(cluster.client.Get(ctx, requestFor(user).NamespacedName, secret)).To(Succeed())
			Expect(canLogIn(bareUser, string(secret.Data["password"]))).To(Succeed())
			Expect(canLogIn(bareUser, "")).ToNot(Succeed())
			status := cluster.fetch(user).Status
			Expect(meta.FindStatusCondition(status.Conditions, mysqlv2alpha1.DatabaseUserValid)).To(BeNil())
			Expect(status.Message).To(Equal("Created user"))
		},
		Entry("with no authentication",
			func(*gorm.DB) *mysqlv2alpha1.DatabaseUserAuthentication { return nil },
			"spec.authentication.secretRef"),
		Entry("with neither secretRef nor plugin",
			func(*gorm.DB) *mysqlv2alpha1.DatabaseUserAuthentication {
				return &mysqlv2alpha1.DatabaseUserAuthentication{Generate: &mysqlv2alpha1.PasswordGenerate{}}
			}, "spec.authentication.secretRef"),
		Entry("with a password plugin alone",
			func(server *gorm.DB) *mysqlv2alpha1.DatabaseUserAuthentication {
				return &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: passwordPlugins(server)[0]}
			}, "needs a password"),
		Entry("with a password plugin written otherwise",
			func(server *gorm.DB) *mysqlv2alpha1.DatabaseUserAuthentication {
				return &mysqlv2alpha1.DatabaseUserAuthentication{
					Plugin: strings.ToUpper(passwordPlugins(server)[0])}
			}, "needs a password"),
	)

	// Holds the list to what this server does.
	It("is refused for every plugin of the server which would leave one", func() {
		server := serverDB()
		var listed []string
		view := "information_schema.PLUGINS"
		if strings.Contains(serverVersion(server), "MariaDB") {
			view = "information_schema.ALL_PLUGINS"
		}
		Expect(server.Raw("SELECT PLUGIN_NAME FROM " + view + " WHERE PLUGIN_TYPE = 'AUTHENTICATION'").
			Scan(&listed).Error).To(Succeed())
		// Install what can be.
		passwordless := passwordlessPlugins(server)
		listed = append(listed, passwordPlugins(server)...)
		listed = append(listed, passwordless...)

		open := []string{}
		for _, plugin := range listed {
			if !canCreateWith(server, plugin) {
				continue
			}
			if canLogIn(bareUser, "") == nil {
				open = append(open, plugin)
			}
		}
		Expect(open).ToNot(BeEmpty())
		for _, plugin := range open {
			Expect(serverPasswordPlugins.Has(strings.ToLower(plugin))).To(BeTrue(),
				"%s takes a login with no password and is allowed without secretRef", plugin)
		}
		for _, plugin := range passwordless {
			Expect(missingAuthentication(&mysqlv2alpha1.DatabaseUser{Spec: mysqlv2alpha1.DatabaseUserSpec{
				Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: plugin},
			}})).To(BeNil(), plugin)
		}
		Expect(missingAuthentication(&mysqlv2alpha1.DatabaseUser{Spec: mysqlv2alpha1.DatabaseUserSpec{
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: "a_plugin_of_someone"},
		}})).To(BeNil())
	})

	Describe("that already exists", func() {

		It("is left as it is, with its grants kept, and not made again", func() {
			server := serverDB()
			database := isolatedDatabase("kept-db", "unauth_kept")
			user := isolatedUser(bareUser, allOn(database.Name))
			cluster := newIsolatedCluster(database, user)
			DeferCleanup(forgetOnServer, server, []string{"unauth_kept"}, []string{bareUser})
			Expect(cluster.reconcile(database)).To(Succeed())
			Expect(cluster.reconcile(user)).To(Succeed())
			secret := &v1.Secret{}
			Expect(cluster.client.Get(ctx, requestFor(user).NamespacedName, secret)).To(Succeed())
			password := string(secret.Data["password"])
			Expect(canLogIn(bareUser, password)).To(Succeed())
			altered := alterations(cluster)

			cluster.fetch(user).Spec.Authentication = nil
			Expect(cluster.client.Update(ctx, user)).To(Succeed())
			execSQL(server, "GRANT SELECT ON `unlisted`.* TO '"+bareUser+"'")
			for range 3 {
				Expect(cluster.reconcile(user)).To(Succeed())
			}

			Expect(*altered).To(BeZero())
			Expect(canLogIn(bareUser, password)).To(Succeed())
			Expect(grantPatterns(server, bareUser)).To(ConsistOf(`unauth\_kept`))
			authenticationMissing(cluster, user)

			execSQL(server, "DROP USER '"+bareUser+"'")
			for range 2 {
				Expect(cluster.reconcile(user)).To(Succeed())
			}
			Expect(userOnServer(server, bareUser)).To(BeFalse())
		})

		It("keeps its password when only a password plugin is named", func() {
			server := serverDB()
			user, secret := isolatedUserWithPassword(bareUser, testPassword)
			cluster := newIsolatedCluster(user, secret)
			DeferCleanup(forgetOnServer, server, []string{}, []string{bareUser})
			Expect(cluster.reconcile(user)).To(Succeed())
			plugins := passwordPlugins(server)

			cluster.fetch(user).Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: plugins[1]}
			Expect(cluster.client.Update(ctx, user)).To(Succeed())
			altered := alterations(cluster)
			for range 2 {
				Expect(cluster.reconcile(user)).To(Succeed())
			}

			Expect(*altered).To(BeZero())
			Expect(canLogIn(bareUser, testPassword)).To(Succeed())
			Expect(canLogIn(bareUser, "")).ToNot(Succeed())
			authenticationMissing(cluster, user)
		})
	})
})
