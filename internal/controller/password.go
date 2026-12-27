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
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const (
	messagePasswordNotApplied    = "Password not applied; see the Valid condition."
	messageAuthenticationMissing = "No way to authenticate; see the Valid condition."

	passwordUnchanged = " The account's password is left as it is."
	noAccountWithout  = " No account is made without it, and one that exists is left as it is."
)

// missingPassword says why there is no password to apply.
type missingPassword struct {
	reason string
	// message is the condition's, and summary the status message.
	message string
	summary string
}

// serverPasswordPlugins are the servers' plugins which check a password the
// server holds. Named without one, each can leave an account that takes a
// login with no password. Any other plugin is taken at its word.
var serverPasswordPlugins = sets.New(
	"mysql_native_password",
	"mysql_old_password",
	"caching_sha2_password",
	"sha256_password",
	"ed25519",
	"parsec",
)

// missingAuthentication says what is lacking where the spec gives no password
// Secret, or nil when it needs none: an account is made only with a password,
// or with a plugin that does without.
func missingAuthentication(instance *mysqlv2alpha1.DatabaseUser) *missingPassword {
	plugin := ""
	if instance.Spec.Authentication != nil {
		plugin = instance.Spec.Authentication.Plugin
	}
	message := "Set spec.authentication.secretRef, or a spec.authentication.plugin which needs no password."
	switch {
	case plugin == "":
	case serverPasswordPlugins.Has(strings.ToLower(plugin)):
		message = fmt.Sprintf("Plugin %q needs a password: set spec.authentication.secretRef.", plugin)
	default:
		return nil
	}
	return &missingPassword{
		reason:  mysqlv2alpha1.DatabaseUserReasonAuthenticationMissing,
		message: message + noAccountWithout,
		summary: messageAuthenticationMissing,
	}
}

// secretProblem is a missingPassword for what the Secret lacks.
func secretProblem(reason string, message string) *missingPassword {
	return &missingPassword{reason: reason, message: message + passwordUnchanged, summary: messagePasswordNotApplied}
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
// apply, and one is needed.
func (r *DatabaseUserReconciler) readPassword(ctx context.Context, loop *UserLoopContext) error {

	ref := passwordRef(loop.instance)
	if ref == nil {
		loop.noPassword = missingAuthentication(loop.instance)
		return nil
	}

	var err error
	loop.secret, err = mysqlv2alpha1.GetSecret(ctx, r.Client, loop.instance.Namespace, ref)
	if errors.IsNotFound(err) {
		if appliedFrom(loop.instance, ref) && loop.instance.Spec.Authentication.Generate == nil {
			loop.noPassword = secretProblem(mysqlv2alpha1.DatabaseUserReasonSecretNotFound,
				fmt.Sprintf("Secret %q does not exist.", ref.Name))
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
		loop.noPassword = secretProblem(mysqlv2alpha1.DatabaseUserReasonPasswordMissing,
			fmt.Sprintf("Secret %q has no key %q.", ref.Name, ref.Key))
	case len(value) == 0:
		loop.noPassword = secretProblem(mysqlv2alpha1.DatabaseUserReasonPasswordMissing,
			fmt.Sprintf("Key %q of Secret %q is empty.", ref.Key, ref.Name))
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
			Message:            missing.message,
			ObservedGeneration: loop.instance.Generation,
		})
		status.Message = missing.summary
		return
	}

	// Any other reason is not this function's to remove.
	found := meta.FindStatusCondition(status.Conditions, mysqlv2alpha1.DatabaseUserValid)
	if found == nil || (found.Reason != mysqlv2alpha1.DatabaseUserReasonPasswordMissing &&
		found.Reason != mysqlv2alpha1.DatabaseUserReasonSecretNotFound &&
		found.Reason != mysqlv2alpha1.DatabaseUserReasonAuthenticationMissing) {
		return
	}
	meta.RemoveStatusCondition(&status.Conditions, mysqlv2alpha1.DatabaseUserValid)
	if status.Message == messagePasswordNotApplied || status.Message == messageAuthenticationMissing {
		status.Message = ""
	}
}
