package controller

// A second API server, for specs that run managers of their own: to stop and
// start one, to watch what it sends, or to give it less than every permission.
// The suite's manager cannot see what is on it.

import (
	"context"
	"fmt"
	"net/http"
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
	// watchNamespaces is --watch-namespaces; all of them when empty.
	watchNamespaces []string
	// client, when set, wraps the client the reconcilers are given.
	client func(client.Client) client.Client
	// rateLimiter, when set, replaces the controllers' retry backoff.
	rateLimiter workqueue.TypedRateLimiter[reconcile.Request]
	// leftRunning means the spec stops the manager itself. Otherwise it is
	// stopped as the spec is cleaned up.
	leftRunning bool
}

// noRetrySoon puts a failed reconcile off for longer than any spec runs, so
// that only an event brings it back.
func noRetrySoon() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Hour, time.Hour)
}

// countedGets counts what the reconcilers ask for by name, which each begins
// by doing with the object it is reconciling.
type countedGets struct {
	client.Client
	mu   sync.Mutex
	gets map[string]int
}

func (c *countedGets) wrap(inner client.Client) client.Client {
	c.Client = inner
	return c
}

func (c *countedGets) Get(ctx context.Context, key client.ObjectKey, object client.Object,
	options ...client.GetOption) error {
	c.mu.Lock()
	if c.gets == nil {
		c.gets = map[string]int{}
	}
	c.gets[fmt.Sprintf("%T %s", object, key)]++
	c.mu.Unlock()
	return c.Client.Get(ctx, key, object, options...)
}

func (c *countedGets) of(object client.Object) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[fmt.Sprintf("%T %s", object, client.ObjectKeyFromObject(object))]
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
	mgr, err := ctrl.NewManager(as, ctrl.Options{
		Scheme:     scheme.Scheme,
		Client:     ClientOptions(),
		Cache:      CacheOptions(setup.adminNamespace, setup.watchNamespaces),
		Metrics:    metricsServer.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
	})
	Expect(err).ToNot(HaveOccurred())

	given := mgr.GetClient()
	if setup.client != nil {
		given = setup.client(given)
	}
	connections := map[types.UID]*orm.ConnectionDefinition{}
	Expect((&AdminConnectionReconciler{
		Client: given, Scheme: mgr.GetScheme(), Connections: connections,
		RateLimiter: setup.rateLimiter,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&DatabaseReconciler{
		Client: given, Scheme: mgr.GetScheme(), Connections: connections,
		AdminNamespace: setup.adminNamespace, RateLimiter: setup.rateLimiter,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&DatabaseUserReconciler{
		Client: given, Scheme: mgr.GetScheme(), Connections: connections,
		AdminNamespace: setup.adminNamespace, RateLimiter: setup.rateLimiter,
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
