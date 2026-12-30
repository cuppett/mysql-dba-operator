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
	"net/http"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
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
	for namespace := range strings.SplitSeq(value, ",") {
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

// resolveOperatorNamespace returns the operator's own namespace. It comes only
// from the NAMESPACE variable the deployment sets through the Downward API,
// never from the service account namespace file.
func resolveOperatorNamespace(getenv func(string) string) (string, error) {
	ownNamespace := strings.TrimSpace(getenv(namespaceVariable))
	if ownNamespace == "" {
		return "", fmt.Errorf("the operator's own namespace is unknown: set %s through the Downward API",
			namespaceVariable)
	}
	if problems := validation.IsDNS1123Label(ownNamespace); len(problems) > 0 {
		return "", fmt.Errorf("the %s environment variable gives %q, which is not a namespace name: %s",
			namespaceVariable, ownNamespace, strings.Join(problems, "; "))
	}
	return ownNamespace, nil
}

// resolveAdminNamespace checks --admin-namespace against the operator's own
// namespace. Both are required and must differ; an unknown operator namespace is
// reported by resolveOperatorNamespace rather than twice here.
func resolveAdminNamespace(flagValue string, operatorNamespace string) (string, error) {
	adminNamespace := strings.TrimSpace(flagValue)
	if adminNamespace == "" {
		return "", fmt.Errorf("the admin namespace is required: set --admin-namespace")
	}
	if problems := validation.IsDNS1123Label(adminNamespace); len(problems) > 0 {
		return "", fmt.Errorf("--admin-namespace gives %q, which is not a namespace name: %s",
			adminNamespace, strings.Join(problems, "; "))
	}
	if operatorNamespace != "" && adminNamespace == operatorNamespace {
		return "", fmt.Errorf("--admin-namespace %q names the operator's own namespace %s=%q: they must differ",
			adminNamespace, namespaceVariable, operatorNamespace)
	}
	return adminNamespace, nil
}

// namespaceScope is the validated namespace configuration the operator runs
// with. OperatorNamespace is excluded from every mode; AdminNamespace is where
// central AdminConnections are shared from; WatchNamespaces is
// --watch-namespaces, empty meaning all namespaces.
type namespaceScope struct {
	OperatorNamespace string
	AdminNamespace    string
	WatchNamespaces   []string
}

// resolveNamespaceScope validates all namespace settings together and joins
// their errors, so a misconfigured operator logs every problem at once rather
// than one per restart. When err is non-nil nothing in scope is safe to run with.
func resolveNamespaceScope(adminFlag, watchFlag string, getenv func(string) string) (namespaceScope, error) {
	var problems []error

	operatorNamespace, operatorErr := resolveOperatorNamespace(getenv)
	if operatorErr != nil {
		problems = append(problems, operatorErr)
	}

	adminNamespace, adminErr := resolveAdminNamespace(adminFlag, operatorNamespace)
	if adminErr != nil {
		problems = append(problems, adminErr)
	}

	watchNamespaces, watchErr := parseWatchNamespaces(watchFlag)
	if watchErr != nil {
		problems = append(problems, watchErr)
	} else if operatorNamespace != "" && slices.Contains(watchNamespaces, operatorNamespace) {
		// Never drop it and carry on: a list naming the operator's own namespace
		// would either watch it or fail cache sync on its limited RBAC.
		problems = append(problems, fmt.Errorf(
			"--watch-namespaces must not name the operator's own namespace %s=%q",
			namespaceVariable, operatorNamespace))
	}

	if err := errors.Join(problems...); err != nil {
		return namespaceScope{}, err
	}
	return namespaceScope{
		OperatorNamespace: operatorNamespace,
		AdminNamespace:    adminNamespace,
		WatchNamespaces:   watchNamespaces,
	}, nil
}

// namespaceConfigChecker reports the namespace configuration error to health
// and readiness probes, and nil when the configuration is valid.
func namespaceConfigChecker(configErr error) healthz.Checker {
	return func(*http.Request) error { return configErr }
}

// resolveClusterID validates --cluster-id. An unset flag (empty) means the
// identity is read from the kube-system namespace at startup instead. A value
// that is set must be non-empty once trimmed and at most 36 characters — the
// size of the ledger's cluster_id column; a UUID is typical.
func resolveClusterID(flagValue string) (string, error) {
	if flagValue == "" {
		return "", nil
	}
	clusterID := strings.TrimSpace(flagValue)
	if clusterID == "" {
		return "", fmt.Errorf("--cluster-id is set but empty")
	}
	if len(clusterID) > 36 {
		return "", fmt.Errorf("--cluster-id gives %q, which is longer than 36 characters", clusterID)
	}
	return clusterID, nil
}
