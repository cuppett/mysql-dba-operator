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
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// namespaceVariable names the environment variable that carries the
	// operator's own namespace, set by the deployment through the Downward API.
	namespaceVariable = "NAMESPACE"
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

// resolveAdminNamespace returns the central namespace for AdminConnections. The
// admin namespace comes only from --admin-namespace, and the operator's own
// namespace only from the NAMESPACE variable the deployment sets through the
// Downward API. Both are required and must differ.
func resolveAdminNamespace(flagValue string, getenv func(string) string) (string, error) {
	adminNamespace := strings.TrimSpace(flagValue)
	if adminNamespace == "" {
		return "", fmt.Errorf("the admin namespace is required: set --admin-namespace")
	}
	if problems := validation.IsDNS1123Label(adminNamespace); len(problems) > 0 {
		return "", fmt.Errorf("--admin-namespace gives %q, which is not a namespace name: %s",
			adminNamespace, strings.Join(problems, "; "))
	}

	ownNamespace := strings.TrimSpace(getenv(namespaceVariable))
	if ownNamespace == "" {
		return "", fmt.Errorf("the operator's own namespace is unknown: set %s through the Downward API",
			namespaceVariable)
	}
	if problems := validation.IsDNS1123Label(ownNamespace); len(problems) > 0 {
		return "", fmt.Errorf("the %s environment variable gives %q, which is not a namespace name: %s",
			namespaceVariable, ownNamespace, strings.Join(problems, "; "))
	}

	if adminNamespace == ownNamespace {
		return "", fmt.Errorf("--admin-namespace %q names the operator's own namespace %s=%q: they must differ",
			adminNamespace, namespaceVariable, ownNamespace)
	}
	return adminNamespace, nil
}
