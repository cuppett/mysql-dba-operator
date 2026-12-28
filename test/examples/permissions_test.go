package examples

// What the users of the shared-cluster example can do, by making the requests.

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var annotate = client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"checked":"yes"}}}`))

// kind is what the requests on one kind of object need.
type kind struct {
	object func() client.Object
	list   func() client.ObjectList
}

var (
	adminConnections = kind{
		func() client.Object { return &mysqlv2alpha1.AdminConnection{} },
		func() client.ObjectList { return &mysqlv2alpha1.AdminConnectionList{} },
	}
	databases = kind{
		func() client.Object { return &mysqlv2alpha1.Database{} },
		func() client.ObjectList { return &mysqlv2alpha1.DatabaseList{} },
	}
	databaseUsers = kind{
		func() client.Object { return &mysqlv2alpha1.DatabaseUser{} },
		func() client.ObjectList { return &mysqlv2alpha1.DatabaseUserList{} },
	}
	connections = kind{
		func() client.Object { return &mysqlv2alpha1.Connection{} },
		func() client.ObjectList { return &mysqlv2alpha1.ConnectionList{} },
	}
	secrets = kind{
		func() client.Object { return &v1.Secret{} },
		func() client.ObjectList { return &v1.SecretList{} },
	}
)

// another is a copy of the object, under a name of its own, ready to create.
func another(object client.Object, namespace, name string) client.Object {
	copied := object.DeepCopyObject().(client.Object)
	copied.SetNamespace(namespace)
	copied.SetName(name)
	copied.SetResourceVersion("")
	copied.SetUID("")
	return copied
}

// reads makes each request that reads the object's kind.
func reads(c client.WithWatch, of kind, object client.Object) map[string]error {
	namespace := client.InNamespace(object.GetNamespace())
	watcher, watchErr := c.Watch(ctx, of.list(), namespace)
	if watchErr == nil {
		watcher.Stop()
	}
	return map[string]error{
		"get":   c.Get(ctx, client.ObjectKeyFromObject(object), of.object()),
		"list":  c.List(ctx, of.list(), namespace),
		"watch": watchErr,
	}
}

// writes makes each request that changes the object's kind, given an object
// which exists. Use it where all of them are to be refused.
func writes(c client.Client, of kind, object client.Object) map[string]error {
	return map[string]error{
		"create": c.Create(ctx, another(object, object.GetNamespace(), "not-permitted")),
		"update": c.Update(ctx, object.DeepCopyObject().(client.Object)),
		"patch":  c.Patch(ctx, object.DeepCopyObject().(client.Object), annotate),
		"delete": c.Delete(ctx, object.DeepCopyObject().(client.Object)),
		"deletecollection": c.DeleteAllOf(ctx, of.object(),
			client.InNamespace(object.GetNamespace())),
	}
}

func forbidden(t *testing.T, on client.Object, results map[string]error) {
	t.Helper()
	for verb, err := range results {
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s %T in %s: got %v, want Forbidden", verb, on, on.GetNamespace(), err)
		}
	}
}

func allowed(t *testing.T, on client.Object, results map[string]error) {
	t.Helper()
	for verb, err := range results {
		if err != nil {
			t.Errorf("%s %T in %s: %v", verb, on, on.GetNamespace(), err)
		}
	}
}

// manages creates the object, reads, changes and deletes it.
func manages(t *testing.T, c client.WithWatch, of kind, object client.Object) {
	t.Helper()
	if err := c.Create(ctx, object); err != nil {
		t.Errorf("create %T in %s: %v", object, object.GetNamespace(), err)
		return
	}
	allowed(t, object, reads(c, of, object))

	current := of.object()
	allowed(t, object, map[string]error{"get": c.Get(ctx, client.ObjectKeyFromObject(object), current)})
	current.SetLabels(map[string]string{"checked": "yes"})
	allowed(t, object, map[string]error{"update": c.Update(ctx, current)})
	allowed(t, object, map[string]error{"patch": c.Patch(ctx, current, annotate)})
	allowed(t, object, map[string]error{"delete": c.Delete(ctx, current)})
}

// local is an AdminConnection of a tenant's own, so that requests on it have
// something to find.
func local(t *testing.T, namespace string) client.Object {
	t.Helper()
	central := sample(t, "AdminConnection", &mysqlv2alpha1.AdminConnection{})
	return created(t, another(central, namespace, "local"))
}

// centralConnection is the example's AdminConnection, as the server has it.
func centralConnection(t *testing.T) *mysqlv2alpha1.AdminConnection {
	t.Helper()
	central := sample(t, "AdminConnection", &mysqlv2alpha1.AdminConnection{})
	if err := admin.Get(ctx, client.ObjectKeyFromObject(central), central); err != nil {
		t.Fatal(err)
	}
	return central
}

// centralSecret is the example's credential Secret, as the server has it.
func centralSecret(t *testing.T) *v1.Secret {
	t.Helper()
	credentials := sample(t, "Secret", &v1.Secret{})
	if err := admin.Get(ctx, client.ObjectKeyFromObject(credentials), credentials); err != nil {
		t.Fatal(err)
	}
	return credentials
}

func secretIn(namespace, name string) *v1.Secret {
	return &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		StringData: map[string]string{"password": "not-a-real-one"},
	}
}

// elsewhere is a namespace neither example user works in, holding a copy of
// the tenant's objects.
func elsewhere(t *testing.T, name string) (database, user client.Object) {
	t.Helper()
	namespace := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := admin.Create(ctx, namespace); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	database = created(t, another(sample(t, "Database", &mysqlv2alpha1.Database{}), name, "theirs"))
	user = created(t, another(sample(t, "DatabaseUser", &mysqlv2alpha1.DatabaseUser{}), name, "theirs"))
	return database, user
}

// connectionIn is a Connection in the given namespace.
func connectionIn(namespace, name string) client.Object {
	return &mysqlv2alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: mysqlv2alpha1.ConnectionSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "shared"},
			DatabaseUser:    "orders-app",
			Database:        "orders",
		},
	}
}

func TestTenantAdministrator(t *testing.T) {
	tenant := tenantNamespace(t)
	c := userClient(t, "tenant-administrator", groupBoundTo(t, appTeamRole, tenant))
	// The bindings take a moment to be seen.
	eventually(t, func() error { return c.List(ctx, databases.list(), client.InNamespace(tenant)) })
	eventually(t, func() error { return c.List(ctx, databaseUsers.list(), client.InNamespace(tenant)) })
	eventually(t, func() error { return c.List(ctx, connections.list(), client.InNamespace(tenant)) })

	// The example's own Database and DatabaseUser, and their status.
	database := sample(t, "Database", &mysqlv2alpha1.Database{})
	user := sample(t, "DatabaseUser", &mysqlv2alpha1.DatabaseUser{})
	manages(t, c, databases, database.DeepCopy())
	manages(t, c, databaseUsers, user.DeepCopy())
	// A tenant creates Connections without gaining any Secret access.
	manages(t, c, connections, connectionIn(tenant, "tenant-connection"))
	for name, object := range map[string]client.Object{
		"database": database, "user": user, "connection": connectionIn(tenant, "tenant-connection"),
	} {
		theirs := created(t, another(object, tenant, "status-"+name))
		allowed(t, theirs, map[string]error{
			"get status": c.SubResource("status").Get(ctx, theirs, theirs.DeepCopyObject().(client.Object)),
		})
		forbidden(t, theirs, map[string]error{
			"update status": c.SubResource("status").Update(ctx, theirs.DeepCopyObject().(client.Object)),
		})
	}

	// No AdminConnection, the central one or one of their own, not even to read.
	for _, connection := range []client.Object{centralConnection(t), local(t, tenant)} {
		forbidden(t, connection, reads(c, adminConnections, connection))
		forbidden(t, connection, writes(c, adminConnections, connection))
		forbidden(t, connection, map[string]error{
			"update status": c.SubResource("status").Update(ctx, connection.DeepCopyObject().(client.Object)),
		})
		forbidden(t, connection, map[string]error{"list everywhere": c.List(ctx, adminConnections.list())})
	}

	// No Secrets, the administrator's or their own.
	for _, secret := range []client.Object{centralSecret(t), created(t, secretIn(tenant, "theirs"))} {
		forbidden(t, secret, reads(c, secrets, secret))
		forbidden(t, secret, writes(c, secrets, secret))
	}

	// Nothing in another namespace.
	otherDatabase, otherUser := elsewhere(t, "somewhere-else")
	forbidden(t, otherDatabase, reads(c, databases, otherDatabase))
	forbidden(t, otherDatabase, writes(c, databases, otherDatabase))
	forbidden(t, otherUser, reads(c, databaseUsers, otherUser))
	forbidden(t, otherUser, writes(c, databaseUsers, otherUser))
	forbidden(t, otherDatabase, map[string]error{"list everywhere": c.List(ctx, databases.list())})
	forbidden(t, otherUser, map[string]error{"list everywhere": c.List(ctx, databaseUsers.list())})
}

func TestPlatformEngineers(t *testing.T) {
	tenant, central := tenantNamespace(t), adminNamespace(t)
	c := userClient(t, "platform-engineer", groupBoundTo(t, adminConnectionEditorRole, central))
	// Three bindings, each seen in its own time.
	eventually(t, func() error { return c.List(ctx, adminConnections.list(), client.InNamespace(central)) })
	eventually(t, func() error { return c.List(ctx, secrets.list(), client.InNamespace(central)) })
	eventually(t, func() error { return c.List(ctx, databases.list()) })

	// AdminConnections and their Secrets, in the admin namespace.
	connection := centralConnection(t)
	manages(t, c, adminConnections, another(connection, central, "second"))
	allowed(t, connection, reads(c, adminConnections, connection))
	manages(t, c, secrets, secretIn(central, "second"))
	allowed(t, centralSecret(t), reads(c, secrets, centralSecret(t)))

	// Every tenant's resources, to read.
	database := created(t, another(sample(t, "Database", &mysqlv2alpha1.Database{}), tenant, "watched"))
	user := created(t, another(sample(t, "DatabaseUser", &mysqlv2alpha1.DatabaseUser{}), tenant, "watched"))
	tenantConnection := created(t, connectionIn(tenant, "watched"))
	allowed(t, database, reads(c, databases, database))
	allowed(t, user, reads(c, databaseUsers, user))
	allowed(t, tenantConnection, reads(c, connections, tenantConnection))
	allowed(t, database, map[string]error{"list everywhere": c.List(ctx, databases.list())})
	allowed(t, user, map[string]error{"list everywhere": c.List(ctx, databaseUsers.list())})
	allowed(t, tenantConnection, map[string]error{"list everywhere": c.List(ctx, connections.list())})
	allowed(t, connection, map[string]error{"list everywhere": c.List(ctx, adminConnections.list())})

	// But not to change, and no tenant's Secrets at all.
	forbidden(t, database, writes(c, databases, database))
	forbidden(t, user, writes(c, databaseUsers, user))
	forbidden(t, tenantConnection, writes(c, connections, tenantConnection))
	theirs := local(t, tenant)
	forbidden(t, theirs, writes(c, adminConnections, theirs))
	secret := created(t, secretIn(tenant, "private"))
	forbidden(t, secret, reads(c, secrets, secret))
	forbidden(t, secret, writes(c, secrets, secret))
	forbidden(t, secret, map[string]error{"list everywhere": c.List(ctx, secrets.list())})

	// Nothing to change in the operator's own namespace, and no Secrets there.
	operators := defaultManager.namespace
	if operators == central {
		t.Fatalf("the admin namespace is the operator's, %s", operators)
	}
	operatorSecret := created(t, secretIn(operators, "the-operators"))
	forbidden(t, operatorSecret, reads(c, secrets, operatorSecret))
	forbidden(t, operatorSecret, writes(c, secrets, operatorSecret))
	operatorConnection := local(t, operators)
	forbidden(t, operatorConnection, writes(c, adminConnections, operatorConnection))
}

func TestViewerInOneNamespace(t *testing.T) {
	tenant := tenantNamespace(t)
	const name = "read-only-teammate"
	created(t, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: viewerRole},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: name}},
	})
	c := userClient(t, name)
	eventually(t, func() error { return c.List(ctx, databases.list(), client.InNamespace(tenant)) })

	for _, check := range []struct {
		of     kind
		object client.Object
	}{
		{adminConnections, local(t, tenant)},
		{databases, created(t, another(sample(t, "Database", &mysqlv2alpha1.Database{}), tenant, "seen"))},
		{databaseUsers, created(t, another(sample(t, "DatabaseUser", &mysqlv2alpha1.DatabaseUser{}), tenant, "seen"))},
		{connections, created(t, connectionIn(tenant, "seen"))},
	} {
		allowed(t, check.object, reads(c, check.of, check.object))
		allowed(t, check.object, map[string]error{
			"get status": c.SubResource("status").Get(ctx, check.object,
				check.object.DeepCopyObject().(client.Object)),
		})
		forbidden(t, check.object, writes(c, check.of, check.object))
		forbidden(t, check.object, map[string]error{"list everywhere": c.List(ctx, check.of.list())})
	}

	// Only the one namespace, and no Secrets.
	connection := centralConnection(t)
	forbidden(t, connection, reads(c, adminConnections, connection))
	otherDatabase, otherUser := elsewhere(t, "not-theirs")
	forbidden(t, otherDatabase, reads(c, databases, otherDatabase))
	forbidden(t, otherUser, reads(c, databaseUsers, otherUser))
	otherConnection := created(t, connectionIn("not-theirs", "theirs"))
	forbidden(t, otherConnection, reads(c, connections, otherConnection))
	secret := created(t, secretIn(tenant, "unseen"))
	forbidden(t, secret, reads(c, secrets, secret))
}
