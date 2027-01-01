package controller

// The manager, running as someone who has only the generated role. The suite's
// own manager runs as a cluster administrator, so its specs do not show that the
// role is enough.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const managerRole = "manager-role"

// loadManagerRole creates manager-role as config/rbac has it.
func loadManagerRole() {
	GinkgoHelper()
	content, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	Expect(err).ToNot(HaveOccurred())
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	for {
		role := &rbacv1.ClusterRole{}
		err := decoder.Decode(role)
		if errors.Is(err, io.EOF) {
			Fail("role.yaml has no " + managerRole)
		}
		Expect(err).ToNot(HaveOccurred())
		if role.Name != managerRole {
			continue
		}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(deleteAndWait, role)
		return
	}
}

// bindManagerRole binds manager-role to the user, cluster-wide when no
// namespaces are given, and in just those otherwise.
func bindManagerRole(user string, namespaces ...string) {
	GinkgoHelper()
	subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}
	role := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: managerRole}
	var bindings []client.Object
	if len(namespaces) == 0 {
		bindings = append(bindings, &rbacv1.ClusterRoleBinding{
			Name: user, Subjects: subjects, RoleRef: role,
		})
	}
	for _, namespace := range namespaces {
		bindings = append(bindings, &rbacv1.RoleBinding{
			Name: user, Namespace: namespace, Subjects: subjects, RoleRef: role,
		})
	}
	for _, binding := range bindings {
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(deleteAndWait, binding)
	}
}

// bindGrantRole gives a user exactly the cluster-scoped permissions the
// OwnershipGrant controller needs, cluster-wide. OwnershipGrants are
// cluster-scoped, so a RoleBinding in one namespace cannot reach them:
// a scoped deployment needs this one binding beside the namespace ones.
func bindGrantRole(user string) {
	GinkgoHelper()
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "ownershipgrants-manager"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{mysqlv2alpha1.GroupVersion.Group}, Resources: []string{"ownershipgrants"},
				Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{mysqlv2alpha1.GroupVersion.Group}, Resources: []string{"ownershipgrants/status"},
				Verbs: []string{"update"}},
		},
	}
	Expect(k8sClient.Create(ctx, role)).To(Succeed())
	DeferCleanup(deleteAndWait, role)
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: user + "-grants"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
	}
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(deleteAndWait, binding)
}

var _ = Describe("The operator's role", func() {

	DescribeTable("is enough for what the operator does",
		func(prefix string, scoped bool) {
			admin, tenant := prefix+"-admin", prefix+"-tenant"
			const operator = "the-operator"
			administrator, username := prefix+"-dba", prefix+"-user"
			server := serverDB()
			cluster := onSeparateCluster()
			createNamespace(admin)
			createNamespace(tenant)
			serverAdministrator(server, administrator, testPassword)
			DeferCleanup(forgetOnServer, server, []string{prefix}, []string{username})

			loadManagerRole()
			account, err := cluster.env.AddUser(envtest.User{Name: operator + "-" + prefix}, &rest.Config{})
			Expect(err).ToNot(HaveOccurred())
			setup := managerSetup{config: account.Config(), adminNamespace: admin}
			if scoped {
				bindManagerRole(operator+"-"+prefix, admin, tenant)
				bindGrantRole(operator + "-" + prefix)
				setup.watchNamespaces = []string{tenant}
			} else {
				bindManagerRole(operator + "-" + prefix)
			}

			// What the role leaves out is refused, so this is a real limit.
			limited, err := client.New(account.Config(), client.Options{Scheme: scheme.Scheme})
			Expect(err).ToNot(HaveOccurred())
			probe := &v1.Secret{Namespace: tenant, Name: "probe"}
			Expect(k8sClient.Create(ctx, probe)).To(Succeed())
			DeferCleanup(deleteAndWait, probe)
			Eventually(func() error {
				return limited.Get(ctx, client.ObjectKeyFromObject(probe), probe.DeepCopy())
			}, waitFor, pollEvery).Should(Succeed())
			// Connection output Secrets are updated and patched, but never
			// deleted: deletion belongs to the owner's garbage collection.
			probe.SetLabels(map[string]string{"touched": "yes"})
			Expect(limited.Update(ctx, probe.DeepCopy())).To(Succeed())
			Expect(apierrors.IsForbidden(limited.Delete(ctx, probe.DeepCopy()))).To(BeTrue())

			manager := cluster.start(setup)

			// The administrator's credentials come from a Secret.
			adminConnection, credentials := credentialsFrom(admin, administrator, testPassword)
			update(adminConnection, func(adminConnection *mysqlv2alpha1.AdminConnection) {
				adminConnection.Spec.AllowedNamespaces = []string{tenant}
			})
			waitForMessage(adminConnection, messagePinged)

			database := createDatabase(tenant, "owned", prefix, refTo(adminConnection))
			user, secret := generatedUser(tenant, username, refTo(adminConnection))
			update(user, func(user *mysqlv2alpha1.DatabaseUser) {
				user.Spec.DatabasePermissions = []mysqlv2alpha1.DatabasePermission{allOn("owned")}
			})
			waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

			// A password change.
			update(secret, func(secret *v1.Secret) { secret.Data["password"] = []byte(secondValue) })
			expectPassword(username, secondValue)

			// The administrator's password is rotated.
			execSQL(server, "ALTER USER '"+administrator+"'@'%' IDENTIFIED BY '"+firstValue+"'")
			update(credentials, func(secret *v1.Secret) { secret.Data["password"] = []byte(firstValue) })
			update(user, func(user *mysqlv2alpha1.DatabaseUser) { user.Spec.Username = username + "-2" })
			DeferCleanup(forgetOnServer, server, []string{}, []string{username + "-2"})
			expectPassword(username+"-2", secondValue)

			// And deletion, which drops both.
			deleteAndWait(user)
			Expect(userOnServer(server, username+"-2")).To(BeFalse())
			deleteAndWait(database)
			Expect(databaseOnServer(server, prefix)).To(BeFalse())

			manager.stop()
			made := manager.requests.all()
			Expect(made).ToNot(BeEmpty())
			for _, request := range made {
				Expect(request.status).ToNot(Equal(403), "%s %s", request.method, request.path)
			}
		},
		Entry("bound cluster-wide", "rbac-cluster", false),
		Entry("bound in the watched and admin namespaces alone", "rbac-scoped", true),
	)
})
