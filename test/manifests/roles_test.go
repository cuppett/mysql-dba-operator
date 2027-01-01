package manifests

// The roles config/rbac ships, and in particular the ones people hold.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

const (
	own = "mysql.apps.cuppett.dev/"
	// aggregationLabel begins the labels which add a ClusterRole to the
	// built-in admin, edit and view roles.
	aggregationLabel = "rbac.authorization.k8s.io/aggregate-to-"
)

var (
	manage = []string{"create", "delete", "get", "list", "patch", "update", "watch"}
	read   = []string{"get", "list", "watch"}
)

// allow is the permissions for the verbs on each of the operator's resources.
func allow(verbs []string, resources ...string) []string {
	var all []string
	for _, resource := range resources {
		for _, verb := range verbs {
			all = append(all, own+resource+" "+verb)
		}
	}
	return all
}

// Each role for people allows exactly this: no wildcard, no Secrets, and
// nothing added to the built-in roles.
func TestRolesForPeople(t *testing.T) {
	roles := []struct {
		file, name string
		allows     []string
	}{
		{"adminconnection_editor_role.yaml", "adminconnection-editor-role", slices.Concat(
			allow(manage, "adminconnections"),
			allow([]string{"get"}, "adminconnections/status"))},
		{"app_team_role.yaml", "app-team-role", slices.Concat(
			allow(manage, "connections", "databases", "databaseusers"),
			allow([]string{"get"}, "connections/status", "databases/status", "databaseusers/status"))},
		{"viewer_role.yaml", "viewer-role", slices.Concat(
			allow(read, "adminconnections", "connections", "databases", "databaseusers"),
			allow([]string{"get"}, "adminconnections/status", "connections/status", "databases/status",
				"databaseusers/status"))},
		{"ownershipgrant_admin_role.yaml", "ownershipgrant-admin-role", slices.Concat(
			allow(manage, "ownershipgrants"),
			allow([]string{"get"}, "ownershipgrants/status"))},
	}

	for _, expected := range roles {
		content, err := os.ReadFile(filepath.Join(root, "config", "rbac", expected.file))
		if err != nil {
			t.Fatal(err)
		}
		objects := documents(t, content)
		if len(objects) != 1 || objects[0].GetKind() != "ClusterRole" {
			t.Fatalf("%s is not one ClusterRole", expected.file)
		}
		var role rbacv1.ClusterRole
		convert(t, objects[0], &role)

		if role.Name != expected.name {
			t.Errorf("%s names %q, want %q", expected.file, role.Name, expected.name)
		}
		want := slices.Clone(expected.allows)
		slices.Sort(want)
		if got := permissions(role.Rules); !slices.Equal(got, want) {
			t.Errorf("%s allows\n  %q\nwant\n  %q", role.Name, got, want)
		}
		for _, rule := range role.Rules {
			if len(rule.NonResourceURLs) > 0 || len(rule.ResourceNames) > 0 {
				t.Errorf("%s has a rule beyond resources: %+v", role.Name, rule)
			}
			for _, value := range slices.Concat(rule.APIGroups, rule.Resources, rule.Verbs) {
				if strings.Contains(value, "*") {
					t.Errorf("%s has a wildcard: %+v", role.Name, rule)
				}
			}
			if slices.Contains(rule.Resources, "secrets") {
				t.Errorf("%s gives access to Secrets: %+v", role.Name, rule)
			}
		}
		if role.AggregationRule != nil {
			t.Errorf("%s aggregates other roles", role.Name)
		}
		for label := range role.Labels {
			if strings.HasPrefix(label, aggregationLabel) {
				t.Errorf("%s has the label %s", role.Name, label)
			}
		}
	}
}

func TestShippedRoles(t *testing.T) {
	var shipped []string
	for _, object := range render(t, filepath.Join("config", "rbac")) {
		shipped = append(shipped, object.GetKind()+" "+object.GetName())
	}
	slices.Sort(shipped)

	want := []string{
		"ClusterRole adminconnection-editor-role",
		"ClusterRole app-team-role",
		"ClusterRole manager-role",
		"ClusterRole metrics-auth-role",
		"ClusterRole metrics-reader",
		"ClusterRole ownershipgrant-admin-role",
		"ClusterRole viewer-role",
		"ClusterRoleBinding manager-rolebinding",
		"ClusterRoleBinding metrics-auth-rolebinding",
		"Role leader-election-role",
		"RoleBinding leader-election-rolebinding",
		"ServiceAccount controller-manager",
	}
	if !slices.Equal(shipped, want) {
		t.Errorf("config/rbac ships\n  %q\nwant\n  %q", shipped, want)
	}
}

// Installing the operator grants nobody anything: only the operator itself is
// bound.
func TestDefaultDeploymentBindsOnlyTheOperator(t *testing.T) {
	bindings := 0
	for _, object := range render(t, filepath.Join("config", "default")) {
		if object.GetKind() != "RoleBinding" && object.GetKind() != "ClusterRoleBinding" {
			continue
		}
		bindings++
		var binding rbacv1.RoleBinding
		convert(t, object, &binding)
		for _, subject := range binding.Subjects {
			if subject.Kind != rbacv1.ServiceAccountKind || subject.Name != "mysql-dba-operator-controller-manager" {
				t.Errorf("%s %s binds %s %s", object.GetKind(), object.GetName(), subject.Kind, subject.Name)
			}
		}
	}
	if bindings == 0 {
		t.Error("found no bindings")
	}
}

// Leases are what leader election locks, and core events are what it records.
func TestLeaderElectionRole(t *testing.T) {
	content, err := os.ReadFile(filepath.Join(root, "config", "rbac", "leader_election_role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.Role
	convert(t, documents(t, content)[0], &role)

	want := []string{"/events create", "/events patch"}
	for _, verb := range []string{"create", "delete", "get", "list", "patch", "update", "watch"} {
		want = append(want, "coordination.k8s.io/leases "+verb)
	}
	slices.Sort(want)
	if got := permissions(role.Rules); !slices.Equal(got, want) {
		t.Errorf("%s allows\n  %q\nwant\n  %q", role.Name, got, want)
	}
}
