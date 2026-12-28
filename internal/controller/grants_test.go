package controller

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

var _ = Describe("Database grant patterns", func() {

	DescribeTable("escaping a database name",
		func(name string, partialRevokes bool, pattern string) {
			Expect(mysqlv2alpha1.DatabaseGrantPattern(name, partialRevokes)).To(Equal(pattern))
		},
		Entry("plain name", "plain-db", false, "plain-db"),
		Entry("underscore", "a_b", false, `a\_b`),
		Entry("percent", "a%b", false, `a\%b`),
		Entry("backslash", `a\b`, false, `a\\b`),
		Entry("backslash before underscore", `a\_b`, false, `a\\\_b`),
		Entry("only underscores", "___", false, `\_\_\_`),
		Entry("partial_revokes keeps underscores", "a_b", true, "a_b"),
		Entry("partial_revokes keeps backslashes", `a\_b`, true, `a\_b`),
	)

	It("quotes identifiers", func() {
		Expect(mysqlv2alpha1.QuoteIdentifier("a`b")).To(Equal("`a``b`"))
	})

	Describe("comparing held grants with wanted ones", func() {
		columns := func(set ...string) map[string]bool {
			row := map[string]bool{"Select_priv": false, "Insert_priv": false, "Delete_priv": false,
				"Grant_priv": false}
			for _, column := range set {
				row[column] = true
			}
			return row
		}
		want := func(pattern string, grants ...[]string) []*wantedGrant {
			wanted := &wantedGrant{pattern: pattern}
			for _, list := range grants {
				wanted.add(mysqlv2alpha1.DatabasePermission{Name: "db", Grants: list})
			}
			return []*wantedGrant{wanted}
		}

		DescribeTable("finds only the differences",
			func(wanted []*wantedGrant, held []string, grant []string, revoke []string) {
				changes, stale := diffGrants(orm.GrantNaming{}, wanted,
					[]orm.DatabaseGrant{{Db: "db", Columns: columns(held...)}})
				Expect(stale).To(BeEmpty())
				if grant == nil && revoke == nil {
					Expect(changes).To(BeEmpty())
					return
				}
				Expect(changes).To(HaveLen(1))
				Expect(changes[0].grant).To(Equal(grant))
				Expect(changes[0].revoke).To(Equal(revoke))
			},
			Entry("same privileges", want("db", []string{"SELECT", "INSERT"}),
				[]string{"Select_priv", "Insert_priv"}, nil, nil),
			Entry("entries for one database are combined", want("db", []string{"SELECT"}, []string{"INSERT"}),
				[]string{"Select_priv", "Insert_priv"}, nil, nil),
			Entry("ALL held", want("db", []string{"ALL"}),
				[]string{"Select_priv", "Insert_priv", "Delete_priv"}, nil, nil),
			Entry("ALL partly held", want("db", []string{"ALL PRIVILEGES"}),
				[]string{"Select_priv"}, []string{"ALL PRIVILEGES"}, nil),
			Entry("missing and extra", want("db", []string{"SELECT", "INSERT"}),
				[]string{"Select_priv", "Delete_priv"}, []string{"INSERT"}, []string{"DELETE"}),
			Entry("grant option is never wanted", want("db", []string{"ALL"}),
				[]string{"Select_priv", "Insert_priv", "Delete_priv", "Grant_priv"}, nil, []string{"GRANT OPTION"}),
		)

		It("keeps no entry for USAGE", func() {
			changes, stale := diffGrants(orm.GrantNaming{}, want("db", []string{"USAGE"}), nil)
			Expect(changes).To(BeEmpty())
			Expect(stale).To(BeEmpty())
		})

		It("compares patterns the way the server stores names", func() {
			held := []orm.DatabaseGrant{{Db: "mixedcase", Columns: columns("Select_priv")}}
			wanted := want("MixedCase", []string{"SELECT"})

			changes, stale := diffGrants(orm.GrantNaming{LowerCaseNames: true}, wanted, held)
			Expect(changes).To(BeEmpty())
			Expect(stale).To(BeEmpty())

			changes, stale = diffGrants(orm.GrantNaming{}, wanted, held)
			Expect(changes).To(HaveLen(1))
			Expect(stale).To(HaveLen(1))
		})

		It("keeps the status within the limits of the resource", func() {
			statements := make([]string, maxStatusGrants+1)
			for i := range statements {
				statements[i] = strings.Repeat("é", maxStatusGrantLength+1)
			}
			bounded := boundStatements(statements)
			Expect(bounded).To(HaveLen(maxStatusGrants))
			Expect([]rune(bounded[0])).To(HaveLen(maxStatusGrantLength))
		})
	})

	It("reaches only the named database when the name has a backslash", func() {
		server := serverDB()
		named, other := `gp\_x`, `gp\yx`
		DeferCleanup(forgetOnServer, server, []string{named, other}, []string{"backslash-user"})

		naming, err := orm.ReadGrantNaming(server)
		Expect(err).ToNot(HaveOccurred())
		createTable(server, named)
		createTable(server, other)
		execSQL(server, "CREATE USER 'backslash-user' IDENTIFIED BY '"+testPassword+"'")
		pattern := mysqlv2alpha1.DatabaseGrantPattern(named, naming.PartialRevokes)
		execSQL(server, "GRANT ALL ON "+mysqlv2alpha1.QuoteIdentifier(pattern)+".* TO 'backslash-user'")

		session := loginAs("backslash-user")
		expectCanRead(session, named)
		expectDenied(session, other)
	})
})

var _ = Describe("Database grants", func() {

	var server *gorm.DB

	BeforeEach(func() {
		server = serverDB()
	})

	It("apply only to the named database", func() {
		createNamespace("grants-own")
		createNamespace("grants-neighbor")
		// Shared between namespaces, so it is in the admin namespace.
		admin := createAdminConnection(adminNamespace, "grants-central", "grants-own", "grants-neighbor")

		createDatabase("grants-neighbor", "neighbor", "neighbor", refTo(admin))
		createTable(server, "neighbor")

		// Names that, read as patterns, would take in other databases.
		createDatabase("grants-own", "wildcards", "________", refTo(admin))
		createDatabase("grants-own", "underscore", "own_db", refTo(admin))
		createTable(server, "________")
		createTable(server, "own_db")
		DeferCleanup(forgetOnServer, server, []string{"ownXdb"}, []string{})
		createTable(server, "ownXdb")

		user := createUser("grants-own", "named-only", refTo(admin), allOn("wildcards"), allOn("underscore"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

		session := loginAs("named-only")
		expectCanRead(session, "________")
		expectCanRead(session, "own_db")
		expectDenied(session, "neighbor")
		expectDenied(session, "ownXdb")
	})

	It("use literal names when the server has partial_revokes enabled", func() {
		var variables []map[string]interface{}
		Expect(server.Raw("SHOW GLOBAL VARIABLES LIKE 'partial_revokes'").Scan(&variables).Error).To(Succeed())
		if len(variables) == 0 {
			Skip("the server has no partial_revokes")
		}
		execSQL(server, "SET GLOBAL partial_revokes = ON")
		DeferCleanup(func() { execSQL(server, "SET GLOBAL partial_revokes = OFF") })

		createNamespace("grants-literal")
		admin := createAdminConnection("grants-literal", "server")
		createDatabase("grants-literal", "literal", "literal_db", refTo(admin))
		createTable(server, "literal_db")
		DeferCleanup(forgetOnServer, server, []string{"literalXdb"}, []string{})
		createTable(server, "literalXdb")

		user := createUser("grants-literal", "literal-user", refTo(admin), allOn("literal"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

		Expect(grantPatterns(server, "literal-user")).To(ConsistOf("literal_db"))
		session := loginAs("literal-user")
		expectCanRead(session, "literal_db")
		expectDenied(session, "literalXdb")
	})

	// Runs where the suite's manager cannot see the objects, so that no other
	// reconcile writes to them or to the server meanwhile.
	It("leave a settled user alone", func() {
		database := isolatedDatabase("quiet-db", "quiet_db")
		user, secret := isolatedUserWithPassword("quiet-user", testPassword,
			mysqlv2alpha1.DatabasePermission{Name: database.Name, Grants: []string{"SELECT", "INSERT"}})
		cluster := newIsolatedCluster(database, user, secret)
		DeferCleanup(forgetOnServer, server, []string{"quiet_db"}, []string{"quiet-user"})

		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())

		// The state left by an earlier version: the name unescaped on the
		// server. The next pass repairs it.
		execSQL(server, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM 'quiet-user'")
		execSQL(server, "GRANT SELECT, INSERT ON `quiet_db`.* TO 'quiet-user'")
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(grantPatterns(server, "quiet-user")).To(ConsistOf(`quiet\_db`))

		execSQL(server, "SET GLOBAL log_output = 'TABLE'")
		execSQL(server, "TRUNCATE TABLE mysql.general_log")
		execSQL(server, "SET GLOBAL general_log = 'ON'")
		DeferCleanup(func() { execSQL(server, "SET GLOBAL general_log = 'OFF'") })

		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())

		logged := func(like string) int64 {
			var count int64
			Expect(server.Raw("SELECT COUNT(*) FROM mysql.general_log WHERE argument LIKE ? "+
				"AND argument LIKE '%quiet-user%'", like).Scan(&count).Error).To(Succeed())
			return count
		}
		Expect(logged("SHOW GRANTS%")).To(BeNumerically(">", 0), "the statements are being logged")
		Expect(logged("GRANT %")).To(BeZero())
		Expect(logged("REVOKE %")).To(BeZero())
		Expect(logged("ALTER USER%")).To(BeZero())
	})

	It("are corrected when the server differs from the spec", func() {
		createNamespace("grants-repair")
		admin := createAdminConnection("grants-repair", "server")
		createDatabase("grants-repair", "repair", "repair_db", refTo(admin))
		user := createUser("grants-repair", "repaired-user", refTo(admin),
			mysqlv2alpha1.DatabasePermission{Name: "repair", Grants: []string{"SELECT", "INSERT"}})
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		Expect(grantPatterns(server, "repaired-user")).To(ConsistOf(`repair\_db`))

		// The state left by an earlier version: the name unescaped on the
		// server, and a status that agrees with it.
		execSQL(server, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM 'repaired-user'")
		execSQL(server, "GRANT SELECT, INSERT ON `repair_db`.* TO 'repaired-user'")
		var rows []map[string]interface{}
		Expect(server.Raw("SHOW GRANTS FOR 'repaired-user'").Scan(&rows).Error).To(Succeed())
		var statements []string
		for _, row := range rows[1:] {
			for _, value := range row {
				statements = append(statements, value.(string))
			}
		}
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user); err != nil {
				return err
			}
			user.Status.Grants = statements
			return k8sClient.Status().Update(ctx, user)
		}, waitFor, pollEvery).Should(Succeed())

		Eventually(func() []string {
			return grantPatterns(server, "repaired-user")
		}, waitFor, pollEvery).Should(ConsistOf(`repair\_db`))

		// A privilege taken away by hand comes back.
		execSQL(server, "REVOKE INSERT ON `repair\\_db`.* FROM 'repaired-user'")
		trigger(user)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			var insert string
			g.Expect(server.Raw("SELECT Insert_priv FROM mysql.db WHERE User = 'repaired-user'").
				Scan(&insert).Error).To(Succeed())
			g.Expect(insert).To(Equal("Y"))
			g.Expect(user.Status.Grants).To(HaveLen(1))
			g.Expect(user.Status.Grants[0]).To(ContainSubstring("SELECT, INSERT"))
		}, waitFor, pollEvery).Should(Succeed())
	})

	It("are kept right while a rename is refused", func() {
		createNamespace("grants-rename")
		admin := createAdminConnection("grants-rename", "server")
		createDatabase("grants-rename", "rename", "rename_db", refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{}, []string{"name-taken"})
		execSQL(server, "CREATE USER 'name-taken'")
		user := createUser("grants-rename", "name-kept", refTo(admin), allOn("rename"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

		execSQL(server, "GRANT SELECT ON `rename_db`.* TO 'name-kept'")
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user); err != nil {
				return err
			}
			user.Spec.Username = "name-taken"
			return k8sClient.Update(ctx, user)
		}, waitFor, pollEvery).Should(Succeed())

		Eventually(func() []string {
			return grantPatterns(server, "name-kept")
		}, waitFor, pollEvery).Should(ConsistOf(`rename\_db`))
		Expect(grantPatterns(server, "name-taken")).To(BeEmpty())
	})

	It("wait for a Database on the same AdminConnection", func() {
		createNamespace("grants-mismatch")
		used := createAdminConnection("grants-mismatch", "used")
		// The same server, so only the AdminConnection differs.
		other := createAdminConnection("grants-mismatch", "other")
		createDatabase("grants-mismatch", "elsewhere", "elsewhere", refTo(other))

		user := createUser("grants-mismatch", "mismatch-user", refTo(used), allOn("elsewhere"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonAdminConnectionMismatch)
		Expect(grantPatterns(server, "mismatch-user")).To(BeEmpty())
	})

	It("are issued once the Database resource exists, without holding back the others", func() {
		createNamespace("grants-later")
		admin := createAdminConnection("grants-later", "server")
		createDatabase("grants-later", "present", "present", refTo(admin))

		user := createUser("grants-later", "early-user", refTo(admin), allOn("absent"), allOn("present"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonDatabaseNotFound)
		Expect(grantPatterns(server, "early-user")).To(ConsistOf("present"))

		createDatabase("grants-later", "absent", "absent", refTo(admin))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		Expect(grantPatterns(server, "early-user")).To(ConsistOf("present", "absent"))
	})

	It("wait for the database to exist on the server", func(ctx SpecContext) {
		database := isolatedDatabase("dropped-db", "dropped")
		user := isolatedUser("waiting-user", allOn(database.Name))
		cluster := newIsolatedCluster(database, user)
		DeferCleanup(forgetOnServer, server, []string{"dropped"}, []string{"waiting-user"})

		reason := func() string {
			Expect(cluster.client.Get(ctx, requestFor(user).NamespacedName, user)).To(Succeed())
			condition := meta.FindStatusCondition(user.Status.Conditions, mysqlv2alpha1.DatabaseUserPermissionsGranted)
			Expect(condition).ToNot(BeNil())
			return condition.Reason
		}

		_, err := cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())
		execSQL(server, "DROP DATABASE dropped")

		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(reason()).To(Equal(mysqlv2alpha1.DatabaseUserReasonDatabaseNotCreated))
		Expect(grantPatterns(server, "waiting-user")).To(BeEmpty())

		// The Database creates it again, and the grant follows.
		_, err = cluster.databases.Reconcile(ctx, requestFor(database))
		Expect(err).ToNot(HaveOccurred())
		_, err = cluster.users.Reconcile(ctx, requestFor(user))
		Expect(err).ToNot(HaveOccurred())
		Expect(reason()).To(Equal(mysqlv2alpha1.DatabaseUserReasonPermissionsApplied))
		Expect(grantPatterns(server, "waiting-user")).To(ConsistOf("dropped"))
	})

	It("are withheld for a database the Database resource does not own", func() {
		createNamespace("grants-unowned")
		admin := createAdminConnection("grants-unowned", "server")
		DeferCleanup(forgetOnServer, server, []string{"preexisting"}, []string{})
		execSQL(server, "CREATE DATABASE preexisting")
		database := newDatabase("grants-unowned", "preexisting", "preexisting", refTo(admin))
		waitForDatabase(database, "No permission to this database.")

		user := createUser("grants-unowned", "unowned-user", refTo(admin), allOn("preexisting"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonDatabaseNotOwned)
		Expect(grantPatterns(server, "unowned-user")).To(BeEmpty())
	})

	It("are withheld when the escaped name is too long for the server", func() {
		createNamespace("grants-long")
		admin := createAdminConnection("grants-long", "server")
		long := "long" + strings.Repeat("_", 31)
		createDatabase("grants-long", "long", long, refTo(admin))

		user := createUser("grants-long", "long-user", refTo(admin), allOn("long"))
		naming, err := orm.ReadGrantNaming(server)
		Expect(err).ToNot(HaveOccurred())
		Expect(naming.PartialRevokes).To(BeFalse())
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonDatabaseNameTooLong)
		Expect(grantPatterns(server, "long-user")).To(BeEmpty())

		// An unescaped entry left by an earlier version is still removed.
		execSQL(server, "GRANT SELECT ON `"+long+"`.* TO 'long-user'")
		trigger(user)
		Eventually(func() []string {
			return grantPatterns(server, "long-user")
		}, waitFor, pollEvery).Should(BeEmpty())
	})

	It("are taken back once the Database is being deleted", func() {
		createNamespace("grants-deleting")
		admin := createAdminConnection("grants-deleting", "server")
		database := createDatabase("grants-deleting", "leaving", "leaving", refTo(admin))
		user := createUser("grants-deleting", "leaving-user", refTo(admin), allOn("leaving"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

		// Another finalizer keeps the object around after the operator is done.
		holdFinalizer(database, true)
		DeferCleanup(holdFinalizer, database, false)
		Expect(k8sClient.Delete(ctx, database)).To(Succeed())

		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonDatabaseDeleting)
		Expect(grantPatterns(server, "leaving-user")).To(BeEmpty())
	})

	It("report a grant the server rejects", func() {
		createNamespace("grants-rejected")
		admin := createAdminConnection("grants-rejected", "server")
		createDatabase("grants-rejected", "good", "good", refTo(admin))
		createDatabase("grants-rejected", "bad", "bad", refTo(admin))

		// RELOAD is a server-wide privilege and cannot be granted on a database.
		user := createUser("grants-rejected", "rejected-user", refTo(admin),
			mysqlv2alpha1.DatabasePermission{Name: "bad", Grants: []string{"RELOAD"}}, allOn("good"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonGrantFailed)
		Expect(grantPatterns(server, "rejected-user")).To(ConsistOf("good"))
	})
})
