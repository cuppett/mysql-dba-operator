package controller

// An AdminConnection is used from its own namespace, or, when it is in the
// admin namespace, from the namespaces it lists. The suite's admin namespace is
// "mysql-dba-operator-admin".

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const adminNamespace = "mysql-dba-operator-admin"

// validCondition fetches the object and returns its Valid condition and status
// message.
func validCondition(g Gomega, object client.Object) (*metav1.Condition, string) {
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
	switch resource := object.(type) {
	case *mysqlv2alpha1.Database:
		return meta.FindStatusCondition(resource.Status.Conditions, mysqlv2alpha1.DatabaseValid),
			resource.Status.Message
	case *mysqlv2alpha1.DatabaseUser:
		return meta.FindStatusCondition(resource.Status.Conditions, mysqlv2alpha1.DatabaseUserValid),
			resource.Status.Message
	}
	Fail("unexpected object")
	return nil, ""
}

// waitForRefusal waits for the object to report that its namespace may not use
// the AdminConnection, and returns what it says.
func waitForRefusal(object client.Object) (condition metav1.Condition, message string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		found, text := validCondition(g, object)
		g.Expect(found).ToNot(BeNil())
		g.Expect(found.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(found.Reason).To(Equal(mysqlv2alpha1.DatabaseReasonNamespaceNotPermitted))
		condition, message = *found, text
	}, waitFor, pollEvery).Should(Succeed())
	return condition, message
}

var _ = Describe("Where an AdminConnection is used from", func() {

	It("includes the namespaces a central one lists", func() {
		const tenant = "central-listed"
		server := serverDB()
		createNamespace(tenant)
		admin := createAdminConnection(adminNamespace, "central-listed", tenant)
		DeferCleanup(forgetOnServer, server, []string{}, []string{"listed-user"})

		createDatabase(tenant, "listed", "central_listed", refTo(admin))
		user := createUser(tenant, "listed-user", refTo(admin), allOn("listed"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		Expect(databaseOnServer(server, "central_listed")).To(BeTrue())
	})

	It("does not include a namespace a central one does not list", func() {
		const tenant = "central-unlisted"
		server := serverDB()
		createNamespace(tenant)
		admin := createAdminConnection(adminNamespace, "central-unlisted", "someone-else")
		database := newDatabase(tenant, "unlisted", "central_unlisted", refTo(admin))
		user := createUser(tenant, "unlisted-user", refTo(admin))

		condition, _ := waitForRefusal(database)
		Expect(condition.Message).To(ContainSubstring(fmt.Sprintf("the admin namespace %q", adminNamespace)))
		waitForRefusal(user)
		Expect(databaseOnServer(server, "central_unlisted")).To(BeFalse())
		Expect(userOnServer(server, "unlisted-user")).To(BeFalse())
	})

	It("does not include what a local one lists", func() {
		server := serverDB()
		createNamespace("central-local")
		createNamespace("central-visitor")
		admin := createAdminConnection("central-local", "server", "central-visitor", "central*")
		database := newDatabase("central-visitor", "visitor", "central_visitor", refTo(admin))
		user := createUser("central-visitor", "visitor-user", refTo(admin))

		waitForRefusal(database)
		waitForRefusal(user)
		Expect(databaseOnServer(server, "central_visitor")).To(BeFalse())
		Expect(userOnServer(server, "visitor-user")).To(BeFalse())
	})

	It("includes its own namespace, named or not", func() {
		const own = "central-own"
		server := serverDB()
		createNamespace(own)
		admin := createAdminConnection(own, "server")
		implicit := mysqlv2alpha1.AdminConnectionRef{Name: admin.Name}
		DeferCleanup(forgetOnServer, server, []string{}, []string{"own-implicit", "own-explicit"})

		createDatabase(own, "implicit", "own_implicit", implicit)
		createDatabase(own, "explicit", "own_explicit", refTo(admin))
		for username, ref := range map[string]mysqlv2alpha1.AdminConnectionRef{
			"own-implicit": implicit, "own-explicit": refTo(admin),
		} {
			user := createUser(own, username, ref, allOn("implicit"))
			waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		}
	})

	It("never includes a third namespace, and says the same whether the object exists", func() {
		server := serverDB()
		createNamespace("central-third")
		createNamespace("central-asking")
		admin := createAdminConnection("central-third", "server", "central-asking")
		absent := mysqlv2alpha1.AdminConnectionRef{Namespace: "central-third", Name: "no-such-server"}

		found := newDatabase("central-asking", "found", "third_found", refTo(admin))
		missing := newDatabase("central-asking", "missing", "third_missing", absent)
		foundUser := createUser("central-asking", "third-found", refTo(admin))
		missingUser := createUser("central-asking", "third-missing", absent)

		same := func(first client.Object, second client.Object) {
			GinkgoHelper()
			firstCondition, firstMessage := waitForRefusal(first)
			secondCondition, secondMessage := waitForRefusal(second)
			Expect(secondMessage).To(Equal(firstMessage))
			Expect(secondCondition.Reason).To(Equal(firstCondition.Reason))
			Expect(secondCondition.Message).To(Equal(firstCondition.Message))
		}
		same(found, missing)
		same(foundUser, missingUser)
		Expect(databaseOnServer(server, "third_found")).To(BeFalse())
		Expect(userOnServer(server, "third-found")).To(BeFalse())
	})

	DescribeTable("stops reporting a refusal once the namespace is listed",
		func(tenant string, reachable bool) {
			server := serverDB()
			createNamespace(tenant)
			admin := createAdminConnection(adminNamespace, tenant, "someone-else")
			databaseName := strings.ReplaceAll(tenant, "-", "_")
			username := tenant + "-user"
			DeferCleanup(forgetOnServer, server, []string{databaseName}, []string{username})

			database := newDatabase(tenant, "awaited", databaseName, refTo(admin))
			user := createUser(tenant, username, refTo(admin))
			waitForRefusal(database)
			waitForRefusal(user)

			// Cleanup needs a server again.
			port := admin.Spec.Port
			DeferCleanup(update[*mysqlv2alpha1.AdminConnection], admin,
				func(admin *mysqlv2alpha1.AdminConnection) { admin.Spec.Port = port })
			update(admin, func(admin *mysqlv2alpha1.AdminConnection) {
				admin.Spec.AllowedNamespaces = []string{tenant}
				if !reachable {
					admin.Spec.Port = 1
				}
			})

			for _, object := range []client.Object{database, user} {
				Eventually(func(g Gomega) {
					condition, _ := validCondition(g, object)
					if condition != nil {
						g.Expect(condition.Reason).ToNot(Equal(mysqlv2alpha1.DatabaseReasonNamespaceNotPermitted))
					}
				}, waitFor, pollEvery).Should(Succeed(), "%T", object)
			}
			if reachable {
				Eventually(func() bool {
					return databaseOnServer(server, databaseName) && userOnServer(server, username)
				}, waitFor, pollEvery).Should(BeTrue())
			}
		},
		Entry("with the server there", "central-later", true),
		Entry("while the server cannot be reached", "central-later-down", false),
	)

	It("is settled for a third namespace without reading the AdminConnection", func() {
		var reads []client.ObjectKey
		watched := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey,
					object client.Object, options ...client.GetOption) error {
					reads = append(reads, key)
					return inner.Get(ctx, key, object, options...)
				},
			}).Build()

		ref := mysqlv2alpha1.AdminConnectionRef{Namespace: "third", Name: "server"}
		for _, central := range []string{"central", ""} {
			adminConnection, err := mysqlv2alpha1.GetAdminConnection(ctx, watched, central, "asking", ref)
			Expect(mysqlv2alpha1.IsNamespaceNotPermitted(err)).To(BeTrue())
			Expect(adminConnection).To(BeNil())
		}
		Expect(reads).To(BeEmpty())
	})
})
