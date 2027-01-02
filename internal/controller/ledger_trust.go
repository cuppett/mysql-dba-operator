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

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reportUntrusted records one untrusted own-cluster ledger row: one log
// line naming the row, one Warning Event on the resource, and the
// LedgerVerifiable condition on the AdminConnection. The caller blocks the
// name and returns without error, so the pass requeues on the recheck
// interval rather than retrying hot.
func reportUntrusted(ctx context.Context, c client.Client, recorder events.EventRecorder,
	object client.Object, adminConnection *mysqlv2alpha1.AdminConnection, untrusted *orm.UntrustedRowError) {

	ctrl.Log.Info("Ledger row is untrusted", "uuid", untrusted.Uuid, "clusterID", untrusted.ClusterID,
		"name", untrusted.Name, "table", untrusted.Table, "reason", untrusted.Reason)
	if recorder != nil {
		recorder.Eventf(object, nil, "Warning", "UntrustedLedgerRow", "",
			"Untrusted ledger row %s (%s, %s): %s", untrusted.Uuid, untrusted.Table, untrusted.Name, untrusted.Reason)
	}
	if adminConnection == nil {
		return
	}
	fresh := &mysqlv2alpha1.AdminConnection{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: adminConnection.Namespace, Name: adminConnection.Name}, fresh); err != nil {
		return
	}
	message := ledgerUntrustedMessage(untrusted)
	condition := meta.FindStatusCondition(fresh.Status.Conditions, mysqlv2alpha1.AdminConnectionLedgerVerifiable)
	if condition != nil && condition.Status == metav1.ConditionFalse && condition.Message == message &&
		condition.ObservedGeneration == fresh.Generation {
		return
	}
	meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.AdminConnectionLedgerVerifiable,
		Status:             metav1.ConditionFalse,
		Reason:             mysqlv2alpha1.AdminConnectionReasonUntrustedRow,
		Message:            message,
		ObservedGeneration: fresh.Generation,
	})
	_ = c.Status().Update(ctx, fresh)
}

// ledgerUntrustedMessage is the message the LedgerVerifiable condition and
// the Event carry for one untrusted row.
func ledgerUntrustedMessage(untrusted *orm.UntrustedRowError) string {
	return "Untrusted ledger row " + untrusted.Uuid + " (" + untrusted.Table + ", " + untrusted.Name + "): " + untrusted.Reason
}

// verifyLedger checks every own-cluster row of the AdminConnection's server
// and reports the first untrusted row, or nil when every row verified. It is
// the whole-ledger check only the AdminConnection reconciler runs: a single
// Database or DatabaseUser reconcile verifies only its own rows and so must
// never clear the AdminConnection-wide warning.
func verifyLedger(db *gorm.DB, clusterID string) (*orm.UntrustedRowError, error) {
	databases, err := orm.DatabaseRowsForCluster(db, clusterID)
	if err != nil {
		return nil, err
	}
	for _, row := range databases {
		if !row.Trusted {
			return &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: row.Uuid, ClusterID: row.ClusterId,
				Name: row.DatabaseName, Reason: row.UntrustedReason}, nil
		}
	}
	users, err := orm.UserRowsForCluster(db, clusterID)
	if err != nil {
		return nil, err
	}
	for _, row := range users {
		if !row.Trusted {
			return &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: row.Uuid, ClusterID: row.ClusterId,
				Name: row.Username, Reason: row.UntrustedReason}, nil
		}
	}
	return nil, nil
}

// applyLedgerTrust sets the LedgerVerifiable condition on the AdminConnection
// from a whole-ledger check: False naming the untrusted row when one was
// found, and True once every own-cluster row verified. untrusted is nil when
// the whole ledger verified. A check that could not run leaves the condition
// as it is.
func applyLedgerTrust(instance *mysqlv2alpha1.AdminConnection, untrusted *orm.UntrustedRowError) {
	condition := meta.FindStatusCondition(instance.Status.Conditions, mysqlv2alpha1.AdminConnectionLedgerVerifiable)
	if untrusted != nil {
		message := fmt.Sprintf("Untrusted ledger row %s (%s, %s): %s",
			untrusted.Uuid, untrusted.Table, untrusted.Name, untrusted.Reason)
		if condition != nil && condition.Status == metav1.ConditionFalse && condition.Message == message &&
			condition.ObservedGeneration == instance.Generation {
			return
		}
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.AdminConnectionLedgerVerifiable,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.AdminConnectionReasonUntrustedRow,
			Message:            message,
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
