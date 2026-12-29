/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"time"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// fetchDatabase fetches a fresh copy of the Database with the given name in
// the admin namespace.
func fetchDatabase(name string) *mysqlv2alpha1.Database {
	database := &mysqlv2alpha1.Database{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: adminNamespace, Name: name}, database)).To(Succeed())
	return database
}

// fetchAdminConnection fetches the suite's AdminConnection, waiting for the
// reconciler to report the server's default character set and collation.
func fetchAdminConnection() *mysqlv2alpha1.AdminConnection {
	var adminConnection *mysqlv2alpha1.AdminConnection
	Eventually(func() bool {
		adminConnection = &mysqlv2alpha1.AdminConnection{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: adminNamespace, Name: ServerAdminConnection.Name}, adminConnection)).To(Succeed())
		return adminConnection.Status.CharacterSet != "" && adminConnection.Status.Collation != ""
	}, "60s", "1s").Should(BeTrue())
	return adminConnection
}

var _ = Describe("Database validation", func() {

	DescribeTable("Name rules (enforced by CEL in the CRD schema)",
		func(name string) {
			database := &mysqlv2alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namerules",
					Namespace: adminNamespace,
				},
				Spec: mysqlv2alpha1.DatabaseSpec{
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Name: name,
				},
			}
			err := k8sClient.Create(ctx, database)
			Expect(err).To(HaveOccurred())
		},
		Entry("should not allow names with question mark", "test?test"),
		Entry("should not allow names with asterisks", "test*test"),
		Entry("should not allow names with backticks", "test`test"),
		Entry("should not allow names with backslashes", `test\test`),
		Entry("should not allow long names", "test0123456789012345678901234567890123456789012345678901234567890123456789"),
	)

	Describe("Immutability (enforced by CEL in the CRD schema)", func() {
		It("should not allow changing spec.name", func() {
			database := &mysqlv2alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "immutable-name",
					Namespace: adminNamespace,
				},
				Spec: mysqlv2alpha1.DatabaseSpec{
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Name: "test",
				},
			}
			Expect(k8sClient.Create(ctx, database)).To(Succeed())
			DeferCleanup(func() {
				deleteAndWait(database)
			})

			// Fetch a fresh copy and retry on 409 conflicts: the reconciler may
			// have added the finalizer between our create and this update.
			Eventually(func() error {
				fresh := fetchDatabase("immutable-name")
				fresh.Spec.Name = "test2"
				return k8sClient.Update(ctx, fresh)
			}).WithContext(ctx).WithTimeout(30 * time.Second).Should(MatchError(ContainSubstring("name is immutable")))
		})

		It("should allow changing something else", func() {
			database := &mysqlv2alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "mutable-other",
					Namespace: adminNamespace,
				},
				Spec: mysqlv2alpha1.DatabaseSpec{
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Name: "test",
				},
			}
			Expect(k8sClient.Create(ctx, database)).To(Succeed())
			DeferCleanup(func() {
				deleteAndWait(database)
			})

			// Fetch a fresh copy and retry on 409 conflicts: the reconciler may
			// have added the finalizer between our create and this update.
			Eventually(func() error {
				fresh := fetchDatabase("mutable-other")
				fresh.Spec.CharacterSet = "utf8mb4"
				return k8sClient.Update(ctx, fresh)
			}).WithContext(ctx).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})

	DescribeTable("Charset and collation validation (reported by the reconciler)",
		func(name string, charset string, collation string, expectStatus metav1.ConditionStatus, expectReason string) {
			database := &mysqlv2alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: adminNamespace,
				},
				Spec: mysqlv2alpha1.DatabaseSpec{
					Name: name,
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					CharacterSet: charset,
					Collate:      collation,
				},
			}
			Expect(k8sClient.Create(ctx, database)).To(Succeed())
			DeferCleanup(func() {
				deleteAndWait(database)
			})

			Eventually(func() string {
				condition := meta.FindStatusCondition(fetchDatabase(name).Status.Conditions, mysqlv2alpha1.DatabaseValid)
				if condition == nil {
					return ""
				}
				return string(condition.Status) + "/" + condition.Reason
			}, "30s", "1s").Should(Equal(string(expectStatus) + "/" + expectReason))
		},
		Entry("Defaults", "default-charset-collate", "", "", metav1.ConditionTrue, mysqlv2alpha1.DatabaseReasonValidationSucceeded),
		Entry("Bad charset", "bad-charset", "foo", "", metav1.ConditionFalse, mysqlv2alpha1.DatabaseReasonCharsetNotSupported),
		Entry("Bad collation for charset", "bad-collate", "utf8mb4", "foo", metav1.ConditionFalse, mysqlv2alpha1.DatabaseReasonCollationNotSupported),
		// utf8mb4_bin is listed under utf8mb4 on every server flavor and is
		// never a charset default, so "valid but not the default" holds
		// everywhere.
		Entry("Non default collation for charset", "non-default-collate", "utf8mb4", "utf8mb4_bin", metav1.ConditionTrue, mysqlv2alpha1.DatabaseReasonCollationNotDefault),
	)

	It("Good combination (the server's own reported default pair)", func() {
		adminConnection := fetchAdminConnection()

		database := &mysqlv2alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "server-default-combo",
				Namespace: adminNamespace,
			},
			Spec: mysqlv2alpha1.DatabaseSpec{
				AdminConnection: mysqlv2alpha1.AdminConnectionRef{
					Name: ServerAdminConnection.Name,
				},
				Name:         "server-default-combo",
				CharacterSet: adminConnection.Status.CharacterSet,
				Collate:      adminConnection.Status.Collation,
			},
		}
		Expect(k8sClient.Create(ctx, database)).To(Succeed())
		DeferCleanup(func() {
			deleteAndWait(database)
		})

		Eventually(func() string {
			condition := meta.FindStatusCondition(fetchDatabase("server-default-combo").Status.Conditions, mysqlv2alpha1.DatabaseValid)
			if condition == nil {
				return ""
			}
			return string(condition.Status) + "/" + condition.Reason
		}, "30s", "1s").Should(Equal(string(metav1.ConditionTrue) + "/" + mysqlv2alpha1.DatabaseReasonValidationSucceeded))
	})

	Describe("Reclaim policy rules (enforced by CEL in the CRD schema)", func() {
		newDatabaseForPolicy := func(name string, policy *mysqlv2alpha1.ReclaimPolicy) *mysqlv2alpha1.Database {
			return &mysqlv2alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adminNamespace},
				Spec: mysqlv2alpha1.DatabaseSpec{
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: ServerAdminConnection.Name},
					Name:            "cel-policy-db",
					ReclaimPolicy:   policy,
				},
			}
		}
		newUserForPolicy := func(name string, policy *mysqlv2alpha1.ReclaimPolicy) *mysqlv2alpha1.DatabaseUser {
			return &mysqlv2alpha1.DatabaseUser{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adminNamespace},
				Spec: mysqlv2alpha1.DatabaseUserSpec{
					AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: ServerAdminConnection.Name},
					Username:        "cel-policy-user",
					ReclaimPolicy:   policy,
				},
			}
		}
		newAdminForPolicy := func(name string, policy *mysqlv2alpha1.ReclaimPolicy) *mysqlv2alpha1.AdminConnection {
			return &mysqlv2alpha1.AdminConnection{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adminNamespace},
				Spec: mysqlv2alpha1.AdminConnectionSpec{
					Host:                 ServerAdminConnection.Spec.Host,
					Port:                 1,
					DefaultReclaimPolicy: policy,
				},
			}
		}
		policy := func(data, binding string) *mysqlv2alpha1.ReclaimPolicy {
			return &mysqlv2alpha1.ReclaimPolicy{Data: data, Binding: binding}
		}
		DescribeTable("Database.spec.reclaimPolicy", func(policy *mysqlv2alpha1.ReclaimPolicy, valid bool) {
			database := newDatabaseForPolicy("cel-db-policy", policy)
			err := k8sClient.Create(ctx, database)
			if !valid {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).ToNot(HaveOccurred())
			deleteAndWait(database)
		},
			Entry("is optional when omitted", (*mysqlv2alpha1.ReclaimPolicy)(nil), true),
			Entry("accepts data: Retain", policy(mysqlv2alpha1.ReclaimRetain, ""), true),
			Entry("accepts data: Delete", policy(mysqlv2alpha1.ReclaimDelete, ""), true),
			Entry("accepts binding: Retain", policy("", mysqlv2alpha1.ReclaimRetain), true),
			Entry("accepts binding: Delete", policy("", mysqlv2alpha1.ReclaimDelete), true),
			Entry("accepts both axes", policy(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimDelete), true),
			Entry("refuses an unknown data value", policy("Purge", ""), false),
			Entry("refuses an unknown binding value", policy("", "Purge"), false),
			Entry("refuses lower case data", policy("retain", ""), false),
			Entry("refuses lower case binding", policy("", "retain"), false),
		)
		DescribeTable("DatabaseUser.spec.reclaimPolicy", func(policy *mysqlv2alpha1.ReclaimPolicy, valid bool) {
			user := newUserForPolicy("cel-user-policy", policy)
			err := k8sClient.Create(ctx, user)
			if !valid {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).ToNot(HaveOccurred())
			deleteAndWait(user)
		},
			Entry("is optional when omitted", (*mysqlv2alpha1.ReclaimPolicy)(nil), true),
			Entry("accepts data: Retain", policy(mysqlv2alpha1.ReclaimRetain, ""), true),
			Entry("accepts data: Delete", policy(mysqlv2alpha1.ReclaimDelete, ""), true),
			Entry("accepts binding: Retain", policy("", mysqlv2alpha1.ReclaimRetain), true),
			Entry("accepts binding: Delete", policy("", mysqlv2alpha1.ReclaimDelete), true),
			Entry("accepts both axes", policy(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimDelete), true),
			Entry("refuses an unknown data value", policy("Purge", ""), false),
			Entry("refuses an unknown binding value", policy("", "Purge"), false),
			Entry("refuses lower case data", policy("retain", ""), false),
			Entry("refuses lower case binding", policy("", "retain"), false),
		)
		DescribeTable("AdminConnection.spec.defaultReclaimPolicy", func(policy *mysqlv2alpha1.ReclaimPolicy, valid bool) {
			admin := newAdminForPolicy("cel-admin-policy", policy)
			err := k8sClient.Create(ctx, admin)
			if !valid {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).ToNot(HaveOccurred())
			deleteAndWait(admin)
		},
			Entry("is optional when omitted", (*mysqlv2alpha1.ReclaimPolicy)(nil), true),
			Entry("accepts data: Retain", policy(mysqlv2alpha1.ReclaimRetain, ""), true),
			Entry("accepts data: Delete", policy(mysqlv2alpha1.ReclaimDelete, ""), true),
			Entry("accepts binding: Retain", policy("", mysqlv2alpha1.ReclaimRetain), true),
			Entry("accepts binding: Delete", policy("", mysqlv2alpha1.ReclaimDelete), true),
			Entry("accepts both axes", policy(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimDelete), true),
			Entry("refuses an unknown data value", policy("Purge", ""), false),
			Entry("refuses an unknown binding value", policy("", "Purge"), false),
			Entry("refuses lower case data", policy("retain", ""), false),
			Entry("refuses lower case binding", policy("", "retain"), false),
		)
	})
})
