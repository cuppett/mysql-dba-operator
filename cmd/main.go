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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"

	"github.com/cuppett/mysql-dba-operator/orm"
	"go.uber.org/zap/zapcore"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	controller "github.com/cuppett/mysql-dba-operator/internal/controller"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(mysqlv2alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// The metrics endpoint checks its callers. That is a cluster-wide permission
// however the rest is bound, so it has a role of its own.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create,roleName=metrics-auth-role
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create,roleName=metrics-auth-role
// The cluster identity defaults to the UID of the kube-system namespace, read
// once at startup straight from the API server.
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get,resourceNames=kube-system

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var connectionCache = make(map[types.UID]*orm.ConnectionDefinition)
	var enableHTTP2 bool
	var secureMetrics = true
	var adminNamespaceFlag, watchNamespacesFlag, clusterIDFlag string

	flag.StringVar(&adminNamespaceFlag, "admin-namespace", "",
		"The namespace whose AdminConnections may be used from other namespaces, as their allowedNamespaces says. "+
			"Required, and must not be the operator's own namespace (NAMESPACE, set through the Downward API). "+
			"config/default passes mysql-dba-operator-admin.")
	flag.StringVar(&watchNamespacesFlag, "watch-namespaces", "",
		"Comma separated namespaces to serve; empty means all. The admin namespace is always included. "+
			"Must not name the operator's own namespace (NAMESPACE).")
	flag.StringVar(&clusterIDFlag, "cluster-id", "",
		"Identifies this cluster in the ownership ledger on the database server, so two operators on one "+
			"server keep separate rows. At most 36 characters; a UUID is typical. When unset, the UID of the "+
			"kube-system namespace is used. A rebuilt cluster needs this flag to reclaim its rows.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.BoolVar(&secureMetrics, "metrics-secure", secureMetrics, "If the metrics endpoint should be served securely.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&enableHTTP2, "enable-http2", enableHTTP2,
		"If HTTP/2 should be enabled for the metrics and webhook servers.")
	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.ISO8601TimeEncoder,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	clusterID, clusterErr := resolveClusterID(clusterIDFlag)
	if clusterErr != nil {
		setupLog.Error(clusterErr, "invalid --cluster-id")
		os.Exit(1)
	}

	scope, configErr := resolveNamespaceScope(adminNamespaceFlag, watchNamespacesFlag, os.Getenv)
	if configErr != nil {
		// A namespace misconfiguration is not fatal: run with no controllers and
		// no watches, live at /healthz/live and NotReady at /readyz, so the pod is
		// neither crash-looped nor doing partial work.
		setupLog.Error(configErr, "invalid namespace configuration; starting with no controllers and no watches")
	} else {
		setupLog.Info("using namespaces", "admin", scope.AdminNamespace,
			"operator", scope.OperatorNamespace, "watched", scope.WatchNamespaces)
	}

	disableHTTP2 := func(c *tls.Config) {
		if enableHTTP2 {
			return
		}
		c.NextProtos = []string{"http/1.1"}
	}

	metricsOptions := metricsServer.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       []func(*tls.Config){disableHTTP2},
	}
	// Protect the metrics endpoint with built-in authentication and
	// authorization (replaces the discontinued kube-rbac-proxy sidecar).
	if secureMetrics {
		metricsOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Client:                 controller.ClientOptions(),
		Cache:                  controller.CacheOptions(scope.AdminNamespace, scope.OperatorNamespace, scope.WatchNamespaces),
		Metrics:                metricsOptions,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "c5e62347.cuppett.dev",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if configErr == nil {
		// The ledger signer is loaded before any controller can write a row.
		if err := ensureLedgerKeys(context.Background(), mgr.GetClient(), scope.OperatorNamespace); err != nil {
			setupLog.Error(err, "unable to load the ledger signing key")
			os.Exit(1)
		}
		// The cluster identity scopes every ownership row. With no flag it is
		// the UID of kube-system, read straight from the API server (the cache
		// has not started). A failure here is a setup failure, not the degraded
		// namespace-config path: nothing can be reconciled without an identity.
		if clusterID == "" {
			kubeSystem := &v1.Namespace{}
			if err := mgr.GetAPIReader().Get(context.Background(),
				client.ObjectKey{Name: "kube-system"}, kubeSystem); err != nil {
				setupLog.Error(err, "unable to read the kube-system namespace for the cluster identity")
				os.Exit(1)
			}
			clusterID = string(kubeSystem.UID)
		}
		setupLog.Info("cluster identity", "clusterID", clusterID)
		if err = setupControllers(mgr, scope, clusterID, connectionCache); err != nil {
			setupLog.Error(err, "unable to create controllers")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := addHealthChecks(mgr, namespaceConfigChecker(configErr)); err != nil {
		setupLog.Error(err, "unable to set up health checks")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// setupControllers registers every controller with the validated namespace
// scope and cluster identity. It is called only when the namespace
// configuration is valid.
func setupControllers(mgr ctrl.Manager, scope namespaceScope, clusterID string,
	connectionCache map[types.UID]*orm.ConnectionDefinition) error {
	if err := (&controller.DatabaseReconciler{
		Client:            mgr.GetClient(),
		Log:               ctrl.Log.WithName("controller").WithName("Database"),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		AdminNamespace:    scope.AdminNamespace,
		OperatorNamespace: scope.OperatorNamespace,
		ClusterID:         clusterID,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.DatabaseUserReconciler{
		Client:            mgr.GetClient(),
		Log:               ctrl.Log.WithName("controller").WithName("DatabaseUser"),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		AdminNamespace:    scope.AdminNamespace,
		OperatorNamespace: scope.OperatorNamespace,
		ClusterID:         clusterID,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.AdminConnectionReconciler{
		Client:            mgr.GetClient(),
		Log:               ctrl.Log.WithName("controller").WithName("AdminConnection"),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		OperatorNamespace: scope.OperatorNamespace,
		ClusterID:         clusterID,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.ConnectionReconciler{
		Client:            mgr.GetClient(),
		Log:               ctrl.Log.WithName("controller").WithName("Connection"),
		Scheme:            mgr.GetScheme(),
		AdminNamespace:    scope.AdminNamespace,
		OperatorNamespace: scope.OperatorNamespace,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	return (&controller.OwnershipGrantReconciler{
		Client:            mgr.GetClient(),
		Log:               ctrl.Log.WithName("controller").WithName("OwnershipGrant"),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		AdminNamespace:    scope.AdminNamespace,
		OperatorNamespace: scope.OperatorNamespace,
		ClusterID:         clusterID,
	}).SetupWithManager(mgr)
}

// addHealthChecks serves liveness at /healthz/live from a ping alone, while both
// aggregated /healthz and /readyz fail when configChecker reports a namespace
// configuration error.
func addHealthChecks(mgr ctrl.Manager, configChecker healthz.Checker) error {
	if err := mgr.AddHealthzCheck("live", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("config", configChecker); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	return mgr.AddReadyzCheck("config", configChecker)
}
