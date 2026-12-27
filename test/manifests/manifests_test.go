// Package manifests checks what the deployment manifests say once rendered.
package manifests

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

var root = filepath.Join("..", "..")

// render builds a kustomize directory with the kustomize binary `make test`
// installs.
func render(t *testing.T, directory string) []unstructured.Unstructured {
	t.Helper()
	kustomize := os.Getenv("KUSTOMIZE")
	if kustomize == "" {
		kustomize = filepath.Join(root, "bin", "kustomize")
	}
	if _, err := os.Stat(kustomize); err != nil {
		t.Fatalf("kustomize is needed (make kustomize): %v", err)
	}
	var out, problems bytes.Buffer
	command := exec.Command(kustomize, "build", filepath.Join(root, directory))
	command.Stdout, command.Stderr = &out, &problems
	if err := command.Run(); err != nil {
		t.Fatalf("kustomize build %s: %v\n%s", directory, err, problems.String())
	}
	return documents(t, out.Bytes())
}

// documents splits a YAML stream into its objects.
func documents(t *testing.T, stream []byte) []unstructured.Unstructured {
	t.Helper()
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(stream), 4096)
	var objects []unstructured.Unstructured
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			return objects
		}
		if err != nil {
			t.Fatal(err)
		}
		if object.Object != nil {
			objects = append(objects, object)
		}
	}
}

func convert(t *testing.T, object unstructured.Unstructured, into any) {
	t.Helper()
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, into); err != nil {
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
