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

	"reflect"
	"strings"
	"time"

	"github.com/cuppett/mysql-dba-operator/orm"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const (
	userFinalizer = "mysql.apps.cuppett.dev/user-finalizer"
)

// DatabaseUserReconciler reconciles a DatabaseUser object
type DatabaseUserReconciler struct {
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

// UserLoopContext Custom variables used for the reconciliation loops
type UserLoopContext struct {
	instance        *mysqlv2alpha1.DatabaseUser
	adminConnection *mysqlv2alpha1.AdminConnection
	// secret is the password Secret as this pass read it, once. Both the
	// password and the version recorded for it come from that read.
	secret *v1.Secret
	// noPassword, when set, says why there is no password to apply.
	noPassword *missingPassword
	db         *gorm.DB
	// clusterID scopes every ledger read and write to this cluster.
	clusterID string
	// recorded is the account the ledger shows to be the resource's own.
	recorded string
	// plugin is the one the server reports for the account, when it exists.
	plugin string
	// The outcome of keepGrants in this pass.
	grantsChanged bool
	grantsErr     error
	// stored is the status as the API server has it.
	stored *mysqlv2alpha1.DatabaseUserStatus
	// username is the account name this resource manages: spec.username,
	// or the name generated from spec.baseName and the resource's UID.
	username string
	// host is the host part of the account: spec.host, or '%'.
	host string
}

// saveStatus writes the status, unless it is what is stored already.
func (r *DatabaseUserReconciler) saveStatus(ctx context.Context, loop *UserLoopContext) error {
	if equality.Semantic.DeepEqual(loop.stored, &loop.instance.Status) {
		return nil
	}
	if err := r.Status().Update(ctx, loop.instance); err != nil {
		return err
	}
	loop.stored = loop.instance.Status.DeepCopy()
	return nil
}

// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databaseusers,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databaseusers/status,verbs=update
// Where OwnerReferencesPermissionEnforcement is on, as in OpenShift, the owner
// reference on a generated Secret needs this.
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databaseusers/finalizers,verbs=update
// Secrets: inputs are only read, and a generated one is only created.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.7.0/pkg/reconcile

func (r *DatabaseUserReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result,
	err error) {

	// Never reconcile in the operator's own namespace, even if a mapper or a
	// requeue hands one over.
	if r.OperatorNamespace != "" && req.Namespace == r.OperatorNamespace {
		return ctrl.Result{}, nil
	}

	_ = r.Log.WithValues("databaseuser", req.NamespacedName)

	loop := UserLoopContext{secret: nil, clusterID: r.ClusterID}

	// Fetch the Database instance
	loop.instance = &mysqlv2alpha1.DatabaseUser{}
	err = r.Get(ctx, req.NamespacedName, loop.instance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			r.Log.Info("DatabaseUser resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		r.Log.Error(err, "Failed to get Database")
		return ctrl.Result{}, err
	}
	loop.stored = loop.instance.Status.DeepCopy()
	loop.username = loop.instance.EffectiveUsername()
	loop.host = loop.instance.EffectiveHost()
	// However the pass ends from here on. An untrusted ledger row blocks
	// the name: report it and end without error so the pass requeues on
	// the recheck interval instead of retrying hot.
	defer func() {
		// Renew this resource's due leases whatever the pass did, as
		// for Database: the renewal helpers only touch rows that
		// already exist and verify, so a failing ALTER must not let
		// the lease lapse while the object is still owned. A deleting
		// resource is left to its finalizer, which tombstones or
		// removes its rows.
		renewed := false
		if loop.db != nil && loop.adminConnection != nil &&
			loop.instance.GetDeletionTimestamp() == nil {
			timeout, timeoutErr := leaseTimeoutFor(loop.adminConnection)
			if timeoutErr != nil {
				// As for Database: report it rather than renew with a
				// guessed default while the object keeps changing.
				err = goerrors.Join(err, fmt.Errorf("reading leaseTimeout for owner row renewal: %w", timeoutErr))
			} else if renewErr := renewUserLeases(loop.db, loop.clusterID,
				string(loop.instance.UID), timeout); renewErr != nil {
				err = goerrors.Join(err, renewErr)
			} else {
				renewed = true
			}
		}
		if remaining, untrusted := splitUntrustedRow(err); untrusted != nil {
			if remaining != nil {
				// As for Database: an untrusted row must not hide a
				// real failure, so the other parts of the error stay
				// and backoff applies.
				r.Log.Error(err, "Ledger row is untrusted alongside other errors")
			}
			reportUntrusted(r.Recorder, loop.instance, untrusted)
			if loop.instance.GetDeletionTimestamp() == nil {
				// As for Database: a live resource requeues on the recheck
				// interval only when the untrusted row was the sole
				// error; on deletion the error stays so the finalizer
				// retries with backoff.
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
	abandon := abandonable(loop.adminConnection, adminErr)
	if adminErr == nil && loop.adminConnection != nil {
		// Grabbing actual database connection here.
		loop.db, adminErr = loop.adminConnection.GetDatabaseConnectionWithin(ctx, r.Client, r.ClusterID,
			r.Connections, r.Limits)
		if adminErr != nil {
			// This could be temporary, we have no way to really know.
			loop.adminConnection = nil
		}
	}

	// Everything below goes by status.username, so make sure it names the
	// account that is the resource's own.
	var saveErr, ownErr error
	if adminErr == nil && loop.adminConnection != nil {
		saveErr, ownErr = r.followLedger(ctx, &loop)
	}

	// Check if the user instance is marked to be deleted, which is
	// indicated by the deletion timestamp being set.
	isUserMarkedToBeDeleted := loop.instance.GetDeletionTimestamp() != nil
	if isUserMarkedToBeDeleted {
		if controllerutil.ContainsFinalizer(loop.instance, userFinalizer) {
			// Run finalization logic for the database. If the
			// finalization logic fails, don't remove the finalizer so
			// that we can retry during the next reconciliation.
			if abandon {
				r.Log.Info("AdminConnection is missing or not permitted, finalizing without dropping user",
					"Name", loop.instance.Status.Username)
			} else {
				finalizeErr := goerrors.Join(adminErr, ownErr)
				if finalizeErr == nil {
					finalizeErr = r.finalizeUser(&loop)
				}
				if finalizeErr != nil {
					// The account is still there, so keep its grants right.
					var grantsErr error
					if adminErr == nil && ownErr == nil {
						_, grantsErr = r.keepGrants(ctx, &loop)
					}
					loop.instance.Status.Message = messageFinalizeFailed
					if unclear, ok := goerrors.AsType[*unclearAccount](ownErr); ok {
						loop.instance.Status.Message = unclear.message
					}
					return ctrl.Result{}, goerrors.Join(finalizeErr, grantsErr, r.saveStatus(ctx, &loop))
				}
			}

			// Remove userFinalizer. Once all finalizers have been
			// removed, the object will be deleted.
			controllerutil.RemoveFinalizer(loop.instance, userFinalizer)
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
				Type:               mysqlv2alpha1.DatabaseUserValid,
				Status:             metav1.ConditionFalse,
				Reason:             mysqlv2alpha1.DatabaseUserReasonNamespaceNotPermitted,
				Message:            refusalMessage(r.AdminNamespace),
				ObservedGeneration: loop.instance.Generation,
			})
			loop.instance.Status.Message = msgFurtherReconcileFailed
			return ctrl.Result{}, r.saveStatus(ctx, &loop)
		}
		r.Log.Error(adminErr, "Failed to obtain AdminConnection or connection to database")
		loop.instance.Status.Message = msgFurtherReconcileFailed
		err = r.saveStatus(ctx, &loop)
		if err != nil {
			return ctrl.Result{}, err
		} else {
			return ctrl.Result{}, adminErr
		}
	}

	if ownErr != nil {
		return r.reportOwnershipError(ctx, &loop, ownErr)
	}

	// Grants come first. What follows depends on things the resource's
	// namespace controls, such as the Secret and the requested user name, and a
	// failure there must not leave the grants wrong.
	loop.grantsChanged, loop.grantsErr = r.keepGrants(ctx, &loop)

	err = r.reconcileAccount(ctx, &loop)
	return ctrl.Result{}, goerrors.Join(saveErr, loop.grantsErr, err)
}

// keepGrants makes the grants of the account the resource is using match the
// spec, saves the outcome, and reports whether any grant changed. It does
// nothing unless status.username exists and is recorded as this resource's own.
func (r *DatabaseUserReconciler) keepGrants(ctx context.Context, loop *UserLoopContext) (bool, error) {

	username := loop.instance.Status.Username
	if username == "" {
		return false, nil
	}
	// Not userExists, which also writes to the status.
	user, err := orm.UserExists(loop.db, username, loop.host)
	if err != nil || user == nil {
		return false, err
	}
	recorded, err := loop.adminConnection.UserRecorded(loop.db, loop.clusterID, loop.instance, username)
	if err != nil || !recorded {
		return false, err
	}

	changed, err := r.syncGrants(ctx, loop)
	// Saved now, because a later step may fail or replace the object.
	return changed, goerrors.Join(err, r.saveStatus(ctx, loop))
}

// reconcileAccount brings the authentication Secret, the finalizer and the
// account on the server up to date.
func (r *DatabaseUserReconciler) reconcileAccount(ctx context.Context, loop *UserLoopContext) error {

	err := r.readPassword(ctx, loop)
	if err != nil {
		return err
	}

	// Only asked when the answer is needed. A failed lookup stops here so
	// nothing changes until the server can be asked.
	claimable := false
	invalid := messageInvalidUsername
	if loop.instance.Status.Username == "" {
		claimable, err = loop.adminConnection.UserMine(loop.db, loop.clusterID, loop.instance,
			r.userGone(ctx))
		if err != nil {
			return err
		}
		if claimable {
			err = r.nameFree(ctx, loop, loop.username)
			if refusal := r.refusedName(loop, loop.username, err, messageInvalidUsername); refusal != "" {
				claimable, invalid, err = false, refusal, nil
			} else if err != nil {
				return err
			}
		}
	}

	if claimable {
		// Ensuring old/new username is always set.
		loop.instance.Status.Username = loop.username
		err = r.saveStatus(ctx, loop)
	} else if !controllerutil.ContainsFinalizer(loop.instance, userFinalizer) {
		// Add finalizer for this CR
		controllerutil.AddFinalizer(loop.instance, userFinalizer)
		err = r.Update(ctx, loop.instance)
		if err != nil {
			r.Log.Error(err, "Failure adding the finalizer.", "Name",
				loop.instance.Name, "Namespace", loop.instance.Namespace)
		}
	} else if loop.instance.Status.Username != "" {
		err = r.reconcileUser(ctx, loop)
	} else if loop.instance.Status.Username == "" {
		loop.instance.Status.Message = invalid
		err = r.saveStatus(ctx, loop)
	}
	return err
}

// reconcileUser creates or updates the user on the server and records the
// outcome in the status.
func (r *DatabaseUserReconciler) reconcileUser(ctx context.Context, loop *UserLoopContext) error {

	exists, err := r.userExists(loop)
	if err != nil {
		return err
	}
	adopt := false
	mine := false
	if exists {
		adopt, err = loop.adminConnection.UserAdoptable(loop.db, loop.clusterID, loop.instance,
			loop.instance.Status.Username, r.userGone(ctx))
		if err != nil {
			return err
		}
	}
	if exists && !adopt {
		mine, err = loop.adminConnection.UserMine(loop.db, loop.clusterID, loop.instance,
			r.userGone(ctx))
		if err != nil {
			return err
		}
	}

	if !exists {
		// An account is not made without the password it is to have.
		if loop.noPassword == nil {
			var created bool
			created, err = r.userCreate(ctx, loop)
			if refusal := r.refusedName(loop, loop.instance.Status.Username, err, messageNoOwnership); refusal != "" {
				loop.instance.Status.Message, err = refusal, nil
			} else if !created {
				return err
			} else {
				now := metav1.Now()
				loop.instance.Status.CreationTime = &now
				loop.instance.Status.Message = "Created user"
			}
		}
	} else if adopt {
		err = r.adoptUser(ctx, loop)
		if refusal := r.refusedName(loop, loop.instance.Status.Username, err, messageNoOwnership); refusal != "" {
			loop.instance.Status.Message, err = refusal, nil
		} else if err == nil && loop.grantsErr == nil {
			synced := metav1.Now()
			loop.instance.Status.SyncTime = &synced
		}
	} else if mine {
		var updated bool
		updated, err = r.userUpdate(ctx, loop)
		if refusal := r.refusedName(loop, loop.username, err, messageNoOwnership); refusal != "" {
			loop.instance.Status.Message, err = refusal, nil
		}
		if updated && err == nil && loop.grantsErr == nil {
			synced := metav1.Now()
			loop.instance.Status.SyncTime = &synced
		}
	} else {
		loop.instance.Status.Message = messageNoOwnership
	}

	if err != nil {
		r.Log.Error(err, "Failure to reconcile user.", "Host", loop.adminConnection.Spec.Host,
			"DatabaseUser", client.ObjectKeyFromObject(loop.instance))
	}
	reportPassword(loop)
	// Recorded after a failure too, so the reason is visible.
	return goerrors.Join(err, r.saveStatus(ctx, loop))
}

// createSecret creates the secret referenced by the user's authentication
// secretRef when it does not exist yet, populated with a generated password.
// The generation policy comes from spec.authentication.generate; when it is
// unset, a 24 character password with one special, numeric and uppercase
// character each is generated, matching the operator's historical default.
//
// The DatabaseUser owns what it generates, from the moment it exists. This is
// the only place the operator writes to a Secret.
func (r *DatabaseUserReconciler) createSecret(ctx context.Context, loop *UserLoopContext) (*v1.Secret, error) {

	secretRef := loop.instance.Spec.Authentication.SecretRef

	length, specials, numbers, uppers := 24, 1, 1, 1
	if generate := loop.instance.Spec.Authentication.Generate; generate != nil {
		if generate.Length > 0 {
			length = int(generate.Length)
		}
		if generate.SpecialCharCount != nil {
			specials = int(*generate.SpecialCharCount)
		}
		if generate.NumberCount != nil {
			numbers = int(*generate.NumberCount)
		}
		if generate.UpperCaseCount != nil {
			uppers = int(*generate.UpperCaseCount)
		}
	}

	// Fetch the Secret instance
	secret := &v1.Secret{
		Name:      secretRef.Name,
		Namespace: loop.instance.Namespace,
	}
	secret.Data = make(map[string][]byte)
	secret.Data[secretRef.Key] = []byte(mysqlv2alpha1.GeneratePassword(length, specials, numbers, uppers))
	if err := controllerutil.SetControllerReference(loop.instance, secret, r.Scheme); err != nil {
		return nil, err
	}

	err := r.Create(ctx, secret)
	if errors.IsAlreadyExists(err) {
		// Someone else made it first, so it is theirs, and only read.
		return mysqlv2alpha1.GetSecret(ctx, r.Client, loop.instance.Namespace, secretRef)
	}
	if err != nil {
		return nil, err
	}
	return secret, nil
}

func (r *DatabaseUserReconciler) userExists(loop *UserLoopContext) (bool, error) {

	user, err := orm.UserExists(loop.db, loop.instance.Status.Username, loop.host)
	if err != nil {
		return false, err
	}

	if user == nil {
		r.Log.Info("User does not exist", "Host", loop.adminConnection.Spec.Host,
			"Name", loop.instance.Status.Username)
		return false, nil
	}

	loop.plugin = user.Plugin
	if loop.instance.Status.Authentication == nil {
		loop.instance.Status.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: user.Plugin}
	} else {
		loop.instance.Status.Authentication.Plugin = user.Plugin
	}
	return true, nil
}

// userCreate creates the user and applies its grants. The returned flag reports
// whether the user was created, even when a later step failed.
func (r *DatabaseUserReconciler) userCreate(ctx context.Context, loop *UserLoopContext) (bool, error) {

	createQuery := "CREATE USER " + mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host)
	params := make([]any, 0)

	userDetails, err := r.userDetailString(loop, true)
	if err != nil {
		return false, err
	}
	if userDetails != "" {
		createQuery += userDetails
	}

	// Asked here, as creating writes over every other row for the name.
	if err := r.nameFree(ctx, loop, loop.instance.Status.Username); err != nil {
		return false, err
	}

	// A first creation is noted beforehand. When the account is made again
	// after being dropped outside the operator, its record is already there.
	note := orm.CreateKey(string(loop.instance.UID))
	ledger, err := readUserLedger(loop)
	if err != nil {
		return false, err
	}
	noted := ledger.creating == loop.instance.Status.Username
	if loop.recorded == "" {
		if err := noteStep(loop, note, loop.instance.Status.Username); err != nil {
			return false, err
		}
	}

	err = r.runStmt(loop, createQuery, params...)
	if err != nil {
		if serverRefused(err) && (!noted || !mayHaveBeenMade(loop, loop.instance.Status.Username)) {
			err = goerrors.Join(err, orm.DeleteUserRows(loop.db, loop.clusterID, note))
		}
		return false, err
	}
	r.Log.Info("Successfully created user", "Host", loop.adminConnection.Spec.Host,
		"Name", loop.instance.Status.Username)

	if err := recordUser(loop, loop.instance.Status.Username); err != nil {
		r.Log.Error(err, "Failed to insert managed user record.", "Host", loop.adminConnection.Spec.Host, "Name",
			loop.instance.Status.Username)
		// Without a record the user would never be ours. It was created just
		// now, so drop it and start over.
		dropErr := r.runStmt(loop, "DROP USER "+mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host))
		if dropErr == nil {
			dropErr = orm.DeleteUserRows(loop.db, loop.clusterID, note)
		}
		return false, goerrors.Join(err, dropErr)
	}
	pluginErr := recordNewAuthentication(loop)
	noteErr := orm.DeleteUserRows(loop.db, loop.clusterID, note)

	_, err = r.syncGrants(ctx, loop)
	return true, goerrors.Join(pluginErr, noteErr, err)
}

// adoptUser takes ownership of an account that already exists on the server and
// is reserved for this resource's namespace by a tombstone/reservation row.
// It runs neither CREATE USER nor ALTER USER on this pass: the account keeps
// its password, authentication plugin and TLS setting, which are recorded in
// the status as they are (with the Secret's current resourceVersion, so an
// unchanged Secret does not trigger a password reset later). Grants are then
// reconciled to the spec's declaration, as for a created user: declared grants
// are applied and undeclared database-level grants revoked.
func (r *DatabaseUserReconciler) adoptUser(ctx context.Context, loop *UserLoopContext) error {
	username := loop.instance.Status.Username
	if err := r.nameFree(ctx, loop, username); err != nil {
		return err
	}
	// Mark adopted before writing the owner row, so a crash in between
	// still reports the adoption.
	loop.instance.Status.Adopted = true
	if err := r.saveStatus(ctx, loop); err != nil {
		return err
	}
	if err := recordUser(loop, username); err != nil {
		r.Log.Error(err, "Failed to record adopted user.", "Host", loop.adminConnection.Spec.Host, "Name", username)
		return err
	}
	r.Log.Info("Adopted existing user", "Host", loop.adminConnection.Spec.Host, "Name", username)
	recordAppliedAuthentication(loop, loop.plugin)
	loop.instance.Status.Message = "Adopted user"
	changed, err := r.syncGrants(ctx, loop)
	loop.grantsChanged = changed
	uid := string(loop.instance.UID)
	return goerrors.Join(err, orm.DeleteUserRows(loop.db, loop.clusterID, orm.CreateKey(uid), orm.RenameKey(uid)))
}

func (r *DatabaseUserReconciler) userUpdate(ctx context.Context, loop *UserLoopContext) (bool, error) {

	// Tolerate a user rename
	if loop.username != "" && loop.username != loop.instance.Status.Username {
		renameQuery := "RENAME USER " + mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host) + " TO " +
			mysqlv2alpha1.QuotedAccount(loop.username, loop.host)
		// No account having the name does not make it free to take.
		if err := r.nameFree(ctx, loop, loop.username); err != nil {
			return false, err
		}
		// Renaming and recording it are two steps, so the new name is noted
		// first. Reconcile has found no account of that name.
		note := orm.RenameKey(string(loop.instance.UID))
		ledger, err := readUserLedger(loop)
		if err != nil {
			return false, err
		}
		noted := ledger.renaming == loop.username
		if err := noteStep(loop, note, loop.username); err != nil {
			return false, err
		}
		err = r.runStmt(loop, renameQuery)
		if err != nil {
			moved := noted && mayHaveBeenMade(loop, loop.username) &&
				!mayHaveBeenMade(loop, loop.instance.Status.Username)
			if serverRefused(err) && !moved {
				err = goerrors.Join(err, orm.DeleteUserRows(loop.db, loop.clusterID, note))
			}
			return false, err
		}
		r.Log.Info("Successfully renamed user", "Host", loop.adminConnection.Spec.Host,
			"Old", loop.instance.Status.Username, "New", loop.username)

		if err := recordUser(loop, loop.username); err != nil {
			r.Log.Error(err, "Failed to update managed user record.", "Host", loop.adminConnection.Spec.Host, "Name",
				loop.username)
			// Without a record the renamed user would not be ours. Put the
			// old name back and try again.
			revertErr := r.runStmt(loop, "RENAME USER "+mysqlv2alpha1.QuotedAccount(loop.username, loop.host)+
				" TO "+mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host))
			if revertErr == nil {
				revertErr = orm.DeleteUserRows(loop.db, loop.clusterID, note)
			}
			return false, goerrors.Join(err, revertErr)
		}
		loop.instance.Status.Username = loop.username
		loop.instance.Status.Message = "User renamed"

		return true, orm.DeleteUserRows(loop.db, loop.clusterID, note)
	}

	// Grants were already synced, by keepGrants.
	altered, err := r.userAlter(loop)
	return altered || loop.grantsChanged, err
}

// refusedName returns the status message when err says the user name is not
// this resource's to take, and logs why. kept is the message for a name another
// resource keeps.
func (r *DatabaseUserReconciler) refusedName(loop *UserLoopContext, username string, err error,
	kept string) string {

	message := ""
	switch {
	case goerrors.Is(err, errNameKept):
		message = kept
		if keptBy, ok := goerrors.AsType[*nameKeptError](err); ok {
			message = fmt.Sprintf("%s The name is kept for namespace %q by a leftover ownership row; "+
				"an administrator can release it in the ownership ledger.", kept, keptBy.namespace)
		}
	case goerrors.Is(err, errNameUnknown):
		message = messageUsernameUnknown
	default:
		return ""
	}
	r.Log.Info("User name not taken.", "DatabaseUser", client.ObjectKeyFromObject(loop.instance),
		"Name", username, "reason", err.Error())
	return message
}

// userAlter applies authentication and TLS changes, and reports whether there
// were any.
func (r *DatabaseUserReconciler) userAlter(loop *UserLoopContext) (bool, error) {

	userDetails, err := r.userDetailString(loop, false)
	if err != nil {
		return false, err
	}
	if userDetails == "" {
		recordAuthentication(loop, loop.plugin)
		return false, nil
	}

	alterQuery := "ALTER USER " + mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host) + userDetails
	params := make([]any, 0)
	err = r.runStmt(loop, alterQuery, params...)
	if err != nil {
		if !serverRefused(err) {
			forgetApplied(loop)
		}
		return false, err
	}
	err = recordNewAuthentication(loop)
	r.Log.Info("Successfully updated user", "Host", loop.adminConnection.Spec.Host,
		"Name", loop.instance.Status.Username)
	loop.instance.Status.Message = "User altered"
	return true, err
}

// forgetApplied drops from the status what an ALTER USER which got no answer may
// have changed, so that the spec is applied again, whatever it says by then.
func forgetApplied(loop *UserLoopContext) {
	loop.instance.Status.AuthenticationResourceVersion = ""
	if tlsClause(loop.instance, false) == "" {
		return
	}
	// With the options removed, what was applied stays: it is what says there
	// was a requirement to take off.
	if loop.instance.Spec.TlsOptions != nil {
		loop.instance.Status.TlsOptions = nil
	}
	meta.SetStatusCondition(&loop.instance.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.DatabaseUserTLSUnconfirmed,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.DatabaseUserReasonAlterUnanswered,
		Message:            "It is not known what the account requires of TLS. It will be set again.",
		ObservedGeneration: loop.instance.Generation,
	})
}

// recordNewAuthentication is recordAuthentication just after the account has
// been created or altered, which may have changed its plugin. The settings are
// recorded even when the server cannot be asked for the plugin's name.
func recordNewAuthentication(loop *UserLoopContext) error {
	user, err := orm.UserExists(loop.db, loop.instance.Status.Username, loop.host)
	plugin := ""
	if user != nil {
		plugin = user.Plugin
	}
	recordAuthentication(loop, plugin)
	return err
}

// recordAuthentication notes in the status that the authentication and TLS
// settings of the spec are the ones on the server, naming the plugin as the
// server does. Call it only once they are.
func recordAuthentication(loop *UserLoopContext, plugin string) {
	// Nil once removed from the spec, when the account has the default again
	// or was never set.
	loop.instance.Status.TlsOptions = loop.instance.Spec.TlsOptions.DeepCopy()
	meta.RemoveStatusCondition(&loop.instance.Status.Conditions, mysqlv2alpha1.DatabaseUserTLSUnconfirmed)
	recordAppliedAuthentication(loop, plugin)
}

// recordAppliedAuthentication notes the authentication settings as applied,
// without touching TLS. Used by adoption, where nothing was applied to TLS and
// the account's existing requirement is left as it is.
func recordAppliedAuthentication(loop *UserLoopContext, plugin string) {
	if loop.instance.Spec.Authentication == nil {
		return
	}
	applied := loop.instance.Spec.Authentication.DeepCopy()
	if loop.noPassword != nil {
		// The account's password is still the one applied before, if any.
		applied.SecretRef = nil
		if last := loop.instance.Status.Authentication; last != nil {
			applied.SecretRef = last.SecretRef
		}
	} else if loop.secret != nil {
		loop.instance.Status.AuthenticationResourceVersion = loop.secret.ResourceVersion
	}
	loop.instance.Status.Authentication = applied
	if plugin != "" {
		loop.instance.Status.Authentication.Plugin = plugin
	}
}

func (r *DatabaseUserReconciler) userDetailString(loop *UserLoopContext, createUser bool) (string, error) {

	queryFragment := ""
	authString := ""
	authPlugin := ""
	pluginsDiff := false
	passwordUpdated := false

	// Without the password it is to have, how the account identifies is left
	// as it is: naming a plugin alone would clear its password.
	if loop.instance.Spec.Authentication != nil && loop.noPassword == nil {

		if ref := loop.instance.Spec.Authentication.SecretRef; ref != nil && loop.secret != nil {
			// Another key of the same Secret has the same resourceVersion.
			passwordUpdated = !appliedFrom(loop.instance, ref) ||
				loop.instance.Status.AuthenticationResourceVersion != loop.secret.ResourceVersion
			authString = mysqlv2alpha1.Escape(string(loop.secret.Data[ref.Key]))
		}

		authPlugin = loop.instance.Spec.Authentication.Plugin
		// Plugin names are not case sensitive.
		if loop.instance.Status.Authentication != nil &&
			!strings.EqualFold(loop.instance.Spec.Authentication.Plugin, loop.instance.Status.Authentication.Plugin) &&
			loop.instance.Spec.Authentication.Plugin != "" {
			pluginsDiff = true
		}
		authPlugin = mysqlv2alpha1.Escape(authPlugin)

		if passwordUpdated || pluginsDiff || createUser {
			// The secret always holds a plaintext password in v2alpha1;
			// provisioning pre-hashed auth strings was a v1alpha1 concern that
			// relied on deprecated server syntax.
			switch {
			case authPlugin != "" && authString != "":
				mariadb, err := orm.IsMariaDB(loop.db)
				if err != nil {
					return "", err
				}
				if mariadb {
					queryFragment += " IDENTIFIED VIA '" + authPlugin + "' USING PASSWORD('" + authString + "')"
				} else {
					queryFragment += " IDENTIFIED WITH '" + authPlugin + "' BY '" + authString + "'"
				}
			case authPlugin != "":
				queryFragment += " IDENTIFIED WITH '" + authPlugin + "'"
			case authString != "":
				queryFragment += " IDENTIFIED BY '" + authString + "'"
			}
		}

	}

	return queryFragment + tlsClause(loop.instance, createUser), nil
}

// tlsClause is what CREATE or ALTER USER needs for the account to require what
// spec.tlsOptions says, or nothing when it already does. With the options
// removed, an account the operator required TLS of goes back to the default,
// as does one where a change got no answer, and any other is left as it is.
func tlsClause(instance *mysqlv2alpha1.DatabaseUser, createUser bool) string {
	wanted, applied := instance.Spec.TlsOptions, instance.Status.TlsOptions
	unconfirmed := meta.IsStatusConditionTrue(instance.Status.Conditions, mysqlv2alpha1.DatabaseUserTLSUnconfirmed)
	switch {
	case wanted == nil:
		// A new account has the default already.
		if !createUser && (unconfirmed || applied != nil && applied.Required == mysqlv2alpha1.TlsRequired) {
			return " REQUIRE NONE"
		}
		return ""
	// A new account has none of it, whatever was applied to one before.
	case !createUser && !unconfirmed && reflect.DeepEqual(wanted, applied):
		return ""
	case wanted.Required == mysqlv2alpha1.TlsRequired:
		return " REQUIRE SSL"
	default:
		return " REQUIRE NONE"
	}
}

func (r *DatabaseUserReconciler) runStmt(loop *UserLoopContext, query string, args ...any) error {
	tx := loop.db.Exec(query, args...)
	if tx.Error != nil {
		// The statement is never logged, as it may hold credentials.
		r.Log.Error(tx.Error, "Failed to execute statement.", "Operation", orm.Operation(query),
			"Host", loop.adminConnection.Spec.Host, "DatabaseUser", client.ObjectKeyFromObject(loop.instance),
			"Name", loop.instance.Status.Username)
		return tx.Error
	}
	return nil
}

// finalizeUser releases a DatabaseUser. The account this resource is using,
// status.username, is affected when it is recorded as this resource's own:
// dropped under data: Delete, left in place (with its grants) under data:
// Retain. What a step still noted was to make is dropped under data: Delete
// unless another resource claims the name. A tombstone keeps each recorded
// owned name for this namespace under binding: Retain; binding: Delete
// writes no tombstone and frees the name for any cluster and namespace. It
// returns nil once the finalizer may be removed.
func (r *DatabaseUserReconciler) finalizeUser(loop *UserLoopContext) error {

	uid := string(loop.instance.UID)
	keys := []string{orm.CreateKey(uid), orm.RenameKey(uid)}
	policy := loop.instance.EffectiveReclaimPolicy(loop.adminConnection)
	dropOnServer := policy.DropsData()

	drop := func(name string) error {
		if err := r.runStmt(loop, "DROP USER IF EXISTS "+mysqlv2alpha1.QuotedAccount(name, loop.host)); err != nil {
			return err
		}
		r.Log.Info("Successfully, deleted user", "Host", loop.adminConnection.Spec.Host, "Name", name)
		return nil
	}

	username := loop.instance.Status.Username
	recorded := false
	if username != "" {
		exists, err := orm.UserExists(loop.db, username, loop.host)
		if err != nil {
			return err
		}
		recorded, err = loop.adminConnection.UserRecorded(loop.db, loop.clusterID, loop.instance, username)
		if err != nil {
			return err
		}
		if !recorded {
			r.Log.Info("User does not belong to this resource, finalizing without dropping",
				"Host", loop.adminConnection.Spec.Host, "Name", username)
		} else {
			keys = append(keys, uid)
			if dropOnServer && exists != nil {
				if err := drop(username); err != nil {
					return err
				}
			}
		}
	}

	// A statement which got no answer may still be running. It is ahead of
	// these drops on the server, which takes account statements in turn.
	ledger, err := readUserLedger(loop)
	if err != nil {
		return err
	}
	if dropOnServer {
		for _, noted := range []string{ledger.creating, ledger.renaming} {
			if noted == "" || (noted == username && recorded) {
				continue
			}
			claimed, err := otherUserClaim(loop, noted)
			if err != nil {
				return err
			}
			if !claimed {
				if err := drop(noted); err != nil {
					return err
				}
			}
		}
	}

	// The tombstone keeps the name for this namespace, with the owner row's
	// created_at, so a later resource here resumes the name's history. A name
	// only noted, never recorded, was never owned and leaves no tombstone.
	// Binding: Delete writes no tombstone: the name is free for any cluster
	// and namespace.
	if recorded && policy.KeepsBinding() {
		rows, err := orm.UserRows(loop.db, loop.clusterID, uid)
		if err != nil {
			return err
		}
		owner := rows[uid]
		owner.Uuid = uid
		owner.Namespace = loop.instance.Namespace
		owner.Name = loop.instance.Name
		owner.Username = username
		owner.Host = loop.host
		if err := orm.TombstoneUser(loop.db, loop.clusterID, owner); err != nil {
			return err
		}
	}

	return orm.DeleteUserRows(loop.db, loop.clusterID, keys...)
}

// SetupWithManager sets up the controller with the Manager.
func (r *DatabaseUserReconciler) SetupWithManager(mgr ctrl.Manager) error {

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
	if recorder := mgr.GetEventRecorder("DatabaseUser"); recorder != nil {
		r.Recorder = recorder
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&mysqlv2alpha1.DatabaseUser{}).
		// By the name in the spec, not by owner: a supplied Secret has none,
		// and several users may share one.
		Watches(&v1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.findObjectsForSecret), builder.OnlyMetadata).
		Watches(&mysqlv2alpha1.Database{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				return r.findObjectsForDatabase(ctx, a.(*mysqlv2alpha1.Database))
			},
		)).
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

// findObjectsForSecret returns the DatabaseUsers that take their password from
// the Secret.
func (r *DatabaseUserReconciler) findObjectsForSecret(ctx context.Context, secret client.Object) []reconcile.Request {

	databaseUsers := &mysqlv2alpha1.DatabaseUserList{}
	if err := r.List(ctx, databaseUsers, client.InNamespace(secret.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list DatabaseUsers for a Secret.", "Secret", client.ObjectKeyFromObject(secret))
		return nil
	}

	var requests []reconcile.Request
	for _, databaseUser := range databaseUsers.Items {
		if ref := passwordRef(&databaseUser); ref != nil && ref.Name == secret.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&databaseUser),
			})
		}
	}
	return requests
}

func (r *DatabaseUserReconciler) findObjectsForDatabase(ctx context.Context, database *mysqlv2alpha1.Database) []reconcile.Request {

	// List all DatabaseUser objects in the same namespace
	databaseUserList := &mysqlv2alpha1.DatabaseUserList{}
	err := r.List(ctx, databaseUserList, &client.ListOptions{Namespace: database.GetNamespace()})
	if err != nil {
		// handle error, perhaps log it
		return nil
	}

	// Prepare a list of reconcile requests
	var requests []reconcile.Request
	for _, dbUser := range databaseUserList.Items {
		// Check if this DatabaseUser references the Database
		for _, dbPerm := range dbUser.Spec.DatabasePermissions {
			if dbPerm.Name == database.Name {
				requests = append(requests, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(&dbUser),
				})
				break
			}
		}
	}

	return requests
}

func (r *DatabaseUserReconciler) findObjectsForAdminConnection(ctx context.Context, adminConnection *mysqlv2alpha1.AdminConnection) []reconcile.Request {

	// List all DatabaseUser objects
	databaseUserList := &mysqlv2alpha1.DatabaseUserList{}
	err := r.List(ctx, databaseUserList, &client.ListOptions{})
	if err != nil {
		// handle error, perhaps log it
		return nil
	}

	// Prepare a list of reconcile requests
	var requests []reconcile.Request
	for _, dbUser := range databaseUserList.Items {
		if dbUser.Spec.AdminConnection.Resolve(dbUser.Namespace) == client.ObjectKeyFromObject(adminConnection) {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&dbUser),
			})
		}
	}

	return requests
}
