// Package manifests checks what the deployment manifests say once rendered.
package manifests

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	manifest "github.com/cuppett/mysql-dba-operator/test/render"
)

var root = manifest.Root

// render builds a kustomize directory.
func render(t *testing.T, directory string) []unstructured.Unstructured {
	t.Helper()
	objects, err := manifest.Kustomize(directory)
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

// documents splits a YAML stream into its objects.
func documents(t *testing.T, stream []byte) []unstructured.Unstructured {
	t.Helper()
	objects, err := manifest.Documents(stream)
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

func convert(t *testing.T, object unstructured.Unstructured, into any) {
	t.Helper()
	if err := manifest.Into(object, into); err != nil {
		t.Fatal(err)
	}
}

// defaultAdminNamespace is where the default install keeps central
// AdminConnections, apart from the operator's own namespace.
const defaultAdminNamespace = "mysql-dba-operator-admin"

func TestDefaultDeploymentCreatesTheAdminNamespace(t *testing.T) {
	var namespaces []string
	for _, object := range render(t, filepath.Join("config", "default")) {
		if object.GetKind() == "Namespace" {
			namespaces = append(namespaces, object.GetName())
		}
	}
	slices.Sort(namespaces)
	// The names exactly, as kustomize's namespace and namePrefix change names.
	if want := []string{defaultAdminNamespace, "mysql-dba-operator-system"}; !slices.Equal(namespaces, want) {
		t.Errorf("config/default creates the namespaces %q, want %q", namespaces, want)
	}
}

func TestDefaultDeploymentNamesTheAdminNamespace(t *testing.T) {
	manager := deployment(t, filepath.Join("config", "default"))
	var named []string
	for _, arg := range manager.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--admin-namespace") {
			named = append(named, arg)
		}
	}
	if want := []string{"--admin-namespace=" + defaultAdminNamespace}; !slices.Equal(named, want) {
		t.Errorf("the manager is told %q, want %q", named, want)
	}
	if manager.Namespace == defaultAdminNamespace {
		t.Errorf("the operator runs in the admin namespace, %s", manager.Namespace)
	}
}

func TestMetricsServiceSelectsTheManager(t *testing.T) {
	directory := filepath.Join("config", "default")
	manager := deployment(t, directory)
	var services []v1.Service
	for _, object := range render(t, directory) {
		if object.GetKind() == "Service" && strings.HasSuffix(object.GetName(), "metrics-service") {
			var service v1.Service
			convert(t, object, &service)
			services = append(services, service)
		}
	}
	if len(services) != 1 {
		t.Fatalf("found %d metrics Services", len(services))
	}

	service := services[0]
	selector := labels.SelectorFromSet(service.Spec.Selector)
	pod := labels.Set(manager.Spec.Template.Labels)
	if service.Namespace != manager.Namespace || selector.Empty() || !selector.Matches(pod) {
		t.Errorf("the Service %s/%s selects %q; the manager's pod in %s is labelled %q",
			service.Namespace, service.Name, selector, manager.Namespace, pod)
	}
}

func TestDefaultDeploymentPassesItsNamespace(t *testing.T) {
	var managers []v1.Container
	for _, object := range render(t, filepath.Join("config", "default")) {
		if object.GetKind() != "Deployment" {
			continue
		}
		var deployment appsv1.Deployment
		convert(t, object, &deployment)
		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.Name == "manager" {
				managers = append(managers, container)
			}
		}
	}
	if len(managers) != 1 {
		t.Fatalf("found %d manager containers", len(managers))
	}

	for _, variable := range managers[0].Env {
		if variable.Name != "NAMESPACE" {
			continue
		}
		if variable.ValueFrom == nil || variable.ValueFrom.FieldRef == nil ||
			variable.ValueFrom.FieldRef.FieldPath != "metadata.namespace" {
			t.Fatalf("NAMESPACE is not the pod's namespace: %+v", variable)
		}
		return
	}
	t.Fatal("the manager is not given NAMESPACE")
}

func TestProbesKeepLivenessSeparateFromReadiness(t *testing.T) {
	directories := [][]string{
		{"config", "manager"},
		{"config", "default"},
		{"config", "examples", "namespaced-install"},
	}
	for _, parts := range directories {
		directory := filepath.Join(parts...)
		manager := deployment(t, directory)
		container := manager.Spec.Template.Spec.Containers[0]
		if container.LivenessProbe == nil || container.LivenessProbe.HTTPGet == nil {
			t.Fatalf("%s: manager has no HTTP liveness probe", directory)
		}
		// /healthz includes the config check and fails on a namespace
		// configuration error; liveness must stay on ping-only /healthz/live.
		if got, want := container.LivenessProbe.HTTPGet.Path, "/healthz/live"; got != want {
			t.Errorf("%s: liveness probe path is %q, want %q", directory, got, want)
		}
		if container.ReadinessProbe == nil || container.ReadinessProbe.HTTPGet == nil {
			t.Fatalf("%s: manager has no HTTP readiness probe", directory)
		}
		if got, want := container.ReadinessProbe.HTTPGet.Path, "/readyz"; got != want {
			t.Errorf("%s: readiness probe path is %q, want %q", directory, got, want)
		}
	}
}
