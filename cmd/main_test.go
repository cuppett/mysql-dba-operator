package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	controller "github.com/cuppett/mysql-dba-operator/internal/controller"
)

// degradedEnv starts one API server for the manager probe tests below.
func degradedEnv(t *testing.T) *rest.Config {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stopping envtest: %v", err)
		}
	})
	return cfg
}

// runDegradedManager runs a manager the way main does on a namespace
// configuration error: no controllers registered, health checks registered from
// configErr. It returns probe responses, the requests the manager made of the
// API server, and whether the manager was still running when checked.
func runDegradedManager(t *testing.T, cfg *rest.Config, configErr error) (map[string]int, []string, bool) {
	t.Helper()

	// Reserve a loopback port, then let the manager bind it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a probe port: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		requests []string
	)
	restCfg := rest.CopyConfig(cfg)
	previousTransport := restCfg.WrapTransport
	restCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if previousTransport != nil {
			rt = previousTransport(rt)
		}
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			requests = append(requests, r.Method+" "+r.URL.RequestURI())
			mu.Unlock()
			return rt.RoundTrip(r)
		})
	}

	scope, _ := resolveNamespaceScope("admin-ns", "", func(string) string { return "operator-ns" })
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Client:                 controller.ClientOptions(),
		Cache:                  controller.CacheOptions(scope.AdminNamespace, scope.OperatorNamespace, scope.WatchNamespaces),
		Metrics:                metricsServer.Options{BindAddress: "0"},
		HealthProbeBindAddress: address,
		LeaderElection:         false,
	})
	if err != nil {
		t.Fatalf("creating manager: %v", err)
	}
	// main registers controllers only when configErr == nil.
	if err := addHealthChecks(mgr, namespaceConfigChecker(configErr)); err != nil {
		t.Fatalf("registering health checks: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- mgr.Start(runCtx) }()
	defer func() {
		cancel()
		select {
		case err := <-finished:
			if err != nil {
				t.Errorf("manager stopped with error: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("manager did not stop after cancellation")
		}
	}()

	base := "http://" + address
	client := &http.Client{Timeout: 2 * time.Second}
	probe := func(path string) (int, string) {
		resp, err := client.Get(base + path)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		status, _ := probe("/healthz/live")
		if status == http.StatusOK {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("manager exited before serving health probes: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("manager never served /healthz/live")
		}
		time.Sleep(50 * time.Millisecond)
	}

	statuses := map[string]int{}
	for _, path := range []string{"/healthz", "/healthz/live", "/healthz/config", "/readyz", "/readyz/ping"} {
		status, body := probe(path)
		statuses[path] = status
		if path == "/healthz/config" && configErr != nil && !strings.Contains(body, configErr.Error()) {
			t.Errorf("/healthz/config body %q does not include the configuration error %q", body, configErr)
		}
	}

	// Give the cache a moment it would have used to start informers.
	time.Sleep(500 * time.Millisecond)
	running := true
	select {
	case err := <-finished:
		running = false
		if err != nil {
			t.Errorf("manager exited on its own: %v", err)
		}
	default:
	}

	mu.Lock()
	defer mu.Unlock()
	return statuses, append([]string(nil), requests...), running
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInvalidNamespaceConfigurationKeepsManagerRunningWithoutWatches(t *testing.T) {
	_, configErr := resolveNamespaceScope("same", "same", func(string) string { return "same" })
	if configErr == nil {
		t.Fatal("expected a namespace configuration error")
	}
	cfg := degradedEnv(t)
	statuses, requests, running := runDegradedManager(t, cfg, configErr)

	if !running {
		t.Error("manager did not stay running on a namespace configuration error")
	}
	want := map[string]int{
		"/healthz":        http.StatusInternalServerError,
		"/healthz/live":   http.StatusOK,
		"/healthz/config": http.StatusInternalServerError,
		"/readyz":         http.StatusInternalServerError,
		"/readyz/ping":    http.StatusOK,
	}
	for path, code := range want {
		if statuses[path] != code {
			t.Errorf("%s = %d, want %d", path, statuses[path], code)
		}
	}

	for _, request := range requests {
		// Only discovery may touch the API server: no watches, and no list of
		// any watched resource's collection.
		if strings.Contains(request, "watch=true") {
			t.Errorf("manager made a watch request while degraded: %s", request)
		}
		_, path, _ := strings.Cut(request, " ")
		watched := []string{"/secrets", "/configmaps", "/adminconnections", "/databases", "/databaseusers", "/connections"}
		for _, resource := range watched {
			if strings.Contains(path, resource) {
				t.Errorf("manager listed or read %s while degraded: %s", resource, request)
			}
		}
	}

	// And with no namespace configuration error, the same checks all serve 200.
	healthyStatuses, _, healthyRunning := runDegradedManager(t, cfg, nil)
	if !healthyRunning {
		t.Error("manager with valid namespace configuration did not stay running")
	}
	for path, status := range healthyStatuses {
		if status != http.StatusOK {
			t.Errorf("valid namespace configuration: %s = %d, want 200", path, status)
		}
	}
}
