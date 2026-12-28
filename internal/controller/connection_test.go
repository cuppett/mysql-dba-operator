package controller

import (
	"database/sql"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// tcpFront is a local TCP endpoint. With a target it forwards to it; without
// one it accepts connections and never says anything.
type tcpFront struct {
	listener net.Listener
	mutex    sync.Mutex
	open     []net.Conn
	// down, while set, has every new connection closed at once.
	down atomic.Bool
}

// cut drops the connections and refuses new ones until restore.
func (f *tcpFront) cut() {
	f.down.Store(true)
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for _, connection := range f.open {
		_ = connection.Close()
	}
	f.open = nil
}

func (f *tcpFront) restore() { f.down.Store(false) }

func newTCPFront(target string) *tcpFront {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).ToNot(HaveOccurred())
	front := &tcpFront{listener: listener}
	go func() {
		for {
			incoming, err := listener.Accept()
			if err != nil {
				return
			}
			if front.down.Load() {
				_ = incoming.Close()
				continue
			}
			front.keep(incoming)
			if target == "" {
				continue
			}
			outgoing, err := net.Dial("tcp", target)
			if err != nil {
				_ = incoming.Close()
				continue
			}
			front.keep(outgoing)
			go func() { _, _ = io.Copy(outgoing, incoming); _ = outgoing.Close() }()
			go func() { _, _ = io.Copy(incoming, outgoing); _ = incoming.Close() }()
		}
	}()
	DeferCleanup(front.stop)
	return front
}

func (f *tcpFront) keep(connection net.Conn) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.open = append(f.open, connection)
}

// stop refuses new connections and drops the ones already made.
func (f *tcpFront) stop() {
	_ = f.listener.Close()
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for _, connection := range f.open {
		_ = connection.Close()
	}
	f.open = nil
}

// adminConnection is an AdminConnection pointing at this endpoint.
func (f *tcpFront) adminConnection(uid string) *mysqlv2alpha1.AdminConnection {
	GinkgoHelper()
	host, port, err := net.SplitHostPort(f.listener.Addr().String())
	Expect(err).ToNot(HaveOccurred())
	number, err := strconv.Atoi(port)
	Expect(err).ToNot(HaveOccurred())
	return &mysqlv2alpha1.AdminConnection{
		ObjectMeta: metav1.ObjectMeta{Name: uid, Namespace: adminNamespace, UID: types.UID(uid)},
		Spec:       mysqlv2alpha1.AdminConnectionSpec{Host: host, Port: int32(number)},
	}
}

// openPools counts the connection pools that have not been closed.
func openPools() int {
	stacks := make([]byte, 1<<22)
	stacks = stacks[:runtime.Stack(stacks, true)]
	return strings.Count(string(stacks), "created by database/sql.OpenDB")
}

var _ = Describe("Server connections", func() {

	It("gives up on a server that does not answer", func() {
		silent := newTCPFront("")
		adminConnection := silent.adminConnection("silent-server")
		result := make(chan error, 1)
		go func() {
			_, err := adminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID,
				map[types.UID]*orm.ConnectionDefinition{})
			result <- err
		}()
		Eventually(result, 15*time.Second).Should(Receive(HaveOccurred()))
	})

	It("closes the pool of a connection that could not be made", func() {
		refusing := newTCPFront("")
		adminConnection := refusing.adminConnection("refusing-server")
		refusing.stop()

		before := openPools()
		for range 20 {
			_, err := adminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID,
				map[types.UID]*orm.ConnectionDefinition{})
			Expect(err).To(HaveOccurred())
		}
		Eventually(openPools).Should(BeNumerically("<", before+10))
	})

	It("closes a cached connection that stops answering", func() {
		front := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))
		adminConnection := front.adminConnection("lost-server")
		cache := map[types.UID]*orm.ConnectionDefinition{}
		db, err := adminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
		Expect(err).ToNot(HaveOccurred())
		var pool *sql.DB
		pool, err = db.DB()
		Expect(err).ToNot(HaveOccurred())

		front.stop()
		_, err = adminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
		Expect(err).To(HaveOccurred())
		// What is kept is the failure, and no connection.
		Expect(cache).To(HaveLen(1))
		Expect(cache[adminConnection.UID].DB).To(BeNil())
		Expect(cache[adminConnection.UID].Failure).To(MatchError(err))
		Expect(pool.Ping()).To(MatchError(ContainSubstring("database is closed")))
	})

	It("dials the endpoint from a ConfigMap and replaces the pool when it changes", func() {
		front := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))
		next := newTCPFront(net.JoinHostPort(ServerAdminConnection.Spec.Host,
			strconv.Itoa(int(ServerAdminConnection.Spec.Port))))

		cm := &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "cm-dial", Name: "endpoints"},
			Data: map[string]string{
				"db-host": "localhost",
				"db-port": strconv.Itoa(int(frontPort(front))),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(cm).Build()
		adminConnection := &mysqlv2alpha1.AdminConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "cm-server", Namespace: "cm-dial", UID: types.UID("cm-server")},
			Spec: mysqlv2alpha1.AdminConnectionSpec{
				EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{
					Name: "endpoints", HostKey: "db-host", PortKey: "db-port",
				},
			},
		}
		cache := map[types.UID]*orm.ConnectionDefinition{}
		DeferCleanup(mysqlv2alpha1.DropDatabaseConnections, cache,
			types.NamespacedName{Namespace: adminConnection.Namespace, Name: adminConnection.Name})

		db, err := adminConnection.GetDatabaseConnection(ctx, c, testClusterID, cache)
		Expect(err).ToNot(HaveOccurred())
		pool, err := db.DB()
		Expect(err).ToNot(HaveOccurred())
		Expect(cache[adminConnection.UID].Config.Addr).To(Equal(
			"localhost:" + strconv.Itoa(int(frontPort(front)))))

		// Point the ConfigMap at another port on the same server; the next pass
		// must dial it and close the old pool.
		cm.Data["db-port"] = strconv.Itoa(int(frontPort(next)))
		Expect(c.Update(ctx, cm)).To(Succeed())
		updated, err := adminConnection.GetDatabaseConnection(ctx, c, testClusterID, cache)
		Expect(err).ToNot(HaveOccurred())
		newPool, err := updated.DB()
		Expect(err).ToNot(HaveOccurred())
		Expect(newPool).NotTo(Equal(pool))
		Expect(pool.Ping()).To(MatchError(ContainSubstring("database is closed")))
		Expect(newPool.Ping()).To(Succeed())
		Expect(cache[adminConnection.UID].Config.Addr).To(Equal(
			"localhost:" + strconv.Itoa(int(frontPort(next)))))
	})
})
