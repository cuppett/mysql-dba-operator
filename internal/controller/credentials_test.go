package controller

// Passwords and password hashes stay out of everything the operator writes:
// its log, stdout and stderr, the errors it returns and the status.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/go-logr/logr"
	"github.com/go-sql-driver/mysql"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// randomTestCredential generates a synthetic runtime password for leak-check
// tests so no high-entropy credential literals sit in the test source.
func randomTestCredential(prefix string, randomBytes int) string {
	raw := make([]byte, randomBytes)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return prefix + "-" + hex.EncodeToString(raw)
}

var (
	firstPassword = randomTestCredential("synthetic-first", 8)
	nextPassword  = randomTestCredential("synthetic-rotated", 8)
)

var (
	defaultVerbosity = []string{}
	mostVerbose      = []string{"--zap-log-level=127", "--zap-stacktrace-level=info"}
)

// operatorLogger is the logger the operator would build from the arguments.
func operatorLogger(output *bytes.Buffer, args []string) logr.Logger {
	GinkgoHelper()
	options := zap.Options{Development: true}
	flags := flag.NewFlagSet("operator", flag.ContinueOnError)
	options.BindFlags(flags)
	Expect(flags.Parse(args)).To(Succeed())
	return zap.New(zap.UseFlagOptions(&options), zap.WriteTo(output))
}

// captureOutput sends stdout and stderr to a file until the returned function
// is called, which gives what was written.
func captureOutput() func() string {
	GinkgoHelper()
	file, err := os.CreateTemp(GinkgoT().TempDir(), "output")
	Expect(err).ToNot(HaveOccurred())
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = file, file
	restore := func() { os.Stdout, os.Stderr = stdout, stderr }
	DeferCleanup(restore)
	return func() string {
		GinkgoHelper()
		restore()
		written, err := os.ReadFile(file.Name())
		Expect(err).ToNot(HaveOccurred())
		return string(written)
	}
}

// quoteBack spoils the next statements that set a password, so that the server
// answers with a syntax error quoting them.
func quoteBack(db *gorm.DB) {
	GinkgoHelper()
	Expect(db.Callback().Raw().Before("gorm:raw").Register("test:spoil", func(tx *gorm.DB) {
		statement := tx.Statement.SQL.String()
		if strings.Contains(statement, "IDENTIFIED ") {
			tx.Statement.SQL.Reset()
			tx.Statement.SQL.WriteString(strings.Replace(statement, "IDENTIFIED ", "IDENTIFIED BOGUS ", 1))
		}
	})).To(Succeed())
}

// expectWithout checks that none of the texts holds a secret or a statement
// that sets one.
func expectWithout(secrets []string, texts map[string]string) {
	GinkgoHelper()
	for where, text := range texts {
		for _, secret := range append(secrets, "IDENTIFIED") {
			Expect(strings.Contains(text, secret)).To(BeFalse(), "%q in the %s:\n%s", secret, where, text)
		}
	}
}

func statusOf(cluster *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) string {
	GinkgoHelper()
	status, err := json.Marshal(cluster.fetch(user).Status)
	Expect(err).ToNot(HaveOccurred())
	return string(status)
}

var _ = Describe("Credentials", func() {

	const name = "secretive"

	DescribeTable("are not written when a statement fails",
		func(operation string, spoil bool, verbosity []string) {
			output := captureOutput()
			user, secret := isolatedUserWithPassword(name, firstPassword)
			cluster := newIsolatedCluster(user, secret)
			logged := &bytes.Buffer{}
			log := operatorLogger(logged, verbosity)
			cluster.users.Log = log
			server := serverDB()
			DeferCleanup(forgetOnServer, server, []string{}, []string{name})

			if operation == "alter user" {
				Expect(cluster.reconcile(user)).To(Succeed())
				Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
				secret.Data["password"] = []byte(nextPassword)
				Expect(cluster.client.Update(ctx, secret)).To(Succeed())
			}
			if spoil {
				quoteBack(cluster.db)
			} else {
				// No server has this plugin.
				cluster.fetch(user).Spec.Authentication.Plugin = "no_such_plugin"
				Expect(cluster.client.Update(ctx, user)).To(Succeed())
			}

			err := cluster.reconcile(user)
			var serverError *mysql.MySQLError
			Expect(errors.As(err, &serverError)).To(BeTrue(), "%v", err)
			// As controller-runtime does with what Reconcile returns.
			log.Error(err, "Reconciler error")

			expectWithout([]string{firstPassword, nextPassword}, map[string]string{
				"log":            logged.String(),
				"output":         output(),
				"returned error": fmt.Sprintf("%v\n%+v", err, err),
				"status":         statusOf(cluster, user),
			})
			Expect(err).To(MatchError(ContainSubstring(operation)))
			Expect(logged.String()).To(And(
				ContainSubstring(`"Operation": "`+operation+`"`),
				ContainSubstring(fmt.Sprintf("Error %d", serverError.Number)),
				ContainSubstring(ServerAdminConnection.Spec.Host),
				ContainSubstring(isolatedNamespace),
				ContainSubstring(name),
			))
		},
		Entry("creating a user", "create user", false, defaultVerbosity),
		Entry("creating a user, at the most verbose", "create user", false, mostVerbose),
		Entry("creating a user, quoted by the server", "create user", true, defaultVerbosity),
		Entry("creating a user, quoted by the server, at the most verbose", "create user", true, mostVerbose),
		Entry("changing a password", "alter user", false, defaultVerbosity),
		Entry("changing a password, at the most verbose", "alter user", false, mostVerbose),
		Entry("changing a password, quoted by the server", "alter user", true, defaultVerbosity),
		Entry("changing a password, quoted by the server, at the most verbose", "alter user", true, mostVerbose),
	)

	It("are what the server quotes back in those specs", func() {
		server, err := serverDB().DB()
		Expect(err).ToNot(HaveOccurred())
		// Run past the operator's own connection handling.
		_, err = server.Exec("CREATE USER 'nobody-made' IDENTIFIED BOGUS BY '" + firstPassword + "'")
		Expect(err).To(MatchError(ContainSubstring(firstPassword)))
	})

	It("are withheld for a statement the operator does not know", func() {
		output := captureOutput()
		cluster := newIsolatedCluster()

		err := cluster.db.Exec("SET PASSWORD FOR BOGUS '" + firstPassword + "'").Error
		Expect(err).To(MatchError(ContainSubstring("Error 1064")))
		rows := []string{}
		scanErr := cluster.db.Raw("SET PASSWORD FOR BOGUS '" + firstPassword + "'").Scan(&rows).Error
		Expect(scanErr).To(MatchError(ContainSubstring("Error 1064")))

		expectWithout([]string{firstPassword}, map[string]string{
			"errors": fmt.Sprintf("%v\n%v", err, scanErr),
			"output": output(),
		})
	})

	It("leave the server's message on statements that hold none", func() {
		cluster := newIsolatedCluster()

		Expect(cluster.db.Exec("DROP DATABASE no_such_database").Error).To(
			MatchError(ContainSubstring("no_such_database")))
		Expect(cluster.db.Exec("RENAME USER 'no_such_user' TO 'other'").Error).To(
			MatchError(ContainSubstring("RENAME USER")))
	})

	It("do not reach the status with the grants", func() {
		output := captureOutput()
		user, secret := isolatedUserWithPassword(name, firstPassword)
		cluster := newIsolatedCluster(user, secret)
		logged := &bytes.Buffer{}
		cluster.users.Log = operatorLogger(logged, mostVerbose)
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})
		Expect(cluster.reconcile(user)).To(Succeed())

		// With a role, MariaDB no longer prints the account's own line first.
		execSQL(server, "CREATE ROLE secretive_role")
		DeferCleanup(func() { execSQL(server, "DROP ROLE secretive_role") })
		execSQL(server, "GRANT secretive_role TO '"+name+"'@'%'")
		execSQL(server, "GRANT PROCESS ON *.* TO '"+name+"'@'%'")
		Expect(cluster.reconcile(user)).To(Succeed())

		Expect(cluster.fetch(user).Status.Grants).ToNot(BeEmpty())
		expectWithout([]string{firstPassword, nativeHash(firstPassword)}, map[string]string{
			"log":    logged.String(),
			"output": output(),
			"status": statusOf(cluster, user),
		})
	})
})

// nativeHash is the password as mysql_native_password stores it.
func nativeHash(password string) string {
	first := sha1.Sum([]byte(password))
	second := sha1.Sum(first[:])
	return fmt.Sprintf("*%X", second[:])
}
