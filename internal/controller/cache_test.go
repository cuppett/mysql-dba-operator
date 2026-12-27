package controller

// Secrets are read from the API server when they are needed. What the manager
// watches and keeps of them is metadata only.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// generatedUser creates a DatabaseUser whose password the operator is to
// generate, and waits for the account.
func generatedUser(namespace string, username string,
	ref mysqlv2alpha1.AdminConnectionRef) (*mysqlv2alpha1.DatabaseUser, *v1.Secret) {
	GinkgoHelper()
	user := &mysqlv2alpha1.DatabaseUser{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: ref,
			Username:        username,
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
				SecretRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: username + "-generated"},
					Key:                  "password",
				},
			},
		},
	}
	Expect(k8sClient.Create(ctx, user)).To(Succeed())
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username + "-generated"}}
	// Nothing collects garbage in envtest.
	DeferCleanup(deleteAndWait, secret)
	DeferCleanup(deleteAndWait, user)

	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		g.Expect(canLogIn(username, string(secret.Data["password"]))).To(Succeed())
	}, waitFor, pollEvery).Should(Succeed())
	return user, secret
}

var _ = Describe("Secrets and the manager's cache", func() {

	It("lists and watches Secrets by their metadata alone, and reads each by name", func() {
		const namespace = "cache-requests"
		cluster := onSeparateCluster()
		server := serverDB()
		createNamespace(namespace)
		manager := cluster.start(managerSetup{adminNamespace: namespace})
		admin := createAdminConnection(namespace, "server")
		DeferCleanup(forgetOnServer, server, []string{}, []string{"cache-user"})
		_, secret := generatedUser(namespace, "cache-user", refTo(admin))

		// A change to the Secret still reaches the account.
		update(secret, func(secret *v1.Secret) { secret.Data["password"] = []byte(testPassword) })
		Eventually(func() error { return canLogIn("cache-user", testPassword) }, waitFor, pollEvery).
			Should(Succeed())

		watched, named := 0, 0
		for _, request := range manager.requests.all() {
			secrets, collection := request.onSecrets()
			switch {
			case !secrets || request.method != "GET":
			case collection:
				watched++
				Expect(request.accept).To(ContainSubstring("as=PartialObjectMetadata"), request.path)
			default:
				named++
				Expect(request.watch).To(BeFalse(), request.path)
			}
		}
		Expect(watched).To(BeNumerically(">", 0), "no list or watch of Secrets was seen")
		Expect(named).To(BeNumerically(">", 0), "no Secret was read by name")

		err := manager.GetCache().Get(ctx, client.ObjectKeyFromObject(secret), &v1.Secret{})
		var notCached *cache.ErrResourceNotCached
		Expect(errors.As(err, &notCached)).To(BeTrue(), "whole Secrets are cached: %v", err)
	})

	It("covers only the watched namespaces and the admin namespace", func() {
		const admin = "scoped-admin"
		const watched = "scoped-watched"
		const unwatched = "scoped-unwatched"
		cluster := onSeparateCluster()
		server := serverDB()
		for _, namespace := range []string{admin, watched, unwatched} {
			createNamespace(namespace)
		}
		manager := cluster.start(managerSetup{adminNamespace: admin, watchNamespaces: []string{watched}})
		central := createAdminConnection(admin, "central", watched, unwatched)
		DeferCleanup(forgetOnServer, server, []string{}, []string{"scoped-user"})

		createDatabase(watched, "served", "scoped_served", refTo(central))
		createDatabase(admin, "central", "scoped_central", refTo(central))
		generatedUser(watched, "scoped-user", refTo(central))
		ignored := newDatabase(unwatched, "ignored", "scoped_ignored", refTo(central))
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ignored), ignored)).To(Succeed())
			g.Expect(ignored.Finalizers).To(BeEmpty())
			g.Expect(ignored.Status.Message).To(BeEmpty())
		}, 3*time.Second, pollEvery).Should(Succeed())
		Expect(databaseOnServer(server, "scoped_ignored")).To(BeFalse())

		namespaced := 0
		for _, request := range manager.requests.all() {
			if request.method != "GET" || !strings.Contains(request.path, "/") {
				continue
			}
			if strings.HasPrefix(request.path, "/api/v1/") ||
				strings.HasPrefix(request.path, "/apis/mysql.apps.cuppett.dev/v2alpha1/") {
				Expect(request.path).To(Or(
					ContainSubstring("/namespaces/"+admin+"/"),
					ContainSubstring("/namespaces/"+watched+"/"),
					// Discovery, which lists no objects.
					Equal("/apis/mysql.apps.cuppett.dev/v2alpha1"), Equal("/api/v1")), request.path)
				namespaced++
			}
		}
		Expect(namespaced).To(BeNumerically(">", 0))
	})

	It("keeps nothing of a Secret that could hold its contents", func() {
		const namespace = "cache-contents"
		const password = "Cached-Nowhere-9fQ"
		encoded := base64.StdEncoding.EncodeToString([]byte(password))
		cluster := onSeparateCluster()
		createNamespace(namespace)

		// As `kubectl apply` leaves it.
		applied := func(value string) string {
			return fmt.Sprintf(`{"apiVersion":"v1","kind":"Secret","stringData":{"password":%q},`+
				`"data":{"password":%q}}`, value, base64.StdEncoding.EncodeToString([]byte(value)))
		}
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: "applied",
				Annotations: map[string]string{"kubectl.kubernetes.io/last-applied-configuration": applied(password)},
				Labels:      map[string]string{"holds": encoded},
			},
			Data: map[string][]byte{"password": []byte(password)},
		}
		Expect(k8sClient.Create(ctx, secret, client.FieldOwner("kubectl"))).To(Succeed())
		DeferCleanup(deleteAndWait, secret)
		manager := cluster.start(managerSetup{adminNamespace: namespace})

		cached := func() *metav1.PartialObjectMetadata {
			GinkgoHelper()
			object := &metav1.PartialObjectMetadata{}
			object.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("Secret"))
			Eventually(func(g Gomega) {
				g.Expect(manager.GetCache().Get(ctx, client.ObjectKeyFromObject(secret), object)).To(Succeed())
				g.Expect(object.ResourceVersion).To(Equal(secret.ResourceVersion))
			}, waitFor, pollEvery).Should(Succeed())
			return object
		}
		check := func() {
			GinkgoHelper()
			object := cached()
			Expect(object.Name).To(Equal("applied"))
			Expect(object.Namespace).To(Equal(namespace))
			Expect(object.UID).To(Equal(secret.UID))
			Expect(object.Annotations).To(BeEmpty())
			Expect(object.Labels).To(BeEmpty())
			Expect(object.ManagedFields).To(BeEmpty())

			all := &metav1.PartialObjectMetadataList{}
			all.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("SecretList"))
			Expect(manager.GetCache().List(ctx, all)).To(Succeed())
			Expect(all.Items).ToNot(BeEmpty())
			text, err := json.Marshal(all)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(text)).ToNot(ContainSubstring(password))
			Expect(string(text)).ToNot(ContainSubstring(encoded))
		}
		Expect(secret.ManagedFields).ToNot(BeEmpty())
		check()

		// And so for what arrives by the watch.
		update(secret, func(secret *v1.Secret) {
			secret.Annotations["kubectl.kubernetes.io/last-applied-configuration"] = applied(password + "-next")
			secret.Data["password"] = []byte(password + "-next")
		})
		check()
	})
})
