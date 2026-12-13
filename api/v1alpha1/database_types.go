/*
Copyright 2022.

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

// Important: Run "make" to regenerate code after modifying this file

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// DatabaseSpec defines the desired state of Database
type DatabaseSpec struct {
	AdminConnection AdminConnectionRef `json:"adminConnection"`
	// +kubebuilder:validation:MinLength:=1
	// +kubebuilder:validation:MaxLength:=64
	// +kubebuilder:validation:Pattern=`^[^\\/?%*:|"<>.\x60]{1,64}$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength:=64
	// +kubebuilder:validation:Optional
	// +nullable
	CharacterSet string `json:"characterSet,omitEmpty"`
	// +kubebuilder:validation:MaxLength:=64
	// +kubebuilder:validation:Optional
	// +nullable
	Collate string `json:"collate,omitEmpty"`
}

// DatabaseStatus defines the observed state of Database
type DatabaseStatus struct {
	// Timestamp identifying when the database was successfully created
	// +kubebuilder:validation:Optional
	// +nullable
	CreationTime metav1.Time `json:"creationTime,omitEmpty"`
	// +kubebuilder:validation:Optional
	// +nullable
	SyncTime metav1.Time `json:"syncTime,omitEmpty"`
	// +kubebuilder:validation:Optional
	CharacterSet string `json:"defaultCharacterSet,omitEmpty"`
	// +kubebuilder:validation:Optional
	Collate string `json:"defaultCollation,omitEmpty"`
	// Indicates current state, phase or issue
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitEmpty"`
	// +kubebuilder:validation:Optional
	// +nullable
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:Optional
	// +nullable
	Host string `json:"host,omitempty"`
	// +kubebuilder:default:=3306
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:validation:Optional
	Port int32 `json:"port"`
	// Conditions represent the latest available observations of the Database's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`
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
)

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status

// Database is the Schema for the databases API
type Database struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DatabaseSpec   `json:"spec,omitempty"`
	Status DatabaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion

// DatabaseList contains a list of Database
type DatabaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Database `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Database{}, &DatabaseList{})
}
