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

// Reclaim policies for Database and DatabaseUser, and for
// AdminConnection.defaultReclaimPolicy. The two axes are independent:
// Data decides what happens to the database or account on the server,
// Binding decides what happens to the name in the ledger. A tombstone
// (Binding: Retain) keeps the name for this namespace; Binding: Delete
// writes no tombstone, so the name is free for any cluster and namespace
// once the resource is gone.
const (
	// ReclaimRetain leaves the database or account on the server, or
	// leaves a tombstone binding the name to its namespace, when the
	// resource is deleted.
	ReclaimRetain = "Retain"
	// ReclaimDelete drops the database or account on the server when the
	// resource is deleted, or writes no tombstone so the name is free.
	ReclaimDelete = "Delete"
)

// ReclaimPolicy is what deletion of a Database or DatabaseUser does,
// split into two independent axes. Either axis may be left unset;
// see EffectiveReclaimPolicy for the resolution order and defaults.
type ReclaimPolicy struct {
	// Data is what happens to the database or account on the server:
	// Retain leaves it in place (with its grants), Delete drops it.
	// +optional
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:validation:MaxLength=6
	Data string `json:"data,omitempty"`

	// Binding is what happens to the name in the ledger: Retain leaves a
	// tombstone that keeps the name for this namespace, Delete writes
	// no tombstone and frees the name for any cluster and namespace.
	// +optional
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:validation:MaxLength=6
	Binding string `json:"binding,omitempty"`
}

// DropsData reports whether the policy drops the database or account
// on the server when the resource is deleted.
func (p ReclaimPolicy) DropsData() bool { return p.Data == ReclaimDelete }

// KeepsBinding reports whether the policy leaves a tombstone keeping
// the name for this namespace when the resource is deleted.
func (p ReclaimPolicy) KeepsBinding() bool { return p.Binding == ReclaimRetain }

// resolveAxis resolves one axis from the resource's spec, then the
// AdminConnection's default (adminConnection may be nil), then Delete:
// the original behavior dropped the server object and left no tombstone.
func resolveAxis(specValue, defaultValue string) string {
	if specValue != "" {
		return specValue
	}
	if defaultValue != "" {
		return defaultValue
	}
	return ReclaimDelete
}

// EffectiveReclaimPolicy resolves the reclaim policy from the resource's
// spec.reclaimPolicy, then the AdminConnection's spec.defaultReclaimPolicy,
// axis by axis, then Delete for each axis left unset.
func EffectiveReclaimPolicy(spec *ReclaimPolicy, adminConnection *AdminConnection) ReclaimPolicy {
	var specPolicy, defaultPolicy ReclaimPolicy
	if spec != nil {
		specPolicy = *spec
	}
	if adminConnection != nil && adminConnection.Spec.DefaultReclaimPolicy != nil {
		defaultPolicy = *adminConnection.Spec.DefaultReclaimPolicy
	}
	return ReclaimPolicy{
		Data:    resolveAxis(specPolicy.Data, defaultPolicy.Data),
		Binding: resolveAxis(specPolicy.Binding, defaultPolicy.Binding),
	}
}

// EffectiveReclaimPolicy resolves this Database's reclaim policy.
func (in *Database) EffectiveReclaimPolicy(adminConnection *AdminConnection) ReclaimPolicy {
	return EffectiveReclaimPolicy(in.Spec.ReclaimPolicy, adminConnection)
}

// EffectiveReclaimPolicy resolves this DatabaseUser's reclaim policy.
func (in *DatabaseUser) EffectiveReclaimPolicy(adminConnection *AdminConnection) ReclaimPolicy {
	return EffectiveReclaimPolicy(in.Spec.ReclaimPolicy, adminConnection)
}
