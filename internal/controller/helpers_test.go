package controller

import (
	"context"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// serverDB opens an administrative connection to the test server.
func serverDB() *gorm.DB {
	GinkgoHelper()
	db, err := ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, map[types.UID]*orm.ConnectionDefinition{})
	Expect(err).ToNot(HaveOccurred())
	sqlDB, err := db.DB()
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(func() { _ = sqlDB.Close() })
	return db
}

// execSQL runs a statement on the server and expects it to succeed.
func execSQL(db *gorm.DB, statement string) {
	GinkgoHelper()
	Expect(db.Exec(statement).Error).ToNot(HaveOccurred(), statement)
}

// serverVersion returns the server's VERSION(), which names MariaDB.
func serverVersion(db *gorm.DB) string {
	GinkgoHelper()
	var version string
	Expect(db.Raw("SELECT VERSION()").Scan(&version).Error).To(Succeed())
	return version
}

// databaseOnServer reports whether the named database exists.
func databaseOnServer(db *gorm.DB, name string) bool {
	GinkgoHelper()
	schema, err := orm.DatabaseExists(db, name)
	Expect(err).ToNot(HaveOccurred())
	return schema != nil
}

// userOnServer reports whether the named user exists.
func userOnServer(db *gorm.DB, name string) bool {
	GinkgoHelper()
	user, err := orm.UserExists(db, name, "%")
	Expect(err).ToNot(HaveOccurred())
	return user != nil
}

// isolatedCluster is an AdminConnection for the test server together with
// reconcilers over an in-memory Kubernetes API. The suite's manager never sees
// these objects, so each reconcile happens only when a spec asks for it.
type isolatedCluster struct {
	client          client.Client
	adminConnection *mysqlv2alpha1.AdminConnection
	db              *gorm.DB
	databases       *DatabaseReconciler
	users           *DatabaseUserReconciler
	connections     *ConnectionReconciler
	grants          *OwnershipGrantReconciler
	// statusDown makes every status write fail.
	statusDown bool
}

const isolatedNamespace = "isolated"

func newIsolatedCluster(objects ...client.Object) *isolatedCluster {
	// The charset capabilities the Database reconciler validates against.
	status := fetchAdminConnection().Status

	adminConnection := &mysqlv2alpha1.AdminConnection{
		// The same server identity as the suite's AdminConnection
		// (namespace/name): every fixture points at the one test server,
		// so rows written by one reconcile verify under reads made
		// through another; a spec that needs a different server identity
		// gives its own AdminConnection a different namespace/name.
		Name: "test", Namespace: adminNamespace, UID: ServerAdminConnection.UID,
		Spec: mysqlv2alpha1.AdminConnectionSpec{
			Host: ServerAdminConnection.Spec.Host,
			Port: ServerAdminConnection.Spec.Port,
			// The fixtures live in isolatedNamespace; allow it by list
			// entry, as the AdminConnection no longer sits in it.
			AllowedNamespaces: []string{isolatedNamespace},
		},
		Status: status,
	}
	return newIsolatedClusterWithAdminConnection(adminConnection, objects...)
}

// newIsolatedClusterWithAdminConnection is newIsolatedCluster over a
// caller-supplied AdminConnection, for specs that need the server
// identity (namespace/name) or the UID to differ.
func newIsolatedClusterWithAdminConnection(adminConnection *mysqlv2alpha1.AdminConnection,
	objects ...client.Object) *isolatedCluster {
	GinkgoHelper()

	cluster := &isolatedCluster{adminConnection: adminConnection}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&mysqlv2alpha1.Database{}, &mysqlv2alpha1.DatabaseUser{},
			&mysqlv2alpha1.AdminConnection{}, &mysqlv2alpha1.Connection{},
			&mysqlv2alpha1.OwnershipGrant{}).
		WithObjects(append(objects, adminConnection)...).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, inner client.Client, subResource string,
				object client.Object, options ...client.SubResourceUpdateOption) error {
				if cluster.statusDown {
					return errInjected
				}
				return inner.SubResource(subResource).Update(ctx, object, options...)
			},
		}).
		Build()

	// Reconcilers reuse a cached connection, so a spec can inject failures
	// into the very connection they use.
	connections := map[types.UID]*orm.ConnectionDefinition{}
	db, err := adminConnection.GetDatabaseConnection(ctx, fakeClient, testClusterID, connections)
	Expect(err).ToNot(HaveOccurred())
	sqlDB, err := db.DB()
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(func() { _ = sqlDB.Close() })

	cluster.client = fakeClient
	cluster.db = db
	cluster.databases = &DatabaseReconciler{Client: fakeClient, Scheme: scheme.Scheme, Connections: connections,
		AdminNamespace: adminNamespace, OperatorNamespace: operatorNamespace, ClusterID: testClusterID,
		Recorder: events.NewFakeRecorder(100)}
	cluster.users = &DatabaseUserReconciler{Client: fakeClient, Scheme: scheme.Scheme, Connections: connections,
		AdminNamespace: adminNamespace, OperatorNamespace: operatorNamespace, ClusterID: testClusterID,
		Recorder: events.NewFakeRecorder(100)}
	cluster.connections = &ConnectionReconciler{Client: fakeClient, Scheme: scheme.Scheme,
		AdminNamespace: adminNamespace, OperatorNamespace: operatorNamespace}
	cluster.grants = &OwnershipGrantReconciler{Client: fakeClient, Scheme: scheme.Scheme, Connections: connections,
		AdminNamespace: adminNamespace, OperatorNamespace: operatorNamespace, ClusterID: testClusterID,
		Recorder: events.NewFakeRecorder(100)}
	return cluster
}

func requestFor(object client.Object) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(object)}
}

func isolatedDatabase(name string, databaseName string) *mysqlv2alpha1.Database {
	return &mysqlv2alpha1.Database{
		Name: name, Namespace: isolatedNamespace, UID: types.UID("database-" + name),
		Finalizers: []string{dbFinalizer},
		Spec: mysqlv2alpha1.DatabaseSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Namespace: adminNamespace, Name: "test"},
			Name:            databaseName,
		},
	}
}

func isolatedUser(username string, permissions ...mysqlv2alpha1.DatabasePermission) *mysqlv2alpha1.DatabaseUser {
	return &mysqlv2alpha1.DatabaseUser{
		Name: username, Namespace: isolatedNamespace, UID: types.UID("user-" + username),
		Finalizers: []string{userFinalizer},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Namespace: adminNamespace, Name: "test"},
			Username:        username,
			// An account needs a way to authenticate.
			Authentication:      generatedPassword(username),
			DatabasePermissions: permissions,
		},
		Status: mysqlv2alpha1.DatabaseUserStatus{Username: username},
	}
}

// generatedPassword asks for a password which the operator generates into the
// named Secret.
func generatedPassword(secretName string) *mysqlv2alpha1.DatabaseUserAuthentication {
	return &mysqlv2alpha1.DatabaseUserAuthentication{
		SecretRef: &v1.SecretKeySelector{
			Name: secretName, Key: "password",
		},
	}
}

// isolatedUserWithPassword is an isolatedUser whose password comes from a
// Secret it already controls.
func isolatedUserWithPassword(username string, password string,
	permissions ...mysqlv2alpha1.DatabasePermission) (*mysqlv2alpha1.DatabaseUser, *v1.Secret) {

	user := isolatedUser(username, permissions...)
	user.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{
		SecretRef: &v1.SecretKeySelector{
			Name: username, Key: "password",
		},
	}
	controller := true
	secret := &v1.Secret{
		Name: username, Namespace: isolatedNamespace,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: mysqlv2alpha1.GroupVersion.String(), Kind: "DatabaseUser",
			Name: user.Name, UID: user.UID, Controller: &controller,
		}},
		Data: map[string][]byte{"password": []byte(password)},
	}
	return user, secret
}

// forgetOnServer removes everything a spec may have left behind for the given
// database and user names.
func forgetOnServer(db *gorm.DB, databases []string, users []string) {
	for _, name := range databases {
		db.Exec("DROP DATABASE IF EXISTS " + "`" + name + "`")
		db.Delete(&orm.ManagedDatabase{}, "database_name = ?", name)
	}
	for _, name := range users {
		db.Exec("DROP USER IF EXISTS '" + mysqlv2alpha1.Escape(name) + "'")
		db.Delete(&orm.ManagedUser{}, "username = ?", name)
	}
}

var errInjected = errors.New("injected failure")

// failStatements makes every matching statement on the connection fail before
// it reaches the server.
func failStatements(db *gorm.DB, matches func(*gorm.Statement) bool) {
	GinkgoHelper()
	fail := func(tx *gorm.DB) {
		if matches(tx.Statement) {
			_ = tx.AddError(errInjected)
		}
	}
	Expect(db.Callback().Query().Before("gorm:query").Register("test:fail", fail)).To(Succeed())
	Expect(db.Callback().Row().Before("gorm:row").Register("test:fail", fail)).To(Succeed())
	Expect(db.Callback().Raw().Before("gorm:raw").Register("test:fail", fail)).To(Succeed())
}

// recoverStatements removes the failures added by failStatements.
func recoverStatements(db *gorm.DB) {
	GinkgoHelper()
	Expect(db.Callback().Query().Remove("test:fail")).To(Succeed())
	Expect(db.Callback().Row().Remove("test:fail")).To(Succeed())
	Expect(db.Callback().Raw().Remove("test:fail")).To(Succeed())
	Expect(db.Callback().Create().Remove("test:fail")).To(Succeed())
	Expect(db.Callback().Update().Remove("test:fail")).To(Succeed())
	Expect(db.Callback().Delete().Remove("test:fail")).To(Succeed())
}

func onTable(table string) func(*gorm.Statement) bool {
	return func(statement *gorm.Statement) bool { return statement.Table == table }
}

func withSQL(fragment string) func(*gorm.Statement) bool {
	return func(statement *gorm.Statement) bool {
		return strings.Contains(statement.SQL.String(), fragment)
	}
}
