package examples

// The operator running against the examples: which namespaces it serves, and
// that the namespaced install's bindings are enough for it.

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	controller "github.com/cuppett/mysql-dba-operator/internal/controller"
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/cuppett/mysql-dba-operator/test/render"
)

const (
	// leaderElectionID is the one cmd/main.go uses.
	leaderElectionID = "c5e62347.cuppett.dev"
	// examplesClusterID is the fixed cluster identity these managers use.
	examplesClusterID = "99999999-8888-7777-6666-555555555555"
	// unreached is the status message of a resource whose AdminConnection it
	// may use, but which cannot be connected to.
	unreached = "Failed to further reconcile against current admin connection."
)

// newManager is the operator's controllers, wired as cmd/main.go wires them.
func newManager(t *testing.T, as *rest.Config, admin, operatorNamespace string, options ctrl.Options) ctrl.Manager {
	t.Helper()
	skip := true
	options.Scheme = scheme
	options.Client = controller.ClientOptions()
	options.Metrics = metricsServer.Options{BindAddress: "0"}
	options.Controller.SkipNameValidation = &skip
	mgr, err := ctrl.NewManager(as, options)
	if err != nil {
		t.Fatal(err)
	}
	connections := map[types.UID]*orm.ConnectionDefinition{}
	for _, reconciler := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&controller.AdminConnectionReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			Connections: connections, OperatorNamespace: operatorNamespace, ClusterID: examplesClusterID},
		&controller.DatabaseReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			Connections: connections, AdminNamespace: admin, OperatorNamespace: operatorNamespace, ClusterID: examplesClusterID},
		&controller.DatabaseUserReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			Connections: connections, AdminNamespace: admin, OperatorNamespace: operatorNamespace, ClusterID: examplesClusterID},
		&controller.ConnectionReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			AdminNamespace: admin, OperatorNamespace: operatorNamespace},
		&controller.OwnershipGrantReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			Connections: connections, AdminNamespace: admin, OperatorNamespace: operatorNamespace,
			ClusterID: examplesClusterID},
	} {
		if err := reconciler.SetupWithManager(mgr); err != nil {
			t.Fatal(err)
		}
	}
	return mgr
}

// start runs the manager until stop, or the end of the test.
func start(t *testing.T, mgr ctrl.Manager) (stop func()) {
	t.Helper()
	running, cancel := context.WithCancel(ctx)
	finished := make(chan error, 1)
	go func() { finished <- mgr.Start(running) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-finished:
			if err != nil {
				t.Errorf("the manager: %v", err)
			}
		case <-time.After(waitFor):
			t.Error("the manager did not stop")
		}
	})
	t.Cleanup(stop)
	return stop
}

// copies creates the example's Database and DatabaseUser in the namespace,
// still referring to the central AdminConnection.
func copies(t *testing.T, namespace, name string) (*mysqlv2alpha1.Database, *mysqlv2alpha1.DatabaseUser) {
	t.Helper()
	database := sample(t, "Database", &mysqlv2alpha1.Database{})
	user := sample(t, "DatabaseUser", &mysqlv2alpha1.DatabaseUser{})
	database.Namespace, database.Name = namespace, name
	user.Namespace, user.Name = namespace, name
	return created(t, database), created(t, user)
}

func namespaceExists(t *testing.T, name string) {
	t.Helper()
	err := admin.Create(ctx, &v1.Namespace{Name: name})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

// waitForMessage waits for the status message of the object, reading it into
// the object.
func waitForMessage(t *testing.T, object client.Object, message func() string, want string) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Eventually(func(g gomega.Gomega) {
		g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(object), object)).To(gomega.Succeed())
		g.Expect(message()).To(gomega.Equal(want))
	}, waitFor, pollEvery).Should(gomega.Succeed())
}

func TestUnlistedNamespaceIsRefused(t *testing.T) {
	const unlisted = "tenant-unlisted"
	// The admin namespace is the one the installed manager is told.
	tenant, central := tenantNamespace(t), defaultManager.admin
	connection := centralConnection(t)
	if connection.AllowedNamespace(central, unlisted) {
		t.Fatalf("the example allows %s", unlisted)
	}
	namespaceExists(t, unlisted)

	start(t, newManager(t, adminConfig, central, defaultManager.namespace,
		ctrl.Options{Cache: controller.CacheOptions(central, defaultManager.namespace, nil)}))
	refusedDatabase, refusedUser := copies(t, unlisted, "unlisted")
	database, user := copies(t, tenant, "listed")

	// What each status must hold.
	refused := func(g gomega.Gomega, conditions []metav1.Condition) {
		condition := meta.FindStatusCondition(conditions, mysqlv2alpha1.DatabaseValid)
		g.Expect(condition).ToNot(gomega.BeNil())
		g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
		g.Expect(condition.Reason).To(gomega.Equal(mysqlv2alpha1.DatabaseReasonNamespaceNotPermitted))
	}
	g := gomega.NewWithT(t)
	g.Eventually(func(g gomega.Gomega) {
		g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(refusedDatabase), refusedDatabase)).To(gomega.Succeed())
		refused(g, refusedDatabase.Status.Conditions)
		g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(refusedUser), refusedUser)).To(gomega.Succeed())
		refused(g, refusedUser.Status.Conditions)
	}, waitFor, pollEvery).Should(gomega.Succeed())

	// The listed namespace gets as far as the server, which is not there.
	waitForMessage(t, database, func() string { return database.Status.Message }, unreached)
	waitForMessage(t, user, func() string { return user.Status.Message }, unreached)
	g.Expect(meta.FindStatusCondition(database.Status.Conditions, mysqlv2alpha1.DatabaseValid)).To(gomega.BeNil())
	g.Expect(meta.FindStatusCondition(user.Status.Conditions, mysqlv2alpha1.DatabaseUserValid)).To(gomega.BeNil())
}

// install is config/examples/namespaced-install: its bindings made in the
// cluster, its manager, and a configuration with the manager's identity.
type install struct {
	manager
	as *rest.Config
}

// installNamespaced creates the Namespaces, Roles, RoleBindings,
// ClusterRoles and ClusterRoleBindings of the namespaced install, so the
// operator's service account holds the leader election role, the ledger-key
// reader role, its own role, the grant controller's narrow ClusterRole and
// the cluster-identity read, and no more. The metrics endpoint, which needs
// a third ClusterRole, is not served here.
var installNamespaced = sync.OnceValues(func() (install, error) {
	var result install
	objects, err := render.Kustomize(filepath.Join("config", "examples", "namespaced-install"))
	if err != nil {
		return result, err
	}
	for _, object := range objects {
		switch object.GetKind() {
		case "Namespace", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding":
			// apply already created config/default's ClusterRoles.
			err = client.IgnoreAlreadyExists(admin.Create(ctx, object.DeepCopy()))
		}
		if err != nil {
			return result, err
		}
	}
	if result.manager, err = managerIn(objects); err != nil {
		return result, err
	}
	user, err := env.AddUser(envtest.User{Name: "system:serviceaccount:" + result.namespace + ":" + result.account},
		&rest.Config{QPS: 100, Burst: 200})
	if err != nil {
		return result, err
	}
	result.as = user.Config()
	return result, nil
})

// responses records what a manager asked of the API server, and the answers.
type responses struct {
	mu   sync.Mutex
	seen []response
}

type response struct {
	method, path string
	status       int
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func (r *responses) record(as *rest.Config) *rest.Config {
	as = rest.CopyConfig(as)
	as.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(request *http.Request) (*http.Response, error) {
			answer, err := next.RoundTrip(request)
			if answer != nil {
				r.mu.Lock()
				r.seen = append(r.seen, response{request.Method, request.URL.Path, answer.StatusCode})
				r.mu.Unlock()
			}
			return answer, err
		})
	})
	return as
}

func (r *responses) all() []response {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]response(nil), r.seen...)
}

func TestNamespacedInstallRunsTheOperator(t *testing.T) {
	installed, err := installNamespaced()
	if err != nil {
		t.Fatal(err)
	}
	if !installed.elect || len(installed.watched) == 0 {
		t.Fatalf("want leader election and watched namespaces: %+v", installed)
	}
	const unserved = "tenant-unserved"
	namespaceExists(t, unserved)

	// The bindings reach the admin namespace and the served ones, and no other.
	account, err := client.New(installed.as, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error { return account.List(ctx, &v1.SecretList{}, client.InNamespace(installed.admin)) })
	if err := account.List(ctx, &v1.SecretList{}); !apierrors.IsForbidden(err) {
		t.Errorf("listing Secrets everywhere: got %v, want Forbidden", err)
	}
	for _, namespace := range []string{unserved, installed.namespace} {
		if err := account.List(ctx, &v1.SecretList{}, client.InNamespace(namespace)); !apierrors.IsForbidden(err) {
			t.Errorf("listing Secrets in %s: got %v, want Forbidden", namespace, err)
		}
	}

	asked := &responses{}
	mgr := newManager(t, asked.record(installed.as), installed.admin, installed.namespace, ctrl.Options{
		Cache:          controller.CacheOptions(installed.admin, installed.namespace, installed.watched),
		LeaderElection: installed.elect,
		// In a pod it is the operator's own; here there is no namespace file
		// to take it from.
		LeaderElectionNamespace: installed.namespace,
		LeaderElectionID:        leaderElectionID,
	})
	stop := start(t, mgr)
	select {
	case <-mgr.Elected():
	case <-time.After(waitFor):
		t.Fatalf("not elected leader: %+v", asked.all())
	}

	g := gomega.NewWithT(t)
	var lease coordinationv1.Lease
	g.Expect(admin.Get(ctx, types.NamespacedName{Namespace: installed.namespace, Name: leaderElectionID}, &lease)).
		To(gomega.Succeed())
	g.Expect(lease.Spec.HolderIdentity).ToNot(gomega.BeNil())
	// The event saying so is recorded with the core events rule.
	g.Eventually(func(g gomega.Gomega) {
		var events v1.EventList
		g.Expect(admin.List(ctx, &events, client.InNamespace(installed.namespace))).To(gomega.Succeed())
		g.Expect(events.Items).To(gomega.ContainElement(gomega.HaveField("Reason", "LeaderElection")))
	}, waitFor, pollEvery).Should(gomega.Succeed())

	// Created first, so it has had at least as long when the other is served.
	ignored, _ := copies(t, unserved, "unserved")
	served, servedUser := copies(t, installed.watched[0], "served")
	waitForMessage(t, served, func() string { return served.Status.Message }, unreached)
	waitForMessage(t, servedUser, func() string { return servedUser.Status.Message }, unreached)
	g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(ignored), ignored)).To(gomega.Succeed())
	g.Expect(ignored.Status.Message).To(gomega.BeEmpty())

	stop()
	leases := 0
	configMaps := 0
	for _, made := range asked.all() {
		if made.status == http.StatusForbidden {
			t.Errorf("refused: %s %s", made.method, made.path)
		}
		if strings.Contains(made.path, "/configmaps") {
			if made.status != http.StatusOK {
				t.Errorf("ConfigMap request not served: %s %s -> %d", made.method, made.path, made.status)
			}
			configMaps++
			continue
		}
		if strings.Contains(made.path, "/leases") {
			leases++
		}
	}
	if leases == 0 {
		t.Error("no request for a Lease was seen")
	}
	if configMaps == 0 {
		t.Error("no request for a ConfigMap was seen: the namespaced bindings do not cover ConfigMap watches")
	}
}

// A watched namespace without its RoleBinding keeps the operator from
// starting, which is why the binding comes first.
func TestNamespacedInstallNeedsEveryBinding(t *testing.T) {
	installed, err := installNamespaced()
	if err != nil {
		t.Fatal(err)
	}
	const unbound = "tenant-unbound"
	namespaceExists(t, unbound)

	watched := append([]string{unbound}, installed.watched...)
	mgr := newManager(t, installed.as, installed.admin, installed.namespace, ctrl.Options{
		Cache:      controller.CacheOptions(installed.admin, installed.namespace, watched),
		Controller: config.Controller{CacheSyncTimeout: 5 * time.Second},
	})
	running, cancel := context.WithTimeout(ctx, waitFor)
	defer cancel()
	if err := mgr.Start(running); err == nil {
		t.Error("the manager ran without a binding in a watched namespace")
	}
}

// sameSet reports whether two string slices hold the same values, in any
// order.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, value := range a {
		if !slices.Contains(b, value) {
			return false
		}
	}
	return true
}

// hasRule reports whether rules contain a rule for exactly the given
// apiGroups, resources, verbs and resourceNames (an empty resourceNames
// means unscoped).
func hasRule(rules []rbacv1.PolicyRule, apiGroups, resources, verbs, resourceNames []string) bool {
	for _, rule := range rules {
		if sameSet(rule.APIGroups, apiGroups) &&
			sameSet(rule.Resources, resources) &&
			sameSet(rule.Verbs, verbs) &&
			sameSet(rule.ResourceNames, resourceNames) {
			return true
		}
	}
	return false
}

// The rendered namespaced install grants exactly what the manager needs at
// startup and for its grant controller: the ledger-key reader Role reads the
// two key Secrets by name, creates them on first start, and updates only
// the verifiers Secret; the grant controller's ClusterRole covers
// OwnershipGrants and its status and nothing else, with a Role in the
// default namespace for its Events; and the cluster-identity ClusterRole
// reads only the kube-system namespace.
func TestNamespacedInstallRBACCoversTheManager(t *testing.T) {
	objects, err := render.Kustomize(filepath.Join("config", "examples", "namespaced-install"))
	if err != nil {
		t.Fatal(err)
	}
	find := func(kind, name string) unstructured.Unstructured {
		for _, object := range objects {
			if object.GetKind() == kind && object.GetName() == name {
				return object
			}
		}
		t.Fatalf("the rendered install has no %s %s", kind, name)
		return unstructured.Unstructured{}
	}

	var reader rbacv1.Role
	if err := render.Into(find("Role", "mysql-dba-operator-ledger-key-reader"), &reader); err != nil {
		t.Fatal(err)
	}
	if !hasRule(reader.Rules, []string{""}, []string{"secrets"}, []string{"get"},
		[]string{"mysql-dba-operator-ledger-key", "mysql-dba-operator-ledger-verifiers"}) {
		t.Error("ledger-key reader Role does not grant get on the two key Secrets by name")
	}
	if !hasRule(reader.Rules, []string{""}, []string{"secrets"}, []string{"create"}, nil) {
		t.Error("ledger-key reader Role does not grant create on Secrets for first start")
	}
	if !hasRule(reader.Rules, []string{""}, []string{"secrets"}, []string{"update"},
		[]string{"mysql-dba-operator-ledger-verifiers"}) {
		t.Error("ledger-key reader Role does not grant update on the verifiers Secret only")
	}
	find("RoleBinding", "mysql-dba-operator-ledger-key-reader")

	var grants rbacv1.ClusterRole
	if err := render.Into(find("ClusterRole", "mysql-dba-operator-grant-controller"), &grants); err != nil {
		t.Fatal(err)
	}
	if len(grants.Rules) != 2 {
		t.Errorf("grant controller ClusterRole has %d rules, want 2", len(grants.Rules))
	}
	if !hasRule(grants.Rules, []string{"mysql.apps.cuppett.dev"}, []string{"ownershipgrants"},
		[]string{"get", "list", "watch"}, nil) {
		t.Error("grant controller ClusterRole does not grant get/list/watch on ownershipgrants")
	}
	if !hasRule(grants.Rules, []string{"mysql.apps.cuppett.dev"}, []string{"ownershipgrants/status"},
		[]string{"update"}, nil) {
		t.Error("grant controller ClusterRole does not grant update on ownershipgrants/status")
	}
	find("ClusterRoleBinding", "mysql-dba-operator-grant-controller")

	// The grant controller's Events land in the default namespace, so a
	// Role there grants create and patch on events, both groups.
	var grantEvents rbacv1.Role
	if err := render.Into(find("Role", "mysql-dba-operator-grant-events"), &grantEvents); err != nil {
		t.Fatal(err)
	}
	if grantEvents.GetNamespace() != "default" {
		t.Errorf("grant-events Role is in %q, want default", grantEvents.GetNamespace())
	}
	for _, group := range []string{"", "events.k8s.io"} {
		if !hasRule(grantEvents.Rules, []string{group}, []string{"events"}, []string{"create", "patch"}, nil) {
			t.Errorf("grant-events Role does not grant create/patch on events in group %q", group)
		}
	}
	find("RoleBinding", "mysql-dba-operator-grant-events")

	var identity rbacv1.ClusterRole
	if err := render.Into(find("ClusterRole", "mysql-dba-operator-cluster-identity"), &identity); err != nil {
		t.Fatal(err)
	}
	if len(identity.Rules) != 1 {
		t.Errorf("cluster-identity ClusterRole has %d rules, want 1", len(identity.Rules))
	}
	if !hasRule(identity.Rules, []string{""}, []string{"namespaces"}, []string{"get"}, []string{"kube-system"}) {
		t.Error("cluster-identity ClusterRole does not grant get on kube-system only")
	}
	find("ClusterRoleBinding", "mysql-dba-operator-cluster-identity")
}

// ensureLedgerKeys (cmd) gets the two ledger-key Secrets by name, creates
// them on first start and updates the verifiers Secret. As the operator's
// service account under the example's bindings, those operations must not
// be refused.
func TestNamespacedInstallLedgerKeyBootstrapAllowed(t *testing.T) {
	installed, err := installNamespaced()
	if err != nil {
		t.Fatal(err)
	}
	account, err := client.New(installed.as, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	deleteAsAdmin := func(name string) {
		secret := &v1.Secret{}
		secret.Namespace, secret.Name = installed.namespace, name
		_ = client.IgnoreNotFound(admin.Delete(ctx, secret))
	}
	t.Cleanup(func() {
		deleteAsAdmin("mysql-dba-operator-ledger-key")
		deleteAsAdmin("mysql-dba-operator-ledger-verifiers")
	})

	key := types.NamespacedName{Namespace: installed.namespace, Name: "mysql-dba-operator-ledger-key"}
	var missing v1.Secret
	if err := account.Get(ctx, key, &missing); !apierrors.IsNotFound(err) {
		t.Errorf("getting the ledger key Secret as the operator: got %v, want NotFound", err)
	}
	secret := &v1.Secret{Type: v1.SecretTypeOpaque,
		Data: map[string][]byte{"key.pem": []byte("key"), "pub.pem": []byte("pub")}}
	secret.Namespace, secret.Name = key.Namespace, key.Name
	if err := account.Create(ctx, secret); err != nil {
		t.Fatalf("creating the ledger key Secret as the operator: %v", err)
	}
	verifiers := &v1.Secret{Type: v1.SecretTypeOpaque,
		Data: map[string][]byte{"0123456789abcdef.pem": []byte("current")}}
	verifiers.Namespace, verifiers.Name = installed.namespace, "mysql-dba-operator-ledger-verifiers"
	if err := account.Create(ctx, verifiers); err != nil {
		t.Fatalf("creating the verifiers Secret as the operator: %v", err)
	}
	verifiers.Data["fedcba9876543210.pem"] = []byte("predecessor")
	if err := account.Update(ctx, verifiers); err != nil {
		t.Fatalf("updating the verifiers Secret as the operator: %v", err)
	}
}

// The CRD caps status.rows at 256 items: a status write over the cap is
// rejected, which is why the grant reconciler truncates the list and
// carries the total in the message instead.
func TestOwnershipGrantStatusRowsCappedByTheCRD(t *testing.T) {
	grant := &mysqlv2alpha1.OwnershipGrant{Spec: mysqlv2alpha1.OwnershipGrantSpec{
		ServerRef: mysqlv2alpha1.AdminConnectionRef{Namespace: "mysql-dba-operator-admin", Name: "db1"},
		Namespace: "tenant-a", Resource: mysqlv2alpha1.GrantResourceDatabase,
		Name: "capped_db", Action: mysqlv2alpha1.GrantActionAdopt,
	}}
	grant.Name = "capped-rows"
	if err := admin.Create(ctx, grant); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Delete(ctx, grant) }()
	grant.Status.Rows = make([]string, 257)
	for i := range grant.Status.Rows {
		grant.Status.Rows[i] = "row"
	}
	err := admin.Status().Update(ctx, grant)
	if err == nil {
		t.Fatal("status with 257 rows accepted, want the CRD MaxItems to reject it")
	}
	if !strings.Contains(err.Error(), "rows") {
		t.Errorf("rejection %v does not name status.rows", err)
	}
}

// The example's bindings name roles which exist.
func TestExampleBindingsNameRoles(t *testing.T) {
	for _, object := range shared {
		if object.GetKind() != "RoleBinding" && object.GetKind() != "ClusterRoleBinding" {
			continue
		}
		var binding rbacv1.RoleBinding
		if err := render.Into(object, &binding); err != nil {
			t.Fatal(err)
		}
		var role client.Object = &rbacv1.ClusterRole{}
		name := types.NamespacedName{Name: binding.RoleRef.Name}
		if binding.RoleRef.Kind == "Role" {
			role, name.Namespace = &rbacv1.Role{}, object.GetNamespace()
		}
		if err := admin.Get(ctx, name, role); err != nil {
			t.Errorf("%s %s: %v", object.GetKind(), object.GetName(), err)
		}
	}
}
