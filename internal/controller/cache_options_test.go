package controller

import (
	"slices"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func TestCacheOptionsNamespaceScopes(t *testing.T) {
	t.Run("neverMatchSelector is non-empty and matches nothing", func(t *testing.T) {
		selector := neverMatchSelector()
		if selector.String() == "" || selector.Empty() {
			t.Fatalf("neverMatchSelector serializes to %q, which the API server reads as no selector", selector.String())
		}
		// labels.Nothing is the trap this selector exists to avoid.
		if labels.Nothing().String() != "" {
			t.Fatalf("labels.Nothing() now serializes to %q; revisit the comment in options.go", labels.Nothing().String())
		}
		for _, set := range []map[string]string{
			nil, {}, {"mysql.apps.cuppett.dev/never": "excluded"},
		} {
			if selector.Matches(labels.Set(set)) {
				t.Fatalf("selector matched labels %v", set)
			}
		}
	})

	t.Run("watch-all excludes only the operator namespace", func(t *testing.T) {
		options := CacheOptions("admin-ns", "operator-ns", nil)
		if len(options.DefaultNamespaces) != 2 {
			t.Fatalf("DefaultNamespaces = %v, want operator and AllNamespaces", options.DefaultNamespaces)
		}
		if _, ok := options.DefaultNamespaces[""]; !ok {
			t.Fatal("watch-all DefaultNamespaces has no AllNamespaces entry")
		}
		cfg, ok := options.DefaultNamespaces["operator-ns"]
		if !ok || cfg.LabelSelector == nil || cfg.LabelSelector.String() == "" {
			t.Fatalf("operator namespace config = %+v, want a never-match label selector", cfg)
		}
		if cfg.LabelSelector.Matches(labels.Set{"any": "label"}) {
			t.Fatal("operator namespace selector matched a non-empty label set")
		}
		foundTransform := false
		for obj, byObj := range options.ByObject {
			if _, isSecret := obj.(*v1.Secret); isSecret && byObj.Transform != nil {
				foundTransform = true
			}
		}
		if !foundTransform {
			t.Fatal("Secret transform was dropped")
		}
	})

	t.Run("watch-all without an operator namespace keeps all namespaces for tests", func(t *testing.T) {
		options := CacheOptions("admin-ns", "", nil)
		if len(options.DefaultNamespaces) != 0 {
			t.Fatalf("DefaultNamespaces = %v, want nil for test-only all namespaces", options.DefaultNamespaces)
		}
	})

	t.Run("scoped mode lists only admin and watch namespaces and never drops and continues on operator", func(t *testing.T) {
		options := CacheOptions("admin-ns", "operator-ns", []string{"tenant-a", "", "tenant-b"})
		want := []string{"admin-ns", "tenant-a", "tenant-b"}
		var got []string
		for namespace := range options.DefaultNamespaces {
			got = append(got, namespace)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("scoped DefaultNamespaces = %v, want %v", got, want)
		}
		if _, present := options.DefaultNamespaces["operator-ns"]; present {
			t.Fatal("operator namespace appeared in scoped DefaultNamespaces")
		}
	})
}
