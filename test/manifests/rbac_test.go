package manifests

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// generatedRoles reads what controller-gen made from the markers.
func generatedRoles(t *testing.T) map[string]rbacv1.ClusterRole {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]rbacv1.ClusterRole{}
	for _, object := range documents(t, content) {
		var role rbacv1.ClusterRole
		convert(t, object, &role)
		if object.GetKind() != "ClusterRole" {
			t.Fatalf("unexpected %s %s", object.GetKind(), object.GetName())
		}
		roles[role.Name] = role
	}
	return roles
}

// permissions flattens rules into "group/resource verb" entries.
func permissions(rules []rbacv1.PolicyRule) []string {
	var all []string
	for _, rule := range rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				for _, verb := range rule.Verbs {
					all = append(all, group+"/"+resource+" "+verb)
				}
			}
		}
	}
	slices.Sort(all)
	return slices.Compact(all)
}

func TestOperatorRolesHaveNoWildcard(t *testing.T) {
	for name, role := range generatedRoles(t) {
		for _, rule := range role.Rules {
			for _, values := range [][]string{rule.APIGroups, rule.Resources, rule.Verbs,
				rule.ResourceNames, rule.NonResourceURLs} {
				for _, value := range values {
					if strings.Contains(value, "*") {
						t.Errorf("%s has a wildcard: %+v", name, rule)
					}
				}
			}
		}
		if role.AggregationRule != nil {
			t.Errorf("%s aggregates other roles", name)
		}
	}
}

// The operator reads Secrets, creates the password Secrets it generates, and
// creates and keeps its Connection output Secrets in sync. It never deletes one
// (the owner's garbage collection removes it).
func TestOperatorSecretVerbs(t *testing.T) {
	var verbs []string
	for _, role := range generatedRoles(t) {
		for _, permission := range permissions(role.Rules) {
			resource, verb, _ := strings.Cut(permission, " ")
			if strings.HasSuffix(resource, "/secrets") {
				if resource != "/secrets" {
					t.Errorf("Secrets are in the core API group only, not %q", resource)
				}
				verbs = append(verbs, verb)
			}
		}
	}
	slices.Sort(verbs)
	if want := []string{"create", "get", "list", "patch", "update", "watch"}; !slices.Equal(verbs, want) {
		t.Errorf("verbs on Secrets are %q, want %q", verbs, want)
	}
}

// The operator's ConfigMap access is exactly what #28 needs: reading endpoint
// ConfigMaps, and owning and keeping a Database's output ConfigMap in sync.
// It never deletes one (the owner's garbage collection removes it).
func TestOperatorConfigMapVerbs(t *testing.T) {
	var verbs []string
	for _, role := range generatedRoles(t) {
		for _, permission := range permissions(role.Rules) {
			resource, verb, _ := strings.Cut(permission, " ")
			if strings.HasSuffix(resource, "/configmaps") {
				if resource != "/configmaps" {
					t.Errorf("ConfigMaps are in the core API group only, not %q", resource)
				}
				verbs = append(verbs, verb)
			}
		}
	}
	slices.Sort(verbs)
	want := []string{"create", "get", "list", "patch", "update", "watch"}
	if !slices.Equal(verbs, want) {
		t.Errorf("verbs on ConfigMaps are %q, want %q", verbs, want)
	}
}

// Every permission of the operator is listed here, so that a new one is a
// decision made on purpose.
func TestOperatorRolesAreExactlyWhatItUses(t *testing.T) {
	const own = "mysql.apps.cuppett.dev/"
	want := map[string][]string{
		"manager-role": {
			"/secrets create", "/secrets get", "/secrets list", "/secrets patch", "/secrets update",
			"/secrets watch",
			"/configmaps create", "/configmaps get", "/configmaps list", "/configmaps patch",
			"/configmaps update", "/configmaps watch",
			"/events create", "/events patch",
			"events.k8s.io/events create", "events.k8s.io/events patch",
			"/namespaces get",
			own + "adminconnections get", own + "adminconnections list", own + "adminconnections watch",
			own + "adminconnections/status update",
			own + "connections get", own + "connections list", own + "connections watch",
			own + "connections/finalizers update",
			own + "connections/status update",
			own + "databases get", own + "databases list", own + "databases update", own + "databases watch",
			own + "databases/finalizers update",
			own + "databases/status update",
			own + "databaseusers get", own + "databaseusers list", own + "databaseusers update",
			own + "databaseusers watch",
			own + "databaseusers/finalizers update",
			own + "databaseusers/status update",
			own + "ownershipgrants get", own + "ownershipgrants list", own + "ownershipgrants watch",
			own + "ownershipgrants/status update",
		},
		"metrics-auth-role": {
			"authentication.k8s.io/tokenreviews create",
			"authorization.k8s.io/subjectaccessreviews create",
		},
	}

	roles := generatedRoles(t)
	if len(roles) != len(want) {
		t.Fatalf("found %d roles, want %d", len(roles), len(want))
	}
	for name, expected := range want {
		slices.Sort(expected)
		if got := permissions(roles[name].Rules); !slices.Equal(got, expected) {
			t.Errorf("%s allows\n  %q\nwant\n  %q", name, got, expected)
		}
	}
}

// The cluster identity defaults to the UID of kube-system, so the operator may
// read that one namespace and no other.
func TestOperatorNamespaceReadIsKubeSystemOnly(t *testing.T) {
	for name, role := range generatedRoles(t) {
		for _, rule := range role.Rules {
			if !slices.Contains(rule.Resources, "namespaces") {
				continue
			}
			if !slices.Equal(rule.Verbs, []string{"get"}) {
				t.Errorf("%s namespaces verbs = %q, want [get]", name, rule.Verbs)
			}
			if !slices.Equal(rule.ResourceNames, []string{"kube-system"}) {
				t.Errorf("%s namespaces resourceNames = %q, want [kube-system]", name, rule.ResourceNames)
			}
		}
	}
}

// Both roles reach the manager, each by a cluster-wide binding.
func TestDefaultDeploymentBindsTheRoles(t *testing.T) {
	bound := map[string]string{}
	for _, object := range render(t, filepath.Join("config", "default")) {
		if object.GetKind() != "ClusterRoleBinding" {
			continue
		}
		var binding rbacv1.ClusterRoleBinding
		convert(t, object, &binding)
		for _, subject := range binding.Subjects {
			bound[binding.RoleRef.Name] = subject.Kind + " " + subject.Namespace + "/" + subject.Name
		}
	}
	const manager = "ServiceAccount mysql-dba-operator-system/mysql-dba-operator-controller-manager"
	for _, role := range []string{"mysql-dba-operator-manager-role", "mysql-dba-operator-metrics-auth-role"} {
		if bound[role] != manager {
			t.Errorf("%s is bound to %q, want %q", role, bound[role], manager)
		}
	}
}
