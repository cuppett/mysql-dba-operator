package controller

// A second API server, for specs that run managers of their own: to stop and
// start one, to watch what it sends, or to give it less than every permission.
// The suite's manager cannot see what is on it.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cuppett/mysql-dba-operator/orm"
)

type separateCluster struct {
	env    *envtest.Environment
	config *rest.Config
	client client.Client
}

// separate is started by the first spec that needs it, and stopped by the
// suite.
var separate *separateCluster

// onSeparateCluster points the helpers, which use k8sClient, at the second API
// server for the rest of the spec.
func onSeparateCluster() *separateCluster {
	GinkgoHelper()
	if separate == nil {
		env := &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
			ErrorIfCRDPathMissing: true,
		}
		// As OpenShift has it: who may set an owner reference is checked.
		env.ControlPlane.GetAPIServer().Configure().
			Append("enable-admission-plugins", "OwnerReferencesPermissionEnforcement")
		adminConfig, err := env.Start()
		Expect(err).ToNot(HaveOccurred())
		adminClient, err := client.New(adminConfig, client.Options{Scheme: scheme.Scheme})
		Expect(err).ToNot(HaveOccurred())
		separate = &separateCluster{env: env, config: adminConfig, client: adminClient}
	}
	suiteClient := k8sClient
	k8sClient = separate.client
	// Registered before anything the spec creates, so it runs after their
	// cleanup.
	DeferCleanup(func() { k8sClient = suiteClient })
	return separate
}

// apiRequest is one request a manager made of the API server.
type apiRequest struct {
	method string
	path   string
	query  url.Values
	watch  bool
	accept string
	status int
}

type requestLog struct {
	mu       sync.Mutex
	requests []apiRequest
}

func (l *requestLog) all() []apiRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]apiRequest(nil), l.requests...)
}

func (l *requestLog) wrap(next http.RoundTripper) http.RoundTripper {
	return roundTrip(func(request *http.Request) (*http.Response, error) {
		made := apiRequest{
			method: request.Method,
			path:   request.URL.Path,
			query:  request.URL.Query(),
			watch:  request.URL.Query().Get("watch") == "true",
			accept: request.Header.Get("Accept"),
		}
		response, err := next.RoundTrip(request)
		if response != nil {
			made.status = response.StatusCode
		}
		l.mu.Lock()
		l.requests = append(l.requests, made)
		l.mu.Unlock()
		return response, err
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// onSecrets reports whether the request is for Secrets, and whether it lists or
// watches them rather than naming one.
func (r apiRequest) onSecrets() (secrets bool, collection bool) {
	segments := strings.Split(strings.Trim(r.path, "/"), "/")
	for i, segment := range segments {
		if segment == "secrets" {
			return true, i == len(segments)-1
		}
	}
	return false, false
}

type managerSetup struct {
	// config is who the manager runs as; the administrator when nil.
	config         *rest.Config
	adminNamespace string
	// operatorNamespace is the operator's own namespace; the suite's when empty.
	operatorNamespace string
	// clusterID is the cluster identity in the ownership ledger; the suite's
	// when empty.
	clusterID string
	// watchNamespaces is --watch-namespaces; all of them when empty.
	watchNamespaces []string
	// client, when set, wraps the client each reconciler is given, told by the
	// kind it reconciles.
	client func(string, client.Client) client.Client
	// rateLimiter, when set, makes each controller's replacement for the retry
	// backoff.
	rateLimiter func() workqueue.TypedRateLimiter[reconcile.Request]
	// recheck is how often resources are checked again; the operator's own
	// interval, far longer than a spec, when zero.
	recheck time.Duration
	// limits are how long servers are waited for and failures remembered; the
	// operator's own where zero.
	limits orm.ConnectionLimits
	// leftRunning means the spec stops the manager itself. Otherwise it is
	// stopped as the spec is cleaned up.
	leftRunning bool
}

// noRetrySoon puts a failed reconcile off for longer than any spec runs, so
// that only an event brings it back.
func noRetrySoon() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Hour, time.Hour)
}

// retrying backs off as the operator does, up to the longest wait given.
func retrying(longest time.Duration) func() workqueue.TypedRateLimiter[reconcile.Request] {
	return func() workqueue.TypedRateLimiter[reconcile.Request] { return retryLimiter(longest) }
}

// countedGets counts the passes over each object: a reconciler begins each one
// by reading the object by name.
type countedGets struct {
	mu   sync.Mutex
	gets map[string]int
}

func (c *countedGets) wrap(kind string, inner client.Client) client.Client {
	return &ownReads{Client: inner, kind: "*v2alpha1." + kind, counted: c}
}

func (c *countedGets) of(object client.Object) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[fmt.Sprintf("%T %s", object, client.ObjectKeyFromObject(object))]
}

// ownReads is one reconciler's client, counting its reads of its own kind.
type ownReads struct {
	client.Client
	kind    string
	counted *countedGets
}

func (c *ownReads) Get(ctx context.Context, key client.ObjectKey, object client.Object,
	options ...client.GetOption) error {
	if kind := fmt.Sprintf("%T", object); kind == c.kind {
		c.counted.mu.Lock()
		if c.counted.gets == nil {
			c.counted.gets = map[string]int{}
		}
		c.counted.gets[kind+" "+key.String()]++
		c.counted.mu.Unlock()
	}
	return c.Client.Get(ctx, key, object, options...)
}

type runningManager struct {
	ctrl.Manager
	requests *requestLog
	stop     func()
}

// start runs the operator's controllers, wired as cmd/main.go wires them, until
// stop or the end of the spec.
func (c *separateCluster) start(setup managerSetup) *runningManager {
	GinkgoHelper()
	as := setup.config
	if as == nil {
		as = c.config
	}
	requests := &requestLog{}
	as = rest.CopyConfig(as)
	as.Wrap(requests.wrap)

	skip := true
	operatorNamespace := setup.operatorNamespace
	if operatorNamespace == "" {
		operatorNamespace = defaultOperatorNamespace
	}
	clusterID := setup.clusterID
	if clusterID == "" {
		clusterID = testClusterID
	}
	mgr, err := ctrl.NewManager(as, ctrl.Options{
		Scheme:     scheme.Scheme,
		Client:     ClientOptions(),
		Cache:      CacheOptions(setup.adminNamespace, operatorNamespace, setup.watchNamespaces),
		Metrics:    metricsServer.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
	})
	Expect(err).ToNot(HaveOccurred())

	given := func(kind string) client.Client {
		if setup.client == nil {
			return mgr.GetClient()
		}
		return setup.client(kind, mgr.GetClient())
	}
	limiter := func() workqueue.TypedRateLimiter[reconcile.Request] {
		if setup.rateLimiter == nil {
			return nil
		}
		return setup.rateLimiter()
	}
	connections := map[types.UID]*orm.ConnectionDefinition{}
	Expect((&AdminConnectionReconciler{
		Client: given("AdminConnection"), Scheme: mgr.GetScheme(), Connections: connections,
		OperatorNamespace: operatorNamespace, ClusterID: clusterID,
		RateLimiter: limiter(), RecheckInterval: setup.recheck, Limits: setup.limits,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&DatabaseReconciler{
		Client: given("Database"), Scheme: mgr.GetScheme(), Connections: connections,
		AdminNamespace: setup.adminNamespace, OperatorNamespace: operatorNamespace, ClusterID: clusterID,
		RateLimiter: limiter(), RecheckInterval: setup.recheck, Limits: setup.limits,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&DatabaseUserReconciler{
		Client: given("DatabaseUser"), Scheme: mgr.GetScheme(), Connections: connections,
		AdminNamespace: setup.adminNamespace, OperatorNamespace: operatorNamespace, ClusterID: clusterID,
		RateLimiter: limiter(), RecheckInterval: setup.recheck, Limits: setup.limits,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&ConnectionReconciler{
		Client: given("Connection"), Scheme: mgr.GetScheme(),
		AdminNamespace: setup.adminNamespace, OperatorNamespace: operatorNamespace,
		RateLimiter: limiter(), RecheckInterval: setup.recheck,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&OwnershipGrantReconciler{
		Client: given("OwnershipGrant"), Scheme: mgr.GetScheme(), Connections: connections,
		AdminNamespace: setup.adminNamespace, OperatorNamespace: operatorNamespace,
		ClusterID: clusterID, RateLimiter: limiter(), RecheckInterval: setup.recheck, Limits: setup.limits,
	}).SetupWithManager(mgr)).To(Succeed())

	running, cancelManager := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(finished)
		Expect(mgr.Start(running)).To(Succeed())
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancelManager()
			Eventually(finished, waitFor).Should(BeClosed())
			for _, connection := range connections {
				if connection.DB == nil {
					continue
				}
				if pool, err := connection.DB.DB(); err == nil {
					_ = pool.Close()
				}
			}
		})
	}
	if !setup.leftRunning {
		DeferCleanup(stop)
	}
	Expect(mgr.GetCache().WaitForCacheSync(running)).To(BeTrue())
	return &runningManager{Manager: mgr, requests: requests, stop: stop}
}
