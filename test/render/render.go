// Package render builds this repository's manifests for the tests that read them.
package render

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// Root is the repository, as seen from a test package two directories down.
var Root = filepath.Join("..", "..")

// Kustomize builds a directory of the repository with the kustomize binary
// `make test` installs.
func Kustomize(directory string) ([]unstructured.Unstructured, error) {
	kustomize := os.Getenv("KUSTOMIZE")
	if kustomize == "" {
		kustomize = filepath.Join(Root, "bin", "kustomize")
	}
	if _, err := os.Stat(kustomize); err != nil {
		return nil, fmt.Errorf("kustomize is needed (make kustomize): %w", err)
	}
	if err := openManifests(); err != nil {
		return nil, err
	}
	var out, problems bytes.Buffer
	command := exec.Command(kustomize, "build", filepath.Join(Root, directory))
	command.Stdout, command.Stderr = &out, &problems
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("kustomize build %s: %w\n%s", directory, err, problems.String())
	}
	return Documents(out.Bytes())
}

// openManifests opens every file under config. `go test` reuses an earlier
// result while what the test process itself read is unchanged, and it does not
// see what kustomize reads.
func openManifests() error {
	return filepath.WalkDir(filepath.Join(Root, "config"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		return file.Close()
	})
}

// Documents splits a YAML stream into its objects.
func Documents(stream []byte) ([]unstructured.Unstructured, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(stream), 4096)
	var objects []unstructured.Unstructured
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, err
		}
		if object.Object != nil {
			objects = append(objects, object)
		}
	}
}

// Into converts an object to its Go type.
func Into(object unstructured.Unstructured, into any) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, into)
}
