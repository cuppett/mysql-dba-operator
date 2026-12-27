package controller

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// resumingFrom starts a watch after the given version.
func resumingFrom(version string) client.ListOption {
	return &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: version}}
}

// writesDuring counts the changes made to the objects of the list's kind in the
// namespace over the period.
func writesDuring(list client.ObjectList, namespace string, period time.Duration) int {
	GinkgoHelper()
	watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).ToNot(HaveOccurred())
	Expect(k8sClient.List(ctx, list, client.InNamespace(namespace))).To(Succeed())
	changes, err := watcher.Watch(ctx, list, client.InNamespace(namespace), resumingFrom(list.GetResourceVersion()))
	Expect(err).ToNot(HaveOccurred())
	defer changes.Stop()

	writes := 0
	end := time.After(period)
	for {
		select {
		case _, open := <-changes.ResultChan():
			Expect(open).To(BeTrue(), "the watch ended early")
			writes++
		case <-end:
			return writes
		}
	}
}

// slowServer is a way to the test server on which everything the server says
// arrives late, so that a reconcile takes longer than the one second to which a
// status timestamp is kept.
func slowServer(delay time.Duration) int32 {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(listener.Close)
	server := net.JoinHostPort(ServerAdminConnection.Spec.Host,
		strconv.Itoa(int(ServerAdminConnection.Spec.Port)))
	go func() {
		for {
			incoming, err := listener.Accept()
			if err != nil {
				return
			}
			outgoing, err := net.Dial("tcp", server)
			if err != nil {
				_ = incoming.Close()
				continue
			}
			go func() { _, _ = io.Copy(outgoing, incoming); _ = outgoing.Close() }()
			go func() {
				defer func() { _ = incoming.Close() }()
				buffer := make([]byte, 1<<16)
				for {
					read, err := outgoing.Read(buffer)
					if read > 0 {
						time.Sleep(delay)
						if _, err := incoming.Write(buffer[:read]); err != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return int32(listener.Addr().(*net.TCPAddr).Port)
}

var _ = Describe("Settled resources", func() {

	const watched = 5 * time.Second

	It("are not written again: an AdminConnection", func() {
		const namespace = "idle-admin"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admin), admin)).To(Succeed())
			g.Expect(admin.Status.ServerVersion).ToNot(BeEmpty())
		}, waitFor, pollEvery).Should(Succeed())
		letTheManagerSee()

		writes := writesDuring(&mysqlv2alpha1.AdminConnectionList{}, namespace, watched)
		AddReportEntry("writes", fmt.Sprintf("AdminConnection written %d times in %s", writes, watched))
		Expect(writes).To(BeZero())
	})

	It("are not written again: a Database and a DatabaseUser", func() {
		settled := settle("idle-users", "idle-user")
		namespace := settled.user.Namespace
		letTheManagerSee()

		// Both kinds over the same period.
		var users int
		counted := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(counted)
			users = writesDuring(&mysqlv2alpha1.DatabaseUserList{}, namespace, watched)
		}()
		databases := writesDuring(&mysqlv2alpha1.DatabaseList{}, namespace, watched)
		<-counted
		AddReportEntry("writes", fmt.Sprintf("Database written %d times, DatabaseUser %d times in %s each",
			databases, users, watched))
		Expect(databases).To(BeZero())
		Expect(users).To(BeZero())
	})

	It("are not written again, however slow the server: a Database", func() {
		const namespace = "idle-slow"
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		update(admin, func(admin *mysqlv2alpha1.AdminConnection) {
			admin.Spec.Host, admin.Spec.Port = "localhost", slowServer(200*time.Millisecond)
		})
		database := newDatabase(namespace, "slow", "idle_slow", refTo(admin))
		DeferCleanup(forgetOnServer, serverDB(), []string{"idle_slow"}, []string{})
		waitForDatabase(database, messageInSync)
		time.Sleep(5 * time.Second)

		writes := writesDuring(&mysqlv2alpha1.DatabaseList{}, namespace, 2*watched)
		AddReportEntry("writes", fmt.Sprintf("Database on a slow server written %d times in %s",
			writes, 2*watched))
		Expect(writes).To(BeZero())
	})
})
