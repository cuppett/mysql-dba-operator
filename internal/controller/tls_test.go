package controller

// spec.tlsOptions says what an account must use to connect, whether or not the
// spec also says how it authenticates.

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const (
	requiresSSL     = "ANY"
	requiresNothing = ""
)

// tlsUser is a DatabaseUser in an isolated cluster, and the ALTER USER
// statements its passes send.
type tlsUser struct {
	cluster *isolatedCluster
	server  *gorm.DB
	user    *mysqlv2alpha1.DatabaseUser
	alters  int
}

// newTLSUser is a user with a password, or, without one, with a plugin which
// needs none.
func newTLSUser(name string, withPassword bool, options *mysqlv2alpha1.TlsOptions) *tlsUser {
	GinkgoHelper()
	u := &tlsUser{server: serverDB()}
	DeferCleanup(forgetOnServer, u.server, []string{}, []string{name})
	if withPassword {
		user, secret := isolatedUserWithPassword(name, testPassword)
		user.Spec.TlsOptions = options
		u.user, u.cluster = user, newIsolatedCluster(user, secret)
	} else {
		u.user = isolatedUser(name)
		u.user.Spec.TlsOptions = options
		u.user.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{
			Plugin: passwordlessPlugins(u.server)[0],
		}
		u.cluster = newIsolatedCluster(u.user)
	}
	Expect(u.cluster.db.Callback().Raw().After("gorm:raw").Register("test:alters", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "ALTER USER") {
			u.alters++
		}
	})).To(Succeed())
	return u
}

// ask changes spec.tlsOptions.
func (u *tlsUser) ask(options *mysqlv2alpha1.TlsOptions) {
	GinkgoHelper()
	u.cluster.fetch(u.user).Spec.TlsOptions = options
	Expect(u.cluster.client.Update(ctx, u.user)).To(Succeed())
}

// userNoLongerAuthenticated is a user whose account was created with a
// password, with spec.authentication taken out since.
func userNoLongerAuthenticated(name string) *tlsUser {
	GinkgoHelper()
	u := newTLSUser(name, true, nil)
	Expect(u.cluster.reconcile(u.user)).To(Succeed())
	u.cluster.fetch(u.user).Spec.Authentication = nil
	Expect(u.cluster.client.Update(ctx, u.user)).To(Succeed())
	return u
}

// settles reconciles, expects the account to require what is given and the
// status to say so, and expects later passes to change nothing. It returns how
// many times the account was altered.
func (u *tlsUser) settles(requirement string, status *mysqlv2alpha1.TlsOptions) int {
	GinkgoHelper()
	before := u.alters
	Expect(u.cluster.reconcile(u.user)).To(Succeed())
	Expect(sslType(u.server, u.user.Name)).To(Equal(requirement))
	altered := u.alters - before

	before = u.alters
	for range 3 {
		Expect(u.cluster.reconcile(u.user)).To(Succeed())
	}
	Expect(u.alters-before).To(BeZero(), "altered again")
	Expect(sslType(u.server, u.user.Name)).To(Equal(requirement))
	Expect(u.cluster.fetch(u.user).Status.TlsOptions).To(Equal(status))
	return altered
}

var _ = Describe("The TLS requirement of an account", func() {

	required := &mysqlv2alpha1.TlsOptions{Required: mysqlv2alpha1.TlsRequired}
	none := &mysqlv2alpha1.TlsOptions{Required: mysqlv2alpha1.TlsNone}

	DescribeTable("is set as the account is created",
		func(name string, withPassword bool) {
			u := newTLSUser(name, withPassword, required.DeepCopy())
			Expect(u.settles(requiresSSL, required)).To(BeZero())
		},
		Entry("with a password", "tls-new-password", true),
		Entry("with a plugin and no password", "tls-new-plugin", false),
	)

	// existing is a user whose account is there, with authentication still in
	// the spec or not.
	existing := func(name string, authenticated bool) *tlsUser {
		GinkgoHelper()
		if authenticated {
			return newTLSUser(name, true, nil)
		}
		return userNoLongerAuthenticated(name)
	}

	DescribeTable("follows spec.tlsOptions, and is the default again once that is removed",
		func(name string, authenticated bool) {
			u := existing(name, authenticated)
			Expect(u.settles(requiresNothing, nil)).To(BeZero())

			u.ask(required.DeepCopy())
			Expect(u.settles(requiresSSL, required)).To(Equal(1))
			u.ask(none.DeepCopy())
			Expect(u.settles(requiresNothing, none)).To(Equal(1))
			u.ask(required.DeepCopy())
			Expect(u.settles(requiresSSL, required)).To(Equal(1))

			u.ask(nil)
			Expect(u.settles(requiresNothing, nil)).To(Equal(1))
			Expect(canLogIn(name, testPassword)).To(Succeed())
		},
		Entry("with a password", "tls-change-password", true),
		Entry("without authentication", "tls-change-bare", false),
	)

	DescribeTable("is left as it is when the operator never set it",
		func(name string, authenticated bool) {
			u := existing(name, authenticated)
			Expect(u.settles(requiresNothing, nil)).To(BeZero())
			execSQL(u.server, "ALTER USER '"+name+"' REQUIRE SSL")

			Expect(u.settles(requiresSSL, nil)).To(BeZero())
		},
		Entry("with a password", "tls-hand-password", true),
		Entry("without authentication", "tls-hand-bare", false),
	)

	It("is not lost when the account cannot be altered", func() {
		u := newTLSUser("tls-refused", true, required.DeepCopy())
		Expect(u.settles(requiresSSL, required)).To(BeZero())
		u.ask(nil)

		failStatements(u.cluster.db, withSQL("ALTER USER"))
		Expect(u.cluster.reconcile(u.user)).To(MatchError(errInjected))
		Expect(u.cluster.fetch(u.user).Status.TlsOptions).To(Equal(required))

		recoverStatements(u.cluster.db)
		Expect(u.cluster.reconcile(u.user)).To(Succeed())
		Expect(sslType(u.server, "tls-refused")).To(Equal(requiresNothing))
		Expect(u.cluster.fetch(u.user).Status.TlsOptions).To(BeNil())
	})
})
