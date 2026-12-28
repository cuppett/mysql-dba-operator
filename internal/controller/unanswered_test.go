package controller

// A server that does not answer costs one wait now and then, not one for every
// resource that uses it.

import (
	"fmt"
	"net"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// frontPort is the port a tcpFront listens on.
func frontPort(front *tcpFront) int32 {
	GinkgoHelper()
	_, port, err := net.SplitHostPort(front.listener.Addr().String())
	Expect(err).ToNot(HaveOccurred())
	number, err := strconv.Atoi(port)
	Expect(err).ToNot(HaveOccurred())
	return int32(number)
}

var _ = Describe("A server that does not answer", func() {

	It("does not hold up what is on another server", func() {
		const namespace = "held-up"
		const waiting = 8
		cluster := onSeparateCluster()
		server := serverDB()
		createNamespace(namespace)
		cluster.start(managerSetup{adminNamespace: namespace})
		healthy := createAdminConnection(namespace, "healthy")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(healthy), healthy)).To(Succeed())
			g.Expect(healthy.Status.ServerVersion).ToNot(BeEmpty())
		}, waitFor, pollEvery).Should(Succeed())

		silent := newTCPFront("")
		unanswered := &mysqlv2alpha1.AdminConnection{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "unanswered"},
			Spec:       mysqlv2alpha1.AdminConnectionSpec{Host: "localhost", Port: frontPort(silent)},
		}
		Expect(k8sClient.Create(ctx, unanswered)).To(Succeed())
		DeferCleanup(deleteAndWait, unanswered)
		for i := range waiting {
			newDatabase(namespace, fmt.Sprintf("waiting-%d", i), fmt.Sprintf("held_waiting_%d", i),
				refTo(unanswered))
		}
		letTheManagerSee()

		DeferCleanup(forgetOnServer, server, []string{"held_served"}, []string{})
		started := time.Now()
		database := newDatabase(namespace, "served", "held_served", refTo(healthy))
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
			g.Expect(database.Status.Message).To(Equal(messageInSync))
		}, waitFor, pollEvery).Should(Succeed())
		took := time.Since(started)

		AddReportEntry("served after", took.String())
		Expect(took).To(BeNumerically("<", 15*time.Second))
	})

	It("is not asked again at once, and the same error is returned", func() {
		silent := newTCPFront("")
		adminConnection := silent.adminConnection("asked-once")
		cache := map[types.UID]*orm.ConnectionDefinition{}
		connect := func() (error, time.Duration) {
			started := time.Now()
			_, err := adminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			return err, time.Since(started)
		}

		first, took := connect()
		Expect(first).To(HaveOccurred())
		Expect(took).To(BeNumerically(">=", time.Second))

		second, took := connect()
		Expect(second).To(BeIdenticalTo(first))
		Expect(took).To(BeNumerically("<", time.Second))

		// Still remembered a moment before ConnectionFailureHold is over, and
		// asked again once it is.
		Expect(mysqlv2alpha1.ConnectionFailureHold).To(Equal(30 * time.Second))
		cache[adminConnection.UID].FailedAt = time.Now().Add(-29 * time.Second)
		third, took := connect()
		Expect(third).To(BeIdenticalTo(first))
		Expect(took).To(BeNumerically("<", time.Second))
		cache[adminConnection.UID].FailedAt = time.Now().Add(-31 * time.Second)
		// Both can be the same timeout value, so the time taken tells them apart.
		fourth, took := connect()
		Expect(fourth).To(HaveOccurred())
		Expect(took).To(BeNumerically(">=", time.Second))
	})

	It("is asked at once when the endpoint or the credentials change", func() {
		server := serverDB()
		serverAdministrator(server, "changed-admin", testPassword)
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: adminNamespace, Name: "changed-admin"},
			Data:       map[string][]byte{"username": []byte("changed-admin"), "password": []byte("wrong")},
		}
		client := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(secret).Build()
		key := func(name string) mysqlv2alpha1.SecretKeySource {
			return mysqlv2alpha1.SecretKeySource{SecretKeyRef: &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: secret.Name}, Key: name,
			}}
		}
		front := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))
		adminConnection := front.adminConnection("changed-server")
		adminConnection.Spec.AdminUser, adminConnection.Spec.AdminPassword = key("username"), key("password")
		cache := map[types.UID]*orm.ConnectionDefinition{}
		DeferCleanup(mysqlv2alpha1.DropDatabaseConnections, cache,
			types.NamespacedName{Namespace: adminNamespace, Name: adminConnection.Name})
		connect := func() error {
			_, err := adminConnection.GetDatabaseConnection(ctx, client, testClusterID, cache)
			return err
		}

		// Credentials.
		Expect(connect()).ToNot(Succeed())
		secret.Data["password"] = []byte(testPassword)
		Expect(client.Update(ctx, secret)).To(Succeed())
		Expect(connect()).To(Succeed())

		// Endpoint.
		working := adminConnection.Spec.Port
		adminConnection.Spec.Port = 1
		Expect(connect()).ToNot(Succeed())
		adminConnection.Spec.Port = working
		Expect(connect()).To(Succeed())
	})

	It("is noticed to have returned once the hold is over", func() {
		const hold = time.Second
		front := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))
		adminConnection := front.adminConnection("returning-server")
		cache := map[types.UID]*orm.ConnectionDefinition{}
		DeferCleanup(mysqlv2alpha1.DropDatabaseConnections, cache,
			types.NamespacedName{Namespace: adminNamespace, Name: adminConnection.Name})
		connect := func() error {
			_, err := adminConnection.GetDatabaseConnectionWithin(ctx, k8sClient, testClusterID, cache,
				orm.ConnectionLimits{FailureHold: hold})
			return err
		}

		front.cut()
		Expect(connect()).ToNot(Succeed())
		front.restore()
		Expect(connect()).ToNot(Succeed())
		Eventually(connect, waitFor, pollEvery).Should(Succeed())
	})

	It("is forgotten with its AdminConnection", func() {
		front := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))
		open := front.adminConnection("forgotten-open")
		unreachable := front.adminConnection("forgotten-unreachable")
		unreachable.Spec.Port = 1
		cache := map[types.UID]*orm.ConnectionDefinition{}
		db, err := open.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
		Expect(err).ToNot(HaveOccurred())
		pool, err := db.DB()
		Expect(err).ToNot(HaveOccurred())
		_, err = unreachable.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
		Expect(err).To(HaveOccurred())
		Expect(cache).To(HaveLen(2))

		// Neither is in the API server, so each is as good as deleted.
		reconciler := &AdminConnectionReconciler{Client: k8sClient, Connections: cache}
		for _, adminConnection := range []*mysqlv2alpha1.AdminConnection{open, unreachable} {
			_, err := reconciler.Reconcile(ctx, requestFor(adminConnection))
			Expect(err).ToNot(HaveOccurred())
		}

		Expect(cache).To(BeEmpty())
		Expect(pool.Ping()).To(MatchError(ContainSubstring("database is closed")))
	})

	It("leaves one entry for a name, whatever object had it before", func() {
		silent := newTCPFront("")
		silent.cut()
		cache := map[types.UID]*orm.ConnectionDefinition{}
		for i := range 5 {
			adminConnection := silent.adminConnection("made-again")
			adminConnection.UID = types.UID(fmt.Sprintf("made-again-%d", i))
			_, err := adminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).To(HaveOccurred())
		}
		Expect(cache).To(HaveLen(1))
		Expect(cache).To(HaveKey(types.UID("made-again-4")))
	})
})
