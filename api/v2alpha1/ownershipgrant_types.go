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

// GrantResource names the kind of ledger row an OwnershipGrant admits.
// +kubebuilder:validation:Enum=Database;DatabaseUser
type GrantResource string

// Grant resources.
const (
	// GrantResourceDatabase grants a database name.
	GrantResourceDatabase GrantResource = "Database"
	// GrantResourceDatabaseUser grants an account name.
	GrantResourceDatabaseUser GrantResource = "DatabaseUser"
)

// GrantAction names what an OwnershipGrant does to the name it grants.
// +kubebuilder:validation:Enum=Adopt;Takeover
type GrantAction string

// Grant actions.
const (
	// GrantActionAdopt admits a name with no ledger row yet.
	GrantActionAdopt GrantAction = "Adopt"
	// GrantActionTakeover replaces a foreign row of sourceCluster whose
	// lease has expired.
	GrantActionTakeover GrantAction = "Takeover"
)

// OwnershipGrantSpec defines the desired state of OwnershipGrant. The spec is
// immutable: a grant that has been applied must not be rewritten into a
// different grant, and a pending grant must not be quietly re-aimed.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.serverRef.namespace) && size(self.serverRef.namespace) > 0",message="serverRef.namespace is required"
// +kubebuilder:validation:XValidation:rule="!(self.action == 'Adopt') || (has(self.name) && size(self.name) > 0)",message="name is required for Adopt"
// +kubebuilder:validation:XValidation:rule="!(self.action == 'Takeover') || (has(self.sourceCluster) && size(self.sourceCluster) > 0)",message="sourceCluster is required for Takeover"
// +kubebuilder:validation:XValidation:rule="!has(self.name) || size(self.name) > 0",message="name must not be empty when set"
// +kubebuilder:validation:XValidation:rule="!(self.resource == 'DatabaseUser') || !has(self.name) || size(self.name) <= 32",message="name is at most 32 characters for DatabaseUser grants, because managed_users.username is VARCHAR(32)"
type OwnershipGrantSpec struct {
	// serverRef names the AdminConnection for the server whose ledger is
	// affected. The grant is cluster-scoped, so serverRef.namespace is
	// required: there is no referring namespace to default it from.
	// +required
	ServerRef AdminConnectionRef `json:"serverRef,omitzero"`

	// namespace is the namespace in this cluster that is being granted.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="namespace must be a valid DNS-1123 label"
	Namespace string `json:"namespace,omitempty"`

	// resource is Database or DatabaseUser.
	// +required
	Resource GrantResource `json:"resource,omitempty"`

	// name is the ledger name granted. Required for Adopt; on Takeover an
	// empty name takes over every row of sourceCluster in namespace.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name,omitempty"`

	// action is Adopt or Takeover.
	// +required
	Action GrantAction `json:"action,omitempty"`

	// sourceCluster is the cluster_id whose rows a Takeover may replace.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	SourceCluster string `json:"sourceCluster,omitempty"`
}

// OwnershipGrantStatus defines the observed state of OwnershipGrant.
type OwnershipGrantStatus struct {
	// conditions represent the latest available observations of the
	// OwnershipGrant's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// appliedAt is when the reservation was written. The Applied
	// condition carries the state: True once the reservation has been
	// written, False while the grant is armed and not yet eligible.
	// An applied grant never fires again; deleting it is the only way
	// to disarm a pending one.
	// +optional
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`

	// rows lists the ledger uuids written by the grant.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=36
	Rows []string `json:"rows,omitempty"`

	// message conveys the current state, phase or issue.
	// Deprecated: prefer reading conditions.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// observedGeneration is the spec generation last reconciled.
	// +optional
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`
}

// Condition types for OwnershipGrant.
const (
	// OwnershipGrantApplied indicates whether the grant has applied.
	OwnershipGrantApplied = "Applied"
)

// Condition reasons for OwnershipGrant.
const (
	// OwnershipGrantReasonApplied the grant wrote its reservation.
	OwnershipGrantReasonApplied = "Applied"
	// OwnershipGrantReasonPending the grant is armed but not yet eligible.
	OwnershipGrantReasonPending = "Pending"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Cluster

// OwnershipGrant is the Schema for the ownershipgrants API.
type OwnershipGrant struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec of the OwnershipGrant.
	// +required
	Spec OwnershipGrantSpec `json:"spec,omitzero"`
	// status of the OwnershipGrant.
	// +optional
	Status OwnershipGrantStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// OwnershipGrantList contains a list of OwnershipGrant.
type OwnershipGrantList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of OwnershipGrants.
	Items []OwnershipGrant `json:"items"`
}

func init() {
	SchemeBuilder.Register(&OwnershipGrant{}, &OwnershipGrantList{})
}
