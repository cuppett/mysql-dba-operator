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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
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
		// 6 + 12 = 18 ASCII [a-z0-9-] bytes so standard base64 has no '=', '+',
		// or '/' and stays a valid Kubernetes label value below.
		password := randomTestCredential("cache", 6)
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

	It("excludes the operator namespace from watch-all cache and lists", func() {
		const (
			ownNS   = "cache-own-operator"
			admin   = "cache-all-admin"
			tenant  = "cache-all-tenant"
			otherNS = "cache-all-other"
		)
		cluster := onSeparateCluster()
		server := serverDB()
		for _, namespace := range []string{ownNS, admin, tenant, otherNS} {
			createNamespace(namespace)
		}
		DeferCleanup(forgetOnServer, server, []string{"cache_served", "cache_other"}, []string{})

		// Start the manager first; the suite's manager watches a different API
		// server and would reconcile objects in ownNS.
		manager := cluster.start(managerSetup{adminNamespace: admin, operatorNamespace: ownNS})

		central := createAdminConnection(admin, "central", tenant, otherNS)
		servedDatabase := createDatabase(tenant, "served", "cache_served", refTo(central))
		otherDatabase := createDatabase(otherNS, "other", "cache_other", refTo(central))

		otherSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: "tenant-secret",
				Labels:      map[string]string{"keep-label": "yes"},
				Annotations: map[string]string{"keep-annotation": "yes"}},
			Data: map[string][]byte{"password": []byte(testPassword)},
		}
		Expect(k8sClient.Create(ctx, otherSecret)).To(Succeed())
		DeferCleanup(deleteAndWait, otherSecret)
		tenantConfigMap := &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: "tenant-config"},
			Data:       map[string]string{"db-host": "localhost"},
		}
		Expect(k8sClient.Create(ctx, tenantConfigMap)).To(Succeed())
		DeferCleanup(deleteAndWait, tenantConfigMap)

		// Objects in the operator's own namespace, created after the manager runs.
		ownConnection := createAdminConnection(ownNS, "own-admin")
		ownDatabase := newDatabase(ownNS, "own-database", "cache_own_db", refTo(ownConnection))
		ownSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ownNS, Name: "own-secret",
				Labels: map[string]string{"where": "operator"}, Annotations: map[string]string{"keep": "no"}},
			Data: map[string][]byte{"password": []byte(testPassword)},
		}
		Expect(k8sClient.Create(ctx, ownSecret)).To(Succeed())
		DeferCleanup(deleteAndWait, ownSecret)
		ownConfigMap := &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: ownNS, Name: "own-config"},
			Data:       map[string]string{"db-host": "localhost"},
		}
		Expect(k8sClient.Create(ctx, ownConfigMap)).To(Succeed())
		DeferCleanup(deleteAndWait, ownConfigMap)

		cachedSecretMeta := func(key client.ObjectKey) *metav1.PartialObjectMetadata {
			object := &metav1.PartialObjectMetadata{}
			object.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("Secret"))
			Expect(manager.GetCache().Get(ctx, key, object)).To(Succeed())
			return object
		}
		cachedConfigMapMeta := func(key client.ObjectKey) *metav1.PartialObjectMetadata {
			object := &metav1.PartialObjectMetadata{}
			object.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("ConfigMap"))
			Expect(manager.GetCache().Get(ctx, key, object)).To(Succeed())
			return object
		}

		// Non-operator namespaces are cached, and Secret metadata is stripped.
		Eventually(func(g Gomega) {
			g.Expect(manager.GetCache().Get(ctx, client.ObjectKeyFromObject(central), &mysqlv2alpha1.AdminConnection{})).To(Succeed())
			g.Expect(manager.GetCache().Get(ctx, client.ObjectKeyFromObject(servedDatabase), &mysqlv2alpha1.Database{})).To(Succeed())
			g.Expect(manager.GetCache().Get(ctx, client.ObjectKeyFromObject(otherDatabase), &mysqlv2alpha1.Database{})).To(Succeed())
			tenantSecret := cachedSecretMeta(client.ObjectKeyFromObject(otherSecret))
			g.Expect(tenantSecret.UID).To(Equal(otherSecret.UID))
			g.Expect(tenantSecret.Labels).To(BeEmpty(), "Secret transform no longer strips labels")
			g.Expect(tenantSecret.Annotations).To(BeEmpty(), "Secret transform no longer strips annotations")
			g.Expect(cachedConfigMapMeta(client.ObjectKeyFromObject(tenantConfigMap)).UID).To(Equal(tenantConfigMap.UID))
		}, waitFor, pollEvery).Should(Succeed())

		// Operator-namespace objects are never cached.
		Consistently(func(g Gomega) {
			notFound := func(key client.ObjectKey, obj client.Object) {
				err := manager.GetCache().Get(ctx, key, obj)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "cache Get %s/%s %T: %v", key.Namespace, key.Name, obj, err)
			}
			notFound(client.ObjectKeyFromObject(ownConnection), &mysqlv2alpha1.AdminConnection{})
			notFound(client.ObjectKeyFromObject(ownDatabase), &mysqlv2alpha1.Database{})
			notFound(client.ObjectKeyFromObject(ownSecret), func() *metav1.PartialObjectMetadata {
				p := &metav1.PartialObjectMetadata{}
				p.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("Secret"))
				return p
			}())
			notFound(client.ObjectKeyFromObject(ownConfigMap), func() *metav1.PartialObjectMetadata {
				p := &metav1.PartialObjectMetadata{}
				p.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("ConfigMap"))
				return p
			}())

			for _, list := range []client.ObjectList{
				&mysqlv2alpha1.AdminConnectionList{}, &mysqlv2alpha1.DatabaseList{},
				&mysqlv2alpha1.DatabaseUserList{}, &mysqlv2alpha1.ConnectionList{},
			} {
				g.Expect(manager.GetCache().List(ctx, list, client.InNamespace(ownNS))).To(Succeed())
				count, err := apimeta.ExtractList(list)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(count).To(BeEmpty(), "%T listed items in the operator namespace", list)
			}
			secretList := &metav1.PartialObjectMetadataList{}
			secretList.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("SecretList"))
			g.Expect(manager.GetCache().List(ctx, secretList, client.InNamespace(ownNS))).To(Succeed())
			g.Expect(secretList.Items).To(BeEmpty())

			cmList := &metav1.PartialObjectMetadataList{}
			cmList.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("ConfigMapList"))
			g.Expect(manager.GetCache().List(ctx, cmList, client.InNamespace(ownNS))).To(Succeed())
			g.Expect(cmList.Items).To(BeEmpty())
		}, 3*time.Second, pollEvery).Should(Succeed())

		// And none of the four kinds is reconciled there: finalizers and status stay untouched.
		Consistently(func(g Gomega) {
			freshDB := &mysqlv2alpha1.Database{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ownDatabase), freshDB)).To(Succeed())
			g.Expect(freshDB.Finalizers).To(BeEmpty())
			g.Expect(freshDB.Status.Message).To(BeEmpty())
			freshAdmin := &mysqlv2alpha1.AdminConnection{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ownConnection), freshAdmin)).To(Succeed())
			g.Expect(freshAdmin.Status.Message).To(BeEmpty())
		}, 3*time.Second, pollEvery).Should(Succeed())
		Expect(databaseOnServer(server, "cache_own_db")).To(BeFalse())

		// API traffic: the all-namespace list/watch carries metadata.namespace!=<operator>,
		// and the operator-namespace list/watch carries the contradictory selector.
		ownFieldExclusions, neverLabels := 0, 0
		for _, request := range manager.requests.all() {
			if request.method != "GET" {
				continue
			}
			fields := request.query.Get("fieldSelector")
			labelsSelector := request.query.Get("labelSelector")
			if strings.Contains(fields, "metadata.namespace!="+ownNS) {
				ownFieldExclusions++
			}
			if strings.Contains(labelsSelector, "mysql.apps.cuppett.dev/never=excluded") &&
				strings.Contains(labelsSelector, "mysql.apps.cuppett.dev/never!=excluded") {
				neverLabels++
			}
		}
		Expect(ownFieldExclusions).To(BeNumerically(">", 0), "no request carried fieldSelector excluding the operator namespace")
		Expect(neverLabels).To(BeNumerically(">", 0), "no request carried the contradictory label selector")
	})

	It("excludes the operator namespace from scoped cache by never listing it", func() {
		const (
			admin   = "scoped-boundary-admin"
			watched = "scoped-boundary-tenant"
			ownNS   = "scoped-boundary-operator"
		)
		cluster := onSeparateCluster()
		server := serverDB()
		createNamespace(admin)
		createNamespace(watched)
		createNamespace(ownNS)
		DeferCleanup(forgetOnServer, server, []string{"scoped_boundary_served"}, []string{})

		manager := cluster.start(managerSetup{
			adminNamespace: admin, operatorNamespace: ownNS, watchNamespaces: []string{watched},
		})

		adminConnection := createAdminConnection(admin, "central", watched)
		adminDB := createDatabase(watched, "served", "scoped_boundary_served", refTo(adminConnection))
		ownDB := newDatabase(ownNS, "own-database", "scoped_boundary_own", refTo(adminConnection))

		Eventually(func(g Gomega) {
			g.Expect(manager.GetCache().Get(ctx, client.ObjectKeyFromObject(adminDB), &mysqlv2alpha1.Database{})).To(Succeed())
		}, waitFor, pollEvery).Should(Succeed())

		err := manager.GetCache().Get(ctx, client.ObjectKeyFromObject(ownDB), &mysqlv2alpha1.Database{})
		Expect(err).To(HaveOccurred(), "scoped cache returned an object from the operator namespace")
		Expect(apierrors.IsNotFound(err)).To(BeFalse(), "expected namespace excluded from cache, got: %v", err)

		Consistently(func(g Gomega) {
			fresh := &mysqlv2alpha1.Database{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ownDB), fresh)).To(Succeed())
			g.Expect(fresh.Finalizers).To(BeEmpty())
			g.Expect(fresh.Status.Message).To(BeEmpty())
		}, 3*time.Second, pollEvery).Should(Succeed())

		for _, request := range manager.requests.all() {
			if strings.HasPrefix(request.path, "/api/v1/namespaces/"+ownNS+"/") ||
				strings.HasPrefix(request.path, "/apis/mysql.apps.cuppett.dev/v2alpha1/namespaces/"+ownNS+"/") {
				Fail("scoped cache queried the operator namespace: " + request.path)
			}
		}
	})
})
