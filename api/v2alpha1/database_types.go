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

// DatabaseSpec defines the desired state of Database.
type DatabaseSpec struct {
	// adminConnection identifies the AdminConnection managing the server
	// this database lives on.
	// +required
	AdminConnection AdminConnectionRef `json:"adminConnection,omitzero"`

	// name is the database name inside the server. It is immutable and must
	// not contain the characters `? % * : | < > . \` or a backtick.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="self.matches('^[^?%*:|<>.\\x60]{1,64}$')",message="name must not contain any of: question mark, percent, asterisk, colon, pipe, backtick, angle brackets, or period"
	// +kubebuilder:validation:XValidation:rule="!self.contains('\\\\')",message="name must not contain a backslash"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	// +required
	Name string `json:"name,omitempty"`

	// characterSet is the character set for the database. When empty, it is
	// the one collate belongs to, or the server default when that is empty too.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	CharacterSet string `json:"characterSet,omitempty"`

	// collate is the collation for the database. When empty, the default
	// collation of the character set is used. Removing both characterSet and
	// collate after either was applied returns the database to the server
	// defaults. A database for which neither was ever given is left as it is.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Collate string `json:"collate,omitempty"`

	// reclaimPolicy is what happens to the database on the server when this
	// resource is deleted. `Delete` drops the database on the server when this
	// resource is deleted; `Retain` leaves it in place. In both cases the name
	// stays bound to this namespace in the ownership ledger until an
	// administrator releases it. Defaults to the AdminConnection's
	// `defaultReclaimPolicy`, else `Delete` (`Retain` for an adopted database).
	// +optional
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:validation:MaxLength=6
	ReclaimPolicy string `json:"reclaimPolicy,omitempty"`
}

// DatabaseStatus defines the observed state of Database.
type DatabaseStatus struct {
	// conditions represent the latest available observations of the
	// Database's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// creationTime identifies when the database was successfully created.
	// +optional
	CreationTime *metav1.Time `json:"creationTime,omitempty"`

	// syncTime identifies when this status was last written after checking the
	// database. It is written only when something else in it changes, so it
	// does not show when the database was last verified.
	// +optional
	SyncTime *metav1.Time `json:"syncTime,omitempty"`

	// message conveys the current state, phase or issue.
	// Deprecated: prefer reading conditions.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// characterSet is the default character set observed for the database.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	CharacterSet string `json:"characterSet,omitempty"`

	// collate is the default collation observed for the database.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Collate string `json:"collate,omitempty"`

	// name is the database name inside the server.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name,omitempty"`

	// appliedCharacterSet is spec.characterSet as last applied to the
	// database, unset when the spec did not give one.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	AppliedCharacterSet string `json:"appliedCharacterSet,omitempty"`

	// appliedCollate is spec.collate as last applied to the database, unset
	// when the spec did not give one.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	AppliedCollate string `json:"appliedCollate,omitempty"`

	// adopted is true when this resource adopted an object that already
	// existed on the server (a reservation or tombstone row matched while the
	// schema/account was present). Adopted objects default to `Retain` when
	// neither the resource nor the AdminConnection sets a policy.
	// +optional
	Adopted bool `json:"adopted,omitempty"`
}

// Condition types for Database.
const (
	// DatabaseValid indicates whether the spec validates against the
	// capabilities reported for the server in its admin connection status.
	DatabaseValid = "Valid"
)

// Condition reasons for Database.
const (
	// DatabaseReasonValidationSucceeded the spec validates for this server.
	DatabaseReasonValidationSucceeded = "ValidationSucceeded"
	// DatabaseReasonCharsetNotSupported the requested character set is not
	// available on the server.
	DatabaseReasonCharsetNotSupported = "CharsetNotSupported"
	// DatabaseReasonCollationNotSupported the requested collation is not
	// available for the requested character set on this server.
	DatabaseReasonCollationNotSupported = "CollationNotSupported"
	// DatabaseReasonCollationNotDefault the requested collation is valid but
	// not the default for the requested character set.
	DatabaseReasonCollationNotDefault = "CollationNotDefault"
	// DatabaseReasonAdminConnectionNotReady the admin connection has not yet
	// reported the server's character set capabilities.
	DatabaseReasonAdminConnectionNotReady = "AdminConnectionNotReady"
	// DatabaseReasonNamespaceNotPermitted the referring namespace is not
	// permitted to use the admin connection.
	DatabaseReasonNamespaceNotPermitted = "NamespaceNotPermitted"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion

// Database is the Schema for the databases API.
type Database struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec of the Database.
	// +required
	Spec DatabaseSpec `json:"spec,omitzero"`
	// status of the Database.
	// +optional
	Status DatabaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DatabaseList contains a list of Database.
type DatabaseList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of Databases.
	Items []Database `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Database{}, &DatabaseList{})
}
