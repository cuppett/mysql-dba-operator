package controller

// Each resource is checked against its server again from time to time, as a
// change made there makes none in the cluster. The specs with a manager give it
// a short interval, and act once it has gone quiet.

import (
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

const often = 500 * time.Millisecond

// aboutTenMinutes matches the wait before the next check.
var aboutTenMinutes = And(BeNumerically(">=", 9*time.Minute), BeNumerically("<=", 11*time.Minute))

// writes counts the requests the manager has made that change something.
func writes(manager *runningManager) int {
	count := 0
	for _, request := range manager.requests.all() {
		if request.method != "GET" {
			count++
		}
	}
	return count
}

// goneQuiet waits until the manager has stopped writing, so that nothing is
// left over from setting up.
func goneQuiet(manager *runningManager) {
	GinkgoHelper()
	Eventually(func() int {
		before := writes(manager)
		time.Sleep(3 * often)
		return writes(manager) - before
	}, waitFor).Should(BeZero())
}

// checkedOften is a namespace on the second API server, with a manager that
// checks often and is in no hurry at all to retry.
func checkedOften(namespace string) (*runningManager, mysqlv2alpha1.AdminConnectionRef, *gorm.DB) {
	GinkgoHelper()
	cluster := onSeparateCluster()
	server := serverDB()
	createNamespace(namespace)
	manager := cluster.start(managerSetup{adminNamespace: namespace, recheck: often, rateLimiter: noRetrySoon})
	admin := createAdminConnection(namespace, "server")
	return manager, refTo(admin), server
}

// sslType is what the account is required to use to connect.
func sslType(server *gorm.DB, username string) string {
	GinkgoHelper()
	var required string
	Expect(server.Raw("SELECT ssl_type FROM mysql.user WHERE User = ? AND Host = '%'", username).
		Scan(&required).Error).To(Succeed())
	return required
}

// serverOffersSSL reports whether the server can answer over TLS. An
// account required to use SSL can never log in on a server that cannot
// offer it, so a spec that logs one in cannot run there — the stock
// mariadb:10.11 image ships with have_ssl DISABLED.
func serverOffersSSL(server *gorm.DB) bool {
	GinkgoHelper()
	var have string
	if err := server.Raw("SELECT @@GLOBAL.have_ssl").Scan(&have).Error; err != nil {
		var mysqlErr *mysql.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1193 {
			Expect(err).To(Succeed())
		}
		// MySQL 8.4+ has no have_ssl variable. There, SSL is on when the
		// server has certificate paths configured.
		var offered bool
		Expect(server.Raw("SELECT (@@GLOBAL.ssl_ca <> '') AND (@@GLOBAL.ssl_cert <> '') AND (@@GLOBAL.ssl_key <> '')").
			Scan(&offered).Error).To(Succeed())
		return offered
	}
	return have != "" && !strings.EqualFold(have, "DISABLED") && !strings.EqualFold(have, "NO")
}

// statementsBy runs the period with the server logging, and returns what the
// account sent to it meanwhile.
func statementsBy(server *gorm.DB, account string, period func()) []string {
	GinkgoHelper()
	var output string
	Expect(server.Raw("SELECT @@GLOBAL.log_output").Scan(&output).Error).To(Succeed())
	execSQL(server, "SET GLOBAL log_output = 'TABLE'")
	DeferCleanup(execSQL, server, "SET GLOBAL log_output = '"+output+"'")
	execSQL(server, "TRUNCATE TABLE mysql.general_log")
	execSQL(server, "SET GLOBAL general_log = 'ON'")
	DeferCleanup(execSQL, server, "SET GLOBAL general_log = 'OFF'")

	period()

	execSQL(server, "SET GLOBAL general_log = 'OFF'")
	var statements []string
	Expect(server.Raw("SELECT argument FROM mysql.general_log WHERE user_host LIKE ? "+
		"AND command_type IN ('Query', 'Prepare', 'Execute')", account+"[%").
		Scan(&statements).Error).To(Succeed())
	return statements
}

var _ = Describe("Checking again", func() {

	It("waits about ten minutes, a tenth either way, after a pass that did not fail", func() {
		database := &mysqlv2alpha1.Database{}
		shortest, longest := time.Hour, time.Duration(0)
		for range 1000 {
			wait := recheck(ctrl.Result{}, nil, database, 0, false).RequeueAfter
			shortest, longest = min(shortest, wait), max(longest, wait)
		}
		Expect(shortest).To(aboutTenMinutes)
		Expect(longest).To(aboutTenMinutes)
		Expect(shortest).To(BeNumerically("<", 9*time.Minute+30*time.Second))
		Expect(longest).To(BeNumerically(">", 10*time.Minute+30*time.Second))

		Expect(recheck(ctrl.Result{}, errInjected, database, 0, false).RequeueAfter).To(BeZero())
		// A failed pass whose renewal succeeded requeues within the
		// lease-aware interval instead of the exponential backoff, and
		// the cap holds exactly, without the spread.
		Expect(recheck(ctrl.Result{}, errInjected, database, 15*time.Second, true).RequeueAfter).
			To(Equal(15 * time.Second))
		now := metav1.Now()
		database.DeletionTimestamp = &now
		Expect(recheck(ctrl.Result{}, nil, database, 0, false).RequeueAfter).To(BeZero())
	})

	It("retries a failure from 5ms, doubling, and never more than ten minutes apart", func() {
		limiter := controllerOptions(nil).RateLimiter
		request := requestFor(isolatedDatabase("retried", "retried"))
		Expect(limiter.When(request)).To(Equal(5 * time.Millisecond))
		Expect(limiter.When(request)).To(Equal(10 * time.Millisecond))
		var wait time.Duration
		for range 100 {
			wait = limiter.When(request)
			Expect(wait).To(BeNumerically("<=", 10*time.Minute))
		}
		Expect(wait).To(Equal(10 * time.Minute))
	})

	It("is asked for by every reconciler", func() {
		database := isolatedDatabase("rechecked-db", "rechecked")
		user := isolatedUser("rechecked-user")
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, serverDB(), []string{"rechecked"}, []string{"rechecked-user"})
		connections := &AdminConnectionReconciler{Client: cluster.client, Connections: cluster.users.Connections}

		Expect(connections.Reconcile(ctx, requestFor(cluster.adminConnection))).To(
			HaveField("RequeueAfter", aboutTenMinutes))
		Expect(cluster.databases.Reconcile(ctx, requestFor(database))).To(
			HaveField("RequeueAfter", aboutTenMinutes))
		Expect(cluster.users.Reconcile(ctx, requestFor(user))).To(
			HaveField("RequeueAfter", aboutTenMinutes))

		cluster.deleteResource(user)
		Expect(cluster.users.Reconcile(ctx, requestFor(user))).To(HaveField("RequeueAfter", BeZero()))
		Expect(cluster.users.Reconcile(ctx, requestFor(user))).To(HaveField("RequeueAfter", BeZero()))
	})

	It("puts back privileges changed on the server", func() {
		const namespace = "recheck-grants"
		manager, ref, server := checkedOften(namespace)
		DeferCleanup(forgetOnServer, server, []string{}, []string{"recheck-grants"})
		createDatabase(namespace, "kept", "recheck_grants", ref)
		user := createUser(namespace, "recheck-grants", ref,
			mysqlv2alpha1.DatabasePermission{Name: "kept", Grants: []string{"SELECT", "INSERT"}})
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		goneQuiet(manager)

		execSQL(server, "GRANT SELECT ON `unlisted`.* TO 'recheck-grants'")
		execSQL(server, "REVOKE INSERT ON `recheck\\_grants`.* FROM 'recheck-grants'")

		Eventually(func(g Gomega) {
			grants, err := orm.AccountDatabaseGrants(server, "recheck-grants", "%")
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(grants).To(HaveLen(1))
			g.Expect(grants[0].Db).To(Equal(`recheck\_grants`))
			g.Expect(grants[0].Columns["Insert_priv"]).To(BeTrue())
			g.Expect(grants[0].Columns["Select_priv"]).To(BeTrue())
		}, waitFor, pollEvery).Should(Succeed())
	})

	It("makes a database and an account dropped on the server again", func() {
		if !serverOffersSSL(serverDB()) {
			Skip("server offers no SSL, so a REQUIRE SSL account cannot log in")
		}
		const namespace = "recheck-dropped"
		const username = "recheck-dropped"
		manager, ref, server := checkedOften(namespace)
		DeferCleanup(forgetOnServer, server, []string{}, []string{username})
		createDatabase(namespace, "kept", "recheck_dropped", ref)
		user := createUser(namespace, username, ref, allOn("kept"))
		update(user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.TlsOptions = &mysqlv2alpha1.TlsOptions{Required: mysqlv2alpha1.TlsRequired}
		})
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		Eventually(func() string { return sslType(server, username) }, waitFor, pollEvery).Should(Equal("ANY"))
		goneQuiet(manager)

		execSQL(server, "DROP DATABASE recheck_dropped")
		execSQL(server, "DROP USER '"+username+"'")

		Eventually(func(g Gomega) {
			g.Expect(databaseOnServer(server, "recheck_dropped")).To(BeTrue())
			g.Expect(canLogIn(username, testPassword)).To(Succeed())
			g.Expect(grantPatterns(server, username)).To(ConsistOf(`recheck\_dropped`))
			// Made again with what it was required to use.
			g.Expect(sslType(server, username)).To(Equal("ANY"))
		}, waitFor, pollEvery).Should(Succeed())
	})

	It("reports a server that becomes unreachable, and its return", func() {
		const namespace = "recheck-outage"
		cluster := onSeparateCluster()
		createNamespace(namespace)
		front := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))
		// A failed pass is retried rather than checked again, so the retries are
		// capped short here, as the operator caps them at the interval, and so is
		// the time a failed connection is remembered.
		manager := cluster.start(managerSetup{adminNamespace: namespace, recheck: often,
			rateLimiter: retrying(often), limits: orm.ConnectionLimits{FailureHold: often}})
		admin := createAdminConnection(namespace, "server")
		update(admin, func(admin *mysqlv2alpha1.AdminConnection) {
			admin.Spec.Host, admin.Spec.Port = "localhost", frontPort(front)
		})
		waitForMessage(admin, messagePinged)
		goneQuiet(manager)

		front.cut()
		waitForMessage(admin, "Failed to connect or ping database")

		front.restore()
		waitForMessage(admin, messagePinged)
	})

	It("writes nothing and changes nothing when all is as it was", Serial, func() {
		const namespace = "recheck-quiet"
		const administrator = "recheck-admin"
		cluster := onSeparateCluster()
		server := serverDB()
		createNamespace(namespace)
		serverAdministrator(server, administrator, testPassword)
		DeferCleanup(forgetOnServer, server, []string{"recheck_quiet"}, []string{"recheck-quiet"})
		passes := &countedGets{}
		manager := cluster.start(managerSetup{adminNamespace: namespace, recheck: often,
			rateLimiter: noRetrySoon, client: passes.wrap})
		admin, _ := credentialsFrom(namespace, administrator, testPassword)
		ref := refTo(admin)
		missing := mysqlv2alpha1.AdminConnectionRef{Name: "no-such-server"}
		third := mysqlv2alpha1.AdminConnectionRef{Namespace: "somewhere-else", Name: "server"}

		// Every way a pass can end without an error.
		kept := createDatabase(namespace, "kept", "recheck_quiet", ref)
		badCharset := &mysqlv2alpha1.Database{
			Namespace: namespace, Name: "bad-charset",
			Spec: mysqlv2alpha1.DatabaseSpec{AdminConnection: ref, Name: "recheck_bad",
				CharacterSet: "no_such_charset"},
		}
		Expect(k8sClient.Create(ctx, badCharset)).To(Succeed())
		DeferCleanup(deleteAndWait, badCharset)
		notOwner := newDatabase(namespace, "second", "recheck_quiet", ref)
		waitForDatabase(notOwner, "No permission to this database.")
		unconnected := newDatabase(namespace, "unconnected", "recheck_unconnected", missing)
		refused := newDatabase(namespace, "refused", "recheck_refused", third)

		settled := createUser(namespace, "recheck-quiet", ref, allOn("kept"))
		waitForPermissions(settled, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		blankSecret := suppliedSecret(namespace, "blank", map[string]string{"password": ""})
		blank := userFrom(namespace, "recheck-blank", blankSecret.Name, "password", ref)
		sameName := &mysqlv2alpha1.DatabaseUser{
			Namespace: namespace, Name: "same-name",
			Spec: mysqlv2alpha1.DatabaseUserSpec{AdminConnection: ref, Username: "recheck-quiet",
				Authentication: generatedPassword("same-name-password")},
		}
		DeferCleanup(deleteAndWait, &v1.Secret{
			Namespace: namespace, Name: "same-name-password"})
		Expect(k8sClient.Create(ctx, sameName)).To(Succeed())
		DeferCleanup(deleteAndWait, sameName)
		bare := &mysqlv2alpha1.DatabaseUser{
			Namespace: namespace, Name: "bare",
			Spec: mysqlv2alpha1.DatabaseUserSpec{AdminConnection: ref, Username: "recheck-bare"},
		}
		Expect(k8sClient.Create(ctx, bare)).To(Succeed())
		DeferCleanup(deleteAndWait, bare)
		unconnectedUser := createUser(namespace, "recheck-unconnected", missing)
		refusedUser := createUser(namespace, "recheck-refused", third)
		goneQuiet(manager)

		everything := []client.Object{admin, kept, badCharset, notOwner, unconnected, refused,
			settled, blank, sameName, bare, unconnectedUser, refusedUser}
		before := map[client.Object]int{}
		var written int
		statements := statementsBy(server, administrator, func() {
			written = writes(manager)
			for _, object := range everything {
				before[object] = passes.of(object)
			}
			for _, object := range everything {
				Eventually(func() int { return passes.of(object) - before[object] }, waitFor, pollEvery).
					Should(BeNumerically(">=", 3), "%T %s", object, object.GetName())
			}
		})

		Expect(writes(manager)).To(Equal(written))
		Expect(statements).ToNot(BeEmpty())
		reading := regexp.MustCompile(`(?i)^\s*(SELECT|SHOW|SET NAMES|SET sql_mode)\b`)
		for _, statement := range statements {
			Expect(reading.MatchString(statement)).To(BeTrue(), statement)
		}
		// None of them ended in a way other than the one set up for.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sameName), sameName)).To(Succeed())
		Expect(sameName.Status.Message).To(Equal("Invalid username specified."))
		for _, object := range []client.Object{refused, refusedUser} {
			waitForRefusal(object)
		}
		for _, database := range []*mysqlv2alpha1.Database{unconnected} {
			waitForDatabase(database, "Failed to further reconcile against current admin connection.")
		}
	})

	It("keeps one timer for an object however many events it has", func() {
		const namespace = "recheck-events"
		cluster := onSeparateCluster()
		createNamespace(namespace)
		passes := &countedGets{}
		cluster.start(managerSetup{adminNamespace: namespace, recheck: often, client: passes.wrap})
		admin := createAdminConnection(namespace, "server")
		database := createDatabase(namespace, "busy", "recheck_busy", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"recheck_busy"}, []string{})

		start := passes.of(database)
		for range 20 {
			trigger(database)
			time.Sleep(50 * time.Millisecond)
		}
		Expect(passes.of(database) - start).To(BeNumerically(">=", 15))
		time.Sleep(2 * often)

		// One for each interval, and the spread. Twenty timers would be many.
		before := passes.of(database)
		time.Sleep(6 * often)
		Expect(passes.of(database) - before).To(And(BeNumerically(">=", 3), BeNumerically("<=", 8)))
	})

	It("stops for what is deleted or being deleted", func() {
		const namespace = "recheck-deleted"
		cluster := onSeparateCluster()
		server := serverDB()
		createNamespace(namespace)
		passes := &countedGets{}
		cluster.start(managerSetup{adminNamespace: namespace, recheck: often, client: passes.wrap})
		admin := createAdminConnection(namespace, "server")
		database := createDatabase(namespace, "going", "recheck_going", refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{}, []string{"recheck-going"})
		user := createUser(namespace, "recheck-going", refTo(admin))
		Eventually(func() bool { return userOnServer(server, "recheck-going") }, waitFor, pollEvery).
			Should(BeTrue())

		// The one the AdminConnection serves last goes last.
		objects := []client.Object{user, database, admin}
		// A leftover timer may bring each one more pass, and no other.
		stopped := func() {
			GinkgoHelper()
			time.Sleep(often)
			counts := map[client.Object]int{}
			for _, object := range objects {
				counts[object] = passes.of(object)
			}
			Consistently(func(g Gomega) {
				for _, object := range objects {
					g.Expect(passes.of(object)).To(BeNumerically("<=", counts[object]+1), "%T", object)
				}
			}, 4*often, pollEvery).Should(Succeed())
		}

		// Held, so that each is seen while being deleted.
		for _, object := range objects {
			holdFinalizer(object, true)
			DeferCleanup(holdFinalizer, object, false)
			Expect(k8sClient.Delete(ctx, object)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
				g.Expect(object.GetFinalizers()).To(ConsistOf(testFinalizer))
			}, waitFor, pollEvery).Should(Succeed())
		}
		stopped()

		for _, object := range objects {
			holdFinalizer(object, false)
			deleteAndWait(object)
		}
		stopped()
	})
})
