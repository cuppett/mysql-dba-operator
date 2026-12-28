package controller

// The operator's own namespace is never reconciled: SetupWithManager requires
// it to be known and apart from the admin namespace, Reconcile drops requests
// for it before its first Get, and every watch's predicates drop its events.

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"unsafe"

	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const testOwnNamespace = "boundary-operator-system"

func init() {
	// The non-Ginkgo tests here run without BeforeSuite.
	utilruntime.Must(mysqlv2alpha1.AddToScheme(scheme.Scheme))
}

// namespaceReconciler adapts the four reconcilers in the tests below.
type namespaceReconciler interface {
	SetupWithManager(mgr ctrl.Manager) error
	Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
}

// namespaceReconcilerCase builds a reconciler configured with admin and
// operator namespaces, and returns its CR to place in an operator namespace.
type namespaceReconcilerCase struct {
	name  string
	build func(admin, operator string, c client.Client) namespaceReconciler
	ownCR func(namespace string) client.Object
}

func namespaceReconcilerCases() []namespaceReconcilerCase {
	return []namespaceReconcilerCase{
		{
			name: "AdminConnection",
			build: func(_, operator string, c client.Client) namespaceReconciler {
				return &AdminConnectionReconciler{
					Client: c, Scheme: scheme.Scheme, Log: logr.Discard(), OperatorNamespace: operator,
					ClusterID: testClusterID,
				}
			},
			ownCR: func(namespace string) client.Object {
				return &mysqlv2alpha1.AdminConnection{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "in-own-namespace"},
					Spec:       mysqlv2alpha1.AdminConnectionSpec{Host: "127.0.0.1", Port: 1},
				}
			},
		},
		{
			name: "Database",
			build: func(admin, operator string, c client.Client) namespaceReconciler {
				return &DatabaseReconciler{
					Client: c, Scheme: scheme.Scheme, Log: logr.Discard(),
					AdminNamespace: admin, OperatorNamespace: operator, ClusterID: testClusterID,
				}
			},
			ownCR: func(namespace string) client.Object {
				return &mysqlv2alpha1.Database{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "in-own-namespace"},
					Spec: mysqlv2alpha1.DatabaseSpec{
						AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
						Name:            "own_namespace_db",
					},
				}
			},
		},
		{
			name: "DatabaseUser",
			build: func(admin, operator string, c client.Client) namespaceReconciler {
				return &DatabaseUserReconciler{
					Client: c, Scheme: scheme.Scheme, Log: logr.Discard(),
					AdminNamespace: admin, OperatorNamespace: operator, ClusterID: testClusterID,
				}
			},
			ownCR: func(namespace string) client.Object {
				return &mysqlv2alpha1.DatabaseUser{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "in-own-namespace"},
					Spec: mysqlv2alpha1.DatabaseUserSpec{
						AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
						Username:        "in_own_namespace",
					},
				}
			},
		},
		{
			name: "Connection",
			build: func(admin, operator string, c client.Client) namespaceReconciler {
				return &ConnectionReconciler{
					Client: c, Scheme: scheme.Scheme, Log: logr.Discard(),
					AdminNamespace: admin, OperatorNamespace: operator,
				}
			},
			ownCR: func(namespace string) client.Object {
				return &mysqlv2alpha1.Connection{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "in-own-namespace"},
					Spec: mysqlv2alpha1.ConnectionSpec{
						AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
						DatabaseUser:    "app-user",
						Database:        "app-db",
					},
				}
			},
		},
	}
}

func TestSetupWithManagerValidatesNamespaces(t *testing.T) {
	for _, tc := range namespaceReconcilerCases() {
		t.Run(tc.name, func(t *testing.T) {
			// The validation runs before mgr is used, which must not be nil-dereferenced.
			if err := tc.build("admin-ns", "", nil).SetupWithManager(nil); !errors.Is(err, errNoOperatorNamespace) {
				t.Fatalf("missing operator namespace: error = %v, want %v", err, errNoOperatorNamespace)
			}
			if tc.name == "AdminConnection" {
				// AdminConnection only requires OperatorNamespace.
				if err := tc.build("", testOwnNamespace, nil).SetupWithManager(&eventWatchingManager{}); err != nil {
					t.Fatalf("valid namespaces: error = %v, want none", err)
				}
				return
			}
			if err := tc.build("", testOwnNamespace, nil).SetupWithManager(nil); !errors.Is(err, errNoAdminNamespace) {
				t.Fatalf("missing admin namespace: error = %v, want %v", err, errNoAdminNamespace)
			}
			if err := tc.build("admin-ns", "admin-ns", nil).SetupWithManager(nil); !errors.Is(err, errAdminIsOperatorNamespace) {
				t.Fatalf("admin == operator namespace: error = %v, want %v", err, errAdminIsOperatorNamespace)
			}
		})
	}
}

func TestSetupWithManagerRequiresClusterID(t *testing.T) {
	// The ledger-using reconcilers refuse to start without a cluster identity,
	// once the namespaces are valid. The check runs before mgr is used.
	admin := &AdminConnectionReconciler{
		Client: nil, Scheme: scheme.Scheme, Log: logr.Discard(),
		OperatorNamespace: testOwnNamespace,
	}
	if err := admin.SetupWithManager(nil); !errors.Is(err, errNoClusterID) {
		t.Fatalf("AdminConnection without cluster id: error = %v, want %v", err, errNoClusterID)
	}
	database := &DatabaseReconciler{
		Client: nil, Scheme: scheme.Scheme, Log: logr.Discard(),
		AdminNamespace: "admin-ns", OperatorNamespace: testOwnNamespace,
	}
	if err := database.SetupWithManager(nil); !errors.Is(err, errNoClusterID) {
		t.Fatalf("Database without cluster id: error = %v, want %v", err, errNoClusterID)
	}
	user := &DatabaseUserReconciler{
		Client: nil, Scheme: scheme.Scheme, Log: logr.Discard(),
		AdminNamespace: "admin-ns", OperatorNamespace: testOwnNamespace,
	}
	if err := user.SetupWithManager(nil); !errors.Is(err, errNoClusterID) {
		t.Fatalf("DatabaseUser without cluster id: error = %v, want %v", err, errNoClusterID)
	}
}

func TestReconcileSkipsOperatorNamespaceBeforeAnyGet(t *testing.T) {
	for _, tc := range namespaceReconcilerCases() {
		t.Run(tc.name, func(t *testing.T) {
			ownKey := client.ObjectKey{Namespace: testOwnNamespace, Name: "in-own-namespace"}
			var (
				mu       sync.Mutex
				ownGets  int
				otherGet int
			)
			notFoundOnOwnNamespace := interceptor.Funcs{
				Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					mu.Lock()
					if key.Namespace == testOwnNamespace {
						ownGets++
					} else {
						otherGet++
					}
					mu.Unlock()
					if key.Namespace == testOwnNamespace {
						// Report NotFound so a reconciler that is not guarded stops
						// cleanly right after its first read instead of dialing.
						return apierrors.NewNotFound(schema.GroupResource{Group: mysqlv2alpha1.GroupVersion.Group}, key.Name)
					}
					return inner.Get(ctx, key, obj, opts...)
				},
			}
			base := fake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithObjects(tc.ownCR(testOwnNamespace), tc.ownCR("tenant-ns")).
				WithStatusSubresource(&mysqlv2alpha1.AdminConnection{}, &mysqlv2alpha1.Database{},
					&mysqlv2alpha1.DatabaseUser{}, &mysqlv2alpha1.Connection{}).
				WithInterceptorFuncs(notFoundOnOwnNamespace).Build()

			r := tc.build("admin-ns", testOwnNamespace, base)
			ctx := context.Background()

			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: ownKey})
			if err != nil || result != (ctrl.Result{}) {
				t.Fatalf("Reconcile in operator namespace = (%+v, %v), want zero result and nil", result, err)
			}
			mu.Lock()
			if ownGets != 0 {
				t.Fatalf("operator-namespace reconcile made %d Gets, want 0", ownGets)
			}
			mu.Unlock()

			// Control: without an OperatorNamespace the same request does read it,
			// proving the interceptor and client would catch an unguarded pass.
			control := tc.build("admin-ns", "", base)
			if _, err := control.Reconcile(ctx, ctrl.Request{NamespacedName: ownKey}); err != nil {
				t.Fatalf("control reconcile: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if ownGets == 0 {
				t.Fatal("control reconcile without OperatorNamespace did not Get the object")
			}
		})
	}
}

// --- Harness for driving the builder's registered watches through events. ---

// eventWatchingManager stands in for a manager during SetupWithManager. It
// captures the controllers added to it and gives them an informer cache of
// ours, so each watch's predicates can be exercised directly.
type eventWatchingManager struct {
	manager.Manager
	controllers []crcontroller.Controller
	cache       *eventSourceCache
}

func (m *eventWatchingManager) Add(r manager.Runnable) error {
	c, ok := r.(crcontroller.Controller)
	if !ok {
		return errors.New("runnable is not a controller")
	}
	m.controllers = append(m.controllers, c)
	return nil
}

func (m *eventWatchingManager) GetScheme() *runtime.Scheme { return scheme.Scheme }

func (m *eventWatchingManager) GetLogger() logr.Logger { return logr.Discard() }

func (m *eventWatchingManager) GetControllerOptions() config.Controller {
	skip := true
	return config.Controller{SkipNameValidation: &skip}
}

func (m *eventWatchingManager) GetCache() cache.Cache {
	if m.cache == nil {
		m.cache = &eventSourceCache{}
	}
	return m.cache
}

func (m *eventWatchingManager) GetRESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{mysqlv2alpha1.GroupVersion, v1.SchemeGroupVersion})
	mapper.Add(mysqlv2alpha1.GroupVersion.WithKind("AdminConnection"), meta.RESTScopeNamespace)
	mapper.Add(mysqlv2alpha1.GroupVersion.WithKind("Database"), meta.RESTScopeNamespace)
	mapper.Add(mysqlv2alpha1.GroupVersion.WithKind("DatabaseUser"), meta.RESTScopeNamespace)
	mapper.Add(mysqlv2alpha1.GroupVersion.WithKind("Connection"), meta.RESTScopeNamespace)
	mapper.Add(v1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
	mapper.Add(v1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	return mapper
}

// registeredWatches reads the sources controller-runtime's controller has
// queued before Start, without starting the controller itself.
func registeredWatches(c crcontroller.Controller) []source.TypedSource[reconcile.Request] {
	field := reflect.ValueOf(c).Elem().FieldByName("startWatches")
	field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	watches := make([]source.TypedSource[reconcile.Request], field.Len())
	for i := range watches {
		watches[i] = field.Index(i).Interface().(source.TypedSource[reconcile.Request])
	}
	return watches
}

// eventSourceCache hands out an informer per watch type and records each
// object's type so the test knows what event payload to feed it.
type eventSourceCache struct {
	cache.Cache
	mu        sync.Mutex
	informers []cache.Informer
	types     []client.Object
}

func (c *eventSourceCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	informer := &eventRecordingInformer{
		ready: make(chan struct{}), done: make(chan struct{}),
		metadata: isPartial(obj), kind: obj.GetObjectKind().GroupVersionKind(),
	}
	close(informer.ready)
	c.informers = append(c.informers, informer)
	c.types = append(c.types, obj)
	return informer, nil
}

func isPartial(obj client.Object) bool {
	_, ok := obj.(*metav1.PartialObjectMetadata)
	return ok
}

func (c *eventSourceCache) WaitForCacheSync(ctx context.Context) bool { return true }

type eventRecordingInformer struct {
	toolscache.SharedIndexInformer
	ready    chan struct{}
	done     chan struct{}
	metadata bool
	kind     schema.GroupVersionKind
	handlers []toolscache.ResourceEventHandler
}

func (i *eventRecordingInformer) AddEventHandlerWithOptions(h toolscache.ResourceEventHandler,
	options toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.handlers = append(i.handlers, h)
	return eventSyncRegistration{}, nil
}

func (i *eventRecordingInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	return i.AddEventHandlerWithOptions(h, toolscache.HandlerOptions{})
}

func (i *eventRecordingInformer) HasSynced() bool { return true }

type eventSyncRegistration struct{}

func (eventSyncRegistration) HasSynced() bool { return true }
func (eventSyncRegistration) HasSyncedChecker() toolscache.DoneChecker {
	return closedDoneChecker{}
}

type closedDoneChecker struct{}

func (closedDoneChecker) Name() string          { return "synced" }
func (closedDoneChecker) Done() <-chan struct{} { ch := make(chan struct{}); close(ch); return ch }

// everyWatchPredicate checks that no watch enqueues an event in the operator
// namespace, and that the primary CR watch does enqueue a tenant event.
func TestWatchEventFilterRejectsOperatorNamespaceEvents(t *testing.T) {
	for _, tc := range namespaceReconcilerCases() {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
			mgr := &eventWatchingManager{}
			if err := tc.build("admin-ns", testOwnNamespace, fakeClient).SetupWithManager(mgr); err != nil {
				t.Fatalf("SetupWithManager: %v", err)
			}
			if len(mgr.controllers) != 1 {
				t.Fatalf("registered %d controllers, want 1", len(mgr.controllers))
			}
			watches := registeredWatches(mgr.controllers[0])
			if len(watches) == 0 {
				t.Fatal("controller registered no watches")
			}
			cacheOfWatches := mgr.GetCache().(*eventSourceCache)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ownMeta := &metav1.PartialObjectMetadata{
				ObjectMeta: metav1.ObjectMeta{Namespace: testOwnNamespace, Name: "in-operator-ns"},
			}
			ownCR := tc.ownCR(testOwnNamespace)
			tenantCR := tc.ownCR("tenant-ns")

			for idx, watch := range watches {
				queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
				defer queue.ShutDown()
				before := len(cacheOfWatches.informers)
				if err := watch.Start(ctx, queue); err != nil {
					t.Fatalf("watch %d Start: %v", idx, err)
				}
				syncSource, ok := watch.(source.TypedSyncingSource[reconcile.Request])
				if !ok {
					t.Fatalf("watch %d is not a syncing source", idx)
				}
				if err := syncSource.WaitForSync(ctx); err != nil {
					t.Fatalf("watch %d WaitForSync: %v", idx, err)
				}

				cacheOfWatches.mu.Lock()
				if len(cacheOfWatches.informers) == before {
					cacheOfWatches.mu.Unlock()
					t.Fatalf("watch %d did not create an informer", idx)
				}
				informer := cacheOfWatches.informers[len(cacheOfWatches.informers)-1].(*eventRecordingInformer)
				cacheOfWatches.mu.Unlock()
				if len(informer.handlers) != 1 {
					t.Fatalf("watch %d registered %d handlers, want 1", idx, len(informer.handlers))
				}
				h := informer.handlers[0]

				ownObject := client.Object(ownCR)
				if informer.metadata {
					// Give the metadata a GVK as OnlyMetadata projection does, so
					// handler.EnqueueRequestForOwner can resolve its kind.
					gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"}
					if informer.kind.Kind != "" {
						gvk = informer.kind
					}
					ownMeta.SetGroupVersionKind(gvk)
					ownObject = ownMeta.DeepCopy()
				}
				for _, eventKind := range []string{"create", "update", "delete"} {
					queue.Forget(reconcile.Request{})
					// Drain anything left in the queue from a prior event type.
					for queue.Len() > 0 {
						item, _ := queue.Get()
						queue.Done(item)
						queue.Forget(item)
					}

					switch eventKind {
					case "create":
						h.OnAdd(ownObject, false)
					case "update":
						h.OnUpdate(ownObject, ownObject)
					case "delete":
						h.OnDelete(ownObject)
					}
					if queue.Len() != 0 {
						t.Errorf("watch %d %s in operator namespace enqueued %d requests, want 0",
							idx, eventKind, queue.Len())
					}
				}
				// Metadata predicates work on any client.Object, including typed ones.
				// PartialObjectMetadata or the typed CR exercise the namespace filter;
				// pass the typed CR as well for non-metadata sources.
				if !informer.metadata {
					h.OnAdd(ownCR, false)
					if queue.Len() != 0 {
						t.Errorf("watch %d typed CR create in operator namespace enqueued %d requests, want 0",
							idx, queue.Len())
					}
				}
				for queue.Len() > 0 {
					item, _ := queue.Get()
					queue.Done(item)
					queue.Forget(item)
				}
			}

			// The primary For watch must still pass tenant events through its filter.
			{
				queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
				defer queue.ShutDown()
				primary := watches[0]
				if err := primary.Start(ctx, queue); err != nil {
					t.Fatalf("primary Start: %v", err)
				}
				if err := primary.(source.TypedSyncingSource[reconcile.Request]).WaitForSync(ctx); err != nil {
					t.Fatalf("primary WaitForSync: %v", err)
				}
				cacheOfWatches.mu.Lock()
				last := cacheOfWatches.informers[len(cacheOfWatches.informers)-1].(*eventRecordingInformer)
				cacheOfWatches.mu.Unlock()
				last.handlers[0].OnAdd(tenantCR, false)
				if queue.Len() == 0 {
					t.Fatalf("primary watch dropped a tenant-namespace event")
				}
			}
		})
	}
}
