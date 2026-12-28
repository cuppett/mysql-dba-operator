package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

func TestParseWatchNamespaces(t *testing.T) {

	tests := []struct {
		value   string
		want    []string
		wantErr bool
	}{
		{value: "", want: nil},
		{value: "  ", want: nil},
		{value: "one", want: []string{"one"}},
		{value: " one , two,one", want: []string{"one", "two"}},
		{value: ",", wantErr: true},
		{value: "one,", wantErr: true},
		{value: "one,,two", wantErr: true},
		{value: "one,Not_A_Namespace", wantErr: true},
		{value: "one;two", wantErr: true},
	}

	for _, test := range tests {
		got, err := parseWatchNamespaces(test.value)
		if (err != nil) != test.wantErr {
			t.Errorf("%q: error = %v, wanted an error: %v", test.value, err, test.wantErr)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%q: got %q, want %q", test.value, got, test.want)
		}
	}
}

func TestResolveNamespaceScope(t *testing.T) {

	tests := []struct {
		name     string
		flag     string
		watch    string
		variable string
		want     namespaceScope
		wantErr  []string
	}{
		{
			name: "valid watch-all",
			flag: "from-flag", variable: "operator-system",
			want: namespaceScope{OperatorNamespace: "operator-system", AdminNamespace: "from-flag"},
		},
		{
			name: "valid scoped",
			flag: "from-flag", watch: " team-a, team-b ,team-a ", variable: "operator-system",
			want: namespaceScope{
				OperatorNamespace: "operator-system",
				AdminNamespace:    "from-flag",
				WatchNamespaces:   []string{"team-a", "team-b"},
			},
		},
		{
			name: "the admin namespace may be listed in watch namespaces",
			flag: "from-flag", watch: "from-flag,tenant", variable: "operator-system",
			want: namespaceScope{
				OperatorNamespace: "operator-system",
				AdminNamespace:    "from-flag",
				WatchNamespaces:   []string{"from-flag", "tenant"},
			},
		},
		{
			name: "space around both values is ignored",
			flag: " from-flag\n", variable: " operator-system ",
			want: namespaceScope{OperatorNamespace: "operator-system", AdminNamespace: "from-flag"},
		},
		{
			name: "the flag is required", variable: "operator-system",
			wantErr: []string{"--admin-namespace"},
		},
		{
			name: "a blank flag is not set", flag: "  ", variable: "operator-system",
			wantErr: []string{"--admin-namespace"},
		},
		{
			name: "the operator's namespace is required", flag: "from-flag",
			wantErr: []string{"operator's own namespace is unknown", "NAMESPACE", "Downward API"},
		},
		{
			name: "a blank operator's namespace is not set", flag: "from-flag", variable: " \n",
			wantErr: []string{"operator's own namespace is unknown", "NAMESPACE", "Downward API"},
		},
		{
			name: "the flag cannot be the operator's namespace", flag: "same", variable: "same",
			wantErr: []string{`--admin-namespace "same"`, `NAMESPACE="same"`, "operator's own namespace", "must differ"},
		},
		{
			name: "trimmed values that match collide", flag: " same ", variable: "same\n",
			wantErr: []string{"--admin-namespace", "operator's own namespace", "must differ"},
		},
		{
			name: "the flag names no namespace", flag: "Not_A_Namespace", variable: "operator-system",
			wantErr: []string{"--admin-namespace", "not a namespace name"},
		},
		{
			name: "the operator's namespace names no namespace", flag: "from-flag", variable: "a/b",
			wantErr: []string{"NAMESPACE", "not a namespace name"},
		},
		{
			name: "labels are lowercase, so values differing only in case are rejected",
			flag: "Admin", variable: "admin",
			wantErr: []string{"--admin-namespace", "not a namespace name"},
		},
		{
			name: "an uppercase operator namespace is rejected too",
			flag: "admin", variable: "Admin",
			wantErr: []string{"NAMESPACE", "not a namespace name"},
		},
		{
			name: "the operator namespace is the only watch namespace",
			flag: "from-flag", watch: "operator-system", variable: "operator-system",
			wantErr: []string{"--watch-namespaces", `NAMESPACE="operator-system"`},
		},
		{
			name: "the operator namespace is one of several watch namespaces",
			flag: "from-flag", watch: "tenant-a,operator-system,tenant-b", variable: "operator-system",
			wantErr: []string{"--watch-namespaces", `NAMESPACE="operator-system"`},
		},
		{
			name: "the operator namespace is duplicated in watch namespaces",
			flag: "from-flag", watch: "operator-system,operator-system", variable: "operator-system",
			wantErr: []string{"--watch-namespaces", `NAMESPACE="operator-system"`},
		},
		{
			name: "the operator namespace is whitespace padded in watch namespaces",
			flag: "from-flag", watch: " tenant-a ,  operator-system\n , tenant-b ", variable: "operator-system",
			wantErr: []string{"--watch-namespaces", `NAMESPACE="operator-system"`},
		},
		{
			name: "all namespace problems are joined",
			flag: "operator-system", watch: "operator-system,Bad_Name", variable: "operator-system",
			wantErr: []string{"must differ", "--watch-namespaces"},
		},
		{
			name:     "missing operator namespace, missing admin flag and bad watch list are all reported",
			variable: "",
			flag:     "",
			watch:    "one,,two",
			wantErr: []string{
				"operator's own namespace is unknown",
				"the admin namespace is required",
				`--watch-namespaces gives "", which is not a namespace name`,
			},
		},
		{
			name: "an invalid operator namespace still refuses it in the watch list when given",
			flag: "from-flag", watch: "Admin", variable: "Admin",
			// Admin is itself an invalid label, so only --watch-namespaces' label
			// error fires; both problems name their flag.
			wantErr: []string{"NAMESPACE", "--watch-namespaces"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			getenv := func(name string) string {
				if name == namespaceVariable {
					return test.variable
				}
				t.Errorf("unexpected environment lookup %q; NAMESPACE only is read", name)
				return ""
			}

			got, err := resolveNamespaceScope(test.flag, test.watch, getenv)
			if len(test.wantErr) == 0 {
				if err != nil {
					t.Fatalf("error = %v, want none", err)
				}
				if got.OperatorNamespace != test.want.OperatorNamespace ||
					got.AdminNamespace != test.want.AdminNamespace ||
					!slices.Equal(got.WatchNamespaces, test.want.WatchNamespaces) {
					t.Errorf("got %+v, want %+v", got, test.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("got %+v, wanted an error", got)
			}
			for _, want := range test.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestResolveClusterID(t *testing.T) {
	tests := []struct {
		name    string
		flag    string
		want    string
		wantErr string
	}{
		{name: "unset means read kube-system", flag: "", want: ""},
		{name: "a uuid", flag: "11111111-2222-3333-4444-555555555555", want: "11111111-2222-3333-4444-555555555555"},
		{name: "trimmed", flag: "  my-cluster\n", want: "my-cluster"},
		{name: "case is preserved", flag: "AbC-123", want: "AbC-123"},
		{name: "36 characters is the limit", flag: strings.Repeat("a", 36), want: strings.Repeat("a", 36)},
		{name: "set but blank is not unset", flag: "   ", wantErr: "--cluster-id"},
		{name: "too long", flag: strings.Repeat("a", 37), wantErr: "36"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveClusterID(test.flag)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %v, want one mentioning %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v, want none", err)
			}
			if got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestNamespaceConfigCheckerAndHealthHandlers(t *testing.T) {
	_, configErr := resolveNamespaceScope("same", "", func(string) string { return "same" })
	if configErr == nil {
		t.Fatal("expected a namespace configuration error")
	}
	checker := namespaceConfigChecker(configErr)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := checker(req); err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("configChecker() = %v, want the namespace configuration error", err)
	}
	if err := namespaceConfigChecker(nil)(req); err != nil {
		t.Fatalf("namespaceConfigChecker(nil)() = %v, want nil", err)
	}

	// Serve the checks the way main registers them on the manager: each handler
	// sees the path relative to its mount point (/healthz or /readyz).
	healthzHandler := &healthz.Handler{Checks: map[string]healthz.Checker{
		"live": healthz.Ping, "config": checker,
	}}
	readyzHandler := &healthz.Handler{Checks: map[string]healthz.Checker{
		"ping": healthz.Ping, "config": checker,
	}}

	for _, probe := range []struct {
		name       string
		subPath    string
		handler    *healthz.Handler
		wantStatus int
	}{
		{name: "aggregated /healthz", subPath: "/", handler: healthzHandler, wantStatus: http.StatusInternalServerError},
		{name: "/healthz/config", subPath: "/config", handler: healthzHandler, wantStatus: http.StatusInternalServerError},
		{name: "/healthz/live", subPath: "/live", handler: healthzHandler, wantStatus: http.StatusOK},
		{name: "aggregated /readyz", subPath: "/", handler: readyzHandler, wantStatus: http.StatusInternalServerError},
		{name: "/readyz/ping", subPath: "/ping", handler: readyzHandler, wantStatus: http.StatusOK},
	} {
		recorder := httptest.NewRecorder()
		probe.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, probe.subPath, nil))
		if recorder.Code != probe.wantStatus {
			t.Errorf("%s: status = %d, want %d", probe.name, recorder.Code, probe.wantStatus)
		}
	}

	// With no configuration error every probe is healthy.
	healthyChecker := namespaceConfigChecker(nil)
	for _, handler := range []*healthz.Handler{
		{Checks: map[string]healthz.Checker{"live": healthz.Ping, "config": healthyChecker}},
		{Checks: map[string]healthz.Checker{"ping": healthz.Ping, "config": healthyChecker}},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
		if recorder.Code != http.StatusOK {
			t.Errorf("valid configuration aggregated probe: status = %d, want 200", recorder.Code)
		}
	}
}
