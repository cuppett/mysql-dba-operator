package controller

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// Helpers for specs that run through the suite's manager. Each spec uses its
// own namespaces and AdminConnections. Cleanup runs in reverse order of
// creation and waits for finalizers, so nothing leaks into other specs.

const (
	testPassword  = "Passw0rd-for-tests"
	waitFor       = 40 * time.Second
	pollEvery     = 200 * time.Millisecond
	triggerKey    = "mysql.apps.cuppett.dev/test-trigger"
	messageInSync = "Database in sync"
)

func createNamespace(name string) {
	GinkgoHelper()
	err := k8sClient.Create(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if !apierrors.IsAlreadyExists(err) {
		Expect(err).ToNot(HaveOccurred())
	}
}

// deleteAndWait deletes the object and waits until it is gone.
func deleteAndWait(object client.Object) {
	GinkgoHelper()
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, object))).To(Succeed())
	Eventually(func() bool {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object)
		return apierrors.IsNotFound(err)
	}, waitFor, pollEvery).Should(BeTrue(), "%T %s was not removed", object, object.GetName())
}

// createAdminConnection creates an AdminConnection to the test server.
func createAdminConnection(namespace string, name string, allowed ...string) *mysqlv2alpha1.AdminConnection {
	GinkgoHelper()
	adminConnection := &mysqlv2alpha1.AdminConnection{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: mysqlv2alpha1.AdminConnectionSpec{
			Host:              ServerAdminConnection.Spec.Host,
			Port:              ServerAdminConnection.Spec.Port,
			AllowedNamespaces: allowed,
		},
	}
	Expect(k8sClient.Create(ctx, adminConnection)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(adminConnection) })
	return adminConnection
}

func refTo(adminConnection *mysqlv2alpha1.AdminConnection) mysqlv2alpha1.AdminConnectionRef {
	return mysqlv2alpha1.AdminConnectionRef{Namespace: adminConnection.Namespace, Name: adminConnection.Name}
}

// newDatabase creates a Database resource without waiting for it.
func newDatabase(namespace string, name string, databaseName string,
	ref mysqlv2alpha1.AdminConnectionRef) *mysqlv2alpha1.Database {
	GinkgoHelper()
	database := &mysqlv2alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       mysqlv2alpha1.DatabaseSpec{AdminConnection: ref, Name: databaseName},
	}
	Expect(k8sClient.Create(ctx, database)).To(Succeed())
	DeferCleanup(func() {
		deleteAndWait(database)
	})
	return database
}

func waitForDatabase(database *mysqlv2alpha1.Database, message string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(database), database)).To(Succeed())
		g.Expect(database.Status.Message).To(Equal(message))
	}, waitFor, pollEvery).Should(Succeed())
}

// createDatabase creates a Database resource and waits for its database.
func createDatabase(namespace string, name string, databaseName string,
	ref mysqlv2alpha1.AdminConnectionRef) *mysqlv2alpha1.Database {
	GinkgoHelper()
	database := newDatabase(namespace, name, databaseName, ref)
	waitForDatabase(database, messageInSync)
	return database
}

// createUser creates a DatabaseUser, and the secret holding its password.
func createUser(namespace string, username string, ref mysqlv2alpha1.AdminConnectionRef,
	permissions ...mysqlv2alpha1.DatabasePermission) *mysqlv2alpha1.DatabaseUser {
	GinkgoHelper()
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username + "-password"},
		Data:       map[string][]byte{"password": []byte(testPassword)},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(secret) })

	user := &mysqlv2alpha1.DatabaseUser{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: ref,
			Username:        username,
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
				SecretRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: secret.Name},
					Key:                  "password",
				},
			},
			DatabasePermissions: permissions,
		},
	}
	Expect(k8sClient.Create(ctx, user)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(user) })
	return user
}

func allOn(database string) mysqlv2alpha1.DatabasePermission {
	return mysqlv2alpha1.DatabasePermission{Name: database, Grants: []string{"ALL"}}
}

// waitForPermissions waits for the PermissionsGranted condition to reach the
// given reason.
func waitForPermissions(user *mysqlv2alpha1.DatabaseUser, reason string) {
	GinkgoHelper()
	expected := metav1.ConditionFalse
	if reason == mysqlv2alpha1.DatabaseUserReasonPermissionsApplied {
		expected = metav1.ConditionTrue
	}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		condition := meta.FindStatusCondition(user.Status.Conditions, mysqlv2alpha1.DatabaseUserPermissionsGranted)
		g.Expect(condition).ToNot(BeNil())
		g.Expect(condition.Reason).To(Equal(reason), condition.Message)
		g.Expect(condition.Status).To(Equal(expected))
	}, waitFor, pollEvery).Should(Succeed())
}

// trigger touches the object so that it is reconciled again.
func trigger(object client.Object) {
	GinkgoHelper()
	Eventually(func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			return err
		}
		annotations := object.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[triggerKey] = time.Now().Format(time.RFC3339Nano)
		object.SetAnnotations(annotations)
		return k8sClient.Update(ctx, object)
	}, waitFor, pollEvery).Should(Succeed())
}

const testFinalizer = "mysql.apps.cuppett.dev/test-hold"

// holdFinalizer adds or removes a finalizer of the spec's own.
func holdFinalizer(object client.Object, hold bool) {
	GinkgoHelper()
	Eventually(func() error {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object)
		if apierrors.IsNotFound(err) && !hold {
			return nil
		}
		if err != nil {
			return err
		}
		if hold {
			controllerutil.AddFinalizer(object, testFinalizer)
		} else {
			controllerutil.RemoveFinalizer(object, testFinalizer)
		}
		return k8sClient.Update(ctx, object)
	}, waitFor, pollEvery).Should(Succeed())
}

// grantPatterns returns the stored patterns of the user's database grants.
func grantPatterns(server *gorm.DB, username string) []string {
	GinkgoHelper()
	grants, err := orm.AccountDatabaseGrants(server, username, "%")
	Expect(err).ToNot(HaveOccurred())
	patterns := []string{}
	for _, grant := range grants {
		patterns = append(patterns, grant.Db)
	}
	return patterns
}

// createTable creates a database, unless it exists, holding one readable table.
func createTable(server *gorm.DB, database string) {
	GinkgoHelper()
	quoted := mysqlv2alpha1.QuoteIdentifier(database)
	execSQL(server, "CREATE DATABASE IF NOT EXISTS "+quoted)
	execSQL(server, "CREATE TABLE "+quoted+".t (v int)")
}

// loginAs opens a connection to the test server as the given user.
func loginAs(username string) *sql.DB {
	GinkgoHelper()
	db, err := sql.Open("mysql", fmt.Sprintf("%s:%s@tcp(%s:%d)/?tls=preferred&allowNativePasswords=true",
		username, testPassword, ServerAdminConnection.Spec.Host, ServerAdminConnection.Spec.Port))
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(func() { _ = db.Close() })
	return db
}

func readTable(db *sql.DB, database string) error {
	rows, err := db.Query("SELECT v FROM " + mysqlv2alpha1.QuoteIdentifier(database) + ".t")
	if err != nil {
		return err
	}
	return rows.Close()
}

func expectCanRead(db *sql.DB, database string) {
	GinkgoHelper()
	Expect(readTable(db, database)).To(Succeed(), "expected access to %s", database)
}

func expectDenied(db *sql.DB, database string) {
	GinkgoHelper()
	err := readTable(db, database)
	var serverError *mysql.MySQLError
	Expect(errors.As(err, &serverError)).To(BeTrue(), "expected to be denied on %s, got %v", database, err)
	// ER_DBACCESS_DENIED_ERROR or ER_TABLEACCESS_DENIED_ERROR
	Expect(serverError.Number).To(BeElementOf(uint16(1044), uint16(1142)), serverError.Message)
}
