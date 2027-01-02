package controller

// Events report an untrusted ledger row on the resource, and grant outcomes.
// recorder.Eventf writes events.k8s.io/v1, not core v1, so both groups are
// needed.
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

import (
	"context"
	goerrors "errors"
	"fmt"
	"slices"
	"strings"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reportUntrusted records one untrusted own-cluster ledger row: one log line
// naming the row and one Warning Event on the resource. The LedgerVerifiable
// condition on the AdminConnection is written only by the AdminConnection
// reconciler, from the whole-ledger check; a resource reconcile never writes
// it. The caller blocks the name and returns without error, so the pass
// requeues on the recheck interval rather than retrying hot.
func reportUntrusted(recorder events.EventRecorder, object client.Object, untrusted *orm.UntrustedRowError) {
	ctrl.Log.Info("Ledger row is untrusted", "uuid", untrusted.Uuid, "clusterID", untrusted.ClusterID,
		"name", untrusted.Name, "table", untrusted.Table, "reason", untrusted.Reason)
	if recorder != nil {
		recorder.Eventf(object, nil, "Warning", "UntrustedLedgerRow", "UntrustedLedgerRow",
			"Untrusted ledger row %s (%s, %s): %s", untrusted.Uuid, untrusted.Table, untrusted.Name, untrusted.Reason)
	}
}

// ledgerUntrustedMessage is the message the LedgerVerifiable condition and
// the Event carry for one untrusted row.
func ledgerUntrustedMessage(untrusted *orm.UntrustedRowError) string {
	return "Untrusted ledger row " + untrusted.Uuid + " (" + untrusted.Table + ", " + untrusted.Name + "): " + untrusted.Reason
}

// verifyLedger checks every ledger row on the server and reports the first
// untrusted-own row, or nil when every row verified or is foreign. It is the
// whole-ledger check only the AdminConnection reconciler runs: a single
// Database or DatabaseUser reconcile verifies only its own rows and so must
// never clear the AdminConnection-wide warning.
//
// Rows are scanned in table order (databases, then users) and, within a
// table, by uuid, so the first row reported is the same across passes and the
// condition write happens once.
//
// A row carrying this cluster's cluster_id that does not verify is
// untrusted-own. A row carrying another cluster_id that verifies under this
// cluster's key with this cluster's cluster_id in the payload was signed by
// this cluster for this cluster and had its cluster_id edited: also
// untrusted-own, reason "cluster_id changed". A row whose uuid is the UID
// of a live Database or DatabaseUser is untrusted-own on the same reason
// even when its signature was cleared too, so editing both columns cannot
// hide a live owner's row as foreign — mirroring OwnDatabaseRow's
// uuid-regardless-of-cluster_id lookup. Any other row that verifies
// neither way is foreign and is not reported here: name-blocking covers it.
func verifyLedger(ctx context.Context, db *gorm.DB, clusterID string, k8sClient client.Client) (*orm.UntrustedRowError, error) {
	liveUIDs, err := liveResourceUIDs(ctx, k8sClient)
	if err != nil {
		return nil, err
	}
	var databases []orm.ManagedDatabase
	if err := db.Find(&databases).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	slices.SortFunc(databases, func(a, b orm.ManagedDatabase) int { return strings.Compare(a.Uuid, b.Uuid) })
	for _, row := range databases {
		if untrusted := databaseRowViolation(row, clusterID, orm.ServerIdentity(db), liveUIDs[row.Uuid]); untrusted != nil {
			return untrusted, nil
		}
	}
	var users []orm.ManagedUser
	if err := db.Find(&users).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	slices.SortFunc(users, func(a, b orm.ManagedUser) int { return strings.Compare(a.Uuid, b.Uuid) })
	for _, row := range users {
		if untrusted := userRowViolation(row, clusterID, orm.ServerIdentity(db), liveUIDs[row.Uuid]); untrusted != nil {
			return untrusted, nil
		}
	}
	return nil, nil
}

// liveResourceUIDs is the set of UIDs of Database and DatabaseUser objects
// the API server knows about: a ledger row carrying one of them is a live
// owner's row whatever cluster_id it now carries.
func liveResourceUIDs(ctx context.Context, k8sClient client.Client) (map[string]bool, error) {
	live := map[string]bool{}
	if k8sClient == nil {
		return live, nil
	}
	var databases mysqlv2alpha1.DatabaseList
	if err := k8sClient.List(ctx, &databases); err != nil {
		return nil, fmt.Errorf("listing Databases for the whole-ledger check: %w", err)
	}
	for _, database := range databases.Items {
		live[string(database.UID)] = true
	}
	var users mysqlv2alpha1.DatabaseUserList
	if err := k8sClient.List(ctx, &users); err != nil {
		return nil, fmt.Errorf("listing DatabaseUsers for the whole-ledger check: %w", err)
	}
	for _, user := range users.Items {
		live[string(user.UID)] = true
	}
	return live, nil
}

// databaseRowViolation reports one database ledger row as untrusted-own, or
// nil when it verified for this cluster or is foreign. liveUID says the
// row's uuid is a Database UID the API server knows about.
func databaseRowViolation(row orm.ManagedDatabase, clusterID, serverID string, liveUID bool) *orm.UntrustedRowError {
	if row.ClusterId == clusterID {
		orm.VerifyDatabaseRow(&row, serverID)
		if !row.Trusted {
			return &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: row.Uuid, ClusterID: row.ClusterId,
				Name: row.DatabaseName, Reason: row.UntrustedReason}
		}
		return nil
	}
	if liveUID {
		// A live owner's row, whatever its signature now says.
		return &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: row.Uuid, ClusterID: row.ClusterId,
			Name:   row.DatabaseName,
			Reason: "cluster_id changed: row carries cluster_id " + row.ClusterId + ", not this cluster's " + clusterID}
	}
	// Signed by this cluster for this cluster, then had cluster_id edited:
	// the payload as written still verifies with this cluster's id.
	signed := row
	signed.ClusterId = clusterID
	orm.VerifyDatabaseRow(&signed, serverID)
	if !signed.Trusted {
		return nil
	}
	return &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: row.Uuid, ClusterID: row.ClusterId,
		Name:   row.DatabaseName,
		Reason: "cluster_id changed: row carries cluster_id " + row.ClusterId + ", not this cluster's " + clusterID}
}

// userRowViolation is databaseRowViolation for an account row.
func userRowViolation(row orm.ManagedUser, clusterID, serverID string, liveUID bool) *orm.UntrustedRowError {
	if row.ClusterId == clusterID {
		orm.VerifyUserRow(&row, serverID)
		if !row.Trusted {
			return &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: row.Uuid, ClusterID: row.ClusterId,
				Name: row.Username, Reason: row.UntrustedReason}
		}
		return nil
	}
	if liveUID {
		return &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: row.Uuid, ClusterID: row.ClusterId,
			Name:   row.Username,
			Reason: "cluster_id changed: row carries cluster_id " + row.ClusterId + ", not this cluster's " + clusterID}
	}
	signed := row
	signed.ClusterId = clusterID
	orm.VerifyUserRow(&signed, serverID)
	if !signed.Trusted {
		return nil
	}
	return &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: row.Uuid, ClusterID: row.ClusterId,
		Name:   row.Username,
		Reason: "cluster_id changed: row carries cluster_id " + row.ClusterId + ", not this cluster's " + clusterID}
}

// applyLedgerTrust sets the LedgerVerifiable condition on the AdminConnection
// from a whole-ledger check: False naming the untrusted row when one was
// found, and True once every own-cluster row verified. untrusted is nil when
// the whole ledger verified. A check that could not run leaves the condition
// as it is. It is the only writer of the condition.
func applyLedgerTrust(instance *mysqlv2alpha1.AdminConnection, untrusted *orm.UntrustedRowError) {
	condition := meta.FindStatusCondition(instance.Status.Conditions, mysqlv2alpha1.AdminConnectionLedgerVerifiable)
	if untrusted != nil {
		if condition != nil && condition.Status == metav1.ConditionFalse &&
			condition.Message == ledgerUntrustedMessage(untrusted) &&
			condition.ObservedGeneration == instance.Generation {
			return
		}
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.AdminConnectionLedgerVerifiable,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.AdminConnectionReasonUntrustedRow,
			Message:            ledgerUntrustedMessage(untrusted),
			ObservedGeneration: instance.Generation,
		})
		return
	}
	if condition == nil || condition.Status == metav1.ConditionTrue {
		return
	}
	meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.AdminConnectionLedgerVerifiable,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.AdminConnectionReasonLedgerVerifiable,
		Message:            "Every own-cluster ledger row verified",
		ObservedGeneration: instance.Generation,
	})
}

// untrustedRow returns the first untrusted row error wrapped in err, if any.
func untrustedRow(err error) *orm.UntrustedRowError {
	untrusted, ok := goerrors.AsType[*orm.UntrustedRowError](err)
	if ok {
		return untrusted
	}
	return nil
}

// splitUntrustedRow separates the untrusted-row errors joined into err
// from everything else. It returns the remaining error — nil when every
// part of err was an untrusted row, so the caller can tell a sole
// untrusted row (which a live resource swallows into a recheck) from a
// pass that also failed some other way — and the first untrusted row
// found, if any.
func splitUntrustedRow(err error) (error, *orm.UntrustedRowError) {
	if err == nil {
		return nil, nil
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		var remaining []error
		var found *orm.UntrustedRowError
		for _, part := range multi.Unwrap() {
			rest, untrusted := splitUntrustedRow(part)
			if untrusted != nil && found == nil {
				found = untrusted
			}
			if rest != nil {
				remaining = append(remaining, rest)
			}
		}
		switch len(remaining) {
		case 0:
			return nil, found
		case 1:
			return remaining[0], found
		default:
			return goerrors.Join(remaining...), found
		}
	}
	if untrusted, ok := goerrors.AsType[*orm.UntrustedRowError](err); ok {
		return nil, untrusted
	}
	return err, nil
}
