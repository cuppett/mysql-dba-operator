package manifests

// The examples under config/examples, as rendered. test/examples applies them
// to an API server and checks what their users can do.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

func examples(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "config", "examples"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}

func deployment(t *testing.T, directory string) appsv1.Deployment {
	t.Helper()
	var found []appsv1.Deployment
	for _, object := range render(t, directory) {
		if object.GetKind() == "Deployment" {
			var deployment appsv1.Deployment
			convert(t, object, &deployment)
			found = append(found, deployment)
		}
	}
	if len(found) != 1 {
		t.Fatalf("found %d deployments in %s", len(found), directory)
	}
	return found[0]
}

func TestExamplesRender(t *testing.T) {
	// A new example needs its own checks here and in test/examples.
	if got, want := examples(t), []string{"namespaced-install", "shared-cluster"}; !slices.Equal(got, want) {
		t.Fatalf("config/examples holds %q, want %q", got, want)
	}
	for _, example := range examples(t) {
		if len(render(t, filepath.Join("config", "examples", example))) == 0 {
			t.Errorf("%s renders nothing", example)
		}
	}
}

func TestNothingIsAddedToTheBuiltInRoles(t *testing.T) {
	directories := []string{filepath.Join("config", "default")}
	for _, example := range examples(t) {
		directories = append(directories, filepath.Join("config", "examples", example))
	}
	for _, directory := range directories {
		for _, object := range render(t, directory) {
			for label := range object.GetLabels() {
				if strings.HasPrefix(label, aggregationLabel) {
					t.Errorf("%s: %s %s has the label %s", directory, object.GetKind(), object.GetName(), label)
				}
			}
			if _, found := object.Object["aggregationRule"]; found {
				t.Errorf("%s: %s %s aggregates other roles", directory, object.GetKind(), object.GetName())
			}
		}
	}
}

// adminNamespaceFlag is what the manager is told with --admin-namespace.
func adminNamespaceFlag(deployment appsv1.Deployment) (value string) {
	// The last one given counts.
	for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
		if given, found := strings.CutPrefix(arg, "--admin-namespace="); found {
			value = given
		}
	}
	return value
}

// installed is what a cluster holds with the example applied: the example's
// objects, and config/default's too for one which is applied on top of it.
func installed(t *testing.T, example string) []unstructured.Unstructured {
	t.Helper()
	objects := render(t, filepath.Join("config", "examples", example))
	if slices.ContainsFunc(objects, func(object unstructured.Unstructured) bool {
		return object.GetKind() == "Deployment"
	}) {
		return objects
	}
	return append(objects, render(t, filepath.Join("config", "default"))...)
}

// Whoever can create a Secret in a namespace can have a token issued for a
// ServiceAccount there. The people who manage AdminConnections create Secrets
// in the admin namespace, so the examples keep it apart from the operator's and
// put no ServiceAccount in it.
func TestExamplesKeepTheAdminNamespaceApart(t *testing.T) {
	own := deployment(t, filepath.Join("config", "default")).Namespace
	for _, example := range examples(t) {
		objects := installed(t, example)

		admin := own
		for _, object := range objects {
			if object.GetKind() == "Deployment" {
				var operator appsv1.Deployment
				convert(t, object, &operator)
				if flag := adminNamespaceFlag(operator); flag != "" {
					admin = flag
				}
			}
		}
		if admin == own {
			t.Errorf("%s: the admin namespace is the operator's, %s", example, own)
		}

		declared := false
		for _, object := range objects {
			switch object.GetKind() {
			case "Namespace":
				declared = declared || object.GetName() == admin
			case "AdminConnection":
				if object.GetNamespace() != admin {
					t.Errorf("%s: AdminConnection %s is in %s, not the admin namespace %s",
						example, object.GetName(), object.GetNamespace(), admin)
				}
			case "ServiceAccount", "Deployment", "Pod":
				if object.GetNamespace() == admin {
					t.Errorf("%s: the admin namespace holds %s %s", example, object.GetKind(), object.GetName())
				}
			case "RoleBinding", "ClusterRoleBinding":
				var binding rbacv1.RoleBinding
				convert(t, object, &binding)
				for _, subject := range binding.Subjects {
					if subject.Kind == rbacv1.ServiceAccountKind && subject.Namespace == admin {
						t.Errorf("%s: %s gives permissions to a ServiceAccount of the admin namespace, %s",
							example, object.GetName(), subject.Name)
					}
				}
			}
		}
		if !declared {
			t.Errorf("%s does not create its admin namespace, %s", example, admin)
		}
	}
}

// The examples are opted into; the default install has none of their
// AdminConnections, Databases, DatabaseUsers or Secrets. The one NetworkPolicy
// it does carry is the manager's own egress policy.
func TestDefaultDeploymentLeavesTheExamplesOut(t *testing.T) {
	namespaces := 0
	policies := 0
	for _, object := range render(t, filepath.Join("config", "default")) {
		switch object.GetKind() {
		case "AdminConnection", "Database", "DatabaseUser", "Secret":
			t.Errorf("config/default has a %s, %s", object.GetKind(), object.GetName())
		case "NetworkPolicy":
			policies++
		case "Namespace":
			namespaces++
		}
	}
	// The operator's and the admin namespace.
	if namespaces != 2 {
		t.Errorf("config/default has %d namespaces, want 2", namespaces)
	}
	if policies != 1 {
		t.Errorf("config/default has %d NetworkPolicies, want the manager egress policy alone", policies)
	}
}

// The default install restricts the manager to DNS, the API server and TCP 3306
// egress, and opens only the probe and metrics ports to ingress.
func TestDefaultInstallCarriesTheManagerEgressPolicy(t *testing.T) {
	operator := deployment(t, filepath.Join("config", "default"))
	var policy networkingv1.NetworkPolicy
	found := false
	for _, object := range render(t, filepath.Join("config", "default")) {
		if object.GetKind() == "NetworkPolicy" {
			convert(t, object, &policy)
			found = true
		}
	}
	if !found {
		t.Fatal("config/default has no NetworkPolicy")
	}
	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Namespace != operator.Namespace || !selector.Matches(labels.Set(operator.Spec.Template.Labels)) {
		t.Errorf("the policy selects %q not the manager pod in %q: %s",
			policy.Namespace, operator.Namespace, selector)
	}
	if !slices.Equal(policy.Spec.PolicyTypes,
		[]networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}) {
		t.Errorf("policyTypes is %q, want ingress and egress", policy.Spec.PolicyTypes)
	}
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].Ports) != 2 {
		t.Errorf("want one ingress rule with the probe and metrics ports: %+v", policy.Spec.Ingress)
	}
	if len(policy.Spec.Egress) != 3 {
		t.Fatalf("found %d egress rules, want DNS, the API server and 3306", len(policy.Spec.Egress))
	}
	databasePort := false
	for _, rule := range policy.Spec.Egress {
		for _, port := range rule.Ports {
			if port.Protocol != nil && *port.Protocol == v1.ProtocolTCP && port.Port.IntValue() == 3306 {
				databasePort = true
			}
		}
	}
	if !databasePort {
		t.Error("no egress rule allows TCP 3306 to the database servers")
	}
}

func TestSharedClusterExample(t *testing.T) {
	operator := deployment(t, filepath.Join("config", "default"))
	admin := adminNamespaceFlag(operator)
	var policies []networkingv1.NetworkPolicy
	var connections []mysqlv2alpha1.AdminConnection
	var tenants []string
	for _, object := range render(t, filepath.Join("config", "examples", "shared-cluster")) {
		switch object.GetKind() {
		case "NetworkPolicy":
			var policy networkingv1.NetworkPolicy
			convert(t, object, &policy)
			policies = append(policies, policy)
		case "AdminConnection":
			var connection mysqlv2alpha1.AdminConnection
			convert(t, object, &connection)
			connections = append(connections, connection)
		case "Database", "DatabaseUser":
			tenants = append(tenants, object.GetNamespace())
		}
	}

	if len(connections) != 1 || connections[0].Namespace != admin {
		t.Fatalf("want one AdminConnection in the admin namespace %q: %+v", admin, connections)
	}
	slices.Sort(tenants)
	tenants = slices.Compact(tenants)
	allowed := connections[0].Spec.AllowedNamespaces
	if !slices.Equal(allowed, tenants) {
		t.Errorf("allowedNamespaces is %q; the tenant objects are in %q", allowed, tenants)
	}
	for _, namespace := range allowed {
		if strings.Contains(namespace, "*") {
			t.Errorf("allowedNamespaces has the pattern %q, want exact names", namespace)
		}
	}

	if len(policies) != 1 {
		t.Fatalf("found %d NetworkPolicies", len(policies))
	}
	policy := policies[0]
	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Namespace != operator.Namespace || selector.Empty() ||
		!selector.Matches(labels.Set(operator.Spec.Template.Labels)) {
		t.Errorf("the policy does not select the operator's pod: %s %s", policy.Namespace, selector)
	}
	if !slices.Equal(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}) {
		t.Errorf("policyTypes is %q, want egress alone", policy.Spec.PolicyTypes)
	}
	// DNS, the API server and the database, each to somewhere in particular.
	if len(policy.Spec.Egress) != 3 {
		t.Errorf("found %d egress rules, want 3", len(policy.Spec.Egress))
	}
	for _, rule := range policy.Spec.Egress {
		if len(rule.To) == 0 || len(rule.Ports) == 0 {
			t.Errorf("an egress rule is not limited to a destination and ports: %+v", rule)
		}
	}
}

func TestNamespacedInstall(t *testing.T) {
	directory := filepath.Join("config", "examples", "namespaced-install")
	operator := deployment(t, directory)
	account := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind,
		Name: operator.Spec.Template.Spec.ServiceAccountName, Namespace: operator.Namespace}

	args := operator.Spec.Template.Spec.Containers[0].Args
	var watched []string
	flags := 0
	for _, arg := range args {
		if value, found := strings.CutPrefix(arg, "--watch-namespaces="); found {
			flags++
			watched = strings.Split(value, ",")
		}
	}
	if flags != 1 {
		t.Fatalf("want --watch-namespaces once: %q", args)
	}
	for _, kept := range []string{"--leader-elect", "--metrics-bind-address=:8443"} {
		if !slices.Contains(args, kept) {
			t.Errorf("the manager has lost %s: %q", kept, args)
		}
	}

	var bound []string
	metrics := false
	for _, object := range render(t, directory) {
		var binding rbacv1.RoleBinding
		switch object.GetKind() {
		case "ClusterRoleBinding", "RoleBinding":
			convert(t, object, &binding)
		default:
			continue
		}
		switch binding.RoleRef.Name {
		case "mysql-dba-operator-manager-role":
			if object.GetKind() == "ClusterRoleBinding" {
				t.Errorf("%s binds the operator's role cluster-wide", object.GetName())
				continue
			}
			bound = append(bound, object.GetNamespace())
			if !slices.Equal(binding.Subjects, []rbacv1.Subject{account}) {
				t.Errorf("the binding in %s is to %+v, want %+v", object.GetNamespace(), binding.Subjects, account)
			}
		case "mysql-dba-operator-metrics-auth-role":
			metrics = object.GetKind() == "ClusterRoleBinding"
		}
	}
	if !metrics {
		t.Error("the metrics endpoint's ClusterRoleBinding is missing")
	}

	// One binding in the admin namespace and in each watched one.
	want := append([]string{adminNamespaceFlag(operator)}, watched...)
	slices.Sort(want)
	slices.Sort(bound)
	if !slices.Equal(bound, want) {
		t.Errorf("the operator's role is bound in %q, want %q", bound, want)
	}
}
