package controller

// Creating and renaming take more than one write. These specs stop or fail the
// operator between the writes and check what later passes make of it. They run
// on an isolated cluster, so each pass happens only when asked for.

import (
	"fmt"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// rowKey is the key of the ledger row a statement writes, if it writes one.
func rowKey(statement *gorm.Statement) string {
	switch row := statement.Dest.(type) {
	case *orm.ManagedUser:
		return row.Uuid
	case *orm.ManagedDatabase:
		return row.Uuid
	}
	return ""
}

func startsWith(statement *gorm.Statement, prefix string) bool {
	return strings.HasPrefix(statement.SQL.String(), prefix)
}

// stops returns a function which, once called, lets nothing more reach the
// server or the status, as if the operator had stopped.
func (c *isolatedCluster) stops(before func(*gorm.Statement) bool) func() {
	GinkgoHelper()
	stopped := false
	stop := func() { stopped, c.statusDown = true, true }
	fail := func(tx *gorm.DB) {
		if before != nil && !stopped && before(tx.Statement) {
			stop()
		}
		if stopped {
			_ = tx.AddError(errInjected)
		}
	}
	Expect(c.db.Callback().Query().Before("gorm:query").Register("test:fail", fail)).To(Succeed())
	Expect(c.db.Callback().Row().Before("gorm:row").Register("test:fail", fail)).To(Succeed())
	Expect(c.db.Callback().Raw().Before("gorm:raw").Register("test:fail", fail)).To(Succeed())
	Expect(c.db.Callback().Create().Before("gorm:create").Register("test:fail", fail)).To(Succeed())
	Expect(c.db.Callback().Update().Before("gorm:update").Register("test:fail", fail)).To(Succeed())
	Expect(c.db.Callback().Delete().Before("gorm:delete").Register("test:fail", fail)).To(Succeed())
	return stop
}

// stopBefore stops the operator as it is about to run the statement.
func (c *isolatedCluster) stopBefore(prefix string) {
	GinkgoHelper()
	c.stops(func(statement *gorm.Statement) bool { return startsWith(statement, prefix) })
}

// stopAfter stops the operator once the statement has run.
func (c *isolatedCluster) stopAfter(prefix string) {
	GinkgoHelper()
	stop := c.stops(nil)
	Expect(c.db.Callback().Raw().After("gorm:raw").Register("test:after", func(tx *gorm.DB) {
		if startsWith(tx.Statement, prefix) && tx.Error == nil {
			stop()
		}
	})).To(Succeed())
}

// stopAfterRecord stops the operator once the ledger row has been recorded.
// A record write is two statements now — the save and the signature write
// that follows it — so the stop waits for the signature write for the key:
// stopping at the save would halt the operator in the middle of the write,
// leaving an unsigned row, which is untrusted and blocks (R2) rather than
// resuming.
func (c *isolatedCluster) stopAfterRecord(key string) {
	GinkgoHelper()
	stop := c.stops(nil)
	Expect(c.db.Callback().Raw().After("gorm:raw").Register("test:after", func(tx *gorm.DB) {
		if tx.Error == nil && strings.Contains(tx.Statement.SQL.String(), "SET signature =") &&
			len(tx.Statement.Vars) == 3 && tx.Statement.Vars[2] == key {
			stop()
		}
	})).To(Succeed())
}

// loseReply runs the statement and then reports a failure, as when the
// connection drops before the server has answered.
func (c *isolatedCluster) loseReply(prefix string) {
	GinkgoHelper()
	Expect(c.db.Callback().Raw().After("gorm:raw").Register("test:after", func(tx *gorm.DB) {
		if startsWith(tx.Statement, prefix) {
			_ = tx.AddError(errInjected)
		}
	})).To(Succeed())
}

// failRecord makes writing the ledger row with the key fail, and no other.
func (c *isolatedCluster) failRecord(key string) {
	GinkgoHelper()
	fail := func(tx *gorm.DB) {
		if rowKey(tx.Statement) == key {
			_ = tx.AddError(errInjected)
		}
	}
	Expect(c.db.Callback().Create().Before("gorm:create").Register("test:record", fail)).To(Succeed())
	Expect(c.db.Callback().Update().Before("gorm:update").Register("test:record", fail)).To(Succeed())
}

// restart removes every injected failure.
func (c *isolatedCluster) restart() {
	GinkgoHelper()
	recoverStatements(c.db)
	Expect(c.db.Callback().Raw().Remove("test:after")).To(Succeed())
	Expect(c.db.Callback().Update().Remove("test:after")).To(Succeed())
	Expect(c.db.Callback().Create().Remove("test:record")).To(Succeed())
	Expect(c.db.Callback().Update().Remove("test:record")).To(Succeed())
	c.statusDown = false
}

// retry reconciles as the queue would, and expects the last pass to succeed.
func (c *isolatedCluster) retry(object *mysqlv2alpha1.DatabaseUser) {
	GinkgoHelper()
	_ = c.reconcile(object)
	_ = c.reconcile(object)
	Expect(c.reconcile(object)).To(Succeed())
}

func (c *isolatedCluster) fetch(user *mysqlv2alpha1.DatabaseUser) *mysqlv2alpha1.DatabaseUser {
	GinkgoHelper()
	Expect(c.client.Get(ctx, requestFor(user).NamespacedName, user)).To(Succeed())
	return user
}

func (c *isolatedCluster) rename(user *mysqlv2alpha1.DatabaseUser, name string) {
	GinkgoHelper()
	c.fetch(user).Spec.Username = name
	Expect(c.client.Update(ctx, user)).To(Succeed())
}

// userLedgerRows are the rows the resource has in the ledger, by key.
func userLedgerRows(server *gorm.DB, user *mysqlv2alpha1.DatabaseUser) map[string]string {
	GinkgoHelper()
	uid := string(user.UID)
	rows, err := orm.UserRows(server, testClusterID, uid, orm.CreateKey(uid), orm.RenameKey(uid))
	Expect(err).ToNot(HaveOccurred())
	names := map[string]string{}
	for key, row := range rows {
		names[key] = row.Username
	}
	return names
}

func accountsOf(server *gorm.DB, names ...string) []string {
	GinkgoHelper()
	found := []string{}
	for _, name := range names {
		if userOnServer(server, name) {
			found = append(found, name)
		}
	}
	return found
}

var moveNames = []string{"move-a", "move-b", "move-c"}

// expectAccount checks that the user has exactly the one account, recorded in
// the ledger and the status, with the grant it asks for.
func (c *isolatedCluster) expectAccount(server *gorm.DB, user *mysqlv2alpha1.DatabaseUser, name string) {
	GinkgoHelper()
	Expect(accountsOf(server, moveNames...)).To(Equal([]string{name}))
	Expect(userLedgerRows(server, user)).To(Equal(map[string]string{string(user.UID): name}))
	Expect(c.fetch(user).Status.Username).To(Equal(name))
	Expect(grantPatterns(server, name)).To(Equal([]string{"movedb"}))
}

// userToMove is a cluster holding a database and a user, move-a, with access to
// it, both reconciled.
func userToMove() (*isolatedCluster, *gorm.DB, *mysqlv2alpha1.DatabaseUser) {
	GinkgoHelper()
	database := isolatedDatabase("move-db", "movedb")
	user := isolatedUser("move-a", mysqlv2alpha1.DatabasePermission{Name: "move-db"})
	cluster := newIsolatedCluster(database, user)
	server := serverDB()
	DeferCleanup(forgetOnServer, server, []string{"movedb"}, moveNames)

	Expect(cluster.reconcile(database)).To(Succeed())
	Expect(cluster.reconcile(user)).To(Succeed())
	cluster.expectAccount(server, user, "move-a")
	return cluster, server, user
}

type interruption struct {
	name      string
	interrupt func(*isolatedCluster, *mysqlv2alpha1.DatabaseUser)
}

// The ways a rename from move-a can be cut short.
var renameInterruptions = []interruption{
	{"stopped before renaming", func(c *isolatedCluster, _ *mysqlv2alpha1.DatabaseUser) {
		c.stopBefore("RENAME USER")
	}},
	{"stopped after renaming", func(c *isolatedCluster, _ *mysqlv2alpha1.DatabaseUser) {
		c.stopAfter("RENAME USER")
	}},
	{"with the reply to it lost", func(c *isolatedCluster, _ *mysqlv2alpha1.DatabaseUser) {
		c.loseReply("RENAME USER")
	}},
	{"stopped after recording it", func(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) {
		c.stopAfterRecord(string(user.UID))
	}},
	{"undone because it could not be recorded", func(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) {
		c.failRecord(string(user.UID))
	}},
	{"neither recorded nor undone", func(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) {
		c.failRecord(string(user.UID))
		failStatements(c.db, withSQL("TO 'move-a'"))
	}},
	{"followed by a failed status write", func(c *isolatedCluster, _ *mysqlv2alpha1.DatabaseUser) {
		c.statusDown = true
	}},
}

var _ = Describe("An interrupted rename", func() {

	for _, point := range renameInterruptions {
		for _, wanted := range []string{"move-b", "move-c", "move-a"} {
			It(fmt.Sprintf("ends with the one account %s when %s", wanted, point.name), func() {
				cluster, server, user := userToMove()
				cluster.rename(user, "move-b")
				point.interrupt(cluster, user)
				Expect(cluster.reconcile(user)).To(MatchError(errInjected))

				cluster.restart()
				cluster.rename(user, wanted)
				cluster.retry(user)
				cluster.expectAccount(server, user, wanted)
			})
		}

		It("drops the user's own account on deletion when "+point.name, func() {
			cluster, server, user := userToMove()
			cluster.rename(user, "move-b")
			point.interrupt(cluster, user)
			Expect(cluster.reconcile(user)).To(MatchError(errInjected))

			cluster.restart()
			cluster.deleteResource(cluster.fetch(user))
			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(cluster.gone(user)).To(BeTrue())
			Expect(accountsOf(server, moveNames...)).To(BeEmpty())
			Expect(userLedgerRows(server, user)).To(BeEmpty())
		})
	}

	// expectUnclear checks that a pass changes nothing and says why.
	expectUnclear := func(c *isolatedCluster, server *gorm.DB, user *mysqlv2alpha1.DatabaseUser, message string) {
		GinkgoHelper()
		accounts := accountsOf(server, moveNames...)
		rows := userLedgerRows(server, user)
		status := c.fetch(user).Status.Username

		Expect(c.reconcile(user)).To(MatchError(ContainSubstring(message)))

		Expect(accountsOf(server, moveNames...)).To(Equal(accounts))
		Expect(userLedgerRows(server, user)).To(Equal(rows))
		Expect(c.fetch(user).Status.Username).To(Equal(status))
		Expect(user.Status.Message).To(ContainSubstring(message))
		condition := meta.FindStatusCondition(user.Status.Conditions, mysqlv2alpha1.DatabaseUserPermissionsGranted)
		Expect(condition).ToNot(BeNil())
		Expect(condition.Reason).To(Equal(mysqlv2alpha1.DatabaseUserReasonAccountUnclear))
	}

	DescribeTable("changes nothing while either of two accounts may be the user's",
		func(interrupt func(*isolatedCluster), handMade string, deleted bool) {
			cluster, server, user := userToMove()
			cluster.rename(user, "move-b")
			interrupt(cluster)
			Expect(cluster.reconcile(user)).To(MatchError(errInjected))
			cluster.restart()

			// An administrator makes an account with the other name.
			execSQL(server, "CREATE USER '"+handMade+"'")
			expectUnclear(cluster, server, user, `Both "move-a" and "move-b" exist`)
			Expect(grantPatterns(server, handMade)).To(BeEmpty())

			if deleted {
				cluster.deleteResource(cluster.fetch(user))
				Expect(cluster.reconcile(user)).To(MatchError(ContainSubstring("Both")))
				Expect(cluster.gone(user)).To(BeFalse())
				Expect(accountsOf(server, moveNames...)).To(Equal([]string{"move-a", "move-b"}))

				execSQL(server, "DROP USER '"+handMade+"'")
				Expect(cluster.reconcile(user)).To(Succeed())
				Expect(cluster.gone(user)).To(BeTrue())
				Expect(accountsOf(server, moveNames...)).To(BeEmpty())
			} else {
				execSQL(server, "DROP USER '"+handMade+"'")
				cluster.retry(user)
				cluster.expectAccount(server, user, "move-b")
			}
		},
		Entry("with the old name taken after renaming",
			func(c *isolatedCluster) { c.stopAfter("RENAME USER") }, "move-a", false),
		Entry("with the new name taken before renaming",
			func(c *isolatedCluster) { c.stopBefore("RENAME USER") }, "move-b", false),
		Entry("when the user is deleted",
			func(c *isolatedCluster) { c.stopAfter("RENAME USER") }, "move-a", true),
	)

	It("is not made up for by creating the old account when nothing noted it", func() {
		cluster, server, user := userToMove()
		// As after a rename by an earlier version that was never recorded.
		execSQL(server, "RENAME USER 'move-a' TO 'move-b'")
		cluster.rename(user, "move-b")

		expectUnclear(cluster, server, user, `"move-a" is missing and "move-b" exists`)

		execSQL(server, "DROP USER 'move-b'")
		cluster.retry(user)
		cluster.expectAccount(server, user, "move-b")
	})

	It("leaves the old name to another user that has since taken it", func() {
		cluster, server, user := userToMove()
		other := isolatedUser("other-user")
		other.Spec.Username, other.Status.Username = "move-a", ""
		Expect(cluster.client.Create(ctx, other)).To(Succeed())

		cluster.rename(user, "move-b")
		cluster.stopAfter("RENAME USER")
		Expect(cluster.reconcile(user)).To(MatchError(errInjected))
		cluster.restart()

		cluster.retry(other)
		cluster.retry(user)
		Expect(accountsOf(server, moveNames...)).To(Equal([]string{"move-a", "move-b"}))
		Expect(userLedgerRows(server, user)).To(Equal(map[string]string{string(user.UID): "move-b"}))
		Expect(userLedgerRows(server, other)).To(Equal(map[string]string{string(other.UID): "move-a"}))
		Expect(cluster.fetch(user).Status.Username).To(Equal("move-b"))
		Expect(cluster.fetch(other).Status.Username).To(Equal("move-a"))
	})

	It("does not reach for a new name another user has since taken", func() {
		cluster, server, user := userToMove()
		other := isolatedUser("other-user")
		other.Spec.Username, other.Status.Username = "move-b", ""
		Expect(cluster.client.Create(ctx, other)).To(Succeed())

		cluster.rename(user, "move-b")
		cluster.stopBefore("RENAME USER")
		Expect(cluster.reconcile(user)).To(MatchError(errInjected))
		cluster.restart()

		cluster.retry(other)
		cluster.retry(user)
		Expect(user.Name).ToNot(Equal(other.Name))
		Expect(cluster.fetch(user).Status.Username).To(Equal("move-a"))
		Expect(user.Status.Message).To(HavePrefix("Ownership failed"))
		Expect(userLedgerRows(server, user)).To(Equal(map[string]string{string(user.UID): "move-a"}))
		Expect(userLedgerRows(server, other)).To(Equal(map[string]string{string(other.UID): "move-b"}))

		cluster.deleteResource(cluster.fetch(user))
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(accountsOf(server, moveNames...)).To(Equal([]string{"move-b"}))
	})

	It("keeps no note of a rename the server refused", func() {
		cluster, server, user := userToMove()
		cluster.rename(user, "move-b")
		refused := &mysql.MySQLError{Number: 1396, Message: "Operation RENAME USER failed"}
		Expect(cluster.db.Callback().Raw().Before("gorm:raw").Register("test:fail", func(tx *gorm.DB) {
			if startsWith(tx.Statement, "RENAME USER") {
				_ = tx.AddError(refused)
			}
		})).To(Succeed())

		Expect(cluster.reconcile(user)).To(MatchError(refused))
		Expect(userLedgerRows(server, user)).To(Equal(map[string]string{string(user.UID): "move-a"}))
	})

	It("goes by the ledger when the status has lost the name", func() {
		cluster, server, user := userToMove()
		cluster.fetch(user).Status.Username = ""
		Expect(cluster.client.Status().Update(ctx, user)).To(Succeed())
		cluster.rename(user, "move-c")

		cluster.retry(user)
		cluster.expectAccount(server, user, "move-c")
	})
})

var _ = Describe("An interrupted user creation", func() {

	const name = "made-user"

	newUser := func() (*isolatedCluster, *gorm.DB, *mysqlv2alpha1.DatabaseUser) {
		GinkgoHelper()
		database := isolatedDatabase("made-db", "madedb")
		user, secret := isolatedUserWithPassword(name, testPassword,
			mysqlv2alpha1.DatabasePermission{Name: "made-db"})
		cluster := newIsolatedCluster(database, user, secret)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{"madedb"}, []string{name})
		Expect(cluster.reconcile(database)).To(Succeed())
		execSQL(server, "CREATE TABLE madedb.t (v int)")
		return cluster, server, user
	}

	interruptions := []TableEntry{
		Entry("stopped after CREATE USER",
			func(c *isolatedCluster, _ *mysqlv2alpha1.DatabaseUser) { c.stopAfter("CREATE USER") }),
		Entry("with the reply to CREATE USER lost",
			func(c *isolatedCluster, _ *mysqlv2alpha1.DatabaseUser) { c.loseReply("CREATE USER") }),
		Entry("neither recorded nor dropped again",
			func(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) {
				c.failRecord(string(user.UID))
				failStatements(c.db, withSQL("DROP USER"))
			}),
	}

	DescribeTable("is finished by a later pass",
		func(interrupt func(*isolatedCluster, *mysqlv2alpha1.DatabaseUser)) {
			cluster, server, user := newUser()
			interrupt(cluster, user)
			Expect(cluster.reconcile(user)).To(MatchError(errInjected))
			Expect(userOnServer(server, name)).To(BeTrue())

			cluster.restart()
			cluster.retry(user)
			Expect(userLedgerRows(server, user)).To(Equal(map[string]string{string(user.UID): name}))
			Expect(cluster.fetch(user).Status.Username).To(Equal(name))
			Expect(grantPatterns(server, name)).To(Equal([]string{"madedb"}))
			expectCanRead(loginAs(name), "madedb")
		},
		interruptions)

	DescribeTable("leaves no account behind when the user is deleted",
		func(interrupt func(*isolatedCluster, *mysqlv2alpha1.DatabaseUser)) {
			cluster, server, user := newUser()
			interrupt(cluster, user)
			Expect(cluster.reconcile(user)).To(MatchError(errInjected))

			cluster.restart()
			cluster.deleteResource(cluster.fetch(user))
			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(cluster.gone(user)).To(BeTrue())
			Expect(userOnServer(server, name)).To(BeFalse())
			Expect(userLedgerRows(server, user)).To(BeEmpty())
		},
		interruptions)

	It("does not take an account that has privileges", func() {
		cluster, server, user := newUser()
		cluster.stopBefore("CREATE USER")
		Expect(cluster.reconcile(user)).To(MatchError(errInjected))
		cluster.restart()
		execSQL(server, "CREATE USER '"+name+"'")
		execSQL(server, "GRANT SELECT ON mysql.* TO '"+name+"'")

		cluster.retry(user)
		Expect(cluster.fetch(user).Status.Message).To(HavePrefix("Ownership failed"))
		Expect(userLedgerRows(server, user)).To(BeEmpty())

		cluster.deleteResource(cluster.fetch(user))
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(userOnServer(server, name)).To(BeTrue())
	})

	It("does not take an account another user has since created", func() {
		cluster, server, user := newUser()
		other := isolatedUser("other-maker")
		other.Spec.Username, other.Status.Username = name, ""
		Expect(cluster.client.Create(ctx, other)).To(Succeed())

		cluster.stopBefore("CREATE USER")
		Expect(cluster.reconcile(user)).To(MatchError(errInjected))
		cluster.restart()
		cluster.retry(other)

		cluster.retry(user)
		Expect(cluster.fetch(user).Status.Message).To(HavePrefix("Ownership failed"))
		Expect(userLedgerRows(server, user)).To(BeEmpty())
		Expect(userLedgerRows(server, other)).To(Equal(map[string]string{string(other.UID): name}))
	})
})

var _ = Describe("An interrupted database creation", func() {

	const name = "halfmade"

	newDatabase := func() (*isolatedCluster, *gorm.DB, *mysqlv2alpha1.Database) {
		GinkgoHelper()
		database := isolatedDatabase("halfmade-db", name)
		cluster := newIsolatedCluster(database)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		return cluster, server, database
	}

	ledgerKeys := func(server *gorm.DB, database *mysqlv2alpha1.Database) []string {
		GinkgoHelper()
		uid := string(database.UID)
		rows, err := orm.DatabaseRows(server, testClusterID, uid, orm.CreateKey(uid))
		Expect(err).ToNot(HaveOccurred())
		keys := []string{}
		for key := range rows {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return keys
	}

	interruptions := []TableEntry{
		Entry("stopped after CREATE DATABASE",
			func(c *isolatedCluster, _ *mysqlv2alpha1.Database) { c.stopAfter("CREATE DATABASE `") }),
		Entry("with the reply to CREATE DATABASE lost",
			func(c *isolatedCluster, _ *mysqlv2alpha1.Database) { c.loseReply("CREATE DATABASE `") }),
		Entry("neither recorded nor dropped again",
			func(c *isolatedCluster, database *mysqlv2alpha1.Database) {
				c.failRecord(string(database.UID))
				failStatements(c.db, withSQL("DROP DATABASE"))
			}),
	}

	DescribeTable("is finished by a later pass",
		func(interrupt func(*isolatedCluster, *mysqlv2alpha1.Database)) {
			cluster, server, database := newDatabase()
			interrupt(cluster, database)
			Expect(cluster.reconcile(database)).To(MatchError(errInjected))
			Expect(databaseOnServer(server, name)).To(BeTrue())

			cluster.restart()
			Expect(cluster.reconcile(database)).To(Succeed())
			Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, database)).To(Succeed())
			Expect(database.Status.Message).To(Equal("Database in sync"))
			Expect(ledgerKeys(server, database)).To(Equal([]string{string(database.UID)}))
		},
		interruptions)

	DescribeTable("leaves no database behind when the resource is deleted",
		func(interrupt func(*isolatedCluster, *mysqlv2alpha1.Database)) {
			cluster, server, database := newDatabase()
			interrupt(cluster, database)
			Expect(cluster.reconcile(database)).To(MatchError(errInjected))

			cluster.restart()
			Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, database)).To(Succeed())
			cluster.deleteResource(database)
			Expect(cluster.reconcile(database)).To(Succeed())
			Expect(cluster.gone(database)).To(BeTrue())
			Expect(databaseOnServer(server, name)).To(BeFalse())
			Expect(ledgerKeys(server, database)).To(BeEmpty())
		},
		interruptions)

	It("does not take a database that holds something", func() {
		cluster, server, database := newDatabase()
		cluster.stopBefore("CREATE DATABASE `")
		Expect(cluster.reconcile(database)).To(MatchError(errInjected))
		cluster.restart()
		createTable(server, name)

		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, database)).To(Succeed())
		Expect(database.Status.Message).To(Equal("No permission to this database."))
		Expect(ledgerKeys(server, database)).To(BeEmpty())

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(databaseOnServer(server, name)).To(BeTrue())
	})

	It("does not take a database another resource has since created", func() {
		cluster, server, database := newDatabase()
		other := isolatedDatabase("other-halfmade", name)
		Expect(cluster.client.Create(ctx, other)).To(Succeed())

		cluster.stopBefore("CREATE DATABASE `")
		Expect(cluster.reconcile(database)).To(MatchError(errInjected))
		cluster.restart()
		Expect(cluster.reconcile(other)).To(Succeed())

		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.client.Get(ctx, requestFor(database).NamespacedName, database)).To(Succeed())
		Expect(database.Status.Message).To(Equal("No permission to this database."))
		Expect(ledgerKeys(server, database)).To(BeEmpty())
		Expect(ledgerKeys(server, other)).To(Equal([]string{string(other.UID)}))
	})
})
