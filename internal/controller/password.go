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

// Where a DatabaseUser's password comes from.
//
// A Secret that exists is an input: it is read, and nothing about it is ever
// changed. When there is none yet, one is generated, owned by the
// DatabaseUser from its creation.

package controller

import (
	"context"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const messagePasswordNotApplied = "Password not applied; see the Valid condition."

// missingPassword says why a Secret gives no password to apply.
type missingPassword struct {
	reason  string
	message string
}

// passwordRef is the Secret key the spec takes the password from, if any.
func passwordRef(instance *mysqlv2alpha1.DatabaseUser) *v1.SecretKeySelector {
	if instance.Spec.Authentication == nil {
		return nil
	}
	return instance.Spec.Authentication.SecretRef
}

// appliedFrom reports whether the password last applied to the account came
// from this Secret key. Only the reference is compared: status.authentication
// can hold a plugin without any password having been applied.
func appliedFrom(instance *mysqlv2alpha1.DatabaseUser, ref *v1.SecretKeySelector) bool {
	last := instance.Status.Authentication
	return last != nil && last.SecretRef != nil &&
		last.SecretRef.Name == ref.Name && last.SecretRef.Key == ref.Key
}

// readPassword reads the password Secret, generating it first when there is
// none, unless its password has been applied before and generate does not ask
// for a replacement. It leaves loop.noPassword set when there is no password to
// apply.
func (r *DatabaseUserReconciler) readPassword(ctx context.Context, loop *UserLoopContext) error {

	ref := passwordRef(loop.instance)
	if ref == nil {
		return nil
	}

	var err error
	loop.secret, err = mysqlv2alpha1.GetSecret(ctx, r.Client, loop.instance.Namespace, ref)
	if errors.IsNotFound(err) {
		if appliedFrom(loop.instance, ref) && loop.instance.Spec.Authentication.Generate == nil {
			loop.noPassword = &missingPassword{
				reason:  mysqlv2alpha1.DatabaseUserReasonSecretNotFound,
				message: fmt.Sprintf("Secret %q does not exist.", ref.Name),
			}
			return nil
		}
		loop.secret, err = r.createSecret(ctx, loop)
	}
	if err != nil {
		return err
	}

	value, found := loop.secret.Data[ref.Key]
	switch {
	case !found:
		loop.noPassword = &missingPassword{
			reason:  mysqlv2alpha1.DatabaseUserReasonPasswordMissing,
			message: fmt.Sprintf("Secret %q has no key %q.", ref.Name, ref.Key),
		}
	case len(value) == 0:
		loop.noPassword = &missingPassword{
			reason:  mysqlv2alpha1.DatabaseUserReasonPasswordMissing,
			message: fmt.Sprintf("Key %q of Secret %q is empty.", ref.Key, ref.Name),
		}
	}
	return nil
}

// reportPassword records in the status that there is no password to apply, or
// that this is no longer so.
func reportPassword(loop *UserLoopContext) {

	status := &loop.instance.Status
	if missing := loop.noPassword; missing != nil {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.DatabaseUserValid,
			Status:             metav1.ConditionFalse,
			Reason:             missing.reason,
			Message:            missing.message + " The account's password is left as it is.",
			ObservedGeneration: loop.instance.Generation,
		})
		status.Message = messagePasswordNotApplied
		return
	}

	// Any other reason is not this function's to remove.
	found := meta.FindStatusCondition(status.Conditions, mysqlv2alpha1.DatabaseUserValid)
	if found == nil || (found.Reason != mysqlv2alpha1.DatabaseUserReasonPasswordMissing &&
		found.Reason != mysqlv2alpha1.DatabaseUserReasonSecretNotFound) {
		return
	}
	meta.RemoveStatusCondition(&status.Conditions, mysqlv2alpha1.DatabaseUserValid)
	if status.Message == messagePasswordNotApplied {
		status.Message = ""
	}
}
