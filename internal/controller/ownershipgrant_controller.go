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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-logr/logr"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
//
// Every grant step that decides eligibility and writes runs in one database
// transaction with the ledger rows for the name locked (SELECT ... FOR
// UPDATE): the decision and the write cannot be split by a concurrent
// reconcile, and a crash between a takeover's delete and its reservation write
// rolls both back. The ledger tables are InnoDB (MigrateLedger ensures it).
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
	// note is appended to the applied status, e.g. rows a namespace-wide
	// account takeover skipped because they are not at host %.
	note string
	err  error
	// done means result is final and written must not be applied.
	done bool
}

// grantDecision is what one transaction-guarded grant step decided: a pending
// message (nothing was written; the transaction rolled back), the reservation
// keys written, and any note to carry into the applied status.
type grantDecision struct {
	message string
	written []string
	note    string
}

// errPendingDecision aborts a grant transaction to roll back when the grant
// cannot apply yet. Nothing is written before a pending decision is taken, but
// rolling back keeps it that way even if that changes.
var errPendingDecision = errors.New("grant pending")

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *OwnershipGrantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	grant := &mysqlv2alpha1.OwnershipGrant{}
	if err := r.Get(ctx, req.NamespacedName, grant); err != nil {
		if apierrors.IsNotFound(err) {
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
		message = truncateStatusMessage(message)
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
			r.Recorder.Eventf(grant, nil, "Warning", "GrantPending", "GrantPending", "%s", message)
		}
		r.Log.Info("Ownership grant pending", "OwnershipGrant", req.NamespacedName,
			"message", message)
		if !equality.Semantic.DeepEqual(before, &grant.Status) {
			if err := r.Status().Update(ctx, grant); err != nil {
				return grantOutcome{err: err}
			}
		}
		return grantOutcome{result: recheck(ctrl.Result{}, nil, grant, r.RecheckInterval, false), done: true}
	}

	adminConnection := &mysqlv2alpha1.AdminConnection{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: grant.Spec.ServerRef.Namespace, Name: grant.Spec.ServerRef.Name,
	}, adminConnection); err != nil {
		if apierrors.IsNotFound(err) {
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

	// A reservation already written under this grant's UID — or an owner row
	// that claimed it and carries its grant_uid — means the write landed and
	// only the status write was lost: record it without writing again, and
	// without touching any row.
	if written, ok, err := r.writtenBy(db, grant); err != nil {
		return ctrl.Result{}, err
	} else if ok {
		return r.apply(ctx, grant, written, "")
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
	return r.apply(ctx, grant, outcome.written, outcome.note)
}

// maxGrantStatusRows is the CRD's MaxItems on status.rows. A
// namespace-wide takeover can write more reservations than that; the
// status keeps the first maxGrantStatusRows and carries the total in the
// message, so the grant still becomes Applied and its one-shot guard
// engages.
const maxGrantStatusRows = 256

// truncateStatusMessage caps a status or condition message at the CRD's
// MaxLength for status.message, so a long pending reason cannot fail the
// write that would record it.
func truncateStatusMessage(message string) string {
	const limit = 256
	runes := []rune(message)
	if len(runes) <= limit {
		return message
	}
	return string(runes[:limit-3]) + "..."
}

// apply records the grant as applied, once.
func (r *OwnershipGrantReconciler) apply(ctx context.Context, grant *mysqlv2alpha1.OwnershipGrant,
	rows []string, note string) (ctrl.Result, error) {

	message := "Grant applied"
	if len(rows) > maxGrantStatusRows {
		message = fmt.Sprintf("Grant applied; listing %d of %d reservations", maxGrantStatusRows, len(rows))
		rows = rows[:maxGrantStatusRows]
	}
	if note != "" {
		message += "; " + note
	}
	message = truncateStatusMessage(message)
	now := metav1.Now()
	grant.Status.AppliedAt = &now
	grant.Status.Rows = rows
	grant.Status.Message = message
	generation := grant.Generation
	grant.Status.ObservedGeneration = &generation
	meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.OwnershipGrantApplied,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.OwnershipGrantReasonApplied,
		Message:            message,
		ObservedGeneration: grant.Generation,
	})
	if err := r.Status().Update(ctx, grant); err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(grant, nil, "Normal", "GrantApplied", "GrantApplied",
			"Grant applied, writing reservation(s) %v %s", rows, note)
	}
	r.Log.Info("Ownership grant applied", "OwnershipGrant", client.ObjectKeyFromObject(grant), "rows", rows)
	return ctrl.Result{}, nil
}

// settled turns one transaction-guarded decision into a grantOutcome: a
// pending message stays armed, a database error retries, and otherwise the
// written reservations are recorded.
func settled(decision grantDecision, err error, pending func(string) grantOutcome) grantOutcome {
	switch {
	case errors.Is(err, errPendingDecision):
		return pending(decision.message)
	case err != nil:
		return grantOutcome{err: err}
	case decision.message != "":
		return pending(decision.message)
	default:
		return grantOutcome{written: decision.written, note: decision.note}
	}
}

// writtenBy reports the reservations this grant already wrote: a ts: row
// carrying its UID, or a trusted owner row of this cluster for the granted
// name carrying its grant_uid (RecordDatabase and RecordUser carry the
// claimed reservation's grant_uid into the owner row, so a tenant claiming the
// reservation before this status write still shows the grant applied). An
// untrusted row carrying the UID is never counted: it is reported by the
// ordinary blocking path instead. For a namespace-wide grant, the rows are
// those found once no source row remains in the namespace. For accounts, the
// namespace-wide scope is host "%" only.
func (r *OwnershipGrantReconciler) writtenBy(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant) ([]string, bool, error) {
	uid := string(grant.UID)
	switch grant.Spec.Resource {
	case mysqlv2alpha1.GrantResourceDatabase:
		if grant.Spec.Name != "" {
			return r.writtenDatabaseName(db, grant, uid)
		}
		return r.writtenDatabaseNamespace(db, grant, uid)
	case mysqlv2alpha1.GrantResourceDatabaseUser:
		if grant.Spec.Name != "" {
			return r.writtenUserName(db, grant, uid)
		}
		return r.writtenUserNamespace(db, grant, uid)
	}
	return nil, false, nil
}

func (r *OwnershipGrantReconciler) writtenDatabaseName(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant,
	uid string) ([]string, bool, error) {

	key := orm.TombstoneKey(r.ClusterID, grant.Spec.Name)
	rows, err := orm.DatabaseRows(db, r.ClusterID, key)
	if err != nil {
		return nil, false, err
	}
	if row, ok := rows[key]; ok && row.Trusted && row.GrantUid == uid && row.Namespace == grant.Spec.Namespace {
		return []string{row.Uuid}, true, nil
	}
	return r.claimedByGrant(db, grant, uid, true)
}

func (r *OwnershipGrantReconciler) writtenUserName(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant,
	uid string) ([]string, bool, error) {

	key := orm.TombstoneUserKey(r.ClusterID, grant.Spec.Name, "%")
	rows, err := orm.UserRows(db, r.ClusterID, key)
	if err != nil {
		return nil, false, err
	}
	if row, ok := rows[key]; ok && row.Trusted && row.GrantUid == uid && row.Namespace == grant.Spec.Namespace {
		return []string{row.Uuid}, true, nil
	}
	return r.claimedByGrant(db, grant, uid, false)
}

// claimedByGrant looks for a trusted own-cluster owner row that claimed this
// grant's reservation: it carries the grant's UID and names the granted
// account or database in the grant's namespace.
func (r *OwnershipGrantReconciler) claimedByGrant(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant,
	uid string, database bool) ([]string, bool, error) {

	if database {
		records, err := orm.DatabaseRecords(db, r.ClusterID, grant.Spec.Name)
		if err != nil {
			return nil, false, err
		}
		for _, row := range records {
			if row.Trusted && row.GrantUid == uid && row.Namespace == grant.Spec.Namespace &&
				row.DatabaseName == grant.Spec.Name && !orm.IsTombstoneKey(row.Uuid) {
				return []string{row.Uuid}, true, nil
			}
		}
		return nil, false, nil
	}
	records, err := orm.UserRecords(db, r.ClusterID, grant.Spec.Name, "%")
	if err != nil {
		return nil, false, err
	}
	for _, row := range records {
		if row.Trusted && row.GrantUid == uid && row.Namespace == grant.Spec.Namespace &&
			row.Username == grant.Spec.Name && strings.EqualFold(row.Host, "%") && !orm.IsTombstoneKey(row.Uuid) {
			return []string{row.Uuid}, true, nil
		}
	}
	return nil, false, nil
}

func (r *OwnershipGrantReconciler) writtenDatabaseNamespace(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant,
	uid string) ([]string, bool, error) {

	all, err := orm.DatabaseRowsInNamespace(db, r.ClusterID, grant.Spec.Namespace)
	if err != nil {
		return nil, false, err
	}
	var written []string
	sourceRemains := false
	for _, row := range all {
		if row.Namespace != grant.Spec.Namespace {
			continue
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			sourceRemains = true
		}
		// Only a trusted row counts as evidence the grant applied: a forged
		// or tampered row carrying the UID must never mark it applied.
		if row.ClusterId == r.ClusterID && row.Trusted && row.GrantUid == uid {
			written = append(written, row.Uuid)
		}
	}
	if len(written) == 0 || sourceRemains {
		return nil, false, nil
	}
	slices.Sort(written)
	return written, true, nil
}

func (r *OwnershipGrantReconciler) writtenUserNamespace(db *gorm.DB, grant *mysqlv2alpha1.OwnershipGrant,
	uid string) ([]string, bool, error) {

	all, err := orm.UserRowsInNamespace(db, r.ClusterID, grant.Spec.Namespace)
	if err != nil {
		return nil, false, err
	}
	var written []string
	sourceRemains := false
	for _, row := range all {
		if row.Namespace != grant.Spec.Namespace {
			continue
		}
		// The namespace-wide account scope is host "%" only: source rows at
		// other hosts are never taken over, and never hold the grant pending.
		if row.ClusterId == grant.Spec.SourceCluster && strings.EqualFold(row.Host, "%") {
			sourceRemains = true
		}
		if row.ClusterId == r.ClusterID && row.Trusted && row.GrantUid == uid {
			written = append(written, row.Uuid)
		}
	}
	if len(written) == 0 || sourceRemains {
		return nil, false, nil
	}
	slices.Sort(written)
	return written, true, nil
}

func (r *OwnershipGrantReconciler) grantDatabase(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	if grant.Spec.Name == "" {
		return r.grantDatabaseNamespace(db, grant, pending)
	}
	var decision grantDecision
	err := db.Transaction(func(tx *gorm.DB) error {
		// The eligibility check and the reservation write are one
		// transaction with the name's rows locked: a grant decision cannot
		// be split by a concurrent grant. Ordinary reconciles check and
		// write outside a transaction; a live owner row still wins.
		naming, err := orm.ReadGrantNaming(tx)
		if err != nil {
			return err
		}
		rows, err := orm.LockDatabaseRowsForName(tx, r.ClusterID, grant.Spec.Name)
		if err != nil {
			return err
		}
		var named []orm.ManagedDatabase
		for _, row := range rows {
			if naming.SameName(row.DatabaseName, grant.Spec.Name) {
				named = append(named, row)
			}
		}
		switch grant.Spec.Action {
		case mysqlv2alpha1.GrantActionAdopt:
			if len(named) > 0 {
				decision.message = blockingDatabase(named, r.ClusterID, grant.Spec.Name)
				return errPendingDecision
			}
			key, err := orm.WriteGrantedDatabaseTombstone(tx, r.ClusterID, string(grant.UID),
				grant.Spec.Namespace, grant.Spec.Name)
			if err != nil {
				return err
			}
			decision.written = []string{key}
			return nil
		case mysqlv2alpha1.GrantActionTakeover:
			decision, err = r.takeoverDatabase(tx, grant, named)
			if err != nil {
				return err
			}
			if decision.message != "" {
				return errPendingDecision
			}
			return nil
		default:
			decision.message = fmt.Sprintf("unknown action %q", grant.Spec.Action)
			return errPendingDecision
		}
	})
	return settled(decision, err, pending)
}

// grantUser is grantDatabase for accounts. Grants name the account at
// host "%" only; the spec has no host field.
func (r *OwnershipGrantReconciler) grantUser(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	if grant.Spec.Name == "" {
		return r.grantUserNamespace(db, grant, pending)
	}
	var decision grantDecision
	err := db.Transaction(func(tx *gorm.DB) error {
		rows, err := orm.LockUserRowsByName(tx, r.ClusterID, grant.Spec.Name, "%")
		if err != nil {
			return err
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
				decision.message = blockingUser(named, r.ClusterID, grant.Spec.Name)
				return errPendingDecision
			}
			key, err := orm.WriteGrantedUserTombstone(tx, r.ClusterID, string(grant.UID),
				grant.Spec.Namespace, grant.Spec.Name, "%")
			if err != nil {
				return err
			}
			decision.written = []string{key}
			return nil
		case mysqlv2alpha1.GrantActionTakeover:
			decision, err = r.takeoverUser(tx, grant, named)
			if err != nil {
				return err
			}
			if decision.message != "" {
				return errPendingDecision
			}
			return nil
		default:
			decision.message = fmt.Sprintf("unknown action %q", grant.Spec.Action)
			return errPendingDecision
		}
	})
	return settled(decision, err, pending)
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
// and writes this cluster's reservation, all inside tx with the name's rows
// locked. It is the sole path allowed to delete another cluster's row, and
// only a row of sourceCluster in the grant's namespace passing the lease
// guard.
//
// The foreign lease is unverified data by design: we hold no foreign public
// keys, so lease_until is taken as stored. What the lock buys is the renew
// race: a source cluster renewing its lease under the same row blocks on the
// lock until this transaction commits, and its compare-and-swap then affects
// no rows. The signature limit stays: a foreign row can lie about its lease.
func (r *OwnershipGrantReconciler) takeoverDatabase(tx *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, named []orm.ManagedDatabase) (grantDecision, error) {

	var decision grantDecision
	for _, row := range named {
		if row.ClusterId == r.ClusterID {
			if !row.Trusted {
				decision.message = fmt.Sprintf("untrusted ledger row %s for %q is not takeable",
					row.Uuid, grant.Spec.Name)
				return decision, nil
			}
			decision.message = fmt.Sprintf("trusted ledger row %s of this cluster is never replaced",
				row.Uuid)
			return decision, nil
		}
	}
	// Rows of other clusters are never touched: they do not block a
	// takeover of the source cluster's rows, and still bind the name
	// through the ordinary claim rules.
	var source []orm.ManagedDatabase
	for _, row := range named {
		if row.ClusterId == grant.Spec.SourceCluster && row.Namespace != grant.Spec.Namespace {
			decision.message = fmt.Sprintf("ledger row %s of cluster %s is bound to namespace %q, not %q",
				row.Uuid, row.ClusterId, row.Namespace, grant.Spec.Namespace)
			return decision, nil
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			source = append(source, row)
		}
	}
	if len(source) == 0 {
		decision.message = fmt.Sprintf("no row of cluster %s holds %q",
			grant.Spec.SourceCluster, grant.Spec.Name)
		return decision, nil
	}
	now, err := orm.ServerNow(tx)
	if err != nil {
		return decision, err
	}
	for _, row := range source {
		if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
			decision.message = message
			return decision, nil
		}
	}
	keys := make([]string, 0, len(source))
	for _, row := range source {
		keys = append(keys, row.Uuid)
	}
	if err := tx.Delete(&orm.ManagedDatabase{},
		"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
		return decision, fmt.Errorf("removing taken-over database rows: %w", err)
	}
	key, err := orm.WriteGrantedDatabaseTombstone(tx, r.ClusterID, string(grant.UID),
		grant.Spec.Namespace, grant.Spec.Name)
	if err != nil {
		return decision, err
	}
	decision.written = []string{key}
	return decision, nil
}

// takeoverUser is takeoverDatabase for accounts at host "%".
func (r *OwnershipGrantReconciler) takeoverUser(tx *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, named []orm.ManagedUser) (grantDecision, error) {

	var decision grantDecision
	for _, row := range named {
		if row.ClusterId == r.ClusterID {
			if !row.Trusted {
				decision.message = fmt.Sprintf("untrusted ledger row %s for %q is not takeable",
					row.Uuid, grant.Spec.Name)
				return decision, nil
			}
			decision.message = fmt.Sprintf("trusted ledger row %s of this cluster is never replaced",
				row.Uuid)
			return decision, nil
		}
	}
	// Rows of other clusters are never touched, as in takeoverDatabase.
	var source []orm.ManagedUser
	for _, row := range named {
		if row.ClusterId == grant.Spec.SourceCluster && row.Namespace != grant.Spec.Namespace {
			decision.message = fmt.Sprintf("ledger row %s of cluster %s is bound to namespace %q, not %q",
				row.Uuid, row.ClusterId, row.Namespace, grant.Spec.Namespace)
			return decision, nil
		}
		if row.ClusterId == grant.Spec.SourceCluster {
			source = append(source, row)
		}
	}
	if len(source) == 0 {
		decision.message = fmt.Sprintf("no row of cluster %s holds %q",
			grant.Spec.SourceCluster, grant.Spec.Name)
		return decision, nil
	}
	now, err := orm.ServerNow(tx)
	if err != nil {
		return decision, err
	}
	for _, row := range source {
		if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
			decision.message = message
			return decision, nil
		}
	}
	keys := make([]string, 0, len(source))
	for _, row := range source {
		keys = append(keys, row.Uuid)
	}
	if err := tx.Delete(&orm.ManagedUser{},
		"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
		return decision, fmt.Errorf("removing taken-over user rows: %w", err)
	}
	key, err := orm.WriteGrantedUserTombstone(tx, r.ClusterID, string(grant.UID),
		grant.Spec.Namespace, grant.Spec.Name, "%")
	if err != nil {
		return decision, err
	}
	decision.written = []string{key}
	return decision, nil
}

// grantDatabaseNamespace takes over every sourceCluster row in the
// grant's namespace, writing one reservation per distinct name. Rows
// of other clusters are untouched and do not block: they still bind
// their names through the ordinary claim rules. One transaction holds the
// lock on the namespace's rows and on each taken-over name's rows.
func (r *OwnershipGrantReconciler) grantDatabaseNamespace(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	var decision grantDecision
	err := db.Transaction(func(tx *gorm.DB) error {
		naming, err := orm.ReadGrantNaming(tx)
		if err != nil {
			return err
		}
		all, err := orm.LockDatabaseRowsInNamespace(tx, r.ClusterID, grant.Spec.Namespace)
		if err != nil {
			return err
		}
		var inNamespace []orm.ManagedDatabase
		for _, row := range all {
			if row.Namespace == grant.Spec.Namespace {
				inNamespace = append(inNamespace, row)
			}
		}
		var source []orm.ManagedDatabase
		var names []string
		for _, row := range inNamespace {
			if row.ClusterId == grant.Spec.SourceCluster {
				source = append(source, row)
				if !slices.ContainsFunc(names, func(other string) bool {
					return naming.SameName(other, row.DatabaseName)
				}) {
					names = append(names, row.DatabaseName)
				}
			}
		}
		if len(source) == 0 {
			decision.message = fmt.Sprintf("no rows of cluster %s in namespace %q",
				grant.Spec.SourceCluster, grant.Spec.Namespace)
			return errPendingDecision
		}
		// Only this cluster's rows for the names actually being taken over
		// block: an unrelated own-cluster name in the same namespace is
		// someone else's and does not pend the grant.
		if message := r.blockingOwnDatabase(inNamespace, names, naming, grant.Spec.Namespace); message != "" {
			decision.message = message
			return errPendingDecision
		}
		slices.Sort(names)
		// A reservation key is (cluster_id, name) with no namespace, so the
		// upsert for a name would rewrite this cluster's row for that name
		// bound to another namespace. Never move a reservation across
		// namespaces implicitly: pend naming the row that holds it.
		for _, name := range names {
			cross, err := orm.LockDatabaseRowsForName(tx, r.ClusterID, name)
			if err != nil {
				return err
			}
			for _, row := range cross {
				if row.ClusterId == r.ClusterID && row.Namespace != grant.Spec.Namespace &&
					naming.SameName(row.DatabaseName, name) {
					decision.message = fmt.Sprintf("ledger row %s of this cluster for %q is bound to namespace %q, not %q",
						row.Uuid, name, row.Namespace, grant.Spec.Namespace)
					return errPendingDecision
				}
			}
		}
		now, err := orm.ServerNow(tx)
		if err != nil {
			return err
		}
		for _, row := range source {
			if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
				decision.message = message
				return errPendingDecision
			}
		}
		keys := make([]string, 0, len(source))
		for _, row := range source {
			keys = append(keys, row.Uuid)
		}
		if err := tx.Delete(&orm.ManagedDatabase{},
			"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
			return fmt.Errorf("removing taken-over database rows: %w", err)
		}
		written := make([]string, 0, len(names))
		for _, name := range names {
			key, err := orm.WriteGrantedDatabaseTombstone(tx, r.ClusterID, string(grant.UID),
				grant.Spec.Namespace, name)
			if err != nil {
				return err
			}
			written = append(written, key)
		}
		decision.written = written
		return nil
	})
	return settled(decision, err, pending)
}

// blockingOwnDatabase reports this cluster's own rows whose database name
// is one of names, matched by the server's case rules: a trusted one is
// never replaced, an untrusted one is not takeable.
func (r *OwnershipGrantReconciler) blockingOwnDatabase(rows []orm.ManagedDatabase, names []string,
	naming orm.GrantNaming, namespace string) string {
	for _, row := range rows {
		if row.ClusterId != r.ClusterID {
			continue
		}
		matched := false
		for _, name := range names {
			if naming.SameName(row.DatabaseName, name) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if !row.Trusted {
			return fmt.Sprintf("untrusted ledger row %s in namespace %q is not takeable",
				row.Uuid, namespace)
		}
		return fmt.Sprintf("trusted ledger row %s of this cluster in namespace %q is never replaced",
			row.Uuid, namespace)
	}
	return ""
}

// grantUserNamespace is grantDatabaseNamespace for accounts, taking over each
// distinct account at host "%". The documented namespace-wide account scope is
// host "%" only: source rows at other hosts are left untouched and reported in
// the applied status.
func (r *OwnershipGrantReconciler) grantUserNamespace(db *gorm.DB,
	grant *mysqlv2alpha1.OwnershipGrant, pending func(string) grantOutcome) grantOutcome {

	type account struct{ username, host string }
	var decision grantDecision
	err := db.Transaction(func(tx *gorm.DB) error {
		all, err := orm.LockUserRowsInNamespace(tx, r.ClusterID, grant.Spec.Namespace)
		if err != nil {
			return err
		}
		var inNamespace []orm.ManagedUser
		for _, row := range all {
			if row.Namespace == grant.Spec.Namespace {
				inNamespace = append(inNamespace, row)
			}
		}
		var source []orm.ManagedUser
		seen := map[account]bool{}
		var accounts []account
		var skipped []string
		for _, row := range inNamespace {
			if row.ClusterId != grant.Spec.SourceCluster {
				continue
			}
			if !strings.EqualFold(row.Host, "%") {
				skipped = append(skipped, row.Username+"@"+row.Host)
				continue
			}
			source = append(source, row)
			a := account{username: row.Username, host: row.Host}
			if !seen[a] {
				seen[a] = true
				accounts = append(accounts, a)
			}
		}
		if len(source) == 0 {
			decision.message = fmt.Sprintf("no rows of cluster %s in namespace %q",
				grant.Spec.SourceCluster, grant.Spec.Namespace)
			return errPendingDecision
		}
		// Only this cluster's own rows for the accounts being taken over
		// (username at host %) block.
		usernames := map[string]bool{}
		for _, a := range accounts {
			usernames[a.username] = true
		}
		for _, row := range inNamespace {
			if row.ClusterId != r.ClusterID || !usernames[row.Username] || !strings.EqualFold(row.Host, "%") {
				continue
			}
			if !row.Trusted {
				decision.message = fmt.Sprintf("untrusted ledger row %s in namespace %q is not takeable",
					row.Uuid, grant.Spec.Namespace)
				return errPendingDecision
			}
			decision.message = fmt.Sprintf("trusted ledger row %s of this cluster in namespace %q is never replaced",
				row.Uuid, grant.Spec.Namespace)
			return errPendingDecision
		}
		slices.SortFunc(accounts, func(a, b account) int {
			if c := strings.Compare(a.username, b.username); c != 0 {
				return c
			}
			return strings.Compare(a.host, b.host)
		})
		// Never move a reservation across namespaces: (cluster_id, username,
		// host) is the reservation key with no namespace.
		for _, a := range accounts {
			cross, err := orm.LockUserRowsByName(tx, r.ClusterID, a.username, "%")
			if err != nil {
				return err
			}
			for _, row := range cross {
				if row.ClusterId == r.ClusterID && row.Namespace != grant.Spec.Namespace &&
					row.Username == a.username && strings.EqualFold(row.Host, "%") {
					decision.message = fmt.Sprintf("ledger row %s of this cluster for %q is bound to namespace %q, not %q",
						row.Uuid, a.username, row.Namespace, grant.Spec.Namespace)
					return errPendingDecision
				}
			}
		}
		now, err := orm.ServerNow(tx)
		if err != nil {
			return err
		}
		for _, row := range source {
			if message := leaseGuard(row.Uuid, orm.IsTombstoneKey(row.Uuid), row.LeaseUntil, now); message != "" {
				decision.message = message
				return errPendingDecision
			}
		}
		keys := make([]string, 0, len(source))
		for _, row := range source {
			keys = append(keys, row.Uuid)
		}
		if err := tx.Delete(&orm.ManagedUser{},
			"cluster_id = BINARY ? AND uuid IN ?", grant.Spec.SourceCluster, keys).Error; err != nil {
			return fmt.Errorf("removing taken-over user rows: %w", err)
		}
		written := make([]string, 0, len(accounts))
		for _, a := range accounts {
			key, err := orm.WriteGrantedUserTombstone(tx, r.ClusterID, string(grant.UID),
				grant.Spec.Namespace, a.username, a.host)
			if err != nil {
				return err
			}
			written = append(written, key)
		}
		decision.written = written
		if len(skipped) > 0 {
			slices.Sort(skipped)
			decision.note = skippedNote(skipped)
		}
		return nil
	})
	return settled(decision, err, pending)
}

// skippedNote names the source rows a namespace-wide account takeover left
// alone because they are not at host "%". It is bounded so the status message
// stays inside its length limit.
func skippedNote(skipped []string) string {
	const room = 160
	note := "skipped rows not at host %: "
	for i, name := range skipped {
		next := name
		if i < len(skipped)-1 {
			next += ", "
		}
		if len(note)+len(next)+16 > room {
			return note + fmt.Sprintf("and %d more", len(skipped)-i)
		}
		note += next
	}
	return note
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
