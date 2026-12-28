// Package examples applies the manifests under config/examples to an API
// server, and checks what each of their users can do and how the operator
// treats them. There is no database server: the examples' host does not
// resolve, so nothing is ever connected to.
package examples

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/test/render"
)

const (
	// The names config/default gives the roles.
	adminConnectionEditorRole = "mysql-dba-operator-adminconnection-editor-role"
	appTeamRole               = "mysql-dba-operator-app-team-role"
	viewerRole                = "mysql-dba-operator-viewer-role"

	waitFor   = time.Minute
	pollEvery = 100 * time.Millisecond
)

var (
	ctx    = context.Background()
	scheme = runtime.NewScheme()
	env    *envtest.Environment
	// admin is a cluster administrator, and adminConfig its configuration.
	admin       client.WithWatch
	adminConfig *rest.Config
	// shared is what config/examples/shared-cluster adds to config/default,
	// rendered.
	shared []unstructured.Unstructured
	// sharedManager is the operator as that example runs it.
	sharedManager manager
)

// manager is the operator as a rendered Deployment runs it.
type manager struct {
	// namespace is the operator's own.
	namespace string
	// admin is the admin namespace: --admin-namespace, or without it the
	// operator's own.
	admin   string
	account string
	watched []string
	elect   bool
}

// managerIn reads what the Deployment among the objects tells the operator.
func managerIn(objects []unstructured.Unstructured) (manager, error) {
	for _, object := range objects {
		if object.GetKind() != "Deployment" {
			continue
		}
		var deployment appsv1.Deployment
		if err := render.Into(object, &deployment); err != nil {
			return manager{}, err
		}
		pod := deployment.Spec.Template.Spec
		result := manager{namespace: deployment.Namespace, admin: deployment.Namespace, account: pod.ServiceAccountName}
		for _, arg := range pod.Containers[0].Args {
			if value, found := strings.CutPrefix(arg, "--admin-namespace="); found {
				result.admin = value
			}
			if value, found := strings.CutPrefix(arg, "--watch-namespaces="); found {
				result.watched = strings.Split(value, ",")
			}
			result.elect = result.elect || arg == "--leader-elect"
		}
		return result, nil
	}
	return manager{}, errors.New("there is no Deployment")
}

func TestMain(m *testing.M) {
	ctrl.SetLogger(logr.Discard())
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(mysqlv2alpha1.AddToScheme(scheme))
	os.Exit(run(m))
}

func run(m *testing.M) (code int) {
	env = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(render.Root, "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	var err error
	if adminConfig, err = env.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "starting the API server:", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "stopping the API server:", err)
			code = 1
		}
	}()
	if err := apply(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// apply creates what the shared-cluster example leaves in a cluster, except the
// tenant's Database and DatabaseUser, which the specs create. Of the install
// the example includes, only the namespace and the ClusterRoles are needed, so
// that nothing is bound but what the example itself binds.
func apply() error {
	var err error
	if admin, err = client.NewWithWatch(adminConfig, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	installed, err := render.Kustomize(filepath.Join("config", "default"))
	if err != nil {
		return err
	}
	example, err := render.Kustomize(filepath.Join("config", "examples", "shared-cluster"))
	if err != nil {
		return err
	}
	if sharedManager, err = managerIn(example); err != nil {
		return err
	}

	var objects []unstructured.Unstructured
	included := map[string]bool{}
	for _, object := range installed {
		included[identity(object)] = true
		if kind := object.GetKind(); kind == "Namespace" || kind == "ClusterRole" {
			objects = append(objects, object)
		}
	}
	for _, object := range example {
		if !included[identity(object)] {
			shared = append(shared, object)
		}
	}
	for _, object := range shared {
		if kind := object.GetKind(); kind != "Database" && kind != "DatabaseUser" {
			objects = append(objects, object)
		}
	}
	// Namespaces first, so the rest have somewhere to go.
	slices.SortStableFunc(objects, func(a, b unstructured.Unstructured) int {
		first := func(object unstructured.Unstructured) int {
			if object.GetKind() == "Namespace" {
				return 0
			}
			return 1
		}
		return first(a) - first(b)
	})

	// Strict, so that a misspelled field in an example is an error.
	strict := client.WithFieldValidation(admin, metav1.FieldValidationStrict)
	for _, object := range objects {
		if err := strict.Create(ctx, object.DeepCopy()); err != nil {
			return fmt.Errorf("creating %s %s: %w", object.GetKind(), object.GetName(), err)
		}
	}
	return nil
}

func identity(object unstructured.Unstructured) string {
	return object.GetKind() + " " + object.GetNamespace() + "/" + object.GetName()
}

// sample reads the example's one object of the kind into the given object.
func sample[T client.Object](t *testing.T, kind string, into T) T {
	t.Helper()
	var found []unstructured.Unstructured
	for _, object := range shared {
		if object.GetKind() == kind {
			found = append(found, object)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the example has %d of %s, want 1", len(found), kind)
	}
	if err := render.Into(found[0], into); err != nil {
		t.Fatal(err)
	}
	return into
}

// adminNamespace is where the example keeps its AdminConnection.
func adminNamespace(t *testing.T) string {
	t.Helper()
	return sample(t, "AdminConnection", &mysqlv2alpha1.AdminConnection{}).Namespace
}

// tenantNamespace is where the example's tenant works.
func tenantNamespace(t *testing.T) string {
	t.Helper()
	return sample(t, "Database", &mysqlv2alpha1.Database{}).Namespace
}

// groupBoundTo is the group the example binds to the role in the namespace.
func groupBoundTo(t *testing.T, role, namespace string) string {
	t.Helper()
	for _, object := range shared {
		if object.GetKind() != "RoleBinding" || object.GetNamespace() != namespace {
			continue
		}
		var binding rbacv1.RoleBinding
		if err := render.Into(object, &binding); err != nil {
			t.Fatal(err)
		}
		if binding.RoleRef.Name == role && len(binding.Subjects) == 1 && binding.Subjects[0].Kind == rbacv1.GroupKind {
			return binding.Subjects[0].Name
		}
	}
	t.Fatalf("the example binds no group to %s in %s", role, namespace)
	return ""
}

// userClient is a client which may do only what the user's bindings allow.
func userClient(t *testing.T, name string, groups ...string) client.WithWatch {
	t.Helper()
	user, err := env.AddUser(envtest.User{Name: name, Groups: groups}, &rest.Config{QPS: 100, Burst: 200})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.NewWithWatch(user.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// eventually waits for the request to succeed.
func eventually(t *testing.T, request func() error) {
	t.Helper()
	gomega.NewWithT(t).Eventually(request, waitFor, pollEvery).Should(gomega.Succeed())
}

// created creates the object as the administrator, for the length of the test.
func created[T client.Object](t *testing.T, object T) T {
	t.Helper()
	if err := admin.Create(ctx, object); err != nil {
		t.Fatalf("creating %T %s/%s: %v", object, object.GetNamespace(), object.GetName(), err)
	}
	t.Cleanup(func() {
		if err := client.IgnoreNotFound(admin.Delete(ctx, object)); err != nil {
			t.Error(err)
		}
	})
	return object
}
