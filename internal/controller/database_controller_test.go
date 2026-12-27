package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	. "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

var _ = Describe("Database", func() {

	Describe("deletion", func() {
		var database *Database
		var connections map[types.UID]*orm.ConnectionDefinition

		BeforeEach(func() {
			connections = make(map[types.UID]*orm.ConnectionDefinition)
			// Simulate a previously managed Database. An unavailable connection
			// would prevent the reconciler from adding the finalizer at creation.
			database = &Database{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "finalizing-database",
					Namespace:  "default",
					Finalizers: []string{dbFinalizer},
				},
				Spec: DatabaseSpec{
					AdminConnection: AdminConnectionRef{Name: "missing-admin"},
					Name:            "finalizing-database",
				},
			}
		})

		AfterEach(func() {
			for _, conn := range connections {
				db, err := conn.DB.DB()
				Expect(err).NotTo(HaveOccurred())
				Expect(db.Close()).To(Succeed())
			}
		})

		It("finishes deletion when the AdminConnection is gone", func(ctx SpecContext) {
			Expect(k8sClient.Create(ctx, database)).To(Succeed())
			Expect(k8sClient.Delete(ctx, database)).To(Succeed())

			key := types.NamespacedName{Namespace: database.Namespace, Name: database.Name}
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key, &Database{}))
			}).WithContext(ctx).Should(BeTrue())
		}, NodeTimeout(15*time.Second))

		It("keeps the finalizer until credentials are available again", func(ctx SpecContext) {
			now := metav1.Now()
			database.DeletionTimestamp = &now
			database.UID = "retry-database"
			admin := ServerAdminConnection.DeepCopy()
			database.Spec.AdminConnection.Name = admin.Name
			admin.Spec.AdminPassword.SecretKeyRef = &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: "unavailable-credentials"},
				Key:                  "password",
			}
			c := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(database, admin).Build()
			reconciler := DatabaseReconciler{Client: c, Connections: connections}
			key := types.NamespacedName{Namespace: database.Namespace, Name: database.Name}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			current := &Database{}
			Expect(c.Get(ctx, key, current)).To(Succeed())
			Expect(current.Finalizers).To(ContainElement(dbFinalizer))

			Expect(c.Create(ctx, &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "unavailable-credentials", Namespace: admin.Namespace},
				Data:       map[string][]byte{"password": {}},
			})).To(Succeed())
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(c.Get(ctx, key, current))).To(BeTrue())
		})

		It("returns an ownership query error instead of assuming the database is absent", func(ctx SpecContext) {
			db, err := ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, connections)
			Expect(err).NotTo(HaveOccurred())
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			mine, err := ServerAdminConnection.CheckDatabaseOwnership(db.WithContext(cancelled), database)
			Expect(err).To(MatchError(context.Canceled))
			Expect(mine).To(BeFalse())
		})
	})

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
