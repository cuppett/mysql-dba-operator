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

package controller

// How the manager reads the API. Secrets are never cached whole: each one is
// read from the API server when it is needed, and the watch on them carries
// metadata only, so no password is held between reconciles. ConfigMaps are
// watched by metadata only as well, and read by name when an endpoint is
// resolved, so the read always sees the current data.

import (
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClientOptions makes the manager's client read Secrets and ConfigMaps from the
// API server. Both are watched by metadata only, so a typed read of either must
// go to the API server rather than the cache.
func ClientOptions() client.Options {
	return client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&v1.Secret{}, &v1.ConfigMap{}}}}
}

// CacheOptions is what the manager's cache is built with. In watch-all mode
// (empty watchNamespaces) it covers every namespace except operatorNamespace; in
// scoped mode it covers watchNamespaces and adminNamespace. The operator
// namespace is never watched or cached in either mode. Validation in cmd rejects
// a watchNamespaces entry naming operatorNamespace rather than dropping it here.
func CacheOptions(adminNamespace, operatorNamespace string, watchNamespaces []string) cache.Options {
	options := cache.Options{
		// A read of something nothing watches fails, rather than starting to
		// cache every object of its kind.
		ReaderFailOnMissingInformer: true,
		ByObject: map[client.Object]cache.ByObject{
			&v1.Secret{}: {Transform: stripSecretMetadata},
		},
	}
	if len(watchNamespaces) > 0 {
		options.DefaultNamespaces = map[string]cache.Config{}
		for _, namespace := range append([]string{adminNamespace}, watchNamespaces...) {
			// An empty name would mean every namespace.
			if namespace != "" {
				options.DefaultNamespaces[namespace] = cache.Config{}
			}
		}
		return options
	}
	// An empty DefaultNamespaces means every namespace. Adding the operator
	// namespace beside cache.AllNamespaces makes the all-namespace informers
	// filter with metadata.namespace!=<operator>, and gives the operator
	// namespace its own informer whose label selector matches nothing.
	if operatorNamespace != "" {
		options.DefaultNamespaces = map[string]cache.Config{
			cache.AllNamespaces: {},
			operatorNamespace:   {LabelSelector: neverMatchSelector()},
		}
	}
	return options
}

// neverMatchSelector is a label selector no object can match. labels.Nothing()
// is not usable for this: its String() is "", so the cache's Selector.ApplyToList
// sends an empty labelSelector and the API server returns everything in the
// namespace. A contradictory pair of requirements serializes to a non-empty
// query that the API server evaluates to no objects.
func neverMatchSelector() labels.Selector {
	selector, err := labels.Parse("mysql.apps.cuppett.dev/never=excluded,mysql.apps.cuppett.dev/never!=excluded")
	if err != nil {
		panic(fmt.Sprintf("invalid never-match selector: %v", err))
	}
	return selector
}

// stripSecretMetadata removes what can repeat a Secret's contents before it is
// cached: `kubectl apply` records the whole object, data included, in an
// annotation. Name, namespace, UID and resourceVersion stay.
func stripSecretMetadata(in any) (any, error) {
	if object, err := meta.Accessor(in); err == nil {
		object.SetAnnotations(nil)
		object.SetLabels(nil)
		object.SetManagedFields(nil)
	}
	return in, nil
}
