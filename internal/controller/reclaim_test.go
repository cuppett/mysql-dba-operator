package controller

// Reclaim policies (Retain vs Delete, defaultReclaimPolicy), adoption of a
// surviving database or account over a same-namespace reservation/tombstone
// row, and the administrator's move and release procedures (#221, #226).

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// insertReservation writes the signed tombstone the operator writes to
// authorize namespace to adopt or claim name. A hand-inserted ts: row no
// longer authorizes anything (issue #217); only an operator-written,
// signed tombstone does.
func insertReservation(c *isolatedCluster, namespace, name string, user bool) {
	GinkgoHelper()
	if user {
		Expect(orm.TombstoneUser(c.db, testClusterID, orm.ManagedUser{
			Namespace: namespace, Name: name, Username: name, Host: "%",
		})).To(Succeed())
		return
	}
	Expect(orm.TombstoneDatabase(c.db, testClusterID, orm.ManagedDatabase{
		Namespace: namespace, Name: name, DatabaseName: name,
	})).To(Succeed())
}

func quoteSQL(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func dbEffectivePolicy(c *isolatedCluster, database *mysqlv2alpha1.Database) mysqlv2alpha1.ReclaimPolicy {
	GinkgoHelper()
	fresh := &mysqlv2alpha1.Database{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
	admin := &mysqlv2alpha1.AdminConnection{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(c.adminConnection), admin)).To(Succeed())
	return fresh.EffectiveReclaimPolicy(admin)
}

func userEffectivePolicy(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser) mysqlv2alpha1.ReclaimPolicy {
	GinkgoHelper()
	fresh := &mysqlv2alpha1.DatabaseUser{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
	admin := &mysqlv2alpha1.AdminConnection{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(c.adminConnection), admin)).To(Succeed())
	return fresh.EffectiveReclaimPolicy(admin)
}

func setDatabasePolicy(c *isolatedCluster, database *mysqlv2alpha1.Database, policy mysqlv2alpha1.ReclaimPolicy) {
	GinkgoHelper()
	fresh := &mysqlv2alpha1.Database{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
	fresh.Spec.ReclaimPolicy = policy
	Expect(c.client.Update(ctx, fresh)).To(Succeed())
}

func setUserPolicy(c *isolatedCluster, user *mysqlv2alpha1.DatabaseUser, policy mysqlv2alpha1.ReclaimPolicy) {
	GinkgoHelper()
	fresh := &mysqlv2alpha1.DatabaseUser{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
	fresh.Spec.ReclaimPolicy = policy
	Expect(c.client.Update(ctx, fresh)).To(Succeed())
}

// reclaim builds a ReclaimPolicy tuple from its two axes.
func reclaim(data, binding string) mysqlv2alpha1.ReclaimPolicy {
	return mysqlv2alpha1.ReclaimPolicy{Data: data, Binding: binding}
}

// addUserWithSecret creates a DatabaseUser in namespace whose password comes
// from the given Secret.
func addUserWithSecret(c *isolatedCluster, namespace, resourceName, uid, username string,
	secret *v1.Secret, permissions ...mysqlv2alpha1.DatabasePermission) *mysqlv2alpha1.DatabaseUser {
	GinkgoHelper()
	user := addUser(c, namespace, resourceName, uid, username)
	fresh := &mysqlv2alpha1.DatabaseUser{}
	Expect(c.client.Get(ctx, client.ObjectKeyFromObject(user), fresh)).To(Succeed())
	fresh.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{
		SecretRef: &v1.SecretKeySelector{
			Name: secret.Name, Key: "password",
		},
	}
	fresh.Spec.DatabasePermissions = permissions
	Expect(c.client.Update(ctx, fresh)).To(Succeed())
	return fresh
}

func secretIn(c *isolatedCluster, namespace, name, password string) *v1.Secret {
	GinkgoHelper()
	secret := &v1.Secret{
		Namespace: namespace, Name: name,
		Data: map[string][]byte{"password": []byte(password)},
	}
	Expect(c.client.Create(ctx, secret)).To(Succeed())
	return secret
}

func schemaShape(server *gorm.DB, name string) (string, string) {
	GinkgoHelper()
	schema, err := orm.DatabaseExists(server, name)
	Expect(err).ToNot(HaveOccurred())
	Expect(schema).ToNot(BeNil())
	return schema.DefaultCharacterSet, schema.DefaultCollation
}

func tableCount(server *gorm.DB, database string) int64 {
	GinkgoHelper()
	var count int64
	Expect(server.Raw("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?", database).
		Scan(&count).Error).To(Succeed())
	return count
}

// reconcileAll reconciles a set of objects a few times, as the running
// controllers do on follow-up events.
func reconcileAll(c *isolatedCluster, passes int, objects ...client.Object) {
	GinkgoHelper()
	for range passes {
		for _, object := range objects {
			Expect(c.reconcile(object)).To(Succeed())
		}
	}
}

var _ = Describe("Reclaim policies and adoption (#221, #226)", func() {

	It("resolves the effective policy axis by axis: spec -> AdminConnection default -> Delete", func() {
		admin := &mysqlv2alpha1.AdminConnection{}
		database := &mysqlv2alpha1.Database{}
		Expect(database.EffectiveReclaimPolicy(nil)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimDelete}))
		// Adoption no longer changes the defaults.
		database.Status.Adopted = true
		Expect(database.EffectiveReclaimPolicy(nil)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimDelete}))

		// AdminConnection defaults, one axis at a time.
		admin.Spec.DefaultReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, "")
		database.Status.Adopted = false
		Expect(database.EffectiveReclaimPolicy(admin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimRetain, Binding: mysqlv2alpha1.ReclaimDelete}))
		admin.Spec.DefaultReclaimPolicy = reclaim("", mysqlv2alpha1.ReclaimRetain)
		Expect(database.EffectiveReclaimPolicy(admin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}))

		// Spec overrides only the axis it sets.
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, "")
		Expect(database.EffectiveReclaimPolicy(admin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}))

		user := &mysqlv2alpha1.DatabaseUser{}
		admin.Spec.DefaultReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
		Expect(user.EffectiveReclaimPolicy(admin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimRetain, Binding: mysqlv2alpha1.ReclaimRetain}))
		user.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, "")
		Expect(user.EffectiveReclaimPolicy(admin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}))
	})

	// T4 (R4): brownfield adoption of a pre-existing schema and account through
	// an admin-inserted reservation row.
	It("T4: adopts a pre-existing database for namespace C and refuses namespace D", func() {
		server := serverDB()
		const name = "brownfield_c"
		namespaceC, namespaceD := "tenant-c", "tenant-d"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		// Pre-existing schema with a non-default collation and a table.
		collation := "utf8mb4_bin"
		execSQL(server, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4 COLLATE "+collation)
		execSQL(server, "CREATE TABLE `"+name+"`.keep_me (v int)")
		execSQL(server, "INSERT INTO `"+name+"`.keep_me VALUES (42)")

		// No reservation yet: R1 refuses even in the namespace that will adopt.
		probe := newIsolatedCluster()
		allow(probe, namespaceC, namespaceD)
		unauthorized := addDatabase(probe, namespaceC, "brownfield-unauth", "uid-brownfield-unauth", name)
		Expect(probe.reconcile(unauthorized)).To(Succeed())
		Expect(databaseSays(probe, unauthorized)).To(Equal(messageNoPermission))

		// Administrator inserts the reservation row for namespace C only.
		insertReservation(probe, namespaceC, name, false)

		// Namespace D asks for the same name: refused, nothing changed.
		inD := addDatabase(probe, namespaceD, "brownfield-d", "uid-brownfield-d", name)
		reconcileAll(probe, 2, inD)
		Expect(databaseSays(probe, inD)).To(Equal(messageNoPermission))
		_, gotCollateD := schemaShape(server, name)
		Expect(gotCollateD).To(Equal(collation))
		Expect(tableCount(server, name)).To(Equal(int64(1)))

		// Namespace C's resource adopts it. Spec names no charset/collation, so
		// the adopted collation must not be ALTERed.
		inC := addDatabase(probe, namespaceC, "brownfield-c", "uid-brownfield-c", name)
		reconcileAll(probe, 3, inC, inD)

		freshC := &mysqlv2alpha1.Database{}
		Expect(probe.client.Get(ctx, client.ObjectKeyFromObject(inC), freshC)).To(Succeed())
		Expect(freshC.Status.Adopted).To(BeTrue())
		Expect(freshC.Status.Collate).To(Equal(collation))
		_, gotCollateAfter := schemaShape(server, name)
		Expect(gotCollateAfter).To(Equal(collation))
		Expect(tableCount(server, name)).To(Equal(int64(1)))
		var value int
		Expect(server.Raw("SELECT v FROM `" + name + "`.keep_me").Scan(&value).Error).To(Succeed())
		Expect(value).To(Equal(42))

		// Tombstone/reservation replaced by the owner row under this UID.
		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, key, string(inC.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).ToNot(HaveKey(key))
		Expect(rows).To(HaveKey(string(inC.UID)))
		Expect(rows[string(inC.UID)].Namespace).To(Equal(namespaceC))

		// Adopted with neither spec nor AdminConnection policy set ->
		// Delete on both axes, like any other object.
		Expect(dbEffectivePolicy(probe, inC)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimDelete}))
		// With Retain set on both axes, deleting it leaves it in place.
		setDatabasePolicy(probe, inC, reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain))
		Expect(dbEffectivePolicy(probe, inC)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimRetain, Binding: mysqlv2alpha1.ReclaimRetain}))
		probe.deleteResource(freshC)
		Expect(probe.reconcile(freshC)).To(Succeed())
		Expect(probe.gone(freshC)).To(BeTrue())
		_, gotCollateDelete := schemaShape(server, name)
		Expect(gotCollateDelete).To(Equal(collation))
	})

	It("T4: adopts an existing database that requests its current collation explicitly without erroring", func() {
		server := serverDB()
		const name = "brownfield_match"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		collation := "utf8mb4_bin"
		execSQL(server, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4 COLLATE "+collation)
		execSQL(server, "CREATE TABLE `"+name+"`.keep_me (v int)")

		cluster := newIsolatedCluster()
		allow(cluster, otherTenant)
		insertReservation(cluster, isolatedNamespace, name, false)

		database := addDatabase(cluster, isolatedNamespace, "adopt-match", "uid-adopt-match", name)
		fresh := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
		fresh.Spec.CharacterSet = "utf8mb4"
		fresh.Spec.Collate = collation
		Expect(cluster.client.Update(ctx, fresh)).To(Succeed())

		reconcileAll(cluster, 3, database)
		got := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), got)).To(Succeed())
		Expect(got.Status.Adopted).To(BeTrue())
		_, gotCollate := schemaShape(server, name)
		Expect(gotCollate).To(Equal(collation))
		Expect(tableCount(server, name)).To(Equal(int64(1)))

		// An existing schema with a reservation for another namespace is refused.
		outside := addDatabase(cluster, otherTenant, "adopt-outside", "uid-adopt-outside", name)
		reconcileAll(cluster, 2, outside)
		Expect(databaseSays(cluster, outside)).To(Equal(messageNoPermission))
		_, gotCollateAfter := schemaShape(server, name)
		Expect(gotCollateAfter).To(Equal(collation))
	})

	It("T4: adopts an existing account with its password intact and applies declared grants", func() {
		server := serverDB()
		const name = "brownfield-user"
		const originalPassword = "Original-Passw0rd!"
		namespaceC, namespaceD := "tenant-c", "tenant-d"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		execSQL(server, "CREATE USER '"+name+"'@'%' IDENTIFIED BY '"+originalPassword+"'")
		// An undeclared database-level grant that syncGrants must revoke.
		execSQL(server, "CREATE DATABASE IF NOT EXISTS `undeclared_grant_db`")
		DeferCleanup(forgetOnServer, server, []string{"undeclared_grant_db"}, []string{})
		execSQL(server, "GRANT SELECT ON `undeclared_grant_db`.* TO '"+name+"'@'%'")

		// A Database to grant on, in the same namespace and AdminConnection.
		cluster := newIsolatedCluster()
		allow(cluster, namespaceC, namespaceD)
		insertReservation(cluster, namespaceC, name, true)

		dbRes := addDatabase(cluster, namespaceC, "granted-db", "uid-granted-db", "granted_target_db")
		reconcileAll(cluster, 2, dbRes)
		Expect(databaseOnServer(server, "granted_target_db")).To(BeTrue())

		// Namespace D cannot adopt the account.
		secretD := secretIn(cluster, namespaceD, "d-secret", "Some-Other-Secret-1")
		inD := addUserWithSecret(cluster, namespaceD, "adopt-d", "uid-adopt-d", name, secretD)
		reconcileAll(cluster, 3, inD)
		Expect(userOnServer(server, name)).To(BeTrue())
		Expect(canLogIn(name, originalPassword)).To(Succeed())
		freshD := &mysqlv2alpha1.DatabaseUser{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(inD), freshD)).To(Succeed())
		Expect(freshD.Status.Adopted).To(BeFalse())

		// Namespace C adopts it with a Secret that does NOT hold its password:
		// the password must not change on adoption.
		secretC := secretIn(cluster, namespaceC, "c-secret", "Secret-Not-Yet-Applied-9")
		inC := addUserWithSecret(cluster, namespaceC, "adopt-c", "uid-adopt-c", name, secretC, allOn(dbRes.Name))
		reconcileAll(cluster, 5, inC)

		freshC := cluster.fetch(&mysqlv2alpha1.DatabaseUser{
			Namespace: namespaceC, Name: inC.Name})
		Expect(freshC.Status.Adopted).To(BeTrue())
		Expect(freshC.Status.Username).To(Equal(name))
		Expect(freshC.Status.AuthenticationResourceVersion).To(Equal(secretC.ResourceVersion))
		Expect(freshC.Status.Authentication).ToNot(BeNil())
		Expect(freshC.Status.Authentication.Plugin).ToNot(BeEmpty())

		// Original password still logs in; the Secret's password was not applied.
		Expect(canLogIn(name, originalPassword)).To(Succeed())
		Expect(canLogIn(name, "Secret-Not-Yet-Applied-9")).ToNot(Succeed())

		// Declared grants applied; undeclared database-level grant revoked.
		grants, err := orm.AccountDatabaseGrants(server, name, "%")
		Expect(err).ToNot(HaveOccurred())
		patterns := []string{}
		for _, grant := range grants {
			patterns = append(patterns, grant.Db)
		}
		Expect(patterns).To(ContainElement("granted\\_target\\_db"))
		Expect(patterns).ToNot(ContainElement("undeclared_grant_db"))

		// Tombstone/reservation claimed by C's UID.
		key := orm.TombstoneUserKey(testClusterID, name, "%")
		rows, err := orm.UserRows(server, testClusterID, key, string(inC.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).ToNot(HaveKey(key))
		Expect(rows).To(HaveKey(string(inC.UID)))

		// Default policy for an adopted user is Delete on both axes.
		Expect(userEffectivePolicy(cluster, inC)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimDelete}))

		// Rotating the Secret after adoption applies its new password.
		freshSecret := &v1.Secret{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secretC), freshSecret)).To(Succeed())
		freshSecret.Data["password"] = []byte("Rotated-Passw0rd-3")
		Expect(cluster.client.Update(ctx, freshSecret)).To(Succeed())
		reconcileAll(cluster, 3, inC)
		Expect(canLogIn(name, "Rotated-Passw0rd-3")).To(Succeed())
		Expect(canLogIn(name, originalPassword)).ToNot(Succeed())
	})

	// T5 (R6): re-pointing a signed tombstone row by hand no longer moves
	// the name — a SQL edit is not an authorization; the cross-namespace
	// move returns with OwnershipGrant in C1b. The claimed-row test below
	// keeps the surviving-object half of the old procedure.
	It("T5: re-pointing a tombstoned name by hand no longer moves it to another namespace", func() {
		server := serverDB()
		const name = "handshake_db"
		namespaceA, namespaceB := "move-a", "move-b"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		allow(cluster, namespaceA, namespaceB)

		// Source object in A: data Delete, binding Retain, so a tombstone
		// binds the name to A on deletion.
		source := addDatabase(cluster, namespaceA, "source-db", "uid-source-a", name)
		setDatabasePolicy(cluster, source, reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain))
		reconcileAll(cluster, 2, source)
		Expect(databaseOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(source)
		Expect(cluster.reconcile(source)).To(Succeed())
		Expect(cluster.gone(source)).To(BeTrue())
		Expect(databaseOnServer(server, name)).To(BeFalse())

		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(namespaceA))

		// B is refused before the re-point.
		inB := addDatabase(cluster, namespaceB, "target-db", "uid-target-b", name)
		reconcileAll(cluster, 2, inB)
		Expect(databaseSays(cluster, inB)).To(Equal(messageNoPermission))
		Expect(databaseOnServer(server, name)).To(BeFalse())

		// The old documented re-point on the tombstone row. It invalidates
		// the row's signature, so B stays blocked and nothing is created.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET namespace = "+quoteSQL(namespaceB)+
			" WHERE uuid = "+quoteSQL(key)+" AND cluster_id = "+quoteSQL(testClusterID))
		rows, err = orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(namespaceB))
		Expect(rows[key].Trusted).To(BeFalse())
		reconcileAll(cluster, 3, inB)
		Expect(databaseOnServer(server, name)).To(BeFalse())
		Expect(databaseSays(cluster, inB)).ToNot(Equal(messageInSync))
		ownerRows, err := orm.DatabaseRows(server, testClusterID, string(inB.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(ownerRows).To(BeEmpty())
	})

	It("T5: re-pointing a CLAIMED row's namespace does not let another namespace claim a surviving object", func() {
		server := serverDB()
		const name = "claimed_move_db"
		namespaceA, namespaceB := "claim-a", "claim-b"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		allow(cluster, namespaceA, namespaceB)
		owner := addDatabase(cluster, namespaceA, "owner-a", "uid-owner-a", name)
		reconcileAll(cluster, 2, owner)
		Expect(databaseOnServer(server, name)).To(BeTrue())

		// Wrong admin move on a UID row: namespace column changes, uuid stays A's UID.
		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_databases SET namespace = "+quoteSQL(namespaceB)+
			" WHERE uuid = "+quoteSQL(string(owner.UID))+" AND cluster_id = "+quoteSQL(testClusterID))

		ownerRows, err := orm.DatabaseRows(server, testClusterID, string(owner.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(ownerRows[string(owner.UID)].Trusted).To(BeFalse())

		inB := addDatabase(cluster, namespaceB, "asker-b", "uid-asker-b", name)
		reconcileAll(cluster, 3, inB)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(databaseSays(cluster, inB)).ToNot(Equal(messageInSync))
		freshB := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(inB), freshB)).To(Succeed())
		Expect(freshB.Status.Adopted).To(BeFalse())

		// Even when its Kubernetes name matches, the UID differs from the row.
		sameName := isolatedDatabase("same-name-b", name)
		sameName.Name, sameName.Namespace = owner.Name, namespaceB
		sameName.UID = types.UID("uid-other-b")
		sameName.Spec.AdminConnection = mysqlv2alpha1.AdminConnectionRef{Namespace: isolatedNamespace, Name: "server"}
		sameName.Status = mysqlv2alpha1.DatabaseStatus{}
		Expect(cluster.client.Create(ctx, sameName)).To(Succeed())
		reconcileAll(cluster, 3, sameName)
		Expect(databaseSays(cluster, sameName)).ToNot(Equal(messageInSync))
		freshSame := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(sameName), freshSame)).To(Succeed())
		Expect(freshSame.Status.Adopted).To(BeFalse())
	})

	It("T5: re-pointing a tombstoned account name by hand no longer moves it to another namespace", func() {
		server := serverDB()
		const name = "handshake-user"
		namespaceA, namespaceB := "move-user-a", "move-user-b"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		cluster := newIsolatedCluster()
		allow(cluster, namespaceA, namespaceB)
		source := addUser(cluster, namespaceA, "source-user", "uid-source-user-a", name)
		setUserPolicy(cluster, source, reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain))
		reconcileAll(cluster, 3, source)
		Expect(userOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(source)
		Expect(cluster.reconcile(source)).To(Succeed())
		Expect(cluster.gone(source)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeFalse())

		key := orm.TombstoneUserKey(testClusterID, name, "%")
		rows, err := orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(namespaceA))

		inB := addUser(cluster, namespaceB, "target-user", "uid-target-user-b", name)
		reconcileAll(cluster, 3, inB)
		Expect(userSays(cluster, inB)).To(Equal(messageInvalidUsername))
		Expect(userOnServer(server, name)).To(BeFalse())

		execSQL(server, "UPDATE "+orm.DatabaseName+".managed_users SET namespace = "+quoteSQL(namespaceB)+
			" WHERE uuid = "+quoteSQL(key)+" AND cluster_id = "+quoteSQL(testClusterID))

		rows, err = orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Trusted).To(BeFalse())
		reconcileAll(cluster, 3, inB)
		Expect(userOnServer(server, name)).To(BeFalse())
		Expect(userSays(cluster, inB)).ToNot(Equal(messageInSync))
		_, err = cluster.adminConnection.UserRecorded(server, testClusterID, inB, name)
		Expect(err).To(MatchError(orm.ErrUntrustedRow))
		ownerRows, err := orm.UserRows(server, testClusterID, string(inB.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(ownerRows).To(BeEmpty())
	})

	It("T8: Retain on delete keeps the schema and tombstone, same-namespace recreate adopts it, Delete drops it", func() {
		server := serverDB()
		const name = "retain_resume_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		cluster := newIsolatedCluster()
		allow(cluster, otherTenant)
		first := isolatedDatabase("retain-owner", name)
		first.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
		Expect(cluster.client.Create(ctx, first)).To(Succeed())
		reconcileAll(cluster, 2, first)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		execSQL(server, "CREATE TABLE `"+name+"`.survives (v int)")
		execSQL(server, "INSERT INTO `"+name+"`.survives VALUES (7)")
		execSQL(server, "ALTER DATABASE `"+name+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
		// A grant on the database made outside this resource: Retain keeps it.
		execSQL(server, "CREATE USER IF NOT EXISTS 'retain-grantee'@'%'")
		DeferCleanup(execSQL, server, "DROP USER IF EXISTS 'retain-grantee'@'%'")
		execSQL(server, "GRANT SELECT ON `"+name+"`.* TO 'retain-grantee'@'%'")

		cluster.deleteResource(first)
		Expect(cluster.reconcile(first)).To(Succeed())
		Expect(cluster.gone(first)).To(BeTrue())

		// Schema survives with data and grants; tombstone bound to this ns.
		Expect(databaseOnServer(server, name)).To(BeTrue())
		_, collate := schemaShape(server, name)
		Expect(collate).To(Equal("utf8mb4_bin"))
		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(isolatedNamespace))

		// A second tenant in another namespace is refused while it survives.
		tenant2 := addDatabase(cluster, otherTenant, "retain-tenant2", "uid-retain-tenant2", name)
		reconcileAll(cluster, 2, tenant2)
		Expect(databaseSays(cluster, tenant2)).To(Equal(messageNoPermission))

		// Recreated in the same namespace: adopts over the surviving schema.
		second := addDatabase(cluster, isolatedNamespace, "retain-owner", "uid-retain-second", name)
		reconcileAll(cluster, 3, second, tenant2)
		freshSecond := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(second), freshSecond)).To(Succeed())
		Expect(freshSecond.Status.Adopted).To(BeTrue())
		_, collateAfter := schemaShape(server, name)
		Expect(collateAfter).To(Equal("utf8mb4_bin"))
		Expect(tableCount(server, name)).To(Equal(int64(1)))

		ownerRows, err := orm.DatabaseRows(server, testClusterID, string(second.UID), key)
		Expect(err).ToNot(HaveOccurred())
		Expect(ownerRows).To(HaveKey(string(second.UID)))
		Expect(ownerRows).ToNot(HaveKey(key))

		// Now switch the recreated resource to Delete and delete it.
		setDatabasePolicy(cluster, second, reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain))
		freshSecond = &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(second), freshSecond)).To(Succeed())
		cluster.deleteResource(freshSecond)
		Expect(cluster.reconcile(freshSecond)).To(Succeed())
		Expect(cluster.gone(freshSecond)).To(BeTrue())
		Expect(databaseOnServer(server, name)).To(BeFalse())
		rows, err = orm.DatabaseRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(isolatedNamespace))

		// Second tenant still refused after a Delete tombstone (T2's guarantee).
		reconcileAll(cluster, 2, tenant2)
		Expect(databaseSays(cluster, tenant2)).To(Equal(messageNoPermission))
		Expect(databaseOnServer(server, name)).To(BeFalse())
	})

	It("T8: Retain on DatabaseUser delete keeps the account and password; recreate adopts and Delete drops", func() {
		server := serverDB()
		const name = "retain-user"
		const password = "Keep-My-Passw0rd-1"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		// Pre-existing account with a password that is NOT in the Secret used
		// to adopt it, so the adoption path keeps the account's password.
		execSQL(server, "CREATE USER '"+name+"'@'%' IDENTIFIED BY '"+password+"'")
		insertReservation(&isolatedCluster{db: server}, isolatedNamespace, name, true)
		user, secret := isolatedUserWithPassword(name, "Secret-Not-The-Accounts-1")
		user.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
		cluster := newIsolatedCluster(user, secret)
		reconcileAll(cluster, 4, user)
		Expect(cluster.fetch(user).Status.Adopted).To(BeTrue())
		Expect(canLogIn(name, password)).To(Succeed())

		// Give the surviving account a grant that Delete would revoke and
		// Retain keeps.
		execSQL(server, "GRANT SELECT ON *.* TO '"+name+"'@'%' WITH GRANT OPTION")

		cluster.deleteResource(cluster.fetch(user))
		Expect(cluster.reconcile(user)).To(Succeed())
		Expect(cluster.gone(user)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeTrue())
		Expect(canLogIn(name, password)).To(Succeed())

		key := orm.TombstoneUserKey(testClusterID, name, "%")
		rows, err := orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(isolatedNamespace))

		// Recreate in the same namespace over a Secret whose password differs:
		// adopted without a password reset.
		nextSecret := secretIn(cluster, isolatedNamespace, name+"-next", "Different-Secret-Pass-4")
		second := addUserWithSecret(cluster, isolatedNamespace, name+"-next", "user-retain-second", name, nextSecret)
		reconcileAll(cluster, 5, second)
		Expect(cluster.fetch(second).Status.Adopted).To(BeTrue())
		Expect(canLogIn(name, password)).To(Succeed())
		ownerRows, err := orm.UserRows(server, testClusterID, string(second.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(ownerRows).To(HaveKey(string(second.UID)))

		// Switch to Delete: the account and its grants go.
		setUserPolicy(cluster, second, reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain))
		cluster.deleteResource(cluster.fetch(second))
		Expect(cluster.reconcile(second)).To(Succeed())
		Expect(cluster.gone(second)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeFalse())
		rows, err = orm.UserRows(server, testClusterID, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows[key].Namespace).To(Equal(isolatedNamespace))

		other := addUser(cluster, otherTenant, "retain-user-other", "uid-retain-user-other", name)
		allow(cluster, otherTenant)
		reconcileAll(cluster, 3, other)
		Expect(userOnServer(server, name)).To(BeFalse())
	})

	It("T8: AdminConnection defaultReclaimPolicy applies when the resource has none, and spec overrides it", func() {
		server := serverDB()
		const retained = "default_retain_db"
		const overridden = "override_delete_db"
		const userRetained = "default-retain-user"
		DeferCleanup(forgetOnServer, server, []string{retained, overridden}, []string{userRetained})

		specAdmin := &mysqlv2alpha1.AdminConnection{
			Spec: mysqlv2alpha1.AdminConnectionSpec{
				DefaultReclaimPolicy: reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)},
		}
		Expect((&mysqlv2alpha1.Database{}).EffectiveReclaimPolicy(specAdmin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimRetain, Binding: mysqlv2alpha1.ReclaimRetain}))
		Expect((&mysqlv2alpha1.DatabaseUser{}).EffectiveReclaimPolicy(specAdmin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimRetain, Binding: mysqlv2alpha1.ReclaimRetain}))
		withOverride := &mysqlv2alpha1.Database{Spec: mysqlv2alpha1.DatabaseSpec{
			ReclaimPolicy: reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain)}}
		Expect(withOverride.EffectiveReclaimPolicy(specAdmin)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimRetain}))

		// End to end through the reconcilers.
		d1 := isolatedDatabase("def-retain", retained)
		d2 := isolatedDatabase("def-override", overridden)
		d2.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain)
		u1 := isolatedUser(userRetained)
		cluster := newIsolatedCluster(d1, d2, u1)
		changeAdminConnection(cluster, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
			spec.DefaultReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
		})
		reconcileAll(cluster, 3, d1, d2, u1)
		Expect(databaseOnServer(server, retained)).To(BeTrue())
		Expect(databaseOnServer(server, overridden)).To(BeTrue())
		Expect(userOnServer(server, userRetained)).To(BeTrue())

		cluster.deleteResource(cluster.fetch(u1))
		cluster.deleteResource(d1)
		cluster.deleteResource(d2)
		for _, object := range []client.Object{d1, d2, u1} {
			Expect(cluster.reconcile(object)).To(Succeed())
			Expect(cluster.gone(object)).To(BeTrue())
		}
		Expect(databaseOnServer(server, retained)).To(BeTrue())
		Expect(userOnServer(server, userRetained)).To(BeTrue())
		Expect(databaseOnServer(server, overridden)).To(BeFalse())
	})

	DescribeTable("finalizers converge after a crash between tombstoning and row cleanup",
		func(kind string) {
			server := serverDB()
			if kind == "database" {
				const name = "crash_retain_db"
				DeferCleanup(forgetOnServer, server, []string{name}, []string{})
				database := isolatedDatabase("crash-db", name)
				database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
				cluster := newIsolatedCluster(database)
				reconcileAll(cluster, 2, database)

				// Simulate a crash after the tombstone landed while the owner
				// row and cr: note were still there, and before dropping.
				cluster.deleteResource(database)
				uid := string(database.UID)
				execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_databases "+
					"(uuid, cluster_id, namespace, name, database_name, created_at, updated_at) VALUES ("+
					quoteSQL(orm.TombstoneKey(testClusterID, name))+","+quoteSQL(testClusterID)+","+
					quoteSQL(isolatedNamespace)+","+quoteSQL(database.Name)+","+quoteSQL(name)+", NOW(3), NOW(3))")
				Expect(orm.AdminSweepResignDatabaseRow(server, testClusterID, orm.TombstoneKey(testClusterID, name))).To(Succeed())
				Expect(cluster.reconcile(database)).To(Succeed())
				Expect(cluster.gone(database)).To(BeTrue())
				Expect(databaseOnServer(server, name)).To(BeTrue())
				rows, err := orm.DatabaseRows(server, testClusterID, uid, orm.TombstoneKey(testClusterID, name))
				Expect(err).ToNot(HaveOccurred())
				Expect(rows).ToNot(HaveKey(uid))
				Expect(rows).To(HaveKey(orm.TombstoneKey(testClusterID, name)))
				return
			}

			const name = "crash-retain-user"
			DeferCleanup(forgetOnServer, server, []string{}, []string{name})
			user := isolatedUser(name)
			user.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
			cluster := newIsolatedCluster(user)
			reconcileAll(cluster, 3, user)

			cluster.deleteResource(cluster.fetch(user))
			uid := string(user.UID)
			execSQL(server, "INSERT INTO "+orm.DatabaseName+".managed_users "+
				"(uuid, cluster_id, namespace, name, username, host, created_at, updated_at) VALUES ("+
				quoteSQL(orm.TombstoneUserKey(testClusterID, name, "%"))+", "+quoteSQL(testClusterID)+","+
				quoteSQL(isolatedNamespace)+", "+quoteSQL(user.Name)+", "+quoteSQL(name)+", '%', NOW(3), NOW(3))")
			Expect(orm.AdminSweepResignUserRow(server, testClusterID, orm.TombstoneUserKey(testClusterID, name, "%"))).To(Succeed())
			Expect(cluster.reconcile(user)).To(Succeed())
			Expect(cluster.gone(user)).To(BeTrue())
			Expect(userOnServer(server, name)).To(BeTrue())
			rows, err := orm.UserRows(server, testClusterID, uid, orm.TombstoneUserKey(testClusterID, name, "%"))
			Expect(err).ToNot(HaveOccurred())
			Expect(rows).ToNot(HaveKey(uid))
			Expect(rows).To(HaveKey(orm.TombstoneUserKey(testClusterID, name, "%")))
		},
		Entry("database", "database"),
		Entry("user", "user"),
	)

	It("leaves no tombstone under Retain when the resource never owned an object", func() {
		server := serverDB()
		const name = "never_owned_retain"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		database := isolatedDatabase("never-owned", name)
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
		cluster := newIsolatedCluster(database)
		// Never reconciled as owner; refuse/never recorded.
		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		rows, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, name))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(BeEmpty())
	})

	It("creates fresh over a reservation row when nothing exists on the server yet", func() {
		server := serverDB()
		const name = "reserved_fresh_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		cluster := newIsolatedCluster()
		insertReservation(cluster, isolatedNamespace, name, false)

		database := addDatabase(cluster, isolatedNamespace, "fresh-reserved", "uid-fresh-reserved", name)
		reconcileAll(cluster, 3, database)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		fresh := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), fresh)).To(Succeed())
		// Created, not adopted: effective policy is the default Delete/Delete.
		Expect(fresh.Status.Adopted).To(BeFalse())
		Expect(fresh.EffectiveReclaimPolicy(cluster.adminConnection)).To(Equal(mysqlv2alpha1.ReclaimPolicy{
			Data: mysqlv2alpha1.ReclaimDelete, Binding: mysqlv2alpha1.ReclaimDelete}))
		key := orm.TombstoneKey(testClusterID, name)
		rows, err := orm.DatabaseRows(server, testClusterID, key, string(database.UID))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).ToNot(HaveKey(key))
		Expect(rows).To(HaveKey(string(database.UID)))
	})

	It("adopts a database and an account without executing any CREATE, ALTER or password statement", func() {
		server := serverDB()
		const dbName = "no_alter_adopt_db"
		const userName = "no-alter-adopt-user"
		const password = "Untouched-Passw0rd-5"
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{userName})

		collation := "utf8mb4_unicode_ci"
		execSQL(server, "CREATE DATABASE `"+dbName+"` CHARACTER SET utf8mb4 COLLATE "+collation)
		execSQL(server, "CREATE TABLE `"+dbName+"`.t1 (v int)")
		execSQL(server, "CREATE USER '"+userName+"'@'%' IDENTIFIED BY '"+password+"'")
		existingUser, err := orm.UserExists(server, userName, "%")
		Expect(err).ToNot(HaveOccurred())

		cluster := newIsolatedCluster()
		secret := secretIn(cluster, isolatedNamespace, "no-alter-secret", "Wrong-Password-In-Secret-8")
		user := addUserWithSecret(cluster, isolatedNamespace, "no-alter-user", "uid-no-alter-user", userName, secret)
		freshUser := cluster.fetch(user)
		freshUser.Spec.TlsOptions = &mysqlv2alpha1.TlsOptions{Required: mysqlv2alpha1.TlsRequired}
		Expect(cluster.client.Update(ctx, freshUser)).To(Succeed())

		database := addDatabase(cluster, isolatedNamespace, "no-alter-db", "uid-no-alter-db", dbName)
		freshDb := &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), freshDb)).To(Succeed())
		freshDb.Spec.CharacterSet = "latin1"
		freshDb.Spec.Collate = "latin1_swedish_ci"
		Expect(cluster.client.Update(ctx, freshDb)).To(Succeed())

		insertReservation(cluster, isolatedNamespace, dbName, false)
		insertReservation(cluster, isolatedNamespace, userName, true)

		// Fail on any schema or account mutation reaching the server.
		failStatements(cluster.db, func(stmt *gorm.Statement) bool {
			sql := strings.ToUpper(stmt.SQL.String())
			for _, verb := range []string{"CREATE DATABASE", "ALTER DATABASE", "CREATE USER", "ALTER USER", "RENAME USER"} {
				if strings.Contains(sql, verb) {
					return true
				}
			}
			return false
		})
		DeferCleanup(func() { recoverStatements(cluster.db) })

		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.reconcile(user)).To(Succeed())
		// Claiming a name takes one pass before the account itself is adopted.
		Expect(cluster.reconcile(user)).To(Succeed())

		// Server state unchanged in that pass.
		_, gotCollate := schemaShape(server, dbName)
		Expect(gotCollate).To(Equal(collation))
		Expect(tableCount(server, dbName)).To(Equal(int64(1)))
		afterUser, err := orm.UserExists(server, userName, "%")
		Expect(err).ToNot(HaveOccurred())
		Expect(afterUser.Plugin).To(Equal(existingUser.Plugin))
		Expect(canLogIn(userName, password)).To(Succeed())
		Expect(canLogIn(userName, "Wrong-Password-In-Secret-8")).ToNot(Succeed())

		freshDb = &mysqlv2alpha1.Database{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(database), freshDb)).To(Succeed())
		Expect(freshDb.Status.Adopted).To(BeTrue())
		Expect(freshDb.Status.Collate).To(Equal(collation))
		gotUser := cluster.fetch(user)
		Expect(gotUser.Status.Adopted).To(BeTrue())
		// Plugin recorded from the server, and Secret's current version recorded.
		Expect(gotUser.Status.Authentication.Plugin).To(Equal(existingUser.Plugin))
		Expect(gotUser.Status.AuthenticationResourceVersion).To(Equal(secret.ResourceVersion))
		// Applied* left unset: with spec now naming latin1, the NEXT pass's
		// ordinary drift logic applies the declared collation.
		recoverStatements(cluster.db)
		reconcileAll(cluster, 3, database)
		_, driftCollate := schemaShape(server, dbName)
		Expect(driftCollate).To(Equal("latin1_swedish_ci"))

		// Likewise TLS declared on the adopted user is applied by ordinary
		// drift on a later pass, not silently recorded as already applied.
		reconcileAll(cluster, 3, user)
		Expect(sslType(server, userName)).To(Equal(requiresSSL))
		Expect(cluster.fetch(user).Status.TlsOptions).To(Equal(&mysqlv2alpha1.TlsOptions{
			Required: mysqlv2alpha1.TlsRequired,
		}))
	})

	It("data: Delete, binding: Delete on Database drops the database and writes no tombstone, freeing the name for another namespace", func() {
		server := serverDB()
		const name = "release_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("release-owner", name)
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimDelete)
		cluster := newIsolatedCluster(database)
		allow(cluster, otherTenant)
		reconcileAll(cluster, 2, database)
		Expect(databaseOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		Expect(databaseOnServer(server, name)).To(BeFalse())
		// No owner row and no tombstone: the name is free outright.
		Expect(orm.DatabaseRecords(server, testClusterID, name)).To(BeEmpty())
		rows, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, name))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).ToNot(HaveKey(orm.TombstoneKey(testClusterID, name)))

		// Another namespace, same cluster, takes the name at once.
		next := addDatabase(cluster, otherTenant, "release-other", "uid-release-other", name)
		reconcileAll(cluster, 2, next)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(databaseSays(cluster, next)).To(Equal(messageInSync))
	})

	It("data: Delete, binding: Delete on DatabaseUser drops the account and writes no tombstone, freeing the name for another namespace", func() {
		server := serverDB()
		const name = "release-user"
		DeferCleanup(forgetOnServer, server, []string{}, []string{name})

		owner := isolatedUser(name)
		owner.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimDelete)
		cluster := newIsolatedCluster(owner)
		allow(cluster, otherTenant)
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(userOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(cluster.fetch(owner))
		Expect(cluster.reconcile(owner)).To(Succeed())
		Expect(cluster.gone(owner)).To(BeTrue())
		Expect(userOnServer(server, name)).To(BeFalse())
		Expect(orm.UserRecords(server, testClusterID, name, "%")).To(BeEmpty())
		rows, err := orm.UserRows(server, testClusterID, orm.TombstoneUserKey(testClusterID, name, "%"))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).ToNot(HaveKey(orm.TombstoneUserKey(testClusterID, name, "%")))

		next := addUser(cluster, otherTenant, "release-other-user", "user-release-other", name)
		reconcileAll(cluster, 3, next)
		Expect(userOnServer(server, name)).To(BeTrue())
	})

	It("data: Retain, binding: Delete on Database keeps the database but frees the name for another namespace", func() {
		server := serverDB()
		const name = "retain_free_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})

		database := isolatedDatabase("retain-free-owner", name)
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimDelete)
		cluster := newIsolatedCluster(database)
		allow(cluster, otherTenant)
		reconcileAll(cluster, 2, database)
		Expect(databaseOnServer(server, name)).To(BeTrue())

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		Expect(cluster.gone(database)).To(BeTrue())
		// Data survives, but no tombstone binds the name.
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(orm.DatabaseRecords(server, testClusterID, name)).To(BeEmpty())
		rows, err := orm.DatabaseRows(server, testClusterID, orm.TombstoneKey(testClusterID, name))
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).ToNot(HaveKey(orm.TombstoneKey(testClusterID, name)))

		// Free means a different namespace can take the name once the
		// surviving database is gone — no tombstone refuses it.
		execSQL(server, "DROP DATABASE IF EXISTS `"+name+"`")
		next := addDatabase(cluster, otherTenant, "retain-free-other", "uid-retain-free-other", name)
		reconcileAll(cluster, 2, next)
		Expect(databaseOnServer(server, name)).To(BeTrue())
		Expect(databaseSays(cluster, next)).To(Equal(messageInSync))
	})

	It("keeps grants on a Retained database and removes them on a Deleted one", func() {
		server := serverDB()
		const name = "grants_retain_db"
		DeferCleanup(forgetOnServer, server, []string{name}, []string{})
		execSQL(server, "CREATE USER IF NOT EXISTS 'retain-grant-check'@'%'")
		DeferCleanup(execSQL, server, "DROP USER IF EXISTS 'retain-grant-check'@'%'")

		database := isolatedDatabase("grants-retain", name)
		database.Spec.ReclaimPolicy = reclaim(mysqlv2alpha1.ReclaimRetain, mysqlv2alpha1.ReclaimRetain)
		cluster := newIsolatedCluster(database)
		reconcileAll(cluster, 2, database)
		execSQL(server, "GRANT SELECT ON `"+name+"`.* TO 'retain-grant-check'@'%'")

		cluster.deleteResource(database)
		Expect(cluster.reconcile(database)).To(Succeed())
		grants, err := orm.DatabaseGrantsOn(server, []string{name})
		Expect(err).ToNot(HaveOccurred())
		Expect(grants).ToNot(BeEmpty())

		// Recreate (adopts the surviving schema), then delete under an explicit
		// Delete policy: database-level grants on it are removed with it.
		next := addDatabase(cluster, isolatedNamespace, "grants-delete", "uid-grants-delete", name)
		reconcileAll(cluster, 3, next)
		setDatabasePolicy(cluster, next, reclaim(mysqlv2alpha1.ReclaimDelete, mysqlv2alpha1.ReclaimRetain))
		cluster.deleteResource(next)
		Expect(cluster.reconcile(next)).To(Succeed())
		grants, err = orm.DatabaseGrantsOn(server, []string{name})
		Expect(err).ToNot(HaveOccurred())
		Expect(grants).To(BeEmpty())
	})
})
