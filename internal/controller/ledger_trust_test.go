package controller

// LedgerVerifiable has one writer: the AdminConnection reconciler, from the
// whole-ledger check. These specs exercise it with a live reconciler over a
// real server: a cluster_id edit and two bad signatures each settle the
// condition False without a write loop, and a resource reconcile alone
// writes nothing to the AdminConnection.

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// reconcileAdminConnection runs one pass of the AdminConnection reconciler
// over the cluster's AdminConnection, as the live manager would.
func (c *isolatedCluster) reconcileAdminConnection() {
	GinkgoHelper()
	c.reconcileAdminConnectionWithRecorder()
}

// reconcileAdminConnectionWithRecorder is reconcileAdminConnection, returning
// the fake recorder so a spec can assert on the Events it emitted.
func (c *isolatedCluster) reconcileAdminConnectionWithRecorder() *events.FakeRecorder {
	GinkgoHelper()
	recorder := events.NewFakeRecorder(100)
	reconciler := &AdminConnectionReconciler{Client: c.client, Scheme: scheme.Scheme,
		Connections: c.databases.Connections, ClusterID: testClusterID,
		OperatorNamespace: operatorNamespace, Recorder: recorder}
	_, err := reconciler.Reconcile(ctx, requestFor(c.adminConnection))
	Expect(err).ToNot(HaveOccurred())
	return recorder
}

// expectEventAction asserts the next event the recorder emitted carries the
// given type, reason and a non-empty action: events/v1 rejects an empty
// Action, and the fake recorder is the only place that would show it.
func expectEventAction(recorder *events.FakeRecorder, eventType, reason, action string) {
	GinkgoHelper()
	var event string
	Eventually(recorder.Events).Should(Receive(&event))
	head, _, _ := strings.Cut(event, ":")
	fields := strings.Fields(head)
	Expect(fields).To(HaveLen(3), "event %q should carry type, reason and action", event)
	Expect(fields[0]).To(Equal(eventType))
	Expect(fields[1]).To(Equal(reason))
	Expect(fields[2]).To(Equal(action))
}

// fetchIsolatedAdminConnection returns the AdminConnection as the cluster's
// fake API now holds it.
func (c *isolatedCluster) fetchIsolatedAdminConnection() *mysqlv2alpha1.AdminConnection {
	GinkgoHelper()
	fresh := &mysqlv2alpha1.AdminConnection{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(c.adminConnection), fresh)).To(Succeed())
	return fresh
}

// ledgerVerifiable returns the LedgerVerifiable condition of the fetched
// AdminConnection.
func ledgerVerifiable(admin *mysqlv2alpha1.AdminConnection) *metav1.Condition {
	return meta.FindStatusCondition(admin.Status.Conditions, mysqlv2alpha1.AdminConnectionLedgerVerifiable)
}

var _ = Describe("LedgerVerifiable single writer", func() {
	It("reports a cluster_id edit as untrusted-own and settles", func() {
		server := serverDB()
		const name = "trust-clusterid_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("trust-clusterid", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET cluster_id = 'other-cluster' WHERE uuid = "+quoteSQL(string(database.UID)))

		cluster.reconcileAdminConnection()
		condition := ledgerVerifiable(cluster.fetchIsolatedAdminConnection())
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(mysqlv2alpha1.AdminConnectionReasonUntrustedRow))
		Expect(condition.Message).To(ContainSubstring(string(database.UID)))
		Expect(condition.Message).To(ContainSubstring("cluster_id changed"))

		// The condition stays False with the same message, and the status is
		// not rewritten: the resourceVersion settles.
		revision := cluster.fetchIsolatedAdminConnection().ResourceVersion
		cluster.reconcileAdminConnection()
		cluster.reconcileAdminConnection()
		admin := cluster.fetchIsolatedAdminConnection()
		Expect(admin.ResourceVersion).To(Equal(revision))
		Expect(ledgerVerifiable(admin).Message).To(Equal(condition.Message))
	})

	It("reports two bad signatures with a stable message and settles", func() {
		server := serverDB()
		first := isolatedDatabase("trust-two-a", "trust-two-a_db")
		second := isolatedDatabase("trust-two-b", "trust-two-b_db")
		DeferCleanup(forgetOnServer, server, []string{"trust-two-a_db", "trust-two-b_db"}, []string{})

		cluster := newIsolatedCluster(first, second)
		Expect(cluster.reconcile(first)).To(Succeed())
		Expect(cluster.reconcile(second)).To(Succeed())
		for _, database := range []*mysqlv2alpha1.Database{first, second} {
			execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = '' "+
				"WHERE uuid = "+quoteSQL(string(database.UID)))
		}

		cluster.reconcileAdminConnection()
		condition := ledgerVerifiable(cluster.fetchIsolatedAdminConnection())
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Message).To(Or(
			ContainSubstring(string(first.UID)), ContainSubstring(string(second.UID))))

		revision := cluster.fetchIsolatedAdminConnection().ResourceVersion
		cluster.reconcileAdminConnection()
		cluster.reconcileAdminConnection()
		admin := cluster.fetchIsolatedAdminConnection()
		Expect(admin.ResourceVersion).To(Equal(revision))
		Expect(ledgerVerifiable(admin).Message).To(Equal(condition.Message))
	})

	It("clears back to True once a tampered row is repaired", func() {
		server := serverDB()
		const name = "trust-cleared_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("trust-cleared", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = '' "+
			"WHERE uuid = "+quoteSQL(string(database.UID)))
		cluster.reconcileAdminConnection()
		condition := ledgerVerifiable(cluster.fetchIsolatedAdminConnection())
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))

		// Repair the row under this cluster's key: the next whole-ledger
		// check reports the condition True again.
		Expect(resignDatabaseRow(server, testClusterID, string(database.UID))).To(Succeed())
		cluster.reconcileAdminConnection()
		condition = ledgerVerifiable(cluster.fetchIsolatedAdminConnection())
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(condition.Reason).To(Equal(mysqlv2alpha1.AdminConnectionReasonLedgerVerifiable))
	})

	It("a resource reconcile alone does not write the AdminConnection status", func() {
		server := serverDB()
		const name = "trust-resource-only_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("trust-resource-only", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = '' "+
			"WHERE uuid = "+quoteSQL(string(database.UID)))
		before := cluster.fetchIsolatedAdminConnection()

		Expect(cluster.reconcile(database)).To(Succeed())

		after := cluster.fetchIsolatedAdminConnection()
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
		Expect(after.Status).To(Equal(before.Status))
	})

	It("untrusted-row Events carry a non-empty action", func() {
		server := serverDB()
		const name = "trust-action_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("trust-action", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET signature = '' "+
			"WHERE uuid = "+quoteSQL(string(database.UID)))

		// The resource reconcile reports the row by Event, with an action.
		Expect(cluster.reconcile(database)).To(Succeed())
		expectEventAction(cluster.databases.Recorder.(*events.FakeRecorder),
			"Warning", "UntrustedLedgerRow", "UntrustedLedgerRow")

		// The AdminConnection whole-ledger check does the same.
		recorder := cluster.reconcileAdminConnectionWithRecorder()
		expectEventAction(recorder, "Warning", "UntrustedLedgerRow", "UntrustedLedgerRow")
	})
})
