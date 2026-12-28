package controller

import (
	"io"
	"net"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var _ = Describe("Database", func() {

	Describe("Creation Scenario", func() {

		var database *Database

		It("Happy Path", func(ctx SpecContext) {

			database = &Database{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-database",
					Namespace: ServerAdminConnection.Namespace,
				},
				Spec: DatabaseSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Name: "test-database",
				},
			}

			err := k8sClient.Create(ctx, database)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				databaseObject := &Database{}
				databaseNamespacedName := types.NamespacedName{
					Namespace: database.Namespace,
					Name:      database.Name,
				}
				err := k8sClient.Get(ctx, databaseNamespacedName, databaseObject)
				Expect(err).ToNot(HaveOccurred())
				return databaseObject.Status.Message
			}).WithContext(ctx).Should(Equal("Database in sync"))
		}, NodeTimeout(time.Second*30))
	})

})

// outputConfigMap fetches the ConfigMap named after the Database, waiting for
// it to exist. envtest runs no garbage collector, so the caller cleans it up.
func outputConfigMap(namespace, name string) *v1.ConfigMap {
	GinkgoHelper()
	configMap := &v1.ConfigMap{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, configMap)).To(Succeed())
	}, waitFor, pollEvery).Should(Succeed())
	DeferCleanup(deleteAndWait, configMap)
	return configMap
}

var _ = Describe("Database output ConfigMap", func() {

	It("projects the name and endpoint, owned by the Database", func(ctx SpecContext) {
		const namespace = "db-output-cm"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		database := createDatabase(namespace, "orders", "output_orders", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"output_orders"}, []string{})

		configMap := outputConfigMap(namespace, "orders")
		Expect(configMap.Data).To(HaveKeyWithValue("database", "output_orders"))
		Expect(configMap.Data).To(HaveKeyWithValue("host", admin.Spec.Host))
		Expect(configMap.Data).To(HaveKeyWithValue("port", strconv.Itoa(int(admin.Spec.Port))))
		Expect(metav1.IsControlledBy(configMap, database)).To(BeTrue())
		Expect(configMap.OwnerReferences[0].BlockOwnerDeletion).ToNot(BeNil())
		Expect(*configMap.OwnerReferences[0].BlockOwnerDeletion).To(BeTrue())
	}, NodeTimeout(60*time.Second))

	It("is updated when the endpoint changes", func(ctx SpecContext) {
		const namespace = "db-output-change"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		database := createDatabase(namespace, "orders", "output_change", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"output_change"}, []string{})
		configMap := outputConfigMap(namespace, "orders")
		Expect(configMap.Data["host"]).To(Equal(admin.Spec.Host))

		// A different hostname for the same server, so the endpoint changes but
		// the database stays reachable. The AdminConnection spec edit bumps its
		// generation, which the Database watches. The listener binds localhost
		// so that it answers on whichever loopback address localhost resolves to.
		listener, err := net.Listen("tcp", net.JoinHostPort("localhost", "0"))
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = listener.Close() })
		serverAddr := net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port)))
		go func() {
			for {
				incoming, err := listener.Accept()
				if err != nil {
					return
				}
				outgoing, err := net.Dial("tcp", serverAddr)
				if err != nil {
					_ = incoming.Close()
					continue
				}
				go func() { _, _ = io.Copy(outgoing, incoming); _ = outgoing.Close() }()
				go func() { _, _ = io.Copy(incoming, outgoing); _ = incoming.Close() }()
			}
		}()
		_, portText, err := net.SplitHostPort(listener.Addr().String())
		Expect(err).ToNot(HaveOccurred())
		frontPortNumber, err := strconv.Atoi(portText)
		Expect(err).ToNot(HaveOccurred())

		update(admin, func(admin *AdminConnection) {
			admin.Spec.Host, admin.Spec.Port = "localhost", int32(frontPortNumber)
		})
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "orders"}, configMap)).To(Succeed())
			g.Expect(configMap.Data["host"]).To(Equal("localhost"))
			g.Expect(configMap.Data["port"]).To(Equal(strconv.Itoa(frontPortNumber)))
			g.Expect(configMap.Data["database"]).To(Equal("output_change"))
		}, waitFor, pollEvery).Should(Succeed())
		Expect(database.Status.Name).To(Equal("output_change"))
	}, NodeTimeout(90*time.Second))

	It("is not rewritten when nothing changed", func(ctx SpecContext) {
		const namespace = "db-output-quiet"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		database := createDatabase(namespace, "orders", "output_quiet", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"output_quiet"}, []string{})
		configMap := outputConfigMap(namespace, "orders")
		version := configMap.ResourceVersion

		// A reconcile that finds nothing to change must not write the ConfigMap.
		trigger(database)
		letTheManagerSee()
		Consistently(func(g Gomega) {
			fresh := &v1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "orders"}, fresh)).To(Succeed())
			g.Expect(fresh.ResourceVersion).To(Equal(version))
		}, 3*time.Second, pollEvery).Should(Succeed())
	}, NodeTimeout(60*time.Second))

	It("keeps the last good projection when the endpoint cannot be resolved", func(ctx SpecContext) {
		const namespace = "db-output-broken"
		createNamespace(namespace)
		configMap := endpointConfigMap(namespace)
		admin := configMapAdminConnection(namespace)
		database := createDatabase(namespace, "orders", "output_broken", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"output_broken"}, []string{})
		out := outputConfigMap(namespace, "orders")
		Expect(out.Data["host"]).To(Equal(ServerAdminConnection.Spec.Host))
		version := out.ResourceVersion

		// Breaking the ConfigMap makes the endpoint unresolvable. The Database
		// cannot reconcile against the server, and keeps the last good ConfigMap.
		update(configMap, func(configMap *v1.ConfigMap) { configMap.Data["db-port"] = "abc" })
		waitForReady(admin, metav1.ConditionFalse, AdminConnectionReasonEndpointInvalid)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
			condition := meta.FindStatusCondition(database.Status.Conditions, DatabaseValid)
			g.Expect(condition).ToNot(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition.Reason).To(Equal(DatabaseReasonAdminConnectionNotReady))
		}, waitFor, pollEvery).Should(Succeed())
		Consistently(func(g Gomega) {
			fresh := &v1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "orders"}, fresh)).To(Succeed())
			g.Expect(fresh.ResourceVersion).To(Equal(version))
			g.Expect(fresh.Data["host"]).To(Equal(ServerAdminConnection.Spec.Host))
		}, 3*time.Second, pollEvery).Should(Succeed())
	}, NodeTimeout(90*time.Second))

	It("is owned for garbage collection when the Database is deleted", func(ctx SpecContext) {
		const namespace = "db-output-gc"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		database := createDatabase(namespace, "orders", "output_gc", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"output_gc"}, []string{})
		configMap := outputConfigMap(namespace, "orders")

		// The controller owner reference with blockOwnerDeletion is what makes
		// the garbage collector remove the ConfigMap with the Database.
		// envtest runs only the API server and etcd, with no garbage collector,
		// so collection itself cannot be observed here; the reference is what
		// this asserts, and DeferCleanup removes the ConfigMap afterwards.
		controller := metav1.GetControllerOf(configMap)
		Expect(controller).ToNot(BeNil())
		Expect(controller.Kind).To(Equal("Database"))
		Expect(controller.Name).To(Equal(database.Name))
		Expect(controller.UID).To(Equal(database.UID))
		Expect(controller.Controller).ToNot(BeNil())
		Expect(*controller.Controller).To(BeTrue())
		Expect(controller.BlockOwnerDeletion).ToNot(BeNil())
		Expect(*controller.BlockOwnerDeletion).To(BeTrue())

		deleteAndWait(database)
	}, NodeTimeout(60*time.Second))
})
