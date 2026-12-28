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
)

// ConnectionSpec defines the desired state of Connection, which projects a
// DatabaseUser's access to a Database into a Secret for an application to use.
// +kubebuilder:validation:XValidation:rule="(!has(self.secretName) && !has(oldSelf.secretName)) || (has(self.secretName) && has(oldSelf.secretName) && self.secretName == oldSelf.secretName)",message="secretName is immutable"
type ConnectionSpec struct {
	// adminConnection identifies the AdminConnection managing the server. It
	// must resolve to the same AdminConnection as the referenced DatabaseUser
	// and Database.
	// +required
	AdminConnection AdminConnectionRef `json:"adminConnection,omitzero"`

	// databaseUser is the name of the DatabaseUser in the Connection's
	// namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="databaseUser must be a valid resource name"
	DatabaseUser string `json:"databaseUser,omitempty"`

	// database is the name of the Database resource in the Connection's
	// namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="database must be a valid resource name"
	Database string `json:"database,omitempty"`

	// secretName is the name of the Secret this Connection owns and writes. It
	// defaults to the Connection's name and is immutable, so an edit cannot
	// orphan or move the output Secret.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="secretName must be a valid DNS-1123 subdomain"
	SecretName string `json:"secretName,omitempty"`

	// includeJdbcUri controls whether the output Secret includes a jdbc-uri
	// key. It defaults to true.
	// +optional
	// +default=true
	IncludeJdbcUri *bool `json:"includeJdbcUri,omitempty"`
}

// ConnectionStatus defines the observed state of Connection.
type ConnectionStatus struct {
	// conditions represent the latest available observations of the
	// Connection's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// secretName is the name of the output Secret this Connection manages.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName,omitempty"`

	// username is the applied user name, as reported by the DatabaseUser.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	Username string `json:"username,omitempty"`

	// database is the applied database name, as reported by the Database.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Database string `json:"database,omitempty"`

	// host is the resolved database server host.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host,omitempty"`

	// port is the resolved database server port.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// authenticationResourceVersion is the resource version of the password
	// Secret last applied to the account and projected into the output Secret.
	// It is empty for an account which needs no password.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	AuthenticationResourceVersion string `json:"authenticationResourceVersion,omitempty"`
}

// Condition types for Connection.
const (
	// ConnectionReady indicates whether the output Secret exists and holds the
	// current connection values.
	ConnectionReady = "Ready"
	// ConnectionValid indicates whether the references resolve and the account
	// has a usable, applied authentication source.
	ConnectionValid = "Valid"
)

// Condition reasons for Connection.
const (
	// ConnectionReasonReady references resolved and the output Secret is up to
	// date.
	ConnectionReasonReady = "Ready"
	// ConnectionReasonDatabaseUserNotFound there is no DatabaseUser of that
	// name in the Connection's namespace.
	ConnectionReasonDatabaseUserNotFound = "DatabaseUserNotFound"
	// ConnectionReasonDatabaseNotFound there is no Database of that name in the
	// Connection's namespace.
	ConnectionReasonDatabaseNotFound = "DatabaseNotFound"
	// ConnectionReasonAdminConnectionNotFound the referenced AdminConnection
	// does not exist.
	ConnectionReasonAdminConnectionNotFound = "AdminConnectionNotFound"
	// ConnectionReasonAdminConnectionMismatch the DatabaseUser, Database and
	// Connection do not all reference the same AdminConnection.
	ConnectionReasonAdminConnectionMismatch = "AdminConnectionMismatch"
	// ConnectionReasonDatabaseUserNotReady the DatabaseUser has not yet applied
	// a user account (or its Valid condition is False).
	ConnectionReasonDatabaseUserNotReady = "DatabaseUserNotReady"
	// ConnectionReasonDatabaseNotReady the Database has not yet applied its
	// database name (or its Valid condition is False), or its owned output
	// ConfigMap proving the database exists on the server is not there yet.
	ConnectionReasonDatabaseNotReady = "DatabaseNotReady"
	// ConnectionReasonAuthenticationNotApplied the DatabaseUser's authentication
	// is missing or has not been applied for the current password Secret.
	ConnectionReasonAuthenticationNotApplied = "AuthenticationNotApplied"
	// ConnectionReasonSecretConflict a Secret of the output name exists and is
	// not controlled by this Connection.
	ConnectionReasonSecretConflict = "SecretConflict"
	// ConnectionReasonInvalid the AdminConnection's endpoint could not be
	// resolved.
	ConnectionReasonInvalid = "Invalid"
	// ConnectionReasonNamespaceNotPermitted the Connection's namespace is not
	// permitted to use the referenced AdminConnection.
	ConnectionReasonNamespaceNotPermitted = "NamespaceNotPermitted"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion

// Connection is the Schema for the connections API.
type Connection struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec of the Connection.
	// +required
	Spec ConnectionSpec `json:"spec,omitzero"`
	// status of the Connection.
	// +optional
	Status ConnectionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ConnectionList contains a list of Connection.
type ConnectionList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of Connections.
	Items []Connection `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Connection{}, &ConnectionList{})
}

// OutputSecretName is the name of the Secret this Connection owns: secretName
// when set, otherwise the Connection's own name.
func (in *Connection) OutputSecretName() string {
	if in.Spec.SecretName != "" {
		return in.Spec.SecretName
	}
	return in.Name
}

// IncludesJdbcUri reports whether the output Secret should include the
// jdbc-uri key.
func (in *Connection) IncludesJdbcUri() bool {
	return in.Spec.IncludeJdbcUri == nil || *in.Spec.IncludeJdbcUri
}
