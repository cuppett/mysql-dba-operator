package controller

// spec.authentication.plugin, with and without a password, on whichever server
// the suite runs against.

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

const pluginUser = "plugged"

// passwordPlugins are plugins of the server which the Go driver can log in with.
// The first is one the server has without installing anything.
func passwordPlugins(server *gorm.DB) []string {
	GinkgoHelper()
	if !strings.Contains(serverVersion(server), "MariaDB") {
		return []string{"caching_sha2_password", "sha256_password"}
	}
	plugins := []string{"mysql_native_password"}
	// Not every release has parsec.
	for _, plugin := range []string{"ed25519", "parsec"} {
		if server.Exec("INSTALL SONAME 'auth_"+plugin+"'").Error == nil {
			DeferCleanup(execSQL, server, "UNINSTALL SONAME 'auth_"+plugin+"'")
			plugins = append(plugins, plugin)
		}
	}
	Expect(plugins).To(ContainElement("ed25519"))
	return plugins
}

// passwordlessPlugins are two plugins of the server which check no password it
// holds, installed for the spec where it does not have them.
func passwordlessPlugins(server *gorm.DB) []string {
	GinkgoHelper()
	install := func(statement string, remove string) {
		if server.Exec(statement).Error == nil {
			DeferCleanup(execSQL, server, remove)
		}
	}
	if strings.Contains(serverVersion(server), "MariaDB") {
		// unix_socket is built in.
		install("INSTALL SONAME 'auth_pam'", "UNINSTALL SONAME 'auth_pam'")
		return []string{"unix_socket", "pam"}
	}
	install("INSTALL PLUGIN auth_socket SONAME 'auth_socket.so'", "UNINSTALL PLUGIN auth_socket")
	install("INSTALL PLUGIN mysql_no_login SONAME 'mysql_no_login.so'", "UNINSTALL PLUGIN mysql_no_login")
	return []string{"auth_socket", "mysql_no_login"}
}

// pluginOnServer is the server's plugin column for the user.
func pluginOnServer(server *gorm.DB) string {
	GinkgoHelper()
	user, err := orm.UserExists(server, pluginUser, "%")
	Expect(err).ToNot(HaveOccurred())
	Expect(user).ToNot(BeNil())
	return user.Plugin
}

// alterations counts the ALTER USER statements run on the cluster's connection.
func alterations(cluster *isolatedCluster) *int {
	GinkgoHelper()
	count := 0
	Expect(cluster.db.Callback().Raw().After("gorm:raw").Register("test:count", func(tx *gorm.DB) {
		if startsWith(tx.Statement, "ALTER USER") {
			count++
		}
	})).To(Succeed())
	return &count
}

// pluggedUser is a cluster with a user asking for the plugin, with a password
// unless it is empty.
func pluggedUser(server *gorm.DB, plugin string, password string) (
	*isolatedCluster, *mysqlv2alpha1.DatabaseUser, *v1.Secret) {

	GinkgoHelper()
	forgetOnServer(server, []string{}, []string{pluginUser})
	user := isolatedUser(pluginUser)
	objects := []client.Object{user}
	var secret *v1.Secret
	if password != "" {
		user, secret = isolatedUserWithPassword(pluginUser, password)
		objects = []client.Object{user, secret}
	} else {
		user.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{}
	}
	user.Spec.Authentication.Plugin = plugin
	cluster := newIsolatedCluster(objects...)
	DeferCleanup(forgetOnServer, server, []string{}, []string{pluginUser})
	return cluster, user, secret
}

func changePlugin(cluster *isolatedCluster, user *mysqlv2alpha1.DatabaseUser, plugin string) {
	GinkgoHelper()
	cluster.fetch(user).Spec.Authentication.Plugin = plugin
	Expect(cluster.client.Update(ctx, user)).To(Succeed())
}

// expectPlugin checks that the account and the status have the plugin, and that
// a later pass leaves the account alone.
func expectPlugin(cluster *isolatedCluster, server *gorm.DB, user *mysqlv2alpha1.DatabaseUser, plugin string) {
	GinkgoHelper()
	Expect(pluginOnServer(server)).To(Equal(plugin))
	Expect(cluster.fetch(user).Status.Authentication.Plugin).To(Equal(plugin))

	altered := alterations(cluster)
	for range 2 {
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(cluster.fetch(user).Status.Authentication.Plugin).To(Equal(plugin))
	}
	Expect(*altered).To(BeZero(), "an unchanged user was altered")
	Expect(cluster.db.Callback().Raw().Remove("test:count")).To(Succeed())
}

var _ = Describe("An authentication plugin", func() {

	It("can be given with a password, which can then be changed", func() {
		server := serverDB()
		for _, plugin := range passwordPlugins(server) {
			By(plugin)
			cluster, user, secret := pluggedUser(server, plugin, testPassword)

			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(canLogIn(pluginUser, testPassword)).To(Succeed())
			expectPlugin(cluster, server, user, plugin)

			changed := "Changed-" + testPassword
			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			secret.Data["password"] = []byte(changed)
			Expect(cluster.client.Update(ctx, secret)).To(Succeed())

			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(canLogIn(pluginUser, changed)).To(Succeed())
			Expect(canLogIn(pluginUser, testPassword)).ToNot(Succeed())
			expectPlugin(cluster, server, user, plugin)
		}
	})

	It("can be changed on its own, keeping the password", func() {
		server := serverDB()
		plugins := passwordPlugins(server)
		cluster, user, _ := pluggedUser(server, plugins[0], testPassword)
		Expect(cluster.reconcile(user)).To(Succeed())

		// Through each of the others and back to the first.
		for _, plugin := range append(plugins[1:], plugins[0]) {
			By(plugin)
			changePlugin(cluster, user, plugin)
			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(canLogIn(pluginUser, testPassword)).To(Succeed())
			expectPlugin(cluster, server, user, plugin)
		}
	})

	It("can be given and changed without a password", func() {
		server := serverDB()
		plugins := passwordlessPlugins(server)
		cluster, user, _ := pluggedUser(server, plugins[0], "")
		Expect(cluster.reconcile(user)).To(Succeed())
		expectPlugin(cluster, server, user, plugins[0])

		changePlugin(cluster, user, plugins[1])
		Expect(cluster.reconcile(user)).To(Succeed())
		expectPlugin(cluster, server, user, plugins[1])
	})

	It("is reported by the server's name for it, however it was written", func() {
		server := serverDB()
		plugin := passwordPlugins(server)[0]
		cluster, user, _ := pluggedUser(server, strings.ToUpper(plugin), testPassword)

		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(canLogIn(pluginUser, testPassword)).To(Succeed())
		expectPlugin(cluster, server, user, plugin)
	})

	It("is reported when the server chose it", func() {
		server := serverDB()
		cluster, user, _ := pluggedUser(server, "", testPassword)

		Expect(cluster.reconcile(user)).To(Succeed())
		expectPlugin(cluster, server, user, pluginOnServer(server))
	})

	It("does not put the password in the log when the server quotes the statement", func() {
		output := captureOutput()
		server := serverDB()
		cluster, user, _ := pluggedUser(server, passwordPlugins(server)[0], firstPassword)
		logged := &bytes.Buffer{}
		log := operatorLogger(logged, mostVerbose)
		cluster.users.Log = log
		quoteBack(cluster.db)

		err := cluster.reconcile(user)
		var serverError *mysql.MySQLError
		Expect(errors.As(err, &serverError)).To(BeTrue(), "%v", err)
		log.Error(err, "Reconciler error")

		expectWithout([]string{firstPassword}, map[string]string{
			"log":            logged.String(),
			"output":         output(),
			"returned error": fmt.Sprintf("%v\n%+v", err, err),
			"status":         statusOf(cluster, user),
		})
		Expect(logged.String()).To(ContainSubstring(fmt.Sprintf("Error %d", serverError.Number)))
	})

	It("does not put the authentication string in the status with the grants", func() {
		output := captureOutput()
		server := serverDB()
		plugins := passwordPlugins(server)
		cluster, user, _ := pluggedUser(server, plugins[1], firstPassword)
		logged := &bytes.Buffer{}
		cluster.users.Log = operatorLogger(logged, mostVerbose)
		Expect(cluster.reconcile(user)).To(Succeed())

		// With a role, MariaDB no longer prints the account's own line first.
		execSQL(server, "CREATE ROLE plugged_role")
		DeferCleanup(execSQL, server, "DROP ROLE plugged_role")
		execSQL(server, "GRANT plugged_role TO '"+pluginUser+"'@'%'")
		execSQL(server, "GRANT PROCESS ON *.* TO '"+pluginUser+"'@'%'")
		Expect(cluster.reconcile(user)).To(Succeed())

		var stored string
		Expect(server.Raw("SELECT authentication_string FROM mysql.user WHERE User = ?", pluginUser).
			Scan(&stored).Error).To(Succeed())
		Expect(stored).ToNot(BeEmpty())

		Expect(cluster.fetch(user).Status.Grants).ToNot(BeEmpty())
		expectWithout([]string{firstPassword, stored}, map[string]string{
			"log":    logged.String(),
			"output": output(),
			"status": statusOf(cluster, user),
		})
	})
})
