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
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-logr/logr"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// OwnershipGrantReconciler reconciles OwnershipGrant objects. A grant is
// the only authorization to admit a ledger row the operator did not write
// or to replace another cluster's row: it writes this cluster's signed
// ts: reservation, and the tenant's Database or DatabaseUser adopts
// through the ordinary *Adoptable path. A grant fires once; an unapplied
// grant stays armed until it is eligible or deleted.
type OwnershipGrantReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
	// Connections is the shared connection cache, as for the other
	// reconcilers.
	Connections map[types.UID]*orm.ConnectionDefinition
	// Recorder emits an Event on apply and on refusal; nil disables Events.
	Recorder events.EventRecorder
	// AdminNamespace holds the AdminConnections other namespaces may be
	// allowed to use.
	AdminNamespace string
	// OperatorNamespace is the operator's own namespace.
	OperatorNamespace string
	// ClusterID identifies this cluster in the ownership ledger.
	ClusterID string
	// RateLimiter spaces out retries; nil means no further apart than
	// recheckInterval.
	RateLimiter workqueue.TypedRateLimiter[ctrl.Request]
	// RecheckInterval is about how often each grant is checked again;
	// zero means recheckInterval.
	RecheckInterval time.Duration
	// Limits are how long the server is waited for and a failure remembered;
	// zero fields mean the constants.
	Limits orm.ConnectionLimits
}

// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=ownershipgrants,verbs=get;list;watch
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=ownershipgrants/status,verbs=update
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

// grantOutcome is what an execution path decides: either the grant was
// applied (written holds the reservation uuids), or the pending path
// already produced the final result, or an error needs a retry.
type grantOutcome struct {
	result  ctrl.Result
	written []string
	err     error
	// done means result is final and written must not be applied.
	done bool
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *OwnershipGrantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	grant := &mysqlv2alpha1.OwnershipGrant{}
	if err := r.Get(ctx, req.NamespacedName, grant); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		r.Log.Error(err, "Failed to get OwnershipGrant")
		return ctrl.Result{}, err
	}
	// One-shot: an applied grant never fires again, and a deleting grant
	// has no finalizer to run.
	applied := meta.FindStatusCondition(grant.Status.Conditions, mysqlv2alpha1.OwnershipGrantApplied)
	if (applied != nil && applied.Status == metav1.ConditionTrue) || grant.GetDeletionTimestamp() != nil {
		return ctrl.Result{}, nil
	}

	before := grant.Status.DeepCopy()
	pending := func(message string) grantOutcome {
		grant.Status.Message = message
		generation := grant.Generation
		grant.Status.ObservedGeneration = &generation
		meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.OwnershipGrantApplied,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.OwnershipGrantReasonPending,
			Message:            message,
			ObservedGeneration: grant.Generation,
		})
		if r.Recorder != nil {
			r.Recorder.Eventf(grant, nil, "Warning", "GrantPending", "", "%s", message)
		}
		r.Log.Info("Ownership grant pending", "OwnershipGrant", req.NamespacedName,
			"message", message)
		if !equality.Semantic.DeepEqual(before, &grant.Status) {
			if err := r.Status().Update(ctx, grant); err != nil {
				return grantOutcome{err: err}
			}
		}
		return grantOutcome{result: recheck(ctrl.Result{}, nil, grant, r.RecheckInterval), done: true}
	}

	adminConnection := &mysqlv2alpha1.AdminConnection{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: grant.Spec.ServerRef.Namespace, Name: grant.Spec.ServerRef.Name,
	}, adminConnection); err != nil {
		if errors.IsNotFound(err) {
			outcome := pending(fmt.Sprintf("AdminConnection %s/%s does not exist",
				grant.Spec.ServerRef.Namespace, grant.Spec.ServerRef.Name))
			return outcome.result, outcome.err
		}
		r.Log.Error(err, "Failed to get AdminConnection for OwnershipGrant")
		return ctrl.Result{}, err
	}
	if !adminConnection.AllowedNamespace(r.AdminNamespace, grant.Spec.Namespace) {
		outcome := pending(fmt.Sprintf("namespace %q is not allowed by AdminConnection %s/%s",
			grant.Spec.Namespace, adminConnection.Namespace, adminConnection.Name))
		return outcome.result, outcome.err
	}

	db, err := adminConnection.GetDatabaseConnectionWithin(ctx, r.Client, r.ClusterID, r.Connections, r.Limits)
	if err != nil {
		return ctrl.Result{}, err
	}

	// A reservation already written under this grant's UID means the
	// write landed and only the status write was lost: record it
	// without writing again, and without touching any row.
	if written, ok, err := r.writtenBy(db, grant); err != nil {
		return ctrl.Result{}, err
	} else if ok {
		return r.apply(ctx, grant, written)
	}

	var outcome grantOutcome
	switch grant.Spec.Resource {
	case mysqlv2alpha1.GrantResourceDatabase:
		outcome = r.grantDatabase(db, grant, pending)
	case mysqlv2alpha1.GrantResourceDatabaseUser:
		outcome = r.grantUser(db, grant, pending)
	default:
		outcome = pending(fmt.Sprintf("unknown resource %q", grant.Spec.Resource))
	}
	if outcome.err != nil {
		return ctrl.Result{}, outcome.err
	}
	if outcome.done {
		return outcome.result, nil
	}
	return r.apply(ctx, grant, outcome.written)
}

// apply records the grant as applied, once.
func (r *OwnershipGrantReconciler) apply(ctx context.Context, grant *mysqlv2alpha1.OwnershipGrant,
	rows []string) (ctrl.Result, error) {

	now := metav1.Now()
	grant.Status.AppliedAt = &now
	grant.Status.Rows = rows
	grant.Status.Message = "Grant applied"
	generation := grant.Generation
	grant.Status.ObservedGeneration = &generation
	meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.OwnershipGrantApplied,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.OwnershipGrantReasonApplied,
		Message:            "Grant applied",
		ObservedGeneration: grant.Generation,
	})
	if err := r.Status().Update(ctx, grant); err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(grant, nil, "Normal", "GrantApplied", "",
			"Grant applied, writing reservation(s) %v", rows)
	}
	r.Log.Info("Ownership grant applied", "OwnershipGrant", client.ObjectKeyFromObject(grant), "rows", rows)
	return ctrl.Result{}, nil
}

// writtenBy reports the reservations this grant already wrote: the ts:
// row(s) carrying its UID. For a name-scoped grant that is the one key;
// for a namespace-wide grant, the keys found once no source row
// remains in the namespace.
func (r *OwnershipGrantReconciler) writtenBy(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant) ([]string, bool, error) {
	uid := string(grant.UID)
	switch grant.Spec.Resource {
	case mysqlv2alpha1.GrantResourceDatabase:
		if grant.Spec.Name != "" {
			key := orm.TombstoneKey(r.ClusterID, grant.Spec.Name)
			rows, err := orm.DatabaseRows(db, r.ClusterID, key)
			if err != nil {
				return nil, false, err
			}
			if row, ok := rows[key]; ok && row.GrantUid == uid && row.Trusted {
				return []string{row.Uuid}, true, nil
			}
			return nil, false, nil
		}
		all, err := orm.DatabaseRowsInNamespace(db, r.ClusterID, grant.Spec.Namespace)
		if err != nil {
			return nil, false, err
		}
		var written []string
		sourceRemains := false
		for _, row := range all {
			if row.ClusterId == grant.Spec.SourceCluster {
				sourceRemains = true
			}
			if row.ClusterId == r.ClusterID && row.GrantUid == uid && orm.IsTombstoneKey(row.Uuid) {
				written = append(written, row.Uuid)
			}
		}
		if len(written) == 0 || sourceRemains {
			return nil, false, nil
		}
		slices.Sort(written)
		return written, true, nil
	case mysqlv2alpha1.GrantResourceDatabaseUser:
		if grant.Spec.Name != "" {
			key := orm.TombstoneUserKey(r.ClusterID, grant.Spec.Name, "%")
			rows, err := orm.UserRows(db, r.ClusterID, key)
			if err != nil {
				return nil, false, err
			}
			if row, ok := rows[key]; ok && row.GrantUid == uid && row.Trusted {
				return []string{row.Uuid}, true, nil
			}
			return nil, false, nil
		}
		all, err := orm.UserRowsInNamespace(db, r.ClusterID, grant.Spec.Namespace)
		if err != nil {
			return nil, false, err
		}
		var written []string
		sourceRemains := false
		for _, row := range all {
			if row.ClusterId == grant.Spec.SourceCluster {
				sourceRemains = true
			}
			if row.ClusterId == r.ClusterID && row.GrantUid == uid && orm.IsTombstoneKey(row.Uuid) {
				written = append(written, row.Uuid)
			}
		}
		if len(written) == 0 || sourceRemains {
			return nil, false, nil
		}
		slices.Sort(written)
		return written, true, nil
	}
	return nil, false, nil
}

func (r *OwnershipGrantReconciler) grantDatabase(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	if grant.Spec.Name == "" {
		return r.grantDatabaseNamespace(db, grant, pending)
	}
	rows, err := orm.DatabaseRowsByName(db, r.ClusterID, grant.Spec.Name)
	if err != nil {
		return grantOutcome{err: err}
	}
	var named []orm.ManagedDatabase
	for _, row := range rows {
		if strings.EqualFold(row.DatabaseName, grant.Spec.Name) {
			named = append(named, row)
		}
	}
	switch grant.Spec.Action {
	case mysqlv2alpha1.GrantActionAdopt:
		if len(named) > 0 {
			return pending(blockingDatabase(named, r.ClusterID, grant.Spec.Name))
		}
		key, err := orm.WriteGrantedDatabaseTombstone(db, r.ClusterID, string(grant.UID),
			grant.Spec.Namespace, grant.Spec.Name)
		if err != nil {
			return grantOutcome{err: err}
		}
		return grantOutcome{written: []string{key}}
	case mysqlv2alpha1.GrantActionTakeover:
		return r.takeoverDatabase(db, grant, named, pending)
	default:
		return pending(fmt.Sprintf("unknown action %q", grant.Spec.Action))
	}
}

// grantUser is grantDatabase for accounts. Grants name the account at
// host "%" only; the spec has no host field.
func (r *OwnershipGrantReconciler) grantUser(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	if grant.Spec.Name == "" {
		return r.grantUserNamespace(db, grant, pending)
	}
	rows, err := orm.UserRowsByName(db, r.ClusterID, grant.Spec.Name, "%")
	if err != nil {
		return grantOutcome{err: err}
	}
	var named []orm.ManagedUser
	for _, row := range rows {
		if row.Username == grant.Spec.Name && strings.EqualFold(row.Host, "%") {
			named = append(named, row)
		}
	}
	switch grant.Spec.Action {
	case mysqlv2alpha1.GrantActionAdopt:
		if len(named) > 0 {
			return pending(blockingUser(named, r.ClusterID, grant.Spec.Name))
		}
		key, err := orm.WriteGrantedUserTombstone(db, r.ClusterID, string(grant.UID),
			grant.Spec.Namespace, grant.Spec.Name, "%")
		if err != nil {
			return grantOutcome{err: err}
		}
		return grantOutcome{written: []string{key}}
	case mysqlv2alpha1.GrantActionTakeover:
		return r.takeoverUser(db, grant, named, pending)
	default:
		return pending(fmt.Sprintf("unknown action %q", grant.Spec.Action))
	}
}

func blockingDatabase(rows []orm.ManagedDatabase, clusterID, name string) string {
	for _, row := range rows {
		if row.ClusterId == clusterID {
			if !row.Trusted {
				return fmt.Sprintf("untrusted ledger row %s blocks %q", row.Uuid, name)
			}
			return fmt.Sprintf("ledger row %s of this cluster already records %q", row.Uuid, name)
		}
	}
	return fmt.Sprintf("a row of another cluster holds %q", name)
}

func blockingUser(rows []orm.ManagedUser, clusterID, name string) string {
	for _, row := range rows {
		if row.ClusterId == clusterID {
			if !row.Trusted {
				return fmt.Sprintf("untrusted ledger row %s blocks %q", row.Uuid, name)
			}
			return fmt.Sprintf("ledger row %s of this cluster already records %q", row.Uuid, name)
		}
	}
	return fmt.Sprintf("a row of another cluster holds %q", name)
}

// leaseGuard decides whether one sourceCluster row may be taken over at
// server time now. A foreign ts: reservation never carries a lease and
// stays takeable. A foreign owner/intent row is takeable only with a
// real lease that has expired: a row carrying no lease (zero or the
// epoch sentinel) predates leases and pends, untouched, telling the
// administrator to delete it and use Adopt instead — without this, every
// row written before leases existed would read as expired and a
// Takeover could supersede a live foreign owner. Returns "" when the
// row is takeable.
func leaseGuard(uuid string, tombstone bool, leaseUntil time.Time, now time.Time) string {
	if tombstone {
		return ""
	}
	if !orm.HasLease(leaseUntil) {
		return fmt.Sprintf("ledger row %s predates leases and carries no lease_until; delete it and use Adopt", uuid)
	}
	if !orm.LeaseExpired(leaseUntil, now) {
		return fmt.Sprintf("lease of ledger row %s has not expired", uuid)
	}
	return ""
}

// takeoverDatabase removes the eligible sourceCluster rows for the name
// and writes this cluster's reservation. It is the sole path allowed to
// delete another cluster's row, and only a row of sourceCluster in the
// grant's namespace passing the lease guard.
func (r *OwnershipGrantReconciler) takeoverDatabase(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, named []orm.ManagedDatabase,
	pending func(string) grantOutcome) grantOutcome {

	for _, row := range named {
		if row.ClusterId == r.ClusterID {
			if !row.Trusted {
				return pending(fmt.Sprintf("untrusted ledger row %s for %q is not takeable",
					row.Uuid, grant.Spec.Name))
			}
			return pending(fmt.Sprintf("trusted ledger row %s of this cluster is never replaced",
				row.Uuid))
		}
	}
	// Rows of other clusters are never touched: they do not block a
	// takeover of the source cluster's rows, and still bind the name
	// through the ordinary claim rules.
	var source []orm.ManagedDatabase
	for _, row := range named {
		if row.ClusterId == grant.Spec.SourceCluster && row.Namespace != grant.Spec.Namespace {
			return pending(fmt.Sprintf("ledger row %s of cluster %s is bound to namespace %q, not %q",
				row.Uuid, row.ClusterId, row.Namespace, grant.Spec.Namespace))
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			source = append(source, row)
		}
	}
	if len(source) == 0 {
		return pending(fmt.Sprintf("no row of cluster %s holds %q",
			grant.Spec.SourceCluster, grant.Spec.Name))
	}
	now, err := orm.ServerNow(db)
	if err != nil {
		return grantOutcome{err: err}
	}
	for _, row := range source {
		if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
			return pending(message)
		}
	}
	keys := make([]string, 0, len(source))
	for _, row := range source {
		keys = append(keys, row.Uuid)
	}
	if err := db.Delete(&orm.ManagedDatabase{},
		"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
		return grantOutcome{err: fmt.Errorf("removing taken-over database rows: %w", err)}
	}
	key, err := orm.WriteGrantedDatabaseTombstone(db, r.ClusterID, string(grant.UID),
		grant.Spec.Namespace, grant.Spec.Name)
	if err != nil {
		return grantOutcome{err: err}
	}
	return grantOutcome{written: []string{key}}
}

// takeoverUser is takeoverDatabase for accounts at host "%".
func (r *OwnershipGrantReconciler) takeoverUser(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, named []orm.ManagedUser,
	pending func(string) grantOutcome) grantOutcome {

	for _, row := range named {
		if row.ClusterId == r.ClusterID {
			if !row.Trusted {
				return pending(fmt.Sprintf("untrusted ledger row %s for %q is not takeable",
					row.Uuid, grant.Spec.Name))
			}
			return pending(fmt.Sprintf("trusted ledger row %s of this cluster is never replaced",
				row.Uuid))
		}
	}
	// Rows of other clusters are never touched, as in takeoverDatabase.
	var source []orm.ManagedUser
	for _, row := range named {
		if row.ClusterId == grant.Spec.SourceCluster && row.Namespace != grant.Spec.Namespace {
			return pending(fmt.Sprintf("ledger row %s of cluster %s is bound to namespace %q, not %q",
				row.Uuid, row.ClusterId, row.Namespace, grant.Spec.Namespace))
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			source = append(source, row)
		}
	}
	if len(source) == 0 {
		return pending(fmt.Sprintf("no row of cluster %s holds %q",
			grant.Spec.SourceCluster, grant.Spec.Name))
	}
	now, err := orm.ServerNow(db)
	if err != nil {
		return grantOutcome{err: err}
	}
	for _, row := range source {
		if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
			return pending(message)
		}
	}
	keys := make([]string, 0, len(source))
	for _, row := range source {
		keys = append(keys, row.Uuid)
	}
	if err := db.Delete(&orm.ManagedUser{},
		"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
		return grantOutcome{err: fmt.Errorf("removing taken-over user rows: %w", err)}
	}
	key, err := orm.WriteGrantedUserTombstone(db, r.ClusterID, string(grant.UID),
		grant.Spec.Namespace, grant.Spec.Name, "%")
	if err != nil {
		return grantOutcome{err: err}
	}
	return grantOutcome{written: []string{key}}
}

// grantDatabaseNamespace takes over every sourceCluster row in the
// grant's namespace, writing one reservation per distinct name. Rows
// of other clusters are untouched and do not block: they still bind
// their names through the ordinary claim rules.
func (r *OwnershipGrantReconciler) grantDatabaseNamespace(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	all, err := orm.DatabaseRowsInNamespace(db, r.ClusterID, grant.Spec.Namespace)
	if err != nil {
		return grantOutcome{err: err}
	}
	var inNamespace []orm.ManagedDatabase
	for _, row := range all {
		if row.Namespace == grant.Spec.Namespace {
			inNamespace = append(inNamespace, row)
		}
	}
	var source []orm.ManagedDatabase
	for _, row := range inNamespace {
		if row.ClusterId == r.ClusterID {
			if !row.Trusted {
				return pending(fmt.Sprintf("untrusted ledger row %s in namespace %q is not takeable",
					row.Uuid, grant.Spec.Namespace))
			}
			return pending(fmt.Sprintf("trusted ledger row %s of this cluster in namespace %q is never replaced",
				row.Uuid, grant.Spec.Namespace))
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			source = append(source, row)
		}
	}
	if len(source) == 0 {
		return pending(fmt.Sprintf("no rows of cluster %s in namespace %q",
			grant.Spec.SourceCluster, grant.Spec.Namespace))
	}
	now, err := orm.ServerNow(db)
	if err != nil {
		return grantOutcome{err: err}
	}
	for _, row := range source {
		if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
			return pending(message)
		}
	}
	keys := make([]string, 0, len(source))
	names := map[string]bool{}
	for _, row := range source {
		keys = append(keys, row.Uuid)
		names[row.DatabaseName] = true
	}
	if err := db.Delete(&orm.ManagedDatabase{},
		"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
		return grantOutcome{err: fmt.Errorf("removing taken-over database rows: %w", err)}
	}
	sorted := slices.Sorted(maps.Keys(names))
	written := make([]string, 0, len(sorted))
	for _, name := range sorted {
		key, err := orm.WriteGrantedDatabaseTombstone(db, r.ClusterID, string(grant.UID),
			grant.Spec.Namespace, name)
		if err != nil {
			return grantOutcome{err: err}
		}
		written = append(written, key)
	}
	return grantOutcome{written: written}
}

// grantUserNamespace is grantDatabaseNamespace for accounts, taking over
// each distinct (username, host) pair.
func (r *OwnershipGrantReconciler) grantUserNamespace(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	all, err := orm.UserRowsInNamespace(db, r.ClusterID, grant.Spec.Namespace)
	if err != nil {
		return grantOutcome{err: err}
	}
	var inNamespace []orm.ManagedUser
	for _, row := range all {
		if row.Namespace == grant.Spec.Namespace {
			inNamespace = append(inNamespace, row)
		}
	}
	var source []orm.ManagedUser
	for _, row := range inNamespace {
		if row.ClusterId == r.ClusterID {
			if !row.Trusted {
				return pending(fmt.Sprintf("untrusted ledger row %s in namespace %q is not takeable",
					row.Uuid, grant.Spec.Namespace))
			}
			return pending(fmt.Sprintf("trusted ledger row %s of this cluster in namespace %q is never replaced",
				row.Uuid, grant.Spec.Namespace))
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			source = append(source, row)
		}
	}
	if len(source) == 0 {
		return pending(fmt.Sprintf("no rows of cluster %s in namespace %q",
			grant.Spec.SourceCluster, grant.Spec.Namespace))
	}
	now, err := orm.ServerNow(db)
	if err != nil {
		return grantOutcome{err: err}
	}
	for _, row := range source {
		if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
			return pending(message)
		}
	}
	keys := make([]string, 0, len(source))
	type account struct{ username, host string }
	seen := map[account]bool{}
	var accounts []account
	for _, row := range source {
		keys = append(keys, row.Uuid)
		a := account{username: row.Username, host: row.Host}
		if !seen[a] {
			seen[a] = true
			accounts = append(accounts, a)
		}
	}
	if err := db.Delete(&orm.ManagedUser{},
		"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
		return grantOutcome{err: fmt.Errorf("removing taken-over user rows: %w", err)}
	}
	slices.SortFunc(accounts, func(a, b account) int {
		if c := strings.Compare(a.username, b.username); c != 0 {
			return c
		}
		return strings.Compare(a.host, b.host)
	})
	written := make([]string, 0, len(accounts))
	for _, a := range accounts {
		key, err := orm.WriteGrantedUserTombstone(db, r.ClusterID, string(grant.UID),
			grant.Spec.Namespace, a.username, a.host)
		if err != nil {
			return grantOutcome{err: err}
		}
		written = append(written, key)
	}
	return grantOutcome{written: written}
}

// SetupWithManager sets up the controller with the Manager.
func (r *OwnershipGrantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.AdminNamespace == "" {
		return errNoAdminNamespace
	}
	if r.OperatorNamespace == "" {
		return errNoOperatorNamespace
	}
	if r.AdminNamespace == r.OperatorNamespace {
		return errAdminIsOperatorNamespace
	}
	if r.ClusterID == "" {
		return errNoClusterID
	}
	if recorder := mgr.GetEventRecorder("OwnershipGrant"); recorder != nil {
		r.Recorder = recorder
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&mysqlv2alpha1.OwnershipGrant{}).
		WithOptions(controllerOptions(r.RateLimiter)).
		Complete(r)
}
