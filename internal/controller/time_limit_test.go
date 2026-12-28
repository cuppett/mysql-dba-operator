package controller

// Everything asked of a server has a time limit.

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// ownSettings picks out what the connection itself sends as it opens.
func ownSettings(statement string) bool {
	return strings.HasPrefix(statement, "SET ") || strings.HasPrefix(statement, "SELECT @@")
}

// servedBesides starts a manager with a Database on a server which goes quiet,
// and returns how long a Database on a healthy server then takes, giving up
// after a minute.
func servedBesides(namespace string, setup managerSetup, establish bool,
	quiet func(string) (unanswered, bool)) time.Duration {

	GinkgoHelper()
	cluster := onSeparateCluster()
	server := serverDB()
	createNamespace(namespace)
	setup.adminNamespace = namespace
	cluster.start(setup)
	healthy := createAdminConnection(namespace, "healthy")
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(healthy), healthy)).To(Succeed())
		g.Expect(healthy.Status.ServerVersion).ToNot(BeEmpty())
	}, waitFor, pollEvery).Should(Succeed())

	// Closed before the manager stops, and before anything is cleaned up.
	proxy := startQuietProxy()
	if !establish {
		proxy.goQuiet(quiet)
	}
	silent := &mysqlv2alpha1.AdminConnection{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "goes-quiet"},
		Spec:       mysqlv2alpha1.AdminConnectionSpec{Host: "localhost", Port: proxy.port()},
	}
	Expect(k8sClient.Create(ctx, silent)).To(Succeed())
	DeferCleanup(deleteAndWait, silent)
	name := strings.ReplaceAll(namespace, "-", "_")
	DeferCleanup(forgetOnServer, server, []string{name + "_stuck", name + "_served"}, []string{})
	if establish {
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(silent), silent)).To(Succeed())
			g.Expect(silent.Status.ServerVersion).ToNot(BeEmpty())
		}, waitFor, pollEvery).Should(Succeed())
		letTheManagerSee()
		proxy.goQuiet(quiet)
	}
	newDatabase(namespace, "stuck", name+"_stuck", refTo(silent))
	// Releases whatever still waits, so that the rest can be cleaned up. A
	// Database on a server which is gone is let go of with its AdminConnection.
	DeferCleanup(deleteAndWait, silent)
	DeferCleanup(proxy.close)
	letTheManagerSee()

	started := time.Now()
	database := newDatabase(namespace, "served", name+"_served", refTo(healthy))
	for time.Since(started) < time.Minute {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
		if database.Status.Message == messageInSync {
			break
		}
		time.Sleep(pollEvery)
	}
	return time.Since(started)
}

// short limits, so that a spec need not wait for the operator's own. An attempt
// is made again as soon as it is asked for.
var short = orm.ConnectionLimits{
	Connect: 2 * time.Second, Statement: time.Second, LongStatement: time.Second,
	FailureHold: time.Millisecond,
}

// quietAt picks out the first statement to hold the fragment, to meet the fate
// given, and leaves the rest of the session alone.
func quietAt(fragment string, fate unanswered) func(string) (unanswered, bool) {
	picked := false
	return func(statement string) (unanswered, bool) {
		if picked || !strings.Contains(statement, fragment) {
			return 0, false
		}
		picked = true
		return fate, true
	}
}

// behind is an isolated cluster whose AdminConnection goes by way of a proxy.
type behind struct {
	*isolatedCluster
	proxy  *quietProxy
	server *gorm.DB
}

func behindProxy(limits orm.ConnectionLimits, objects ...client.Object) *behind {
	GinkgoHelper()
	c := &behind{isolatedCluster: newIsolatedCluster(objects...), server: serverDB()}
	c.proxy = startQuietProxy()
	changeAdminConnection(c.isolatedCluster, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
		spec.Host, spec.Port = "127.0.0.1", c.proxy.port()
	})
	c.users.Limits, c.databases.Limits = limits, limits
	return c
}

// settle reconciles until a pass goes through, and then once more, as the queue
// and the events would.
func (c *behind) settle(object client.Object) {
	GinkgoHelper()
	Eventually(func() error { return c.reconcile(object) }, waitFor, pollEvery).Should(Succeed())
	for range 2 {
		Expect(c.reconcile(object)).To(Succeed())
	}
}

// timesOut reconciles with the statement going unanswered, and expects the pass
// to give up on it.
func (c *behind) timesOut(object client.Object, fragment string, fate unanswered) {
	GinkgoHelper()
	c.proxy.goQuiet(quietAt(fragment, fate))
	Eventually(func() error { return c.reconcile(object) }, waitFor, pollEvery).
		Should(MatchError(orm.ErrUnanswered))
}

var fates = []TableEntry{
	Entry("and it was carried out", runAtOnce, false),
	Entry("and it is carried out before the next pass", runLater, false),
	Entry("and it is still running as the next pass tries again", runLater, true),
	Entry("and it never reached the server", neverRun, false),
}

// resume lets the server answer again. With overtaken, a statement held back is
// carried out only as the next one of the same kind arrives.
func (c *behind) resume(fragment string, overtaken bool) {
	GinkgoHelper()
	if !overtaken {
		c.proxy.recover()
		return
	}
	c.proxy.goQuiet(func(statement string) (unanswered, bool) {
		return runHeldFirst, strings.Contains(statement, fragment)
	})
}

var _ = Describe("A server that goes quiet", func() {

	It("does not hold up another server while a connection is being set up", func() {
		took := servedBesides("quiet-setup", managerSetup{limits: short}, false,
			func(statement string) (unanswered, bool) { return neverRun, !ownSettings(statement) })
		AddReportEntry("served after", took.String())
		Expect(took).To(BeNumerically("<", 30*time.Second))
	})

	It("does not hold up another server during a later statement", func() {
		took := servedBesides("quiet-later", managerSetup{limits: short}, true,
			func(statement string) (unanswered, bool) {
				return neverRun, strings.Contains(statement, "SCHEMATA")
			})
		AddReportEntry("served after", took.String())
		Expect(took).To(BeNumerically("<", 30*time.Second))
	})

	DescribeTable("leaves a database creation to be finished",
		func(fate unanswered, overtaken bool) {
			database := isolatedDatabase("late-made", "late_made")
			c := behindProxy(short, database)
			DeferCleanup(forgetOnServer, c.server, []string{"late_made"}, []string{})
			c.timesOut(database, "CREATE DATABASE `", fate)
			Expect(c.fetchDatabase(database).Status.CreationTime).To(BeNil())

			c.resume("CREATE DATABASE `", overtaken)
			c.settle(database)

			Expect(databaseOnServer(c.server, "late_made")).To(BeTrue())
			Expect(c.fetchDatabase(database).Status.Message).To(Equal(messageInSync))
			Expect(c.adminConnection.DatabaseRecorded(c.server, testClusterID, database)).To(BeTrue())
		},
		fates)

	DescribeTable("leaves a user creation to be finished",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-user-made", testPassword)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-user-made"})
			c.timesOut(user, "CREATE USER", fate)
			Expect(c.fetch(user).Status.AuthenticationResourceVersion).To(BeEmpty())

			c.resume("CREATE USER", overtaken)
			c.settle(user)

			Expect(canLogIn("late-user-made", testPassword)).To(Succeed())
			Expect(c.adminConnection.UserRecorded(c.server, testClusterID, user, "late-user-made")).To(BeTrue())
		},
		fates)

	DescribeTable("leaves a rename to be finished",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-from", testPassword)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-from", "late-to"})
			c.settle(user)
			c.rename(user, "late-to")
			c.timesOut(user, "RENAME USER", fate)
			Expect(c.fetch(user).Status.Username).To(Equal("late-from"))

			c.resume("RENAME USER", overtaken)
			c.settle(user)

			Expect(userOnServer(c.server, "late-from")).To(BeFalse())
			Expect(canLogIn("late-to", testPassword)).To(Succeed())
			Expect(c.fetch(user).Status.Username).To(Equal("late-to"))
			Expect(userLedgerRows(c.server, user)).To(Equal(map[string]string{string(user.UID): "late-to"}))
		},
		fates)

	DescribeTable("leaves a password change to be finished",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-password", firstValue)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-password"})
			c.settle(user)
			applied := c.fetch(user).Status.AuthenticationResourceVersion
			Expect(c.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			secret.Data["password"] = []byte(secondValue)
			Expect(c.client.Update(ctx, secret)).To(Succeed())
			Expect(applied).ToNot(BeEmpty())
			c.timesOut(user, "ALTER USER", fate)
			// Neither password is known to be the account's.
			Expect(c.fetch(user).Status.AuthenticationResourceVersion).To(BeEmpty())

			c.resume("ALTER USER", overtaken)
			c.settle(user)

			Expect(canLogIn("late-password", secondValue)).To(Succeed())
			Expect(canLogIn("late-password", firstValue)).ToNot(Succeed())
			Expect(c.fetch(user).Status.AuthenticationResourceVersion).To(Equal(secret.ResourceVersion))
		},
		fates)

	DescribeTable("applies the spec again when it changes back during a password change",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-returned", firstValue)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-returned"})
			c.settle(user)
			Expect(c.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			secret.Data["other"] = []byte(secondValue)
			Expect(c.client.Update(ctx, secret)).To(Succeed())
			c.settle(user)
			c.useKey(user, "other")
			c.timesOut(user, "ALTER USER", fate)
			c.useKey(user, "password")

			c.resume("ALTER USER", overtaken)
			c.settle(user)

			c.proxy.recover()
			Expect(canLogIn("late-returned", firstValue)).To(Succeed())
			Expect(canLogIn("late-returned", secondValue)).ToNot(Succeed())
		},
		fates)

	// The option is one of required, none, or "" for no tlsOptions at all. ended
	// is mysql.user's ssl_type once the option is back as it began.
	for _, change := range []struct{ name, began, changed, ended string }{
		{"from required to none", mysqlv2alpha1.TlsRequired, mysqlv2alpha1.TlsNone, "ANY"},
		{"removed", mysqlv2alpha1.TlsRequired, "", "ANY"},
		{"added", "", mysqlv2alpha1.TlsRequired, ""},
	} {
		DescribeTable("applies the TLS option again when it changes back, having been "+change.name,
			func(fate unanswered, overtaken bool) {
				user, secret := isolatedUserWithPassword("late-tls", testPassword)
				user.Spec.TlsOptions = tlsOptions(change.began)
				c := behindProxy(short, user, secret)
				DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-tls"})
				c.settle(user)
				c.requireTLS(user, change.changed)
				c.timesOut(user, "ALTER USER", fate)
				// Neither is known to be what the account requires.
				Expect(meta.IsStatusConditionTrue(c.fetch(user).Status.Conditions,
					mysqlv2alpha1.DatabaseUserTLSUnconfirmed)).To(BeTrue())
				c.requireTLS(user, change.began)

				c.resume("ALTER USER", overtaken)
				c.settle(user)

				c.proxy.recover()
				Expect(sslType(c.server, "late-tls")).To(Equal(change.ended))
				Expect(c.fetch(user).Status.TlsOptions).To(Equal(tlsOptions(change.began)))
				Expect(meta.FindStatusCondition(c.fetch(user).Status.Conditions,
					mysqlv2alpha1.DatabaseUserTLSUnconfirmed)).To(BeNil())
			},
			fates)
	}

	DescribeTable("keeps the old name when a rename is taken back",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-kept", testPassword)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-kept", "late-unwanted"})
			c.settle(user)
			c.rename(user, "late-unwanted")
			c.timesOut(user, "RENAME USER", fate)
			c.rename(user, "late-kept")

			c.resume("RENAME USER", overtaken)
			c.settle(user)

			c.proxy.recover()
			Expect(userOnServer(c.server, "late-unwanted")).To(BeFalse())
			Expect(canLogIn("late-kept", testPassword)).To(Succeed())
			Expect(c.fetch(user).Status.Username).To(Equal("late-kept"))
			Expect(userLedgerRows(c.server, user)).To(Equal(map[string]string{string(user.UID): "late-kept"}))
		},
		fates)

	DescribeTable("leaves a database drop to be finished",
		func(fate unanswered, overtaken bool) {
			database := isolatedDatabase("late-dropped", "late_dropped")
			c := behindProxy(short, database)
			DeferCleanup(forgetOnServer, c.server, []string{"late_dropped"}, []string{})
			c.settle(database)
			c.deleteResource(c.fetchDatabase(database))
			c.timesOut(database, "DROP DATABASE", fate)
			Expect(c.gone(database)).To(BeFalse())

			c.resume("DROP DATABASE", overtaken)
			Eventually(func() error { return c.reconcile(database) }, waitFor, pollEvery).Should(Succeed())

			Expect(c.gone(database)).To(BeTrue())
			Expect(databaseOnServer(c.server, "late_dropped")).To(BeFalse())
		},
		fates)

	DescribeTable("leaves a user drop to be finished",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-removed", testPassword)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-removed"})
			c.settle(user)
			c.deleteResource(c.fetch(user))
			c.timesOut(user, "DROP USER", fate)
			Expect(c.gone(user)).To(BeFalse())

			c.resume("DROP USER", overtaken)
			Eventually(func() error { return c.reconcile(user) }, waitFor, pollEvery).Should(Succeed())

			Expect(c.gone(user)).To(BeTrue())
			Expect(userOnServer(c.server, "late-removed")).To(BeFalse())
		},
		fates)

	// The statement is ahead of the drop on the server, which takes account
	// statements in turn.
	It("leaves no database behind when deleted while its creation is still running", func() {
		database := isolatedDatabase("late-gone", "late_gone")
		c := behindProxy(short, database)
		DeferCleanup(forgetOnServer, c.server, []string{"late_gone"}, []string{})
		c.timesOut(database, "CREATE DATABASE `", runLater)
		c.deleteResource(c.fetchDatabase(database))

		c.resume("DROP DATABASE", true)
		Eventually(func() error { return c.reconcile(database) }, waitFor, pollEvery).Should(Succeed())

		Expect(c.gone(database)).To(BeTrue())
		// Nothing held is left to make it afterwards.
		c.proxy.recover()
		Expect(databaseOnServer(c.server, "late_gone")).To(BeFalse())
	})

	It("leaves no account behind when deleted while its creation is still running", func() {
		user, secret := isolatedUserWithPassword("late-gone-user", testPassword)
		c := behindProxy(short, user, secret)
		DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-gone-user"})
		c.timesOut(user, "CREATE USER", runLater)
		c.deleteResource(c.fetch(user))

		c.resume("DROP USER", true)
		Eventually(func() error { return c.reconcile(user) }, waitFor, pollEvery).Should(Succeed())

		Expect(c.gone(user)).To(BeTrue())
		c.proxy.recover()
		Expect(userOnServer(c.server, "late-gone-user")).To(BeFalse())
	})

	// The status never came to name the account, so only the note says that there
	// is one, or is about to be.
	DescribeTable("leaves no account behind when deleted with no name in the status",
		func(fate unanswered, overtaken bool) {
			user, secret := isolatedUserWithPassword("late-unnamed", testPassword)
			c := behindProxy(short, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{}, []string{"late-unnamed"})
			c.timesOut(user, "CREATE USER", fate)
			c.fetch(user).Status.Username = ""
			Expect(c.client.Status().Update(ctx, user)).To(Succeed())
			c.deleteResource(c.fetch(user))

			c.resume("DROP USER", overtaken)
			Eventually(func() error { return c.reconcile(user) }, waitFor, pollEvery).Should(Succeed())

			Expect(c.gone(user)).To(BeTrue())
			// Nothing held is left to make it afterwards.
			c.proxy.recover()
			Expect(userOnServer(c.server, "late-unnamed")).To(BeFalse())
			Expect(userLedgerRows(c.server, user)).To(BeEmpty())
		},
		fates)

	DescribeTable("leaves neither name's account behind when deleted during a rename",
		func(fate unanswered, overtaken bool) {
			database := isolatedDatabase("late-moved-db", "late_moved")
			user, secret := isolatedUserWithPassword("late-old", testPassword, allOn(database.Name))
			c := behindProxy(short, database, user, secret)
			DeferCleanup(forgetOnServer, c.server, []string{"late_moved"}, []string{"late-old", "late-new"})
			c.settle(database)
			c.settle(user)
			c.rename(user, "late-new")
			c.timesOut(user, "RENAME USER", fate)
			c.deleteResource(c.fetch(user))

			c.resume("DROP USER", overtaken)
			Eventually(func() error { return c.reconcile(user) }, waitFor, pollEvery).Should(Succeed())

			Expect(c.gone(user)).To(BeTrue())
			c.proxy.recover()
			Expect(userOnServer(c.server, "late-old")).To(BeFalse())
			Expect(userOnServer(c.server, "late-new")).To(BeFalse())
		},
		fates)
})

// patient limits tell the two statement limits apart, and remember a server
// which did not answer for as long as a spec runs.
var patient = orm.ConnectionLimits{
	Connect: 10 * time.Second, Statement: time.Second, LongStatement: 10 * time.Second,
	FailureHold: time.Hour,
}

// connection asks for the pool of the AdminConnection, as a reconciler does.
func (c *behind) connection(within context.Context) (*gorm.DB, error) {
	GinkgoHelper()
	adminConnection := &mysqlv2alpha1.AdminConnection{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(c.adminConnection), adminConnection)).To(Succeed())
	return adminConnection.GetDatabaseConnectionWithin(within, c.client, testClusterID, c.databases.Connections, patient)
}

// inTransaction runs the two statements as one transaction.
func inTransaction(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DO 1").Error; err != nil {
			return err
		}
		return tx.Exec("DO 2").Error
	})
}

var _ = Describe("Everything asked of a server", func() {

	// failsFast expects the next to want the server not to wait for it again.
	failsFast := func(c *behind) {
		GinkgoHelper()
		started := time.Now()
		_, err := c.connection(ctx)
		Expect(err).To(MatchError(orm.ErrUnanswered))
		Expect(time.Since(started)).To(BeNumerically("<", time.Second))
	}

	DescribeTable("is given up on",
		func(fragment string, send func(db *gorm.DB) error) {
			c := behindProxy(patient)
			db, err := c.connection(ctx)
			Expect(err).ToNot(HaveOccurred())
			c.proxy.goQuiet(quietAt(fragment, neverRun))

			started := time.Now()
			Expect(send(db)).To(MatchError(orm.ErrUnanswered))
			Expect(time.Since(started)).To(BeNumerically("<", 5*time.Second))
			failsFast(c)
		},
		Entry("a statement", "DO 1", func(db *gorm.DB) error { return db.Exec("DO 1").Error }),
		Entry("preparing a statement", "DO ?", func(db *gorm.DB) error { return db.Exec("DO ?", 1).Error }),
		Entry("running a prepared statement", "EXECUTE PREPARED",
			func(db *gorm.DB) error { return db.Exec("DO ?", 1).Error }),
		Entry("a query", "SELECT 1", func(db *gorm.DB) error {
			var one int
			return db.Raw("SELECT 1").Scan(&one).Error
		}),
		Entry("a query gorm builds", "managed_users", func(db *gorm.DB) error {
			return db.Find(&[]orm.ManagedUser{}).Error
		}),
		Entry("the start of a transaction", "START TRANSACTION", inTransaction),
		Entry("a statement in a transaction", "DO 2", inTransaction),
		Entry("the end of a transaction", "COMMIT", inTransaction),
	)

	It("is given up on while its rows are being read", func() {
		c := behindProxy(patient)
		db, err := c.connection(ctx)
		Expect(err).ToNot(HaveOccurred())
		c.proxy.goQuiet(quietAt("REPEAT", cutShort))

		started := time.Now()
		var rows []string
		Expect(db.Raw("SELECT REPEAT('a', 100000)").Scan(&rows).Error).To(HaveOccurred())
		Expect(time.Since(started)).To(BeNumerically("<", 5*time.Second))
		failsFast(c)
	})

	// Each is answered after longer than other statements are waited for.
	DescribeTable("is waited for longer when it can rightly take long",
		func(statement string, long bool) {
			c := behindProxy(patient)
			db, err := c.connection(ctx)
			Expect(err).ToNot(HaveOccurred())
			c.proxy.goQuiet(quietAt(statement, answeredLate))

			err = db.Exec(statement).Error
			if long {
				// Answered, with success or with a refusal.
				Expect(err).To(Or(Not(HaveOccurred()), Not(MatchError(orm.ErrUnanswered))))
				Expect(db.Exec("DO 1").Error).To(Succeed())
			} else {
				Expect(err).To(MatchError(orm.ErrUnanswered))
			}
		},
		Entry("dropping a database", "DROP DATABASE IF EXISTS `slow_to_drop`", true),
		Entry("altering a database", "ALTER DATABASE `slow_to_alter` CHARACTER SET utf8mb4", true),
		Entry("but not another statement", "DO 1", false),
	)

	It("is not held against the server when the operator stops during a statement", func() {
		c := behindProxy(patient)
		db, err := c.connection(ctx)
		Expect(err).ToNot(HaveOccurred())
		c.proxy.goQuiet(quietAt("DO 1", neverRun))
		stopping, stop := context.WithCancel(ctx)
		time.AfterFunc(200*time.Millisecond, stop)

		Expect(db.WithContext(stopping).Exec("DO 1").Error).To(MatchError(context.Canceled))

		again, err := c.connection(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(again.Exec("DO 1").Error).To(Succeed())
	})

	It("is not held against the server when the operator stops during setup", func() {
		c := behindProxy(patient)
		c.proxy.goQuiet(func(statement string) (unanswered, bool) { return neverRun, !ownSettings(statement) })
		stopping, stop := context.WithCancel(ctx)
		time.AfterFunc(500*time.Millisecond, stop)

		_, err := c.connection(stopping)
		Expect(err).To(HaveOccurred())

		c.proxy.recover()
		_, err = c.connection(ctx)
		Expect(err).ToNot(HaveOccurred())
	})

	// The limit is over the whole of the setting up, not each statement of it.
	It("has one limit over the whole of connecting", func() {
		c := behindProxy(patient)
		adminConnection := &mysqlv2alpha1.AdminConnection{}
		Expect(c.client.Get(ctx, client.ObjectKeyFromObject(c.adminConnection), adminConnection)).To(Succeed())
		slow := patient
		slow.Connect, slow.Statement = 3*time.Second, 3*time.Second
		c.proxy.goQuiet(func(statement string) (unanswered, bool) {
			return answeredLate, !ownSettings(statement)
		})

		started := time.Now()
		_, err := adminConnection.GetDatabaseConnectionWithin(ctx, c.client, testClusterID, c.databases.Connections, slow)

		Expect(err).To(HaveOccurred())
		Expect(time.Since(started)).To(BeNumerically("<", 6*time.Second))
	})

	DescribeTable("is given up on when an AdminConnection reads it",
		func(fragment string, message string) {
			c := behindProxy(patient)
			_, err := c.connection(ctx)
			Expect(err).ToNot(HaveOccurred())
			reconciler := &AdminConnectionReconciler{Client: c.client, Scheme: scheme.Scheme,
				Connections: c.databases.Connections, Limits: patient, ClusterID: testClusterID}
			Expect(c.client.Get(ctx, requestFor(c.adminConnection).NamespacedName, c.adminConnection)).To(Succeed())
			c.adminConnection.Status = mysqlv2alpha1.AdminConnectionStatus{}
			Expect(c.client.Status().Update(ctx, c.adminConnection)).To(Succeed())
			c.proxy.goQuiet(quietAt(fragment, neverRun))

			_, err = reconciler.Reconcile(ctx, requestFor(c.adminConnection))

			Expect(err).To(MatchError(orm.ErrUnanswered))
			Expect(c.client.Get(ctx, requestFor(c.adminConnection).NamespacedName, c.adminConnection)).To(Succeed())
			Expect(c.adminConnection.Status.Message).To(Equal("Failed to retrieve " + message))
			Expect(c.adminConnection.Status.ServerVersion).To(BeEmpty())
		},
		Entry("the server's default character set", "character_set_server", "default server character set"),
		Entry("the collations", "SHOW COLLATION", "available character sets"),
		Entry("the default collations", "SHOW CHARACTER SET", "available character sets"),
		Entry("the version", "'version'", "server version"),
	)
})

// useKey takes the password from another key of the same Secret.
func (c *behind) useKey(user *mysqlv2alpha1.DatabaseUser, key string) {
	GinkgoHelper()
	c.fetch(user).Spec.Authentication.SecretRef.Key = key
	Expect(c.client.Update(ctx, user)).To(Succeed())
}

// tlsOptions is spec.tlsOptions for the requirement, or none for "".
func tlsOptions(requirement string) *mysqlv2alpha1.TlsOptions {
	if requirement == "" {
		return nil
	}
	return &mysqlv2alpha1.TlsOptions{Required: requirement}
}

func (c *behind) requireTLS(user *mysqlv2alpha1.DatabaseUser, requirement string) {
	GinkgoHelper()
	c.fetch(user).Spec.TlsOptions = tlsOptions(requirement)
	Expect(c.client.Update(ctx, user)).To(Succeed())
}

func (c *behind) fetchDatabase(database *mysqlv2alpha1.Database) *mysqlv2alpha1.Database {
	GinkgoHelper()
	Expect(c.client.Get(ctx, requestFor(database).NamespacedName, database)).To(Succeed())
	return database
}
