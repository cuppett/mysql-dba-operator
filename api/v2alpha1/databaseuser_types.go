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

package v2alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"reflect"

	v1 "k8s.io/api/core/v1"
)

// DatabaseUserSpec defines the desired state of DatabaseUser.
//
// Exactly one of username and baseName is set, and which one it is cannot
// change.
// +kubebuilder:validation:XValidation:rule="has(self.username) != has(self.baseName)",message="exactly one of username and baseName must be set"
// +kubebuilder:validation:XValidation:rule="has(self.username) == has(oldSelf.username)",message="username and baseName cannot be interchanged"
// +kubebuilder:validation:XValidation:rule="(!has(self.baseName) && !has(oldSelf.baseName)) || (has(self.baseName) && has(oldSelf.baseName) && self.baseName == oldSelf.baseName)",message="baseName is immutable"
// +kubebuilder:validation:XValidation:rule="(!has(self.host) && !has(oldSelf.host)) || (has(self.host) && has(oldSelf.host) && self.host == oldSelf.host)",message="host is immutable"
type DatabaseUserSpec struct {
	// adminConnection identifies the AdminConnection managing the server
	// this user lives on.
	// +required
	AdminConnection AdminConnectionRef `json:"adminConnection,omitzero"`

	// username is the user name inside the server. Changes are applied by
	// renaming the user on the server. It and baseName are alternatives:
	// exactly one of the two is set.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^[A-Za-z0-9_-]+$')",message="username must contain only letters, numbers, underscore and dash"
	// +optional
	Username string `json:"username,omitempty"`

	// baseName is the start of the user name inside the server. The operator
	// appends a dash and a suffix derived from the resource's UID, and
	// reports the full name in status.username. It is immutable, and is the
	// alternative to username: exactly one of the two is set. Changing it
	// is rejected, not a rename, and deleting and recreating the resource
	// derives a different name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=21
	// +kubebuilder:validation:XValidation:rule="self.matches('^[A-Za-z0-9_-]{1,21}$')",message="baseName must contain only letters, numbers, underscore and dash"
	// +optional
	BaseName string `json:"baseName,omitempty"`

	// host is the host part of the account, as in 'username'@'host'. It
	// defaults to '%', any host. Host patterns use the server's wildcards
	// ('%' and '_'). It is immutable, as baseName is: changing it is
	// rejected, not a move, and deleting and recreating the resource is
	// the way to change it. The account's identity is the
	// (username, host) pair: two resources may use the same username at
	// different hosts.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self.matches('^[A-Za-z0-9_.%_-]+$')",message="host must contain only letters, numbers, dot, dash, underscore and percent"
	// +optional
	Host string `json:"host,omitempty"`

	// authentication configures how the user authenticates. An account is
	// created only with a secretRef, or with a plugin which needs no password.
	// Removing it from a user that has an account leaves the account's password
	// as it is.
	// +optional
	Authentication *DatabaseUserAuthentication `json:"authentication,omitempty"`

	// databasePermissions lists the Database resources this user receives
	// grants on. Database names are Kubernetes resource names, not server
	// database names.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	DatabasePermissions []DatabasePermission `json:"databasePermissions,omitempty"`

	// tlsOptions controls the TLS requirements for this user, with or without
	// authentication. Removing it after TLS was required sets the account back
	// to none. An account whose requirement was never set through it is left
	// as it is.
	// +optional
	TlsOptions *TlsOptions `json:"tlsOptions,omitempty"`

	// reclaimPolicy is what happens to the account on the server when this
	// resource is deleted. `Delete` drops the account on the server when this
	// resource is deleted; `Retain` leaves it in place. In both cases the name
	// stays bound to this namespace in the ownership ledger until an
	// administrator releases it. `Release` drops the account and writes no
	// tombstone, freeing the name for any cluster and namespace. Defaults to
	// the AdminConnection's
	// `defaultReclaimPolicy`, else `Delete` (`Retain` for an adopted account).
	// +optional
	// +kubebuilder:validation:Enum=Retain;Delete;Release
	// +kubebuilder:validation:MaxLength=7
	ReclaimPolicy string `json:"reclaimPolicy,omitempty"`
}

// DatabaseUserAuthentication configures the identification of a database
// user.
type DatabaseUserAuthentication struct {
	// secretRef references the secret key holding the password (or auth
	// string) for the user. It is required unless plugin names a plugin which
	// needs no password.
	// +optional
	SecretRef *v1.SecretKeySelector `json:"secretRef,omitempty"`

	// plugin is the authentication plugin to use (e.g. mysql_native_password
	// or caching_sha2_password). When empty, the server default plugin is
	// used. The value is shape-validated at admission; a plugin the server
	// does not support fails when the change is applied and is retried
	// by the reconciler. The server's own password plugins
	// (mysql_native_password, mysql_old_password, caching_sha2_password,
	// sha256_password, ed25519 and parsec) need secretRef.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="self.matches('^[A-Za-z0-9_]+$')",message="plugin must contain only letters, numbers and underscore"
	Plugin string `json:"plugin,omitempty"`

	// generate declares that the operator should generate the password and
	// store it in a secret.
	// +optional
	Generate *PasswordGenerate `json:"generate,omitempty"`
}

// PasswordGenerate describes how the operator generates a password.
type PasswordGenerate struct {
	// length of the generated password. Defaults to 20.
	// +optional
	// +default=20
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:validation:Maximum=128
	Length int32 `json:"length,omitempty"`

	// specialCharCount is the number of special characters to include.
	// A pointer is used so that zero (no special characters) is a
	// distinguishable, valid choice. When unset, one is used.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=32
	SpecialCharCount *int32 `json:"specialCharCount,omitempty"`

	// numberCount is the number of numeric characters to include.
	// A pointer is used so that zero (no numbers) is a distinguishable,
	// valid choice. When unset, one is used.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=32
	NumberCount *int32 `json:"numberCount,omitempty"`

	// upperCaseCount is the number of uppercase characters to include.
	// A pointer is used so that zero (no uppercase letters) is a
	// distinguishable, valid choice. When unset, one is used.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=32
	UpperCaseCount *int32 `json:"upperCaseCount,omitempty"`
}

// DatabasePermission grants a user privileges on a Database resource.
type DatabasePermission struct {
	// name of the Database resource this permission applies to.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="name must be a valid resource name"
	Name string `json:"name,omitempty"`

	// grants are the MySQL privileges to grant, e.g. SELECT, INSERT, ALL.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:items:XValidation:rule="self.matches('^(ALL([ _]PRIVILEGES)?|[A-Z][A-Z_]+)$')",message="grants must be well-formed privilege names in upper case"
	Grants []string `json:"grants,omitempty"`
}

// TlsOptions controls TLS usage for a database user.
type TlsOptions struct {
	// required is the TLS requirement level for connections of this user.
	// When omitted, TLS is not required.
	// +optional
	// +default="none"
	// +kubebuilder:validation:Enum=none;required
	Required string `json:"required,omitempty"`
}

// TLS requirement levels for a database user.
const (
	// TlsNone does not require TLS for connections.
	TlsNone = "none"
	// TlsRequired requires TLS for connections.
	TlsRequired = "required"
)

// DatabaseUserStatus defines the observed state of DatabaseUser.
type DatabaseUserStatus struct {
	// conditions represent the latest available observations of the
	// DatabaseUser's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// creationTime identifies when the user was successfully created.
	// +optional
	CreationTime *metav1.Time `json:"creationTime,omitempty"`

	// syncTime identifies when an existing account or its grants were last
	// changed to match the spec. A check that finds nothing to change leaves
	// it, so it does not show when the user was last verified.
	// +optional
	SyncTime *metav1.Time `json:"syncTime,omitempty"`

	// message conveys the current state, phase or issue.
	// Deprecated: prefer reading conditions.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// username is the current user name being managed in the database.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	Username string `json:"username,omitempty"`

	// databasePermissions is the list of database permissions last applied.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	DatabasePermissions []DatabasePermission `json:"databasePermissions,omitempty"`

	// grants identifies the current permissions of the user as reported by
	// SHOW GRANTS.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Grants []string `json:"grants,omitempty"`

	// authentication is the authentication configuration last applied.
	// +optional
	Authentication *DatabaseUserAuthentication `json:"authentication,omitempty"`

	// authenticationResourceVersion is the resource version of the
	// authentication secret last consumed, used to detect rotation.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	AuthenticationResourceVersion string `json:"authenticationResourceVersion,omitempty"`

	// tlsOptions is the TLS configuration last applied.
	// +optional
	TlsOptions *TlsOptions `json:"tlsOptions,omitempty"`

	// adopted is true when this resource adopted an object that already
	// existed on the server (a reservation or tombstone row matched while the
	// schema/account was present). Adopted objects default to `Retain` when
	// neither the resource nor the AdminConnection sets a policy.
	// +optional
	Adopted bool `json:"adopted,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion

// DatabaseUser is the Schema for the databaseusers API.
type DatabaseUser struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec of the DatabaseUser.
	// +required
	Spec DatabaseUserSpec `json:"spec,omitzero"`
	// status of the DatabaseUser.
	// +optional
	Status DatabaseUserStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DatabaseUserList contains a list of DatabaseUser.
type DatabaseUserList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of DatabaseUsers.
	Items []DatabaseUser `json:"items"`
}

// Condition types for DatabaseUser.
const (
	// DatabaseUserValid is False while the spec cannot be carried out: the
	// AdminConnection does not permit this namespace, or there is no way to
	// authenticate or no password to apply. It is removed once the cause is
	// gone.
	DatabaseUserValid = "Valid"
	// DatabaseUserPermissionsGranted indicates whether every entry in
	// spec.databasePermissions is granted on the server. An entry that cannot
	// be granted yet is granted once its Database is ready.
	DatabaseUserPermissionsGranted = "PermissionsGranted"
	// DatabaseUserTLSUnconfirmed is True while it is not known what the account
	// requires of TLS, because a statement changing it got no answer. It is
	// removed once the change has been made again.
	DatabaseUserTLSUnconfirmed = "TLSUnconfirmed"
)

// Condition reasons for DatabaseUser.
const (
	// DatabaseUserReasonNamespaceNotPermitted the referring namespace is not
	// permitted to use the admin connection.
	DatabaseUserReasonNamespaceNotPermitted = "NamespaceNotPermitted"
	// DatabaseUserReasonAuthenticationMissing spec.authentication gives neither
	// a secretRef nor a plugin which needs no password. No account is created,
	// and one that exists is left as it is.
	DatabaseUserReasonAuthenticationMissing = "AuthenticationMissing"
	// DatabaseUserReasonPasswordMissing the password Secret lacks the key in
	// spec.authentication.secretRef, or its value is empty. The account's
	// password is left as it is, and no account is created.
	DatabaseUserReasonPasswordMissing = "PasswordMissing"
	// DatabaseUserReasonSecretNotFound the Secret the password was applied
	// from is gone, and spec.authentication.generate does not ask for another.
	// The account's password is left as it is, and no account is created,
	// until the Secret returns.
	DatabaseUserReasonSecretNotFound = "SecretNotFound"
	// DatabaseUserReasonPermissionsApplied every permission is granted.
	DatabaseUserReasonPermissionsApplied = "PermissionsApplied"
	// DatabaseUserReasonDatabaseNotFound there is no Database resource of
	// that name in this namespace.
	DatabaseUserReasonDatabaseNotFound = "DatabaseNotFound"
	// DatabaseUserReasonDatabaseDeleting the Database resource is being
	// deleted.
	DatabaseUserReasonDatabaseDeleting = "DatabaseDeleting"
	// DatabaseUserReasonAdminConnectionMismatch the Database resource uses a
	// different AdminConnection than the DatabaseUser.
	DatabaseUserReasonAdminConnectionMismatch = "AdminConnectionMismatch"
	// DatabaseUserReasonDatabaseNotCreated the database does not exist on the
	// server.
	DatabaseUserReasonDatabaseNotCreated = "DatabaseNotCreated"
	// DatabaseUserReasonDatabaseNotOwned the database on the server is not
	// recorded as belonging to the Database resource.
	DatabaseUserReasonDatabaseNotOwned = "DatabaseNotOwned"
	// DatabaseUserReasonDatabaseNameTooLong the server cannot express a grant
	// for only this database, because the escaped name is too long.
	DatabaseUserReasonDatabaseNameTooLong = "DatabaseNameTooLong"
	// DatabaseUserReasonGrantFailed the server rejected a GRANT.
	DatabaseUserReasonGrantFailed = "GrantFailed"
	// DatabaseUserReasonAccountUnclear it cannot be told which account on the
	// server is this resource's. Nothing is changed until an administrator
	// has resolved it.
	DatabaseUserReasonAccountUnclear = "AccountUnclear"
	// DatabaseUserReasonAlterUnanswered the server did not answer the
	// statement in time.
	DatabaseUserReasonAlterUnanswered = "AlterUnanswered"
)

func init() {
	SchemeBuilder.Register(&DatabaseUser{}, &DatabaseUserList{})
}

// PermissionListEqual reports whether the desired and observed permission
// lists match.
func (r *DatabaseUser) PermissionListEqual() bool {
	// Always has GRANT USAGE as the first one. Only when we have something more complicated than
	if len(r.Status.Grants) != len(r.Spec.DatabasePermissions) {
		return false
	}
	return reflect.DeepEqual(r.Spec.DatabasePermissions, r.Status.DatabasePermissions)
}
