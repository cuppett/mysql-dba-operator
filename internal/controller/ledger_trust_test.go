package controller

// LedgerVerifiable has one writer: the AdminConnection reconciler, from the
// whole-ledger check. These specs exercise it with a live reconciler over a
// real server: a cluster_id edit and two bad signatures each settle the
// condition False without a write loop, and a resource reconcile alone
// writes nothing to the AdminConnection.

import (
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
// the capturing recorder so a spec can assert on the Events it emitted.
func (c *isolatedCluster) reconcileAdminConnectionWithRecorder() *capturingRecorder {
	GinkgoHelper()
	recorder := newCapturingRecorder()
	reconciler := &AdminConnectionReconciler{Client: c.client, Scheme: scheme.Scheme,
		Connections: c.databases.Connections, ClusterID: testClusterID,
		OperatorNamespace: operatorNamespace, Recorder: recorder}
	_, err := reconciler.Reconcile(ctx, requestFor(c.adminConnection))
	Expect(err).ToNot(HaveOccurred())
	return recorder
}

// recordedEvent is one Eventf call, keeping the type, reason and action
// the caller passed.
type recordedEvent struct {
	eventType, reason, action string
}

// capturingRecorder is an EventRecorder that keeps every Eventf call.
// events.FakeRecorder's channel drops the action, so it cannot show that
// one is present; events/v1 rejects an empty Action, so the action is
// asserted here instead.
type capturingRecorder struct {
	events []recordedEvent
}

func newCapturingRecorder() *capturingRecorder { return &capturingRecorder{} }

func (r *capturingRecorder) Event(_, _ runtime.Object, _, _, _ string) {}

func (r *capturingRecorder) Eventf(_, _ runtime.Object, eventType, reason, action, note string, _ ...interface{}) {
	r.events = append(r.events, recordedEvent{eventType: eventType, reason: reason, action: action})
}

func (r *capturingRecorder) AnnotatedEventf(_, _ runtime.Object, _ map[string]string, eventType, reason, action, note string, _ ...interface{}) {
	r.events = append(r.events, recordedEvent{eventType: eventType, reason: reason, action: action})
}

var _ events.EventRecorder = (*capturingRecorder)(nil)

// expectEventAction asserts the recorder's next Eventf call carries the
// given type, reason and a non-empty action.
func expectEventAction(recorder *capturingRecorder, eventType, reason, action string) {
	GinkgoHelper()
	Expect(recorder.events).ToNot(BeEmpty(), "expected an Eventf call, saw none")
	next := recorder.events[0]
	recorder.events = recorder.events[1:]
	Expect(next.eventType).To(Equal(eventType))
	Expect(next.reason).To(Equal(reason))
	Expect(next.action).To(Equal(action))
	Expect(next.action).ToNot(BeEmpty())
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
	It("reports a cluster_id and signature edit on a live owner row as untrusted-own", func() {
		server := serverDB()
		const name = "trust-both-db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("trust-both", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		// Editing cluster_id alone is caught by the restored-payload
		// check; clearing the signature too must not hide the row as
		// foreign: its uuid is a live Database UID.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET cluster_id = 'other-cluster', signature = '' WHERE uuid = "+quoteSQL(string(database.UID)))
		Expect(untrustedUuids(server)).To(ContainElement(string(database.UID)))

		cluster.reconcileAdminConnection()
		condition := ledgerVerifiable(cluster.fetchIsolatedAdminConnection())
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(mysqlv2alpha1.AdminConnectionReasonUntrustedRow))
		Expect(condition.Message).To(ContainSubstring(string(database.UID)))
		Expect(condition.Message).To(ContainSubstring("cluster_id changed"))
	})

	It("reports a cluster_id edit as untrusted-own and settles", func() {
		server := serverDB()
		const name = "trust-clusterid_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("trust-clusterid", name)
		cluster := newIsolatedCluster(database)
		Expect(cluster.reconcile(database)).To(Succeed())

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases "+
			"SET cluster_id = 'other-cluster' WHERE uuid = "+quoteSQL(string(database.UID)))

		// Scoped to this spec's row: the ledger is shared with every
		// other spec, so the row's own trust state is asserted, not
		// that the whole ledger is otherwise clean.
		Expect(untrustedUuids(server)).To(ContainElement(string(database.UID)))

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

		// Repair the row under this cluster's key. Asserted scoped to
		// this spec's row: the ledger is shared, so a leftover untrusted
		// row from another spec must not make this row look unrepaired.
		Expect(resignDatabaseRow(server, testClusterID, string(database.UID))).To(Succeed())
		Expect(untrustedUuids(server)).ToNot(ContainElement(string(database.UID)))
		found, ok, err := orm.OwnDatabaseRow(server, testClusterID, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(found.Trusted).To(BeTrue(), found.UntrustedReason)
		cluster.reconcileAdminConnection()
		condition = ledgerVerifiable(cluster.fetchIsolatedAdminConnection())
		Expect(condition).ToNot(BeNil())
		// The condition must no longer report this row as the finding.
		// It is True when this row was the only finding, and names some
		// other row only when a leftover from another spec is present.
		if condition.Status == metav1.ConditionFalse {
			Expect(condition.Message).ToNot(ContainSubstring(string(database.UID)))
		} else {
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			Expect(condition.Reason).To(Equal(mysqlv2alpha1.AdminConnectionReasonLedgerVerifiable))
		}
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
		recorder := newCapturingRecorder()
		cluster.databases.Recorder = recorder
		Expect(cluster.reconcile(database)).To(Succeed())
		expectEventAction(recorder, "Warning", "UntrustedLedgerRow", "UntrustedLedgerRow")

		// The AdminConnection whole-ledger check does the same.
		adminRecorder := cluster.reconcileAdminConnectionWithRecorder()
		expectEventAction(adminRecorder, "Warning", "UntrustedLedgerRow", "UntrustedLedgerRow")
	})
})

// splitUntrustedRow keeps a real failure when an untrusted row is
// joined into the same error, and reports nil remaining only when the
// untrusted row is the sole error.
func TestSplitUntrustedRow(t *testing.T) {
	untrusted := &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: "uid", ClusterID: "c", Name: "db"}
	other := errors.New("alter failed")

	if found, remaining := splitUntrustedRow(nil); found != nil || remaining != nil {
		t.Errorf("nil error: got (%v, %v), want (nil, nil)", found, remaining)
	}
	if found, remaining := splitUntrustedRow(untrusted); remaining != nil || found != untrusted {
		t.Errorf("sole untrusted row: got (%v, %v), want (untrusted, nil)", found, remaining)
	}
	if found, remaining := splitUntrustedRow(other); remaining != other || found != nil {
		t.Errorf("sole other error: got (%v, %v), want (nil, other)", found, remaining)
	}
	if found, remaining := splitUntrustedRow(errors.Join(other, untrusted)); !errors.Is(remaining, other) || found != untrusted {
		t.Errorf("joined errors: got (%v, %v), want (untrusted, other)", found, remaining)
	}
	if found, remaining := splitUntrustedRow(errors.Join(untrusted, other, untrusted)); !errors.Is(remaining, other) || found != untrusted {
		t.Errorf("joined errors with two untrusted rows: got (%v, %v), want (untrusted, other)", found, remaining)
	}
}

// A cluster_id edit on a live owner's row is untrusted even with the
// signature cleared, on both tables; a foreign row with no live UID is
// not reported here.
func TestRowViolationLiveUIDClusterIDEdit(t *testing.T) {
	databaseRow := orm.ManagedDatabase{Uuid: "live-db-uid", ClusterId: "other-cluster",
		Namespace: isolatedNamespace, Name: "live-db", DatabaseName: "live_db"}
	if got := databaseRowViolation(databaseRow, testClusterID, "server-id", true); got == nil ||
		!strings.Contains(got.Reason, "cluster_id changed") {
		t.Errorf("database row with live UID, edited cluster_id and no signature: got %v, want cluster_id changed", got)
	}
	if got := databaseRowViolation(databaseRow, testClusterID, "server-id", false); got != nil {
		t.Errorf("foreign database row with no live UID and no signature: got %v, want nil", got)
	}

	userRow := orm.ManagedUser{Uuid: "live-user-uid", ClusterId: "other-cluster",
		Namespace: isolatedNamespace, Name: "live-user", Username: "live-user", Host: "%"}
	if got := userRowViolation(userRow, testClusterID, "server-id", true); got == nil ||
		!strings.Contains(got.Reason, "cluster_id changed") {
		t.Errorf("user row with live UID, edited cluster_id and no signature: got %v, want cluster_id changed", got)
	}
	if got := userRowViolation(userRow, testClusterID, "server-id", false); got != nil {
		t.Errorf("foreign user row with no live UID and no signature: got %v, want nil", got)
	}
}
