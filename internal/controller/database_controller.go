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

package controller

import (
	"context"
	goerrors "errors"
	"fmt"
	"strconv"

	"time"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-logr/logr"
	_ "github.com/go-sql-driver/mysql"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	dbFinalizer = "mysql.apps.cuppett.dev/db-finalizer"
)

// DatabaseReconciler reconciles a Database object
type DatabaseReconciler struct {
	client.Client
	Log         logr.Logger
	Scheme      *runtime.Scheme
	Connections map[types.UID]*orm.ConnectionDefinition
	// Recorder emits an Event per untrusted ledger row; nil disables Events.
	Recorder events.EventRecorder
	// AdminNamespace holds the AdminConnections other namespaces may be
	// allowed to use.
	AdminNamespace string
	// OperatorNamespace is the operator's own namespace, never reconciled.
	OperatorNamespace string
	// ClusterID identifies this cluster in the ownership ledger. Every ledger
	// read and write is scoped by it.
	ClusterID string
	// RateLimiter spaces out retries; nil means no further apart than
	// recheckInterval.
	RateLimiter workqueue.TypedRateLimiter[reconcile.Request]
	// RecheckInterval is about how often each resource is checked again; zero
	// means recheckInterval.
	RecheckInterval time.Duration
	// Limits are how long the server is waited for and a failure remembered;
	// zero fields mean the constants.
	Limits orm.ConnectionLimits
}

// DatabaseLoopContext Custom variables used for the reconciliation loops
type DatabaseLoopContext struct {
	instance        *mysqlv2alpha1.Database
	adminConnection *mysqlv2alpha1.AdminConnection
	db              *gorm.DB
	// clusterID scopes every ledger read and write to this cluster.
	clusterID string
	// stored is the status as the API server has it.
	stored *mysqlv2alpha1.DatabaseStatus
	// name is the server name this resource manages: spec.name, or the
	// name generated from spec.baseName and the resource's UID.
	name string
}

// saveStatus writes the status, unless it is what is stored already.
func (r *DatabaseReconciler) saveStatus(ctx context.Context, loop *DatabaseLoopContext) error {
	if equality.Semantic.DeepEqual(loop.stored, &loop.instance.Status) {
		return nil
	}
	if err := r.Status().Update(ctx, loop.instance); err != nil {
		return err
	}
	loop.stored = loop.instance.Status.DeepCopy()
	return nil
}

// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databases,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databases/status,verbs=update
// Where OwnerReferencesPermissionEnforcement is on, as in OpenShift, the owner
// reference on the output ConfigMap needs this.
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databases/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// The output ConfigMap projecting the database name and endpoint is owned by
// the Database and kept in sync.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.7.0/pkg/reconcile
func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	// Never reconcile in the operator's own namespace, even if a mapper or a
	// requeue hands one over.
	if r.OperatorNamespace != "" && req.Namespace == r.OperatorNamespace {
		return ctrl.Result{}, nil
	}

	_ = r.Log.WithValues("Database", req.NamespacedName)

	loop := DatabaseLoopContext{clusterID: r.ClusterID}

	// Fetch the Database instance
	loop.instance = &mysqlv2alpha1.Database{}
	err = r.Get(ctx, req.NamespacedName, loop.instance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			r.Log.Info("Database resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		r.Log.Error(err, "Failed to get Database")
		return ctrl.Result{}, err
	}
	loop.stored = loop.instance.Status.DeepCopy()
	loop.name = loop.instance.EffectiveName()
	// However the pass ends from here on. An untrusted ledger row blocks
	// the name: report it and end without error so the pass requeues on
	// the recheck interval instead of retrying hot.
	defer func() {
		// Renew this resource's due leases whatever the pass did: the
		// renewal helpers only touch rows that already exist and
		// verify, so a failing ALTER must not let the lease lapse
		// while the object is still owned. A deleting resource is left
		// to its finalizer, which tombstones or removes its rows.
		renewed := false
		if loop.db != nil && loop.adminConnection != nil &&
			loop.instance.GetDeletionTimestamp() == nil {
			timeout, timeoutErr := leaseTimeoutFor(loop.adminConnection)
			if timeoutErr != nil {
				// An unresolvable leaseTimeout is a reportable failure: do
				// not renew with a guessed default, and do not let the
				// object keep changing silently while the lease lapses.
				err = goerrors.Join(err, fmt.Errorf("reading leaseTimeout for owner row renewal: %w", timeoutErr))
			} else if renewErr := renewDatabaseLeases(loop.db, loop.clusterID,
				string(loop.instance.UID), timeout); renewErr != nil {
				err = goerrors.Join(err, renewErr)
			} else {
				renewed = true
			}
		}
		if untrusted, remaining := splitUntrustedRow(err); untrusted != nil {
			if remaining != nil {
				// An untrusted row must not hide a real failure: keep
				// the other parts of the error so backoff applies.
				r.Log.Error(err, "Ledger row is untrusted alongside other errors")
			}
			reportUntrusted(r.Recorder, loop.instance, untrusted)
			if loop.instance.GetDeletionTimestamp() == nil {
				// A live resource requeues on the recheck interval instead
				// of retrying hot, unless the pass also failed: then the
				// remaining error stays and backoff applies. On
				// deletion the error stays, so the finalizer retries
				// with backoff rather than dropping it.
				err = remaining
			}
		}
		result = recheck(result, err, loop.instance, leaseAwareInterval(r.RecheckInterval, loop.adminConnection), renewed)
	}()

	// Getting admin connection
	var adminErr error
	loop.adminConnection, adminErr = mysqlv2alpha1.GetAdminConnection(ctx, r.Client, r.AdminNamespace,
		loop.instance.Namespace, loop.instance.Spec.AdminConnection)
	// Saved at once, as not every pass writes the status again.
	if clearRefusal(&loop.instance.Status.Conditions, adminErr) {
		loop.instance.Status.Message = ""
		if err := r.saveStatus(ctx, &loop); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Decided before connecting: a connection can fail for a missing Secret,
	// which is not a missing AdminConnection.
	// Whether the endpoint could not be resolved (as opposed to a server that
	// did not answer): reported through Valid, without touching any ConfigMap
	// already written. On deletion an unresolvable endpoint abandons dropping
	// the database on the server (nothing can be dialed), so the finalizer does
	// not trap the resource.
	endpointErr := error(nil)
	if adminErr == nil && loop.adminConnection != nil {
		if _, _, resolveErr := loop.adminConnection.ResolveEndpoint(ctx, r.Client); resolveErr != nil {
			endpointErr = resolveErr
			adminErr = resolveErr
			loop.adminConnection = nil
		}
	}
	abandon := abandonable(loop.adminConnection, adminErr) || endpointErr != nil
	if adminErr == nil && loop.adminConnection != nil {
		// Grabbing actual database connection here.
		loop.db, adminErr = loop.adminConnection.GetDatabaseConnectionWithin(ctx, r.Client, r.ClusterID,
			r.Connections, r.Limits)
		if adminErr != nil {
			// This could be temporary, we have no way to really know.
			loop.adminConnection = nil
		}
	}

	// Check if the database instance is marked to be deleted, which is
	// indicated by the deletion timestamp being set.
	isDatabaseMarkedToBeDeleted := loop.instance.GetDeletionTimestamp() != nil
	if isDatabaseMarkedToBeDeleted {
		if controllerutil.ContainsFinalizer(loop.instance, dbFinalizer) {
			// Run finalization logic for the database. If the
			// finalization logic fails, don't remove the finalizer so
			// that we can retry during the next reconciliation.
			if abandon {
				r.Log.Info("AdminConnection is missing or not permitted, finalizing without dropping database",
					"Name", loop.name)
			} else {
				finalizeErr := adminErr
				if finalizeErr == nil {
					finalizeErr = r.finalizeDatabase(&loop)
				}
				if finalizeErr != nil {
					loop.instance.Status.Message = messageFinalizeFailed
					return ctrl.Result{}, goerrors.Join(finalizeErr, r.saveStatus(ctx, &loop))
				}
			}

			// Remove dbFinalizer. Once all finalizers have been
			// removed, the object will be deleted.
			controllerutil.RemoveFinalizer(loop.instance, dbFinalizer)
			err := r.Update(ctx, loop.instance)
			if err != nil {
				r.Log.Error(err, "Failure removing the finalizer.")
				return ctrl.Result{}, err
			}
		}

		return ctrl.Result{}, nil
	}

	if loop.adminConnection == nil {
		if mysqlv2alpha1.IsNamespaceNotPermitted(adminErr) {
			// A stable refusal state: the AdminConnection does not permit
			// this namespace. Reported as a condition; no error requeue.
			meta.SetStatusCondition(&loop.instance.Status.Conditions, metav1.Condition{
				Type:               mysqlv2alpha1.DatabaseValid,
				Status:             metav1.ConditionFalse,
				Reason:             mysqlv2alpha1.DatabaseReasonNamespaceNotPermitted,
				Message:            refusalMessage(r.AdminNamespace),
				ObservedGeneration: loop.instance.Generation,
			})
			loop.instance.Status.Message = msgFurtherReconcileFailed
			return ctrl.Result{}, r.saveStatus(ctx, &loop)
		}
		r.Log.Error(adminErr, "Failed to obtain AdminConnection or connection to database")
		loop.instance.Status.Message = msgFurtherReconcileFailed
		if endpointErr != nil {
			// Endpoint resolution failed: say why through Valid and leave any
			// ConfigMap already written alone (last good projection).
			meta.SetStatusCondition(&loop.instance.Status.Conditions, metav1.Condition{
				Type:               mysqlv2alpha1.DatabaseValid,
				Status:             metav1.ConditionFalse,
				Reason:             mysqlv2alpha1.DatabaseReasonAdminConnectionNotReady,
				Message:            endpointErr.Error(),
				ObservedGeneration: loop.instance.Generation,
			})
			return ctrl.Result{}, goerrors.Join(endpointErr, r.saveStatus(ctx, &loop))
		}
		err = r.saveStatus(ctx, &loop)
		if err != nil {
			return ctrl.Result{}, err
		} else {
			return ctrl.Result{}, adminErr
		}
	}

	// Validate the requested character set/collation combination against the
	// capabilities reported for the server in the AdminConnection status.
	// (Previously enforced by an admission webhook; reported as a status
	// condition so no webhook server is required.)
	if !r.validateCharsetCollation(&loop) {
		err := r.saveStatus(ctx, &loop)
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer for this CR
	if !controllerutil.ContainsFinalizer(loop.instance, dbFinalizer) {
		controllerutil.AddFinalizer(loop.instance, dbFinalizer)
		err = r.Update(ctx, loop.instance)
		if err != nil {
			r.Log.Error(err, "Failure adding the finalizer.")
		}
	} else {
		exists, err := r.databaseExists(&loop)
		if err != nil {
			return ctrl.Result{}, err
		}

		mine := false
		adopt := false
		adopted := false
		if exists {
			// An existing database is ours when the ledger records it for us,
			// or when a tombstone/reservation of this namespace authorizes us
			// to adopt it.
			adopt, err = loop.adminConnection.DatabaseAdoptable(loop.db, loop.clusterID, loop.instance,
				r.databaseGone(ctx))
			if err != nil {
				return ctrl.Result{}, err
			}
			if !adopt {
				mine, err = r.ownDatabase(&loop)
				if err != nil {
					return ctrl.Result{}, err
				}
			}
		}

		loop.instance.Status.Name = loop.name

		var serverErr error
		created := false
		if !exists {
			var createErr error
			created, createErr = r.databaseCreate(ctx, &loop)
			if refusal := r.refusedName(&loop, createErr); refusal != "" {
				loop.instance.Status.Message = refusal
			} else if createErr != nil {
				serverErr = createErr
				loop.instance.Status.Message = "Failed to create database"
			} else if created {
				createdAt := metav1.Now()
				loop.instance.Status.CreationTime = &createdAt
				loop.instance.Status.Message = "Created database"
			}
		} else if adopt {
			// Observe-first: record what the database has, never CREATE or
			// ALTER it on this pass.
			if adoptErr := r.adoptDatabase(ctx, &loop); adoptErr != nil {
				if refusal := r.refusedName(&loop, adoptErr); refusal != "" {
					loop.instance.Status.Message = refusal
				} else {
					serverErr = adoptErr
					loop.instance.Status.Message = "Failed to adopt database"
				}
			} else {
				adopted = true
			}
		} else if mine {
			updated, updateErr := r.databaseUpdate(&loop)
			if updateErr != nil {
				serverErr = updateErr
				loop.instance.Status.Message = "Failed to update database"
			} else if updated {
				loop.instance.Status.Message = "Altered database"
			} else {
				loop.instance.Status.Message = "Database in sync"
			}
		} else {
			loop.instance.Status.Message = messageNoPermission
		}

		// Written only when there is news. A write reconciles the Database
		// again, so a timestamp alone would keep it going for as long as each
		// pass takes over a second.
		var statusErr error
		if !equality.Semantic.DeepEqual(loop.stored, &loop.instance.Status) {
			synced := metav1.Now()
			loop.instance.Status.SyncTime = &synced
			if statusErr = r.saveStatus(ctx, &loop); statusErr != nil {
				r.Log.Error(statusErr, "Failure recording status.")
			}
		}

		// Project the database name and resolved endpoint into a ConfigMap the
		// Database owns, once the database is created or verified. A failed
		// endpoint resolution leaves any ConfigMap already written as it is.
		var configMapErr error
		if serverErr == nil && (created || adopted || (exists && mine)) {
			configMapErr = r.syncEndpointConfigMap(ctx, &loop)
		}
		return ctrl.Result{}, goerrors.Join(serverErr, statusErr, configMapErr)
	}

	return ctrl.Result{}, err
}

// validateCharsetCollation checks the effective character set/collation
// combination against the capabilities reported by the server in the
// AdminConnection status. It records the result in the DatabaseValid status
// condition and returns false when reconciliation should not proceed.
func (r *DatabaseReconciler) validateCharsetCollation(loop *DatabaseLoopContext) bool {
	database := loop.instance
	adminConnection := loop.adminConnection

	// If there is no admin connection reference, there is nothing to
	// validate against.
	if database.Spec.AdminConnection.Name == "" {
		return true
	}

	setCondition := func(status metav1.ConditionStatus, reason string, message string) bool {
		meta.SetStatusCondition(&database.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.DatabaseValid,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: database.Generation,
		})
		return status == metav1.ConditionTrue
	}
	valid := func() bool {
		return setCondition(metav1.ConditionTrue, mysqlv2alpha1.DatabaseReasonValidationSucceeded,
			"Charset and collation combination valid for this server.")
	}

	server := &adminConnection.Status
	if len(server.AvailableCharsets) == 0 {
		// The admin connection has not (yet) reported server capabilities.
		return setCondition(metav1.ConditionFalse, mysqlv2alpha1.DatabaseReasonAdminConnectionNotReady,
			"Waiting for the AdminConnection to report server character set capabilities.")
	}

	charset, collation := effectiveCharset(&database.Spec, server)
	if charset == "" {
		return setCondition(metav1.ConditionFalse, mysqlv2alpha1.DatabaseReasonCollationNotSupported,
			"Collation not valid for this server.")
	}
	found := charsetNamed(server, charset)
	if found == nil {
		return setCondition(metav1.ConditionFalse, mysqlv2alpha1.DatabaseReasonCharsetNotSupported,
			"Charset not valid for this server.")
	}

	// A character set's own default is valid whether or not the catalog lists
	// it: MariaDB 11.4+ does not list its uca1400 defaults.
	switch {
	case collation == found.DefaultCollation:
		return valid()
	case listsCollation(found, collation):
		return setCondition(metav1.ConditionTrue, mysqlv2alpha1.DatabaseReasonCollationNotDefault,
			"Collation not the default for this charset.")
	// Nor need the server's own default be listed or marked as a default.
	case charset == server.CharacterSet && collation == server.Collation:
		return valid()
	default:
		return setCondition(metav1.ConditionFalse, mysqlv2alpha1.DatabaseReasonCollationNotSupported,
			"Charset and collation combination not valid for this server.")
	}
}

// syncEndpointConfigMap creates or updates the ConfigMap that projects this
// Database's server name and resolved endpoint for other workloads to consume.
// It is named after the Database, owned by it, and only Data is touched, so an
// unchanged reconcile writes nothing. A failure to resolve the endpoint leaves
// any ConfigMap already written as it is and is reported as a condition.
func (r *DatabaseReconciler) syncEndpointConfigMap(ctx context.Context, loop *DatabaseLoopContext) error {
	host, port, err := loop.adminConnection.ResolveEndpoint(ctx, r.Client)
	if err != nil {
		meta.SetStatusCondition(&loop.instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.DatabaseValid,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.DatabaseReasonAdminConnectionNotReady,
			Message:            err.Error(),
			ObservedGeneration: loop.instance.Generation,
		})
		return goerrors.Join(err, r.saveStatus(ctx, loop))
	}

	name := loop.instance.Status.Name
	if name == "" {
		name = loop.name
	}
	configMap := &v1.ConfigMap{
		Namespace: loop.instance.Namespace, Name: loop.instance.Name,
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, configMap, func() error {
		if err := controllerutil.SetControllerReference(loop.instance, configMap, r.Scheme); err != nil {
			return err
		}
		configMap.Data = map[string]string{
			"database": name,
			"host":     host,
			"port":     strconv.Itoa(int(port)),
		}
		return nil
	})
	return err
}

func (r *DatabaseReconciler) databaseExists(loop *DatabaseLoopContext) (bool, error) {

	schema, err := orm.DatabaseExists(loop.db, loop.name)
	if err != nil {
		return false, err
	}
	if schema == nil {
		r.Log.Info("Database does not exist", "Host", loop.adminConnection.Spec.Host,
			"Name", loop.name)
		return false, nil
	}

	if loop.instance.Status.Collate == "" || loop.instance.Status.Collate != schema.DefaultCollation {
		loop.instance.Status.Collate = schema.DefaultCollation
	}
	if loop.instance.Status.CharacterSet == "" || loop.instance.Status.CharacterSet != schema.DefaultCharacterSet {
		loop.instance.Status.CharacterSet = schema.DefaultCharacterSet
	}
	return true, nil
}

// databaseUpdate alters the database when it does not have what the spec says.
// Call it after databaseExists, which puts what the database has in the status.
func (r *DatabaseReconciler) databaseUpdate(loop *DatabaseLoopContext) (bool, error) {

	spec, status := &loop.instance.Spec, &loop.instance.Status
	named := spec.CharacterSet != "" || spec.Collate != ""
	wasNamed := status.AppliedCharacterSet != "" || status.AppliedCollate != ""

	// With neither named, now or before, the database is left as it is.
	requireAlter := false
	charset, collation := "", ""
	if named || wasNamed {
		charset, collation = effectiveCharset(spec, &loop.adminConnection.Status)
		requireAlter = charset != status.CharacterSet || collation != status.Collate
	}
	// The server chooses what the spec leaves out, unless it names neither
	// any longer and the server's defaults are to be put back.
	if named {
		charset, collation = spec.CharacterSet, spec.Collate
	}

	if requireAlter {
		r.Log.Info("Required to alter database", "Host", loop.adminConnection.Spec.Host, "Name",
			loop.name)
		alterQuery := "ALTER DATABASE `" + loop.name + "`" + charsetClauses(charset, collation)
		tx := loop.db.Exec(alterQuery)
		if tx.Error != nil {
			r.Log.Error(tx.Error, "Failed to alter database.", "Host", loop.adminConnection.Spec.Host,
				"Database", client.ObjectKeyFromObject(loop.instance), "Name", loop.name)
			return false, tx.Error
		}
		r.Log.Info("Successfully altered database", "Host", loop.adminConnection.Spec.Host,
			"Name", loop.name)
	}
	recordApplied(loop.instance)
	_, err := r.databaseExists(loop)
	return requireAlter, err
}

// refusedName returns the status message when err says the database name is not
// this resource's to take, and logs why.
func (r *DatabaseReconciler) refusedName(loop *DatabaseLoopContext, err error) string {
	message := ""
	switch {
	case goerrors.Is(err, errNameKept):
		message = messageNoPermission
		if kept, ok := goerrors.AsType[*nameKeptError](err); ok {
			message = fmt.Sprintf("%s The name is kept for namespace %q by a leftover ownership row; "+
				"an administrator can release it in the ownership ledger.", messageNoPermission, kept.namespace)
		}
	case goerrors.Is(err, errNameUnknown):
		message = messageDatabaseNameUnknown
	default:
		return ""
	}
	r.Log.Info("Database name not taken.", "Database", client.ObjectKeyFromObject(loop.instance),
		"Name", loop.name, "reason", err.Error())
	return message
}

func (r *DatabaseReconciler) databaseCreate(ctx context.Context, loop *DatabaseLoopContext) (bool, error) {

	createQuery := "CREATE DATABASE `" + loop.name + "`" +
		charsetClauses(loop.instance.Spec.CharacterSet, loop.instance.Spec.Collate)

	// Asked here, as creating writes over every other row for the name.
	if err := r.nameFree(ctx, loop); err != nil {
		return false, err
	}

	// A first creation is noted beforehand. When the database is made again
	// after being dropped outside the operator, its record is already there.
	note := orm.CreateKey(string(loop.instance.UID))
	recorded, err := loop.adminConnection.DatabaseRecorded(loop.db, loop.clusterID, loop.instance)
	if err != nil {
		return false, err
	}
	noted, err := creationNoted(loop)
	if err != nil {
		return false, err
	}
	if !recorded {
		if err := r.noteDatabase(loop, note); err != nil {
			return false, err
		}
	}

	tx := loop.db.Exec(createQuery)
	if tx.Error != nil {
		r.Log.Error(tx.Error, "Failed to create database.", "Host", loop.adminConnection.Spec.Host,
			"Database", client.ObjectKeyFromObject(loop.instance), "Name", loop.name)
		if serverRefused(tx.Error) {
			// Under a note already there, the database may be the work of an
			// earlier attempt which got no answer. The note then stays for a
			// later pass to settle.
			if noted {
				if schema, err := orm.DatabaseExists(loop.db, loop.name); err != nil || schema != nil {
					return false, goerrors.Join(tx.Error, err)
				}
			}
			return false, goerrors.Join(tx.Error, orm.DeleteDatabaseRows(loop.db, loop.clusterID, note))
		}
		return false, tx.Error
	}

	if err := r.recordDatabase(loop); err != nil {
		r.Log.Error(err, "Failed to insert managed record.", "Host", loop.adminConnection.Spec.Host, "Name",
			loop.name)
		// Without a record the database would never be ours. It was created
		// just now, so drop it and start over.
		dropErr := loop.db.Exec("DROP DATABASE " + mysqlv2alpha1.QuoteIdentifier(loop.name)).Error
		if dropErr == nil {
			dropErr = orm.DeleteDatabaseRows(loop.db, loop.clusterID, note)
		}
		return false, goerrors.Join(err, dropErr)
	}
	recordApplied(loop.instance)
	if err := orm.DeleteDatabaseRows(loop.db, loop.clusterID, note); err != nil {
		return false, err
	}

	exists, err := r.databaseExists(loop)
	return exists, err
}

// recordApplied notes what of the spec the database now has. Call it only once
// it has.
func recordApplied(database *mysqlv2alpha1.Database) {
	database.Status.AppliedCharacterSet = database.Spec.CharacterSet
	database.Status.AppliedCollate = database.Spec.Collate
}

// adoptDatabase takes ownership of a database that already exists on the server
// and is reserved for this resource's namespace by a tombstone row, without
// creating or altering it. The character set and collation read into status by
// databaseExists are the server's, and Applied* stay unset: from the next pass
// the ordinary drift logic applies, which leaves a database alone while
// characterSet and collate are unset. The claim replaces the tombstone with
// this resource's owner row, keeping its created_at.
func (r *DatabaseReconciler) adoptDatabase(ctx context.Context, loop *DatabaseLoopContext) error {
	if err := r.nameFree(ctx, loop); err != nil {
		return err
	}
	// Mark adopted before writing the owner row, so a crash in between
	// still reports the adoption.
	loop.instance.Status.Adopted = true
	loop.instance.Status.Message = "Adopted database"
	if err := r.saveStatus(ctx, loop); err != nil {
		return err
	}
	if err := r.recordDatabase(loop); err != nil {
		return err
	}
	r.Log.Info("Adopted existing database", "Host", loop.adminConnection.Spec.Host,
		"Name", loop.name)
	_, err := r.databaseExists(loop)
	return goerrors.Join(err, orm.DeleteDatabaseRows(loop.db, loop.clusterID, orm.CreateKey(string(loop.instance.UID))))
}

// creationNoted reports whether this resource's creation of the database is
// noted in the ledger.
func creationNoted(loop *DatabaseLoopContext) (bool, error) {
	key := orm.CreateKey(string(loop.instance.UID))
	rows, err := orm.DatabaseRows(loop.db, loop.clusterID, key)
	if err != nil {
		return false, err
	}
	note, ok := rows[key]
	if ok && !note.Trusted {
		return false, untrustedError(orm.TableDatabases, note.Uuid, note.ClusterId, note.DatabaseName, note.UntrustedReason)
	}
	return ok && note.DatabaseName == loop.name && note.Name == loop.instance.Name &&
		note.Namespace == loop.instance.Namespace, nil
}

// dropPending drops the database whose creation is noted and which is not
// there, unless another resource claims the name. The statement to create it
// may have had no answer and still be running, ahead of this one on the server.
func (r *DatabaseReconciler) dropPending(loop *DatabaseLoopContext) error {
	noted, err := creationNoted(loop)
	if err != nil || !noted {
		return err
	}
	schema, err := orm.DatabaseExists(loop.db, loop.name)
	if err != nil || schema != nil {
		return err
	}
	naming, err := orm.ReadGrantNaming(loop.db)
	if err != nil {
		return err
	}
	claims, err := orm.DatabaseRecords(loop.db, loop.clusterID, loop.name)
	if err != nil {
		return err
	}
	for _, claim := range claims {
		if naming.SameName(claim.DatabaseName, loop.name) && !claim.Trusted {
			return untrustedError(orm.TableDatabases, claim.Uuid, claim.ClusterId, claim.DatabaseName, claim.UntrustedReason)
		}
		if claim.Uuid != orm.CreateKey(string(loop.instance.UID)) &&
			naming.SameName(claim.DatabaseName, loop.name) {
			return nil
		}
	}
	return loop.db.Exec("DROP DATABASE IF EXISTS " + mysqlv2alpha1.QuoteIdentifier(loop.name)).Error
}

// recordDatabase notes in the ledger that the database belongs to this
// resource. Call it only once the database has just been created, or is proven
// to be its own.
func (r *DatabaseReconciler) recordDatabase(loop *DatabaseLoopContext) error {
	uid := string(loop.instance.UID)
	return r.writeDatabaseRow(loop, uid, orm.CreateKey(uid))
}

// noteDatabase writes, under key, the name of the database about to be created.
// Call it only while there is no database of that name.
func (r *DatabaseReconciler) noteDatabase(loop *DatabaseLoopContext, key string) error {
	return r.writeDatabaseRow(loop, key, string(loop.instance.UID))
}

func (r *DatabaseReconciler) writeDatabaseRow(loop *DatabaseLoopContext, key string, own string) error {
	naming, err := orm.ReadGrantNaming(loop.db)
	if err != nil {
		return err
	}
	timeout, err := leaseTimeoutFor(loop.adminConnection)
	if err != nil {
		return err
	}
	return orm.RecordDatabase(loop.db, loop.clusterID, orm.ManagedDatabase{
		Uuid:         key,
		Namespace:    loop.instance.Namespace,
		Name:         loop.instance.Name,
		DatabaseName: loop.name,
	}, timeout, func(name string) bool {
		return naming.SameName(name, loop.name)
	}, own)
}

// finalizeDatabase releases a Database. Only a database recorded as this
// resource's own is affected. Data: Delete drops it from the server
// (losing all data) and removes its database-level grants; Retain leaves
// both in place. Binding: Retain then keeps the name for this namespace
// by a tombstone; Delete writes no tombstone, so the name is free for any
// cluster and namespace. The owner row and intent notes are removed
// either way. A resource that never owned a database leaves no tombstone.
// It returns nil once the finalizer may be removed, and every step can be
// repeated.
func (r *DatabaseReconciler) finalizeDatabase(loop *DatabaseLoopContext) error {

	uid := string(loop.instance.UID)
	note := orm.CreateKey(uid)
	recorded, err := r.ownDatabase(loop)
	if err != nil {
		return err
	}
	if !recorded {
		if err := r.dropPending(loop); err != nil {
			return err
		}
		r.Log.Info("Database does not belong to this resource, finalizing without dropping",
			"Host", loop.adminConnection.Spec.Host, "Name", loop.name)
		return orm.DeleteDatabaseRows(loop.db, loop.clusterID, note)
	}

	policy := loop.instance.EffectiveReclaimPolicy(loop.adminConnection)
	if policy.DropsData() {
		// Grants go first, so a failure leaves nothing for a later database of
		// the same name, and again after the drop for any made in between.
		if err := removeDatabaseGrants(loop.db, loop.name); err != nil {
			return err
		}
		if err := loop.db.Exec("DROP DATABASE IF EXISTS " + mysqlv2alpha1.QuoteIdentifier(loop.name)).Error; err != nil {
			r.Log.Error(err, "Failed to drop database.", "Host", loop.adminConnection.Spec.Host,
				"Database", client.ObjectKeyFromObject(loop.instance), "Name", loop.name)
			return err
		}
		r.Log.Info("Successfully, deleted database", "Host", loop.adminConnection.Spec.Host, "Name", loop.name)
		if err := removeDatabaseGrants(loop.db, loop.name); err != nil {
			return err
		}
	} else {
		r.Log.Info("Retaining database on the server", "Host", loop.adminConnection.Spec.Host,
			"Name", loop.name)
	}

	// The tombstone keeps the name for this namespace. The owner row's
	// created_at carries to it, so a later resource here resumes the name's
	// history. Binding: Delete writes no tombstone: the name is free for
	// any cluster and namespace.
	if !policy.KeepsBinding() {
		return orm.DeleteDatabaseRows(loop.db, loop.clusterID, uid, note)
	}
	rows, err := orm.DatabaseRows(loop.db, loop.clusterID, uid)
	if err != nil {
		return err
	}
	owner := rows[uid]
	owner.Uuid = uid
	owner.Namespace = loop.instance.Namespace
	owner.Name = loop.instance.Name
	owner.DatabaseName = loop.name
	if err := orm.TombstoneDatabase(loop.db, loop.clusterID, owner); err != nil {
		return err
	}
	return orm.DeleteDatabaseRows(loop.db, loop.clusterID, uid, note)
}

// SetupWithManager sets up the controller with the Manager.
func (r *DatabaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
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
	if recorder := mgr.GetEventRecorder("Database"); recorder != nil {
		r.Recorder = recorder
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&mysqlv2alpha1.Database{}).
		Watches(&mysqlv2alpha1.AdminConnection{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				return r.findObjectsForAdminConnection(ctx, a.(*mysqlv2alpha1.AdminConnection))
			},
		)).
		WithEventFilter(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return r.OperatorNamespace == "" || obj.GetNamespace() != r.OperatorNamespace
		})).
		WithOptions(controllerOptions(r.RateLimiter)).
		Complete(r)
}

func (r *DatabaseReconciler) findObjectsForAdminConnection(ctx context.Context, adminConnection *mysqlv2alpha1.AdminConnection) []reconcile.Request {

	// List all Database objects
	databaseList := &mysqlv2alpha1.DatabaseList{}
	err := r.List(ctx, databaseList, &client.ListOptions{})
	if err != nil {
		// handle error, perhaps log it
		return nil
	}

	// Prepare a list of reconcile requests
	var requests []reconcile.Request
	for _, db := range databaseList.Items {
		if db.Spec.AdminConnection.Resolve(db.Namespace) == client.ObjectKeyFromObject(adminConnection) {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&db),
			})
		}
	}

	return requests
}
