package controller

// spec.characterSet and spec.collate may each be given alone. A character set
// alone takes its default collation, a collation alone takes the character set
// it belongs to, and with neither the server's defaults apply.

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// formedDatabase is a Database in an isolated cluster, and the ALTER DATABASE
// statements its passes send.
type formedDatabase struct {
	cluster  *isolatedCluster
	server   *gorm.DB
	database *mysqlv2alpha1.Database
	alters   int
}

func countAlters(cluster *isolatedCluster, alters *int) {
	GinkgoHelper()
	Expect(cluster.db.Callback().Raw().After("gorm:raw").Register("test:alters", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "ALTER DATABASE") {
			*alters++
		}
	})).To(Succeed())
}

func newFormedDatabase(name string, charset string, collate string) *formedDatabase {
	GinkgoHelper()
	databaseName := strings.ReplaceAll(name, "-", "_")
	d := &formedDatabase{server: serverDB(), database: isolatedDatabase(name, databaseName)}
	d.database.Spec.CharacterSet, d.database.Spec.Collate = charset, collate
	DeferCleanup(forgetOnServer, d.server, []string{databaseName}, []string{})
	d.cluster = newIsolatedCluster(d.database)
	countAlters(d.cluster, &d.alters)
	return d
}

func (d *formedDatabase) ask(charset string, collate string) {
	GinkgoHelper()
	database := d.fetch()
	database.Spec.CharacterSet, database.Spec.Collate = charset, collate
	Expect(d.cluster.client.Update(ctx, database)).To(Succeed())
}

func (d *formedDatabase) fetch() *mysqlv2alpha1.Database {
	GinkgoHelper()
	Expect(d.cluster.client.Get(ctx, requestFor(d.database).NamespacedName, d.database)).To(Succeed())
	return d.database
}

// onServer is the character set and collation the database has.
func onServer(server *gorm.DB, name string) [2]string {
	GinkgoHelper()
	schema, err := orm.DatabaseExists(server, name)
	Expect(err).ToNot(HaveOccurred())
	Expect(schema).ToNot(BeNil(), "no database %s", name)
	return [2]string{schema.DefaultCharacterSet, schema.DefaultCollation}
}

// settles reconciles, expects the database and its status to have what is
// given, and expects later passes to change nothing. It returns how many times
// the database was altered.
func (d *formedDatabase) settles(want [2]string) int {
	GinkgoHelper()
	before := d.alters
	Expect(d.cluster.reconcile(d.database)).To(Succeed())
	Expect(onServer(d.server, d.database.Spec.Name)).To(Equal(want))
	altered := d.alters - before

	before = d.alters
	for range 3 {
		Expect(d.cluster.reconcile(d.database)).To(Succeed())
	}
	Expect(d.alters-before).To(BeZero(), "altered again")
	status := d.fetch().Status
	Expect([2]string{status.CharacterSet, status.Collate}).To(Equal(want))
	Expect(meta.IsStatusConditionTrue(status.Conditions, mysqlv2alpha1.DatabaseValid)).To(BeTrue())
	return altered
}

// catalog returns the server's defaults, and each character set's default
// collation.
func catalog() (serverDefaults [2]string, defaults map[string]string) {
	GinkgoHelper()
	status := fetchAdminConnection().Status
	defaults = map[string]string{}
	for _, charset := range status.AvailableCharsets {
		defaults[charset.Name] = charset.DefaultCollation
	}
	return [2]string{status.CharacterSet, status.Collation}, defaults
}

var _ = Describe("A database's character set and collation", func() {

	DescribeTable("may each be given alone",
		func(name string, charset string, collate string, reason string) {
			serverDefaults, defaults := catalog()
			want := serverDefaults
			switch {
			case collate != "":
				want = [2]string{"latin1", collate}
			case charset != "":
				want = [2]string{charset, defaults[charset]}
			}
			d := newFormedDatabase(name, charset, collate)

			Expect(d.settles(want)).To(BeZero())

			condition := meta.FindStatusCondition(d.fetch().Status.Conditions, mysqlv2alpha1.DatabaseValid)
			Expect(condition.Reason).To(Equal(reason))
		},
		Entry("the character set", "form-charset", "latin1", "",
			mysqlv2alpha1.DatabaseReasonValidationSucceeded),
		Entry("the collation", "form-collate", "", "latin1_bin",
			mysqlv2alpha1.DatabaseReasonCollationNotDefault),
		Entry("both", "form-both", "latin1", "latin1_bin",
			mysqlv2alpha1.DatabaseReasonCollationNotDefault),
		Entry("neither", "form-neither", "", "",
			mysqlv2alpha1.DatabaseReasonValidationSucceeded),
	)

	// Catalogs differ between servers, and do not all list every default.
	It("work for every character set the server has, with either alone", func() {
		_, defaults := catalog()
		Expect(defaults).ToNot(BeEmpty())
		server := serverDB()
		cluster := newIsolatedCluster()
		alters := 0
		countAlters(cluster, &alters)

		for charset, collation := range defaults {
			for suffix, spec := range map[string][2]string{"s": {charset, ""}, "c": {"", collation}} {
				name := "every_" + charset + "_" + suffix
				database := isolatedDatabase(strings.ReplaceAll(name, "_", "-"), name)
				database.Spec.CharacterSet, database.Spec.Collate = spec[0], spec[1]
				Expect(cluster.client.Create(ctx, database)).To(Succeed())
				DeferCleanup(forgetOnServer, server, []string{name}, []string{})

				for range 3 {
					Expect(cluster.reconcile(database)).To(Succeed())
				}

				Expect(onServer(server, name)).To(Equal([2]string{charset, collation}), "%v", spec)
			}
		}
		Expect(alters).To(BeZero())
	})

	It("are what the spec says after moving between the forms", func() {
		serverDefaults, defaults := catalog()
		latin := [2]string{"latin1", defaults["latin1"]}
		binary := [2]string{"latin1", "latin1_bin"}
		d := newFormedDatabase("form-moving", "", "")
		Expect(d.settles(serverDefaults)).To(BeZero())

		for _, step := range []struct {
			charset, collate string
			want             [2]string
		}{
			{"latin1", "", latin},
			{"", "latin1_bin", binary},
			{"latin1", "", latin},
			{"utf8mb4", "utf8mb4_bin", [2]string{"utf8mb4", "utf8mb4_bin"}},
			{"utf8mb4", "", [2]string{"utf8mb4", defaults["utf8mb4"]}},
			{"latin1", "latin1_bin", binary},
			// Taken out of the spec, so back to the server's defaults.
			{"", "", serverDefaults},
		} {
			d.ask(step.charset, step.collate)
			Expect(d.settles(step.want)).To(Equal(1), "%q %q", step.charset, step.collate)
		}
		Expect(d.fetch().Status.AppliedCharacterSet).To(BeEmpty())
		Expect(d.fetch().Status.AppliedCollate).To(BeEmpty())
	})

	It("are left as they are where the spec never named them", func() {
		d := newFormedDatabase("form-unnamed", "", "")
		serverDefaults, defaults := catalog()
		Expect(d.settles(serverDefaults)).To(BeZero())

		execSQL(d.server, "ALTER DATABASE form_unnamed CHARACTER SET latin1")

		Expect(d.settles([2]string{"latin1", defaults["latin1"]})).To(BeZero())
	})

	DescribeTable("are put back when changed on the server",
		func(name string, charset string, collate string, change string) {
			_, defaults := catalog()
			want := [2]string{"latin1", defaults["latin1"]}
			if collate != "" {
				want = [2]string{"latin1", collate}
			}
			d := newFormedDatabase(name, charset, collate)
			Expect(d.settles(want)).To(BeZero())

			execSQL(d.server, "ALTER DATABASE "+d.database.Spec.Name+" "+change)

			Expect(d.settles(want)).To(Equal(1))
		},
		Entry("the collation, under a character set alone", "back-charset", "latin1", "",
			"COLLATE latin1_bin"),
		Entry("the character set, under a collation alone", "back-collate", "", "latin1_bin",
			"CHARACTER SET utf8mb4"),
	)

	It("are not reported as changed while the server refuses the change", func() {
		serverDefaults, defaults := catalog()
		d := newFormedDatabase("form-refused", "latin1", "")
		latin := [2]string{"latin1", defaults["latin1"]}
		Expect(d.settles(latin)).To(BeZero())
		d.ask("", "")

		failStatements(d.cluster.db, withSQL("ALTER DATABASE"))
		Expect(d.cluster.reconcile(d.database)).To(MatchError(errInjected))
		status := d.fetch().Status
		Expect([2]string{status.CharacterSet, status.Collate}).To(Equal(latin))
		Expect(status.AppliedCharacterSet).To(Equal("latin1"))

		recoverStatements(d.cluster.db)
		Expect(d.settles(serverDefaults)).To(Equal(1))
	})

	DescribeTable("are refused when the server has no such thing",
		func(name string, charset string, collate string, reason string) {
			d := newFormedDatabase(name, charset, collate)

			Expect(d.cluster.reconcile(d.database)).To(Succeed())

			condition := meta.FindStatusCondition(d.fetch().Status.Conditions, mysqlv2alpha1.DatabaseValid)
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(reason))
			Expect(databaseOnServer(d.server, d.database.Spec.Name)).To(BeFalse())
		},
		Entry("an unknown collation alone", "none-collate", "", "no_such_collation",
			mysqlv2alpha1.DatabaseReasonCollationNotSupported),
		Entry("an unknown character set alone", "none-charset", "no_such_charset", "",
			mysqlv2alpha1.DatabaseReasonCharsetNotSupported),
		Entry("a collation of another character set", "none-pair", "latin1", "utf8mb4_bin",
			mysqlv2alpha1.DatabaseReasonCollationNotSupported),
	)
})
