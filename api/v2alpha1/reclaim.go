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
// AdminConnection.defaultReclaimPolicy.
const (
	// ReclaimRetain leaves the database or account on the server when the
	// resource is deleted.
	ReclaimRetain = "Retain"
	// ReclaimDelete drops the database or account on the server when the
	// resource is deleted, and leaves a tombstone binding the name to
	// its namespace.
	ReclaimDelete = "Delete"
	// ReclaimRelease drops the database or account on the server when the
	// resource is deleted, and writes no tombstone: the name is free
	// for any cluster and namespace once the resource is gone.
	ReclaimRelease = "Release"
)

// DropsOnDelete reports whether the policy drops the database or account
// on the server when the resource is deleted: Delete and Release both
// drop; only Release also frees the name.
func DropsOnDelete(policy string) bool {
	return policy == ReclaimDelete || policy == ReclaimRelease
}

// EffectiveReclaimPolicy resolves the reclaim policy from the resource's
// spec.reclaimPolicy, then the AdminConnection's spec.defaultReclaimPolicy
// (adminConnection may be nil), then Retain for an adopted object (whose
// schema or account survives from before this resource), else Delete.
func EffectiveReclaimPolicy(specPolicy string, adminConnection *AdminConnection, adopted bool) string {
	if specPolicy != "" {
		return specPolicy
	}
	if adminConnection != nil && adminConnection.Spec.DefaultReclaimPolicy != "" {
		return adminConnection.Spec.DefaultReclaimPolicy
	}
	if adopted {
		return ReclaimRetain
	}
	return ReclaimDelete
}

// EffectiveReclaimPolicy resolves this Database's reclaim policy.
func (in *Database) EffectiveReclaimPolicy(adminConnection *AdminConnection) string {
	return EffectiveReclaimPolicy(in.Spec.ReclaimPolicy, adminConnection, in.Status.Adopted)
}

// EffectiveReclaimPolicy resolves this DatabaseUser's reclaim policy.
func (in *DatabaseUser) EffectiveReclaimPolicy(adminConnection *AdminConnection) string {
	return EffectiveReclaimPolicy(in.Spec.ReclaimPolicy, adminConnection, in.Status.Adopted)
}
