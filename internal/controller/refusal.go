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
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// msgFurtherReconcileFailed is the status message a resource carries while its
// AdminConnection cannot be used: the next pass may succeed without the spec
// changing.
const msgFurtherReconcileFailed = "Failed to further reconcile against current admin connection."

// errNoAdminNamespace stops a controller from starting without being told the
// admin namespace, which would leave every AdminConnection usable only from its
// own namespace.
var errNoAdminNamespace = errors.New("the admin namespace is not set")

// errNoOperatorNamespace stops a controller from starting without being told
// the operator's own namespace, which it must never reconcile.
var errNoOperatorNamespace = errors.New("the operator namespace is not set")

// errAdminIsOperatorNamespace stops a controller from starting when the admin
// namespace is the operator's own namespace.
var errAdminIsOperatorNamespace = errors.New("the admin namespace must differ from the operator namespace")

// errNoClusterID stops a ledger-using controller from starting without a cluster
// identity, which would scope every ownership row to the empty cluster id.
var errNoClusterID = errors.New("the cluster id is not set")

// clearRefusal removes the report that the namespace may not use the
// AdminConnection once that is no longer so, and reports whether there was one.
// adminErr is what GetAdminConnection returned in this pass; after any error
// the report stays.
func clearRefusal(conditions *[]metav1.Condition, adminErr error) bool {
	// The Valid condition has the same name and reason on both kinds.
	found := meta.FindStatusCondition(*conditions, mysqlv2alpha1.DatabaseValid)
	if adminErr != nil || found == nil || found.Reason != mysqlv2alpha1.DatabaseReasonNamespaceNotPermitted {
		return false
	}
	return meta.RemoveStatusCondition(conditions, mysqlv2alpha1.DatabaseValid)
}

// refusalMessage says what a namespace may use. It is the same for every
// refusal, so it tells nothing about what exists elsewhere.
func refusalMessage(adminNamespace string) string {
	return fmt.Sprintf("Namespace not permitted to use the referenced AdminConnection. Use one in this "+
		"namespace, or one in the admin namespace %q that lists this namespace in allowedNamespaces.",
		adminNamespace)
}
