package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// User host scoping (#225): the account identity is (username, host).

func accountOnServer(db *gorm.DB, username, host string) bool {
	GinkgoHelper()
	user, err := orm.UserExists(db, username, host)
	Expect(err).ToNot(HaveOccurred())
	return user != nil
}

func dropAccounts(db *gorm.DB, username string, hosts ...string) {
	for _, host := range hosts {
		db.Exec("DROP USER IF EXISTS " + mysqlv2alpha1.QuotedAccount(username, host))
	}
	db.Delete(&orm.ManagedUser{}, "username = ?", username)
}

var _ = Describe("DatabaseUser host admission (#225)", func() {
	DescribeTable("host shapes rejected by CEL",
		func(host string) {
			user := &mysqlv2alpha1.DatabaseUser{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-host", Namespace: adminNamespace},
				Spec: mysqlv2alpha1.DatabaseUserSpec{
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: ServerAdminConnection.Name},
					Username:        "bad-host-user",
					Host:            host,
				},
			}
			Expect(k8sClient.Create(ctx, user, client.DryRunAll)).To(HaveOccurred())
		},
		Entry("quote", "10.0.%'"),
		Entry("backslash", `10.0.\%`),
		Entry("space", "10.0 %"),
		Entry("at sign", "user@%"),
		Entry("semicolon", "10.0.;%"),
	)

	It("accepts a valid host and rejects changing it", func() {
		user := &mysqlv2alpha1.DatabaseUser{
			ObjectMeta: metav1.ObjectMeta{Name: "immutable-host", Namespace: adminNamespace},
			Spec: mysqlv2alpha1.DatabaseUserSpec{
				AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: ServerAdminConnection.Name},
				Username:        "immutable-host-user",
				Host:            "10.244.%",
			},
		}
		Expect(k8sClient.Create(ctx, user)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(user) })

		Eventually(func() error {
			fresh := &mysqlv2alpha1.DatabaseUser{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
			fresh.Spec.Host = "%"
			return k8sClient.Update(ctx, fresh)
		}).WithContext(ctx).WithTimeout(30 * time.Second).Should(MatchError(ContainSubstring("host is immutable")))
	})
})

var _ = Describe("DatabaseUser host scoping (#225)", func() {
	It("creates the account at spec.host only", func() {
		server := serverDB()
		const name = "hosted-user"
		DeferCleanup(dropAccounts, server, name, "%", "10.244.%")

		user := isolatedUser(name)
		user.Spec.Host = "10.244.%"
		cluster := newIsolatedCluster(user)
		reconcileAll(cluster, 2, user)

		Expect(accountOnServer(server, name, "10.244.%")).To(BeTrue())
		Expect(accountOnServer(server, name, "%")).To(BeFalse())
		rows, err := orm.UserRecords(server, testClusterID, name, "10.244.%")
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Host).To(Equal("10.244.%"))
	})

	It("keeps the same username at two hosts apart, grants included", func() {
		server := serverDB()
		const name, dbName = "shared-name", "hosted_db"
		DeferCleanup(func() {
			dropAccounts(server, name, "%", "10.244.%")
			server.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
			server.Delete(&orm.ManagedDatabase{}, "database_name = ?", dbName)
		})
		database := isolatedDatabase("hosted-db", dbName)
		perm := mysqlv2alpha1.DatabasePermission{Name: "hosted-db", Grants: []string{"SELECT"}}

		any := isolatedUser(name, perm)
		cluster := newIsolatedCluster(database, any)
		reconcileAll(cluster, 2, database, any)

		// A second resource for the same username, at a scoped host.
		scoped := isolatedUser(name, perm)
		scoped.Name = "hosted-scoped"
		scoped.UID = types.UID("user-hosted-scoped")
		scoped.Spec.Host = "10.244.%"
		cluster2 := newIsolatedCluster(database, scoped)
		reconcileAll(cluster2, 2, database, scoped)

		Expect(accountOnServer(server, name, "%")).To(BeTrue())
		Expect(accountOnServer(server, name, "10.244.%")).To(BeTrue())
		// Each host's grants are its own.
		anyGrants, err := orm.AccountDatabaseGrants(server, name, "%")
		Expect(err).ToNot(HaveOccurred())
		Expect(anyGrants).To(HaveLen(1))
		scopedGrants, err := orm.AccountDatabaseGrants(server, name, "10.244.%")
		Expect(err).ToNot(HaveOccurred())
		Expect(scopedGrants).To(HaveLen(1))
		Expect(orm.UserRecords(server, testClusterID, name, "%")).To(HaveLen(1))
		Expect(orm.UserRecords(server, testClusterID, name, "10.244.%")).To(HaveLen(1))
	})

	It("renames within the host", func() {
		server := serverDB()
		const oldName, newName = "hosted-old", "hosted-new"
		DeferCleanup(dropAccounts, server, oldName, "%", "10.244.%")
		DeferCleanup(dropAccounts, server, newName, "%", "10.244.%")

		user := isolatedUser(oldName)
		user.Spec.Host = "10.244.%"
		cluster := newIsolatedCluster(user)
		reconcileAll(cluster, 2, user)
		Expect(accountOnServer(server, oldName, "10.244.%")).To(BeTrue())

		fresh := &mysqlv2alpha1.DatabaseUser{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
		fresh.Spec.Username = newName
		Expect(cluster.client.Update(ctx, fresh)).To(Succeed())
		reconcileAll(cluster, 2, fresh)

		Expect(accountOnServer(server, oldName, "10.244.%")).To(BeFalse())
		Expect(accountOnServer(server, newName, "10.244.%")).To(BeTrue())
		Expect(accountOnServer(server, newName, "%")).To(BeFalse())
	})

	It("deleting one host leaves the other", func() {
		server := serverDB()
		const name = "twin-user"
		DeferCleanup(dropAccounts, server, name, "%", "10.244.%")

		any := isolatedUser(name)
		cluster := newIsolatedCluster(any)
		reconcileAll(cluster, 2, any)
		scoped := isolatedUser(name)
		scoped.Name = "twin-scoped"
		scoped.UID = types.UID("user-twin-scoped")
		scoped.Spec.Host = "10.244.%"
		scoped.Spec.ReclaimPolicy = &mysqlv2alpha1.ReclaimPolicy{Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}
		cluster2 := newIsolatedCluster(scoped)
		reconcileAll(cluster2, 2, scoped)
		Expect(accountOnServer(server, name, "%")).To(BeTrue())
		Expect(accountOnServer(server, name, "10.244.%")).To(BeTrue())

		cluster2.deleteResource(cluster2.fetch(scoped))
		Expect(cluster2.reconcile(scoped)).To(Succeed())
		Expect(cluster2.gone(scoped)).To(BeTrue())
		Expect(accountOnServer(server, name, "10.244.%")).To(BeFalse())
		Expect(accountOnServer(server, name, "%")).To(BeTrue())
		rows, err := orm.UserRows(server, testClusterID, orm.TombstoneUserKey(testClusterID, name, "10.244.%"))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(HaveKey(orm.TombstoneUserKey(testClusterID, name, "10.244.%")))
	})

	It("defaults to '%' when host is omitted", func() {
		Expect((&mysqlv2alpha1.DatabaseUser{}).EffectiveHost()).To(Equal("%"))
		Expect((&mysqlv2alpha1.DatabaseUser{Spec: mysqlv2alpha1.DatabaseUserSpec{Host: "10.0.%"}}).EffectiveHost()).To(Equal("10.0.%"))
	})
})
