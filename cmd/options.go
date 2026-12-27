/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// namespaceVariable names the environment variable that carries the
	// operator's own namespace, set by the deployment.
	namespaceVariable = "NAMESPACE"
	// serviceAccountNamespaceFile is where a pod finds its own namespace.
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// parseWatchNamespaces reads the comma separated --watch-namespaces. No names,
// which is all namespaces, comes only from an empty value: an empty entry, as a
// trailing comma leaves, is an error rather than a wider scope.
func parseWatchNamespaces(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}

	var namespaces []string
	for _, namespace := range strings.Split(value, ",") {
		namespace = strings.TrimSpace(namespace)
		if problems := validation.IsDNS1123Label(namespace); len(problems) > 0 {
			return nil, fmt.Errorf("--watch-namespaces gives %q, which is not a namespace name: %s",
				namespace, strings.Join(problems, "; "))
		}
		if !slices.Contains(namespaces, namespace) {
			namespaces = append(namespaces, namespace)
		}
	}
	return namespaces, nil
}

// resolveAdminNamespace returns the central namespace for AdminConnections: the
// flag, else the operator's own namespace from the environment, else from its
// service account. A source that is empty is passed over; one that names no
// possible namespace is an error.
func resolveAdminNamespace(flagValue string, getenv func(string) string,
	readFile func(string) ([]byte, error)) (string, error) {

	sources := []struct {
		name string
		read func() (string, error)
	}{
		{"--admin-namespace", func() (string, error) { return flagValue, nil }},
		{"the " + namespaceVariable + " environment variable", func() (string, error) {
			return getenv(namespaceVariable), nil
		}},
		{serviceAccountNamespaceFile, func() (string, error) {
			content, err := readFile(serviceAccountNamespaceFile)
			if errors.Is(err, fs.ErrNotExist) {
				return "", nil
			}
			return string(content), err
		}},
	}

	for _, source := range sources {
		value, err := source.read()
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", source.name, err)
		}
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		if problems := validation.IsDNS1123Label(value); len(problems) > 0 {
			return "", fmt.Errorf("%s gives %q, which is not a namespace name: %s",
				source.name, value, strings.Join(problems, "; "))
		}
		return value, nil
	}

	return "", fmt.Errorf("the admin namespace is unknown: set --admin-namespace or the %s environment variable",
		namespaceVariable)
}
