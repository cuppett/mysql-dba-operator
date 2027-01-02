/*
Copyright 2021.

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
	goerrors "errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-logr/logr"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// AdminConnectionReconciler reconciles a AdminConnection object
type AdminConnectionReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
	// Connections is the shared connection cache, as for the other
	// reconcilers.
	Connections map[types.UID]*orm.ConnectionDefinition
	// Recorder emits an Event when the whole-ledger check finds an untrusted
	// row; nil disables Events.
	Recorder events.EventRecorder
	// RateLimiter spaces out retries; nil means no further apart than
	// recheckInterval.
	RateLimiter workqueue.TypedRateLimiter[reconcile.Request]
	// RecheckInterval is about how often each resource is checked again; zero
	// means recheckInterval.
	RecheckInterval time.Duration
	// Limits are how long the server is waited for and a failure remembered;
	// zero fields mean the constants.
	Limits orm.ConnectionLimits
	// OperatorNamespace is the operator's own namespace, never reconciled.
	OperatorNamespace string
	// ClusterID identifies this cluster in the ownership ledger, stamped when
	// the control database is migrated.
	ClusterID string
}

// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections,verbs=get;list;watch
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections/status,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// ConfigMaps hold the endpoint when spec.endpointConfigMap is used; they are
// watched by metadata and read by name.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.7.0/pkg/reconcile
func (r *AdminConnectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result,
	err error) {

	// Never reconcile in the operator's own namespace, even if a mapper or a
	// requeue hands one over.
	if r.OperatorNamespace != "" && req.Namespace == r.OperatorNamespace {
		return ctrl.Result{}, nil
	}

	_ = r.Log.WithValues("AdminConnection", req.NamespacedName)

	// Fetch the AdminConnection instance
	instance := &mysqlv2alpha1.AdminConnection{}
	err = r.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			r.Log.Info("AdminConnection resource not found. Ignoring since object must be deleted")
			mysqlv2alpha1.DropDatabaseConnections(r.Connections, req.NamespacedName)
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		r.Log.Error(err, "Failed to get AdminConnection")
		return ctrl.Result{}, err
	}

	// Deferred first, so it sees the outcome of saving the status.
	defer func() { result = recheck(result, err, instance, r.RecheckInterval, false) }()

	// Whatever happens, save what was found, if it is news. A write is an event
	// which reconciles this object again, and every Database and DatabaseUser
	// that uses it, so writing without news would never stop.
	before := instance.Status.DeepCopy()
	defer func() {
		if equality.Semantic.DeepEqual(before, &instance.Status) {
			return
		}
		now := metav1.Now()
		instance.Status.SyncTime = &now
		err = goerrors.Join(err, r.Status().Update(ctx, instance))
	}()

	// leaseTimeout is parsed and validated here; owner rows are stamped with
	// it as they are written, and renewed at half-life. A value under the
	// minimum is a stable refusal.
	if _, leaseErr := instance.LeaseTimeout(); leaseErr != nil {
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.AdminConnectionReady,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.AdminConnectionReasonLeaseTimeoutInvalid,
			Message:            leaseErr.Error(),
			ObservedGeneration: instance.Generation,
		})
		instance.Status.Message = "Invalid leaseTimeout"
		return ctrl.Result{}, nil
	}

	// Resolve the endpoint before dialing, so a ConfigMap that cannot be read
	// is reported as such and never dialed with a fallback address.
	if _, _, resolveErr := instance.ResolveEndpoint(ctx, r.Client); resolveErr != nil {
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.AdminConnectionReady,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.AdminConnectionReasonEndpointInvalid,
			Message:            resolveErr.Error(),
			ObservedGeneration: instance.Generation,
		})
		instance.Status.Message = "Failed to resolve endpoint from ConfigMap"
		return ctrl.Result{}, resolveErr
	}

	// Establish the database connection
	db, err := instance.GetDatabaseConnectionWithin(ctx, r.Client, r.ClusterID, r.Connections, r.Limits)
	if err != nil {
		instance.Status.Message = "Failed to connect or ping database"
		if refused, ok := goerrors.AsType[*orm.SessionError](err); ok {
			instance.Status.Message = refused.Error()
		}
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.AdminConnectionReady,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.AdminConnectionReasonConnectionFailed,
			Message:            instance.Status.Message,
			ObservedGeneration: instance.Generation,
		})
		return ctrl.Result{}, err
	}

	instance.Status.CharacterSet, err = r.getVariable("character_set_server", db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve default server character set"
		return ctrl.Result{}, err
	}

	instance.Status.Collation, err = r.getVariable("collation_server", db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve default server collation"
		return ctrl.Result{}, err
	}

	instance.Status.AvailableCharsets, err = r.getCharSets(db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve available character sets"
		return ctrl.Result{}, err
	}

	// Detect the server flavor and version. The auth dialect used when
	// provisioning users (e.g. mysql_native_password vs
	// caching_sha2_password) depends on this.
	version, err := r.getVariable("version", db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve server version"
		return ctrl.Result{}, err
	}
	instance.Status.ServerVersion = version
	instance.Status.ServerFlavor = "MySQL"
	if strings.Contains(version, "MariaDB") {
		instance.Status.ServerFlavor = "MariaDB"
	}

	instance.Status.Message = "Successfully pinged database"
	instance.Status.ControlDatabase = orm.DatabaseName
	meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.AdminConnectionReady,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.AdminConnectionReasonReady,
		Message:            instance.Status.Message,
		ObservedGeneration: instance.Generation,
	})

	// The whole-ledger check is the one place LedgerVerifiable is decided:
	// every row on this server is checked, and one untrusted-own row holds
	// the condition False naming it. A resource's own reconcile verifies
	// only its own rows and never writes this condition.
	untrusted, ledgerErr := verifyLedger(ctx, db, r.ClusterID, r.Client)
	if ledgerErr != nil {
		// Neither verified nor a finding: the condition keeps its last
		// truth, and the error requeues the check with backoff.
		return ctrl.Result{}, ledgerErr
	}
	if untrusted != nil && r.Recorder != nil {
		r.Recorder.Eventf(instance, nil, "Warning", "UntrustedLedgerRow", "UntrustedLedgerRow",
			"Untrusted ledger row %s (%s, %s): %s", untrusted.Uuid, untrusted.Table, untrusted.Name, untrusted.Reason)
	}
	applyLedgerTrust(instance, untrusted)
	return ctrl.Result{}, nil
}

func (r *AdminConnectionReconciler) getVariable(name string, db *gorm.DB) (string, error) {

	var results []map[string]any
	query := "SHOW VARIABLES LIKE '" + mysqlv2alpha1.Escape(name) + "'"
	tx := db.Raw(query).Scan(&results)
	if tx.Error != nil {
		return "", tx.Error
	}

	if len(results) != 1 {
		return "", fmt.Errorf("expected 1 row, got %v", len(results))
	}

	return results[0]["Value"].(string), nil
}

func (r *AdminConnectionReconciler) getCharSets(db *gorm.DB) ([]mysqlv2alpha1.Charset, error) {

	var toReturn []mysqlv2alpha1.Charset

	query := "SHOW COLLATION WHERE Charset IS NOT NULL"
	var results []map[string]any
	tx := db.Raw(query).Scan(&results)
	if tx.Error != nil {
		return toReturn, tx.Error
	}

	var collation, charset string
	sortedResults := make(map[string][]mysqlv2alpha1.Collation)
	for _, row := range results {
		collation, _ = row["Collation"].(string)
		charset, _ = row["Charset"].(string)

		if _, ok := sortedResults[charset]; !ok {
			sortedResults[charset] = make([]mysqlv2alpha1.Collation, 0)
		}
		sortedResults[charset] = append(sortedResults[charset], mysqlv2alpha1.Collation{
			Name: collation,
		})
	}

	defaults, err := r.charsetDefaultCollations(db, results)
	if err != nil {
		return toReturn, err
	}

	// In a fixed order, so that the same answer from the server is the same
	// status.
	for _, charset := range slices.Sorted(maps.Keys(sortedResults)) {
		collations := sortedResults[charset]
		slices.SortFunc(collations, func(a, b mysqlv2alpha1.Collation) int {
			return strings.Compare(a.Name, b.Name)
		})
		toReturn = append(toReturn, mysqlv2alpha1.Charset{
			Name:             charset,
			DefaultCollation: defaults[charset],
			Collations:       collations,
		})
	}

	return toReturn, nil
}

// charsetDefaultCollations determines the default collation for every
// charset. Servers disagree on where this is discoverable: MariaDB and
// MySQL <= 8.0 mark it in the Default column of SHOW COLLATION;
// MariaDB 11.4+ leaves some charsets unmarked (its own server default,
// utf8mb4_uca1400_ai_ci, is invisible to every catalog); some MySQL
// 8.0.3+ builds drop the column entirely. The "Default collation"
// column of SHOW CHARACTER SET is complete everywhere observed, so it
// fills any gaps. Row-map access must stay optional throughout: gorm
// surfaces absent columns as nil and a bare type assertion panics the
// reconcile.
func (r *AdminConnectionReconciler) charsetDefaultCollations(db *gorm.DB,
	results []map[string]any) (map[string]string, error) {

	defaults := make(map[string]string)
	known := make(map[string]bool)

	for _, row := range results {
		charset, charsetOk := row["Charset"].(string)
		collation, collationOk := row["Collation"].(string)
		if charsetOk && collationOk {
			known[charset] = true
			if isDefault, ok := row["Default"].(string); ok && isDefault == "Yes" {
				defaults[charset] = collation
			}
		}
	}

	var charsets []map[string]any
	tx := db.Raw("SHOW CHARACTER SET").Scan(&charsets)
	if tx.Error != nil {
		r.Log.Error(tx.Error, "Failed to query default collations via SHOW CHARACTER SET")
		// Without an answer, what was found so far is not the whole of it.
		if !serverRefused(tx.Error) {
			return nil, tx.Error
		}
		return defaults, nil
	}
	for _, row := range charsets {
		charset, charsetOk := row["Charset"].(string)
		collation, collationOk := row["Default collation"].(string)
		if charsetOk && collationOk && known[charset] {
			if _, marked := defaults[charset]; !marked {
				defaults[charset] = collation
			}
		}
	}

	return defaults, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *AdminConnectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.OperatorNamespace == "" {
		return errNoOperatorNamespace
	}
	if r.ClusterID == "" {
		return errNoClusterID
	}
	if recorder := mgr.GetEventRecorder("AdminConnection"); recorder != nil {
		r.Recorder = recorder
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&mysqlv2alpha1.AdminConnection{}).
		// New credentials are used as soon as they are in the Secret.
		Watches(&v1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.findObjectsForSecret), builder.OnlyMetadata).
		// A changed endpoint ConfigMap is used as soon as it is written.
		Watches(&v1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.findObjectsForConfigMap), builder.OnlyMetadata).
		WithEventFilter(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return r.OperatorNamespace == "" || obj.GetNamespace() != r.OperatorNamespace
		})).
		WithOptions(controllerOptions(r.RateLimiter)).
		Complete(r)
}

// findObjectsForSecret returns the AdminConnections that read credentials from
// the Secret.
func (r *AdminConnectionReconciler) findObjectsForSecret(ctx context.Context, secret client.Object) []reconcile.Request {

	adminConnections := &mysqlv2alpha1.AdminConnectionList{}
	if err := r.List(ctx, adminConnections, client.InNamespace(secret.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list AdminConnections for a Secret.", "Secret", client.ObjectKeyFromObject(secret))
		return nil
	}

	names := func(source mysqlv2alpha1.SecretKeySource) bool {
		return source.SecretKeyRef != nil && source.SecretKeyRef.Name == secret.GetName()
	}
	var requests []reconcile.Request
	for _, adminConnection := range adminConnections.Items {
		if names(adminConnection.Spec.AdminUser) || names(adminConnection.Spec.AdminPassword) {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&adminConnection),
			})
		}
	}
	return requests
}

// findObjectsForConfigMap returns the AdminConnections that read their endpoint
// from the ConfigMap. Only a ConfigMap in the AdminConnection's own namespace
// can be its endpoint source.
func (r *AdminConnectionReconciler) findObjectsForConfigMap(ctx context.Context, configMap client.Object) []reconcile.Request {

	adminConnections := &mysqlv2alpha1.AdminConnectionList{}
	if err := r.List(ctx, adminConnections, client.InNamespace(configMap.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list AdminConnections for a ConfigMap.", "ConfigMap", client.ObjectKeyFromObject(configMap))
		return nil
	}

	var requests []reconcile.Request
	for _, adminConnection := range adminConnections.Items {
		ref := adminConnection.Spec.EndpointConfigMap
		if ref.Name != "" && ref.Name == configMap.GetName() && adminConnection.Namespace == configMap.GetNamespace() {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&adminConnection),
			})
		}
	}
	return requests
}
