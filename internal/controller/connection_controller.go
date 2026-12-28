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
	"strings"
	"time"

	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// errConnectionSecretConflict is returned from a CreateOrUpdate mutate when the
// output Secret turns out to be controlled by something else.
var errConnectionSecretConflict = errors.New("connection output Secret is owned by another object")

// ConnectionReconciler reconciles a Connection object
type ConnectionReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
	// AdminNamespace holds the AdminConnections other namespaces may be
	// allowed to use.
	AdminNamespace string
	// OperatorNamespace is the operator's own namespace, never reconciled.
	OperatorNamespace string
	// RateLimiter spaces out retries; nil means no further apart than
	// recheckInterval.
	RateLimiter workqueue.TypedRateLimiter[reconcile.Request]
	// RecheckInterval is about how often each resource is checked again; zero
	// means recheckInterval.
	RecheckInterval time.Duration
}

// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=connections,verbs=get;list;watch
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=connections/status,verbs=update
// Where OwnerReferencesPermissionEnforcement is on, as in OpenShift, the owner
// reference on the output Secret needs this.
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=connections/finalizers,verbs=update
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databaseusers,verbs=get;list;watch
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=databases,verbs=get;list;watch
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections,verbs=get;list;watch
// Password inputs are read live and the output Secret is created and kept in
// sync; it is never deleted (the owner's garbage collection removes it).
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// Endpoint ConfigMaps are watched by metadata and read by name through
// ResolveEndpoint.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *ConnectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result,
	err error) {

	// Never reconcile in the operator's own namespace, even if a mapper or a
	// requeue hands one over.
	if r.OperatorNamespace != "" && req.Namespace == r.OperatorNamespace {
		return ctrl.Result{}, nil
	}

	instance := &mysqlv2alpha1.Connection{}
	if err = r.Client.Get(ctx, req.NamespacedName, instance); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !instance.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	stored := instance.Status.DeepCopy()
	// However the pass ends from here on.
	defer func() { result = recheck(result, err, instance, r.RecheckInterval) }()

	instance.Status.SecretName = instance.OutputSecretName()
	secretName := instance.Status.SecretName

	saveStatus := func() error {
		if equality.Semantic.DeepEqual(stored, &instance.Status) {
			return nil
		}
		if err := r.Status().Update(ctx, instance); err != nil {
			return err
		}
		stored = instance.Status.DeepCopy()
		return nil
	}
	fail := func(reason, message string) (ctrl.Result, error) {
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.ConnectionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: instance.Generation,
		})
		meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.ConnectionValid,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: instance.Generation,
		})
		return ctrl.Result{}, saveStatus()
	}

	// Dependencies resolve only in the Connection's own namespace.
	databaseUser := &mysqlv2alpha1.DatabaseUser{}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: instance.Namespace,
		Name: instance.Spec.DatabaseUser}, databaseUser); err != nil {
		if apierrors.IsNotFound(err) {
			return fail(mysqlv2alpha1.ConnectionReasonDatabaseUserNotFound,
				fmt.Sprintf("DatabaseUser %q not found in namespace %q.",
					instance.Spec.DatabaseUser, instance.Namespace))
		}
		return ctrl.Result{}, err
	}
	database := &mysqlv2alpha1.Database{}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: instance.Namespace,
		Name: instance.Spec.Database}, database); err != nil {
		if apierrors.IsNotFound(err) {
			return fail(mysqlv2alpha1.ConnectionReasonDatabaseNotFound,
				fmt.Sprintf("Database %q not found in namespace %q.",
					instance.Spec.Database, instance.Namespace))
		}
		return ctrl.Result{}, err
	}

	// All three references must name the same AdminConnection.
	adminRef := instance.Spec.AdminConnection.Resolve(instance.Namespace)
	if databaseUser.Spec.AdminConnection.Resolve(instance.Namespace) != adminRef ||
		database.Spec.AdminConnection.Resolve(instance.Namespace) != adminRef {
		return fail(mysqlv2alpha1.ConnectionReasonAdminConnectionMismatch,
			"The DatabaseUser, Database and Connection must reference the same AdminConnection.")
	}

	adminConnection, adminErr := mysqlv2alpha1.GetAdminConnection(ctx, r.Client, r.AdminNamespace,
		instance.Namespace, instance.Spec.AdminConnection)
	if adminErr != nil {
		if mysqlv2alpha1.IsNamespaceNotPermitted(adminErr) {
			return fail(mysqlv2alpha1.ConnectionReasonNamespaceNotPermitted,
				refusalMessage(r.AdminNamespace))
		}
		return ctrl.Result{}, adminErr
	}
	if adminConnection == nil {
		return fail(mysqlv2alpha1.ConnectionReasonAdminConnectionNotFound,
			fmt.Sprintf("AdminConnection %s not found.", adminRef))
	}

	// The endpoint is always resolved through ResolveEndpoint, the single
	// source of truth; a resolution failure leaves the last good Secret alone.
	host, port, endpointErr := adminConnection.ResolveEndpoint(ctx, r.Client)
	if endpointErr != nil {
		return fail(mysqlv2alpha1.ConnectionReasonInvalid,
			"AdminConnection endpoint could not be resolved: "+endpointErr.Error())
	}

	// Wait for both dependent objects to have applied what the Secret needs.
	// The status names must be the effective ones: a status written before
	// the effective name was resolved must never be published.
	if databaseUser.Status.Username == "" || databaseUser.Status.Username != databaseUser.EffectiveUsername() ||
		meta.IsStatusConditionFalse(databaseUser.Status.Conditions, mysqlv2alpha1.DatabaseUserValid) {
		return fail(mysqlv2alpha1.ConnectionReasonDatabaseUserNotReady,
			"The DatabaseUser has not applied a usable account yet.")
	}
	if database.Status.Name == "" || database.Status.Name != database.EffectiveName() ||
		meta.IsStatusConditionFalse(database.Status.Conditions, mysqlv2alpha1.DatabaseValid) {
		return fail(mysqlv2alpha1.ConnectionReasonDatabaseNotReady,
			"The Database has not applied its database name yet.")
	}
	// Status.Name can be set before the create on the server has succeeded. The
	// Database's owned output ConfigMap is written only after the server
	// confirmed the database was created or already exists under this
	// Database's ledger ownership, so it is the readiness proof.
	projection := &v1.ConfigMap{}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: database.Namespace,
		Name: database.Name}, projection); err != nil {
		if apierrors.IsNotFound(err) {
			return fail(mysqlv2alpha1.ConnectionReasonDatabaseNotReady,
				fmt.Sprintf("Database %q has not written its output ConfigMap yet.", database.Name))
		}
		return ctrl.Result{}, err
	}
	if !metav1.IsControlledBy(projection, database) {
		return fail(mysqlv2alpha1.ConnectionReasonDatabaseNotReady,
			fmt.Sprintf("ConfigMap %q is not controlled by Database %q.", database.Name, database.Name))
	}

	// Determine the password source. A password is published only once the
	// DatabaseUser reports it applied the same Secret version: never before the
	// server account has it.
	auth := databaseUser.Spec.Authentication
	if auth == nil {
		return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
			"The DatabaseUser has no spec.authentication.")
	}

	var (
		password       string
		hasPassword    bool
		authResourceRV string
	)
	if auth.SecretRef != nil {
		ref := auth.SecretRef
		if databaseUser.Status.Authentication == nil || !appliedFrom(databaseUser, ref) ||
			databaseUser.Status.AuthenticationResourceVersion == "" {
			return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
				"The DatabaseUser has not applied the referenced password Secret.")
		}
		secret, err := mysqlv2alpha1.GetSecret(ctx, r.Client, instance.Namespace, ref)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
					fmt.Sprintf("Password Secret %q not found.", ref.Name))
			}
			return ctrl.Result{}, err
		}
		value, found := secret.Data[ref.Key]
		if !found || len(value) == 0 {
			return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
				fmt.Sprintf("Password Secret %q has no non-empty key %q.", ref.Name, ref.Key))
		}
		if databaseUser.Status.AuthenticationResourceVersion != secret.ResourceVersion {
			return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
				"The password Secret has been changed but not applied to the account yet.")
		}
		password = string(value)
		hasPassword = true
		authResourceRV = databaseUser.Status.AuthenticationResourceVersion
	} else {
		if auth.Plugin == "" || missingAuthentication(databaseUser) != nil {
			return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
				"The DatabaseUser authentication needs a password Secret.")
		}
		applied := databaseUser.Status.Authentication
		if applied == nil || applied.SecretRef != nil ||
			!strings.EqualFold(applied.Plugin, auth.Plugin) {
			return fail(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied,
				"The DatabaseUser's authentication plugin has not been applied yet.")
		}
	}

	tlsRequired := databaseUser.Spec.TlsOptions != nil &&
		databaseUser.Spec.TlsOptions.Required == mysqlv2alpha1.TlsRequired
	secretValues := ConnectionSecretValues{
		Host:           host,
		Port:           port,
		Database:       database.Status.Name,
		Username:       databaseUser.Status.Username,
		Password:       password,
		HasPassword:    hasPassword,
		TLSRequired:    tlsRequired,
		IncludeJdbcURI: instance.IncludesJdbcUri(),
	}
	desired := secretValues.Data()

	// Refuse to touch a Secret of the output name that this Connection does not
	// control; never read it into status or adopt it.
	key := types.NamespacedName{Namespace: instance.Namespace, Name: secretName}
	existing := &v1.Secret{}
	err = r.Client.Get(ctx, key, existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if err == nil && !metav1.IsControlledBy(existing, instance) {
		return fail(mysqlv2alpha1.ConnectionReasonSecretConflict,
			fmt.Sprintf("Secret %q exists and is not owned by this Connection.", secretName))
	}

	output := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: instance.Namespace, Name: secretName}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, output, func() error {
		if output.UID != "" && !metav1.IsControlledBy(output, instance) {
			return errConnectionSecretConflict
		}
		if err := controllerutil.SetControllerReference(instance, output, r.Scheme); err != nil {
			return err
		}
		if output.Type == "" {
			output.Type = v1.SecretTypeOpaque
		}
		output.Data = desired
		return nil
	})
	if errors.Is(err, errConnectionSecretConflict) {
		return fail(mysqlv2alpha1.ConnectionReasonSecretConflict,
			fmt.Sprintf("Secret %q exists and is not owned by this Connection.", secretName))
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	instance.Status.Username = secretValues.Username
	instance.Status.Database = secretValues.Database
	instance.Status.Host = secretValues.Host
	instance.Status.Port = secretValues.Port
	instance.Status.AuthenticationResourceVersion = authResourceRV
	meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.ConnectionReady,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.ConnectionReasonReady,
		Message:            "Connection Secret is up to date.",
		ObservedGeneration: instance.Generation,
	})
	meta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               mysqlv2alpha1.ConnectionValid,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.ConnectionReasonReady,
		Message:            "References resolved and authentication is applied.",
		ObservedGeneration: instance.Generation,
	})
	return ctrl.Result{}, saveStatus()
}

// SetupWithManager sets up the controller with the Manager.
func (r *ConnectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.AdminNamespace == "" {
		return errNoAdminNamespace
	}
	if r.OperatorNamespace == "" {
		return errNoOperatorNamespace
	}
	if r.AdminNamespace == r.OperatorNamespace {
		return errAdminIsOperatorNamespace
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&mysqlv2alpha1.Connection{}).
		Watches(&mysqlv2alpha1.DatabaseUser{}, handler.EnqueueRequestsFromMapFunc(r.findConnectionsForDatabaseUser)).
		Watches(&mysqlv2alpha1.Database{}, handler.EnqueueRequestsFromMapFunc(r.findConnectionsForDatabase)).
		Watches(&mysqlv2alpha1.AdminConnection{}, handler.EnqueueRequestsFromMapFunc(r.findConnectionsForAdminConnection)).
		// Password inputs are watched by metadata only.
		Watches(&v1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.findConnectionsForSecret), builder.OnlyMetadata).
		// Endpoint ConfigMaps are watched by metadata only.
		Watches(&v1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.findConnectionsForConfigMap), builder.OnlyMetadata).
		// The output Secret is owned by the Connection; its deletion or an edit
		// is repaired. Owns() is avoided so whole Secrets are never cached.
		Watches(&v1.Secret{}, handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
			&mysqlv2alpha1.Connection{}, handler.OnlyControllerOwner()), builder.OnlyMetadata).
		WithEventFilter(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return r.OperatorNamespace == "" || obj.GetNamespace() != r.OperatorNamespace
		})).
		WithOptions(controllerOptions(r.RateLimiter)).
		Complete(r)
}

func (r *ConnectionReconciler) findConnectionsForDatabaseUser(ctx context.Context, object client.Object) []reconcile.Request {
	connections := &mysqlv2alpha1.ConnectionList{}
	if err := r.Client.List(ctx, connections, client.InNamespace(object.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list Connections for a DatabaseUser.", "DatabaseUser", client.ObjectKeyFromObject(object))
		return nil
	}
	var requests []reconcile.Request
	for _, connection := range connections.Items {
		if connection.Spec.DatabaseUser == object.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&connection)})
		}
	}
	return requests
}

func (r *ConnectionReconciler) findConnectionsForDatabase(ctx context.Context, object client.Object) []reconcile.Request {
	connections := &mysqlv2alpha1.ConnectionList{}
	if err := r.Client.List(ctx, connections, client.InNamespace(object.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list Connections for a Database.", "Database", client.ObjectKeyFromObject(object))
		return nil
	}
	var requests []reconcile.Request
	for _, connection := range connections.Items {
		if connection.Spec.Database == object.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&connection)})
		}
	}
	return requests
}

func (r *ConnectionReconciler) findConnectionsForAdminConnection(ctx context.Context, object client.Object) []reconcile.Request {
	connections := &mysqlv2alpha1.ConnectionList{}
	if err := r.Client.List(ctx, connections); err != nil {
		r.Log.Error(err, "Failed to list Connections for an AdminConnection.", "AdminConnection", client.ObjectKeyFromObject(object))
		return nil
	}
	target := client.ObjectKeyFromObject(object)
	var requests []reconcile.Request
	for _, connection := range connections.Items {
		if connection.Spec.AdminConnection.Resolve(connection.Namespace) == target {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&connection)})
		}
	}
	return requests
}

// findConnectionsForSecret returns the Connections whose DatabaseUser takes its
// password from the changed Secret, whether the spec or the retained status
// names it.
func (r *ConnectionReconciler) findConnectionsForSecret(ctx context.Context, object client.Object) []reconcile.Request {
	databaseUsers := &mysqlv2alpha1.DatabaseUserList{}
	if err := r.Client.List(ctx, databaseUsers, client.InNamespace(object.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list DatabaseUsers for a Secret.", "Secret", client.ObjectKeyFromObject(object))
		return nil
	}
	names := map[string]bool{}
	for _, user := range databaseUsers.Items {
		matches := false
		if ref := passwordRef(&user); ref != nil && ref.Name == object.GetName() {
			matches = true
		}
		if !matches && user.Status.Authentication != nil &&
			user.Status.Authentication.SecretRef != nil &&
			user.Status.Authentication.SecretRef.Name == object.GetName() {
			matches = true
		}
		if matches {
			names[user.Name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	connections := &mysqlv2alpha1.ConnectionList{}
	if err := r.Client.List(ctx, connections, client.InNamespace(object.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list Connections for a Secret.", "Secret", client.ObjectKeyFromObject(object))
		return nil
	}
	var requests []reconcile.Request
	for _, connection := range connections.Items {
		if names[connection.Spec.DatabaseUser] {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&connection)})
		}
	}
	return requests
}

// findConnectionsForConfigMap returns the Connections, in any namespace, whose
// resolved AdminConnection reads its endpoint from the changed ConfigMap, and
// the Connections in the ConfigMap's own namespace whose Database bears its
// name: the Database's output ConfigMap is the readiness proof, so its
// appearance must bring the Connection a new pass.
func (r *ConnectionReconciler) findConnectionsForConfigMap(ctx context.Context, object client.Object) []reconcile.Request {
	adminConnections := &mysqlv2alpha1.AdminConnectionList{}
	if err := r.Client.List(ctx, adminConnections, client.InNamespace(object.GetNamespace())); err != nil {
		r.Log.Error(err, "Failed to list AdminConnections for a ConfigMap.", "ConfigMap", client.ObjectKeyFromObject(object))
		return nil
	}
	targets := map[types.NamespacedName]bool{}
	for _, adminConnection := range adminConnections.Items {
		ref := adminConnection.Spec.EndpointConfigMap
		if ref.Name != "" && ref.Name == object.GetName() {
			targets[client.ObjectKeyFromObject(&adminConnection)] = true
		}
	}
	// With no AdminConnection reading this ConfigMap, only the Database
	// projection in its own namespace can match, so an unrelated ConfigMap
	// never costs a cluster-wide Connection list.
	var listOptions []client.ListOption
	if len(targets) == 0 {
		listOptions = append(listOptions, client.InNamespace(object.GetNamespace()))
	}
	connections := &mysqlv2alpha1.ConnectionList{}
	if err := r.Client.List(ctx, connections, listOptions...); err != nil {
		r.Log.Error(err, "Failed to list Connections for a ConfigMap.", "ConfigMap", client.ObjectKeyFromObject(object))
		return nil
	}
	seen := map[types.NamespacedName]bool{}
	var requests []reconcile.Request
	for _, connection := range connections.Items {
		endpoint := targets[connection.Spec.AdminConnection.Resolve(connection.Namespace)]
		projection := connection.Namespace == object.GetNamespace() &&
			connection.Spec.Database == object.GetName()
		if !endpoint && !projection {
			continue
		}
		key := client.ObjectKeyFromObject(&connection)
		if !seen[key] {
			seen[key] = true
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}
