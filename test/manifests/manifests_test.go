// Package manifests checks what the deployment manifests say once rendered.
package manifests

import (
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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
