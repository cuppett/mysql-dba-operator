package controller

import (
	"context"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var _ = Describe("ServerAdminConnection", func() {

	Describe("Testing ServerAdminConnection for database and user happy paths", func() {

		It("should have good status", func(ctx SpecContext) {
			Eventually(func() string {
				adminConnectionNamespacedName := types.NamespacedName{
					Namespace: ServerAdminConnection.Namespace,
					Name:      ServerAdminConnection.Name,
				}
				err := k8sClient.Get(ctx, adminConnectionNamespacedName, ServerAdminConnection)
				Expect(err).ToNot(HaveOccurred())
				return ServerAdminConnection.Status.Message
			}).WithContext(ctx).Should(Equal("Successfully pinged database"))
		}, NodeTimeout(time.Second*30))

		It("should have character set and collation data", func(ctx SpecContext) {
			Expect(ServerAdminConnection.Status.CharacterSet).ShouldNot(BeEmpty())
			Expect(ServerAdminConnection.Status.Collation).ShouldNot(BeEmpty())
			Expect(ServerAdminConnection.Status.AvailableCharsets).ShouldNot(BeEmpty())
		})

	})
})

// waitForReady waits for the AdminConnection's Ready condition to reach the
// given status and reason.
func waitForReady(adminConnection *mysqlv2alpha1.AdminConnection, status metav1.ConditionStatus, reason string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(adminConnection), adminConnection)).To(Succeed())
		condition := meta.FindStatusCondition(adminConnection.Status.Conditions, mysqlv2alpha1.AdminConnectionReady)
		g.Expect(condition).ToNot(BeNil())
		g.Expect(condition.Status).To(Equal(status))
		g.Expect(condition.Reason).To(Equal(reason), condition.Message)
	}, waitFor, pollEvery).Should(Succeed())
}

// endpointConfigMap creates a ConfigMap holding the test server's endpoint.
func endpointConfigMap(namespace string) *v1.ConfigMap {
	GinkgoHelper()
	configMap := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "endpoints"},
		Data: map[string]string{
			"db-host": ServerAdminConnection.Spec.Host,
			"db-port": strconv.Itoa(int(ServerAdminConnection.Spec.Port)),
		},
	}
	Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
	DeferCleanup(deleteAndWait, configMap)
	return configMap
}

// configMapAdminConnection creates an AdminConnection reading its endpoint from
// the named ConfigMap.
func configMapAdminConnection(namespace string) *mysqlv2alpha1.AdminConnection {
	GinkgoHelper()
	adminConnection := &mysqlv2alpha1.AdminConnection{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "server"},
		Spec: mysqlv2alpha1.AdminConnectionSpec{
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{
				Name: "endpoints", HostKey: "db-host", PortKey: "db-port",
			},
		},
	}
	Expect(k8sClient.Create(ctx, adminConnection)).To(Succeed())
	DeferCleanup(deleteAndWait, adminConnection)
	return adminConnection
}

var _ = Describe("AdminConnection endpoint from a ConfigMap", func() {

	It("enqueues on a ConfigMap change when nothing else brings a pass", func() {
		// With retries put off (noRetrySoon) and recheck far away, only the
		// ConfigMap watch can bring a new pass over the AdminConnection.
		const namespace = "admin-cm-watch"
		cluster := onSeparateCluster()
		createNamespace(namespace)
		cluster.start(managerSetup{adminNamespace: namespace, rateLimiter: noRetrySoon, recheck: time.Hour})

		configMap := endpointConfigMap(namespace)
		adminConnection := configMapAdminConnection(namespace)
		waitForReady(adminConnection, metav1.ConditionTrue, mysqlv2alpha1.AdminConnectionReasonReady)
		waitForMessage(adminConnection, messagePinged)
		// Break the port key so endpoint resolution fails outright.
		update(configMap, func(configMap *v1.ConfigMap) { configMap.Data["db-port"] = "not-a-port" })
		waitForReady(adminConnection, metav1.ConditionFalse, mysqlv2alpha1.AdminConnectionReasonEndpointInvalid)

		// Fix only the ConfigMap; the AdminConnection object is never touched.
		update(configMap, func(configMap *v1.ConfigMap) {
			configMap.Data["db-port"] = strconv.Itoa(int(ServerAdminConnection.Spec.Port))
		})
		waitForReady(adminConnection, metav1.ConditionTrue, mysqlv2alpha1.AdminConnectionReasonReady)
		waitForMessage(adminConnection, messagePinged)
	})

	It("resolves, follows the ConfigMap, and reports Ready", func(ctx SpecContext) {
		const namespace = "admin-endpoint-cm"
		createNamespace(namespace)
		configMap := endpointConfigMap(namespace)
		adminConnection := configMapAdminConnection(namespace)

		waitForReady(adminConnection, metav1.ConditionTrue, mysqlv2alpha1.AdminConnectionReasonReady)
		waitForMessage(adminConnection, messagePinged)

		// A bad port in the ConfigMap is picked up by the watch: the endpoint
		// resolves but the server cannot be reached, so it is not Ready.
		update(configMap, func(configMap *v1.ConfigMap) { configMap.Data["db-port"] = "1" })
		waitForReady(adminConnection, metav1.ConditionFalse, mysqlv2alpha1.AdminConnectionReasonConnectionFailed)

		// Restoring the ConfigMap brings Ready back, without touching the
		// AdminConnection itself.
		update(configMap, func(configMap *v1.ConfigMap) {
			configMap.Data["db-port"] = strconv.Itoa(int(ServerAdminConnection.Spec.Port))
		})
		waitForReady(adminConnection, metav1.ConditionTrue, mysqlv2alpha1.AdminConnectionReasonReady)
	}, NodeTimeout(90*time.Second))

	DescribeTable("is not Ready when the endpoint cannot be resolved",
		func(namespace string, data map[string]string, createConfigMap bool) {
			createNamespace(namespace)
			if createConfigMap {
				configMap := &v1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "endpoints"},
					Data:       data,
				}
				Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
				DeferCleanup(deleteAndWait, configMap)
			}
			adminConnection := configMapAdminConnection(namespace)
			waitForReady(adminConnection, metav1.ConditionFalse, mysqlv2alpha1.AdminConnectionReasonEndpointInvalid)
		},
		Entry("the ConfigMap is missing", "admin-endpoint-missing", nil, false),
		Entry("the host key is missing", "admin-endpoint-nohost", map[string]string{"db-port": "3306"}, true),
		Entry("the port is not a number", "admin-endpoint-badport", map[string]string{"db-host": "db.example.invalid", "db-port": "abc"}, true),
	)

	It("enqueues only AdminConnections naming the ConfigMap in its namespace", func() {
		connection := func(namespace, name, configMapName string) *mysqlv2alpha1.AdminConnection {
			spec := mysqlv2alpha1.AdminConnectionSpec{Host: "server"}
			if configMapName != "" {
				spec = mysqlv2alpha1.AdminConnectionSpec{
					EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: configMapName, HostKey: "db-host"},
				}
			}
			return &mysqlv2alpha1.AdminConnection{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Spec:       spec,
			}
		}
		reconciler := &AdminConnectionReconciler{Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(
				connection("one", "matches", "endpoints"),
				connection("one", "other-cm", "different"),
				connection("one", "inline", ""),
				connection("two", "matches", "endpoints"),
			).Build()}
		about := func(namespace, name string) []reconcile.Request {
			return reconciler.findObjectsForConfigMap(context.Background(),
				&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
		}
		request := func(namespace, name string) reconcile.Request {
			return reconcile.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}
		}

		Expect(about("one", "endpoints")).To(ConsistOf(request("one", "matches")))
		Expect(about("two", "endpoints")).To(ConsistOf(request("two", "matches")))
		Expect(about("one", "unrelated")).To(BeEmpty())
	})
})
