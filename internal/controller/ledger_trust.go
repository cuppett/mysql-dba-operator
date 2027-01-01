package controller

import (
	"context"
	goerrors "errors"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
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
	meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.AdminConnectionLedgerVerifiable,
		Status:             metav1.ConditionFalse,
		Reason:             mysqlv2alpha1.AdminConnectionReasonUntrustedRow,
		Message:            "Untrusted ledger row " + untrusted.Uuid + " (" + untrusted.Table + ", " + untrusted.Name + "): " + untrusted.Reason,
		ObservedGeneration: fresh.Generation,
	})
	_ = c.Status().Update(ctx, fresh)
}

// clearLedgerUntrusted transitions LedgerVerifiable back to True when a
// reconcile read the ledger without hitting an untrusted row. It writes the
// AdminConnection status only when the condition is currently False.
func clearLedgerUntrusted(ctx context.Context, c client.Client, adminConnection *mysqlv2alpha1.AdminConnection) {
	if adminConnection == nil {
		return
	}
	fresh := &mysqlv2alpha1.AdminConnection{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: adminConnection.Namespace, Name: adminConnection.Name}, fresh); err != nil {
		return
	}
	condition := meta.FindStatusCondition(fresh.Status.Conditions, mysqlv2alpha1.AdminConnectionLedgerVerifiable)
	if condition == nil || condition.Status != metav1.ConditionFalse {
		return
	}
	meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.AdminConnectionLedgerVerifiable,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.AdminConnectionReasonLedgerVerifiable,
		Message:            "Every own-cluster ledger row verified",
		ObservedGeneration: fresh.Generation,
	})
	_ = c.Status().Update(ctx, fresh)
}

// untrustedRow returns the first untrusted row error wrapped in err, if any.
func untrustedRow(err error) *orm.UntrustedRowError {
	untrusted, ok := goerrors.AsType[*orm.UntrustedRowError](err)
	if ok {
		return untrusted
	}
	return nil
}
