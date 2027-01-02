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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// grantName is a name of the given length made only of the characters a
// schema or account name allows.
func grantName(length int) string {
	return strings.Repeat("a", length)
}

var _ = Describe("OwnershipGrant admission", func() {
	// The ledger stores managed_users.username as VARCHAR(32), so a longer
	// account grant name could never be written; the CRD rejects it up front
	// instead of failing deep inside a grant transaction.
	It("caps a DatabaseUser grant name at 32 characters", func() {
		grant := &mysqlv2alpha1.OwnershipGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "too-long-account-grant"},
			Spec: mysqlv2alpha1.OwnershipGrantSpec{
				ServerRef: grantServerRef(),
				Namespace: isolatedNamespace,
				Resource:  mysqlv2alpha1.GrantResourceDatabaseUser,
				Name:      grantName(33),
				Action:    mysqlv2alpha1.GrantActionAdopt,
			},
		}
		err := k8sClient.Create(ctx, grant)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("at most 32 characters"))

		grant.Name = "longest-account-grant"
		grant.Spec.Name = grantName(32)
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())
		DeferCleanup(deleteAndWait, grant)
	})

	// A database name may be longer, and the 32-character rule must not leak
	// onto Database grants.
	It("admits a longer Database grant name", func() {
		grant := &mysqlv2alpha1.OwnershipGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "long-database-grant"},
			Spec: mysqlv2alpha1.OwnershipGrantSpec{
				ServerRef: grantServerRef(),
				Namespace: isolatedNamespace,
				Resource:  mysqlv2alpha1.GrantResourceDatabase,
				Name:      grantName(48),
				Action:    mysqlv2alpha1.GrantActionAdopt,
			},
		}
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())
		DeferCleanup(deleteAndWait, grant)
	})
})
