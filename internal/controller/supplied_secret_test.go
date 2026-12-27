package controller

// A password Secret that already exists is an input. A change to it reaches the
// account, and nothing about the Secret is ever changed. These specs run through
// a running manager, without editing the DatabaseUser except where the spec is
// about that.

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

const (
	firstValue  = "First-Passw0rd-1"
	secondValue = "Second-Passw0rd-2"
)

// stored fetches the Secret as the API server has it now.
func stored(namespace string, name string) *v1.Secret {
	GinkgoHelper()
	secret := &v1.Secret{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)).To(Succeed())
	return secret
}

// suppliedSecret creates a Secret as a user of the cluster would.
func suppliedSecret(namespace string, name string, data map[string]string,
	owners ...metav1.OwnerReference) *v1.Secret {
	GinkgoHelper()
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name,
			Labels:          map[string]string{"supplied-by": "someone"},
			Annotations:     map[string]string{"note": "keep as it is"},
			OwnerReferences: owners,
		},
		StringData: data,
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	DeferCleanup(deleteAndWait, secret)
	return stored(namespace, name)
}

// setValue changes one key of a supplied Secret and returns it as stored.
func setValue(secret *v1.Secret, key string, value string) *v1.Secret {
	GinkgoHelper()
	update(secret.DeepCopy(), func(secret *v1.Secret) { secret.Data[key] = []byte(value) })
	return stored(secret.Namespace, secret.Name)
}

// expectAsLeft checks the Secret is exactly as its owner last left it.
func expectAsLeft(left *v1.Secret) {
	GinkgoHelper()
	now := stored(left.Namespace, left.Name)
	Expect(now.ObjectMeta).To(Equal(left.ObjectMeta))
	Expect(now.Data).To(Equal(left.Data))
}

// userFrom creates a DatabaseUser taking its password from the Secret's key.
func userFrom(namespace string, username string, secretName string, key string,
	ref mysqlv2alpha1.AdminConnectionRef) *mysqlv2alpha1.DatabaseUser {
	GinkgoHelper()
	user := &mysqlv2alpha1.DatabaseUser{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: ref,
			Username:        username,
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
				SecretRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: secretName}, Key: key,
				},
			},
		},
	}
	Expect(k8sClient.Create(ctx, user)).To(Succeed())
	DeferCleanup(deleteAndWait, user)
	return user
}

// expectPassword waits until the account takes the password, and none of the
// others.
func expectPassword(username string, password string, others ...string) {
	GinkgoHelper()
	Eventually(func() error { return canLogIn(username, password) }, waitFor, pollEvery).Should(Succeed())
	for _, other := range others {
		Expect(canLogIn(username, other)).ToNot(Succeed())
	}
}

// suppliedSetup is a namespace with an AdminConnection and its server.
func suppliedSetup(namespace string, usernames ...string) mysqlv2alpha1.AdminConnectionRef {
	GinkgoHelper()
	createNamespace(namespace)
	admin := createAdminConnection(namespace, "server")
	DeferCleanup(forgetOnServer, serverDB(), []string{}, usernames)
	return refTo(admin)
}

var _ = Describe("A supplied password Secret", func() {

	It("is followed when it changes", func() {
		const namespace = "supplied-change"
		ref := suppliedSetup(namespace, "supplied-user")
		secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
		userFrom(namespace, "supplied-user", secret.Name, "password", ref)
		expectPassword("supplied-user", firstValue)
		expectAsLeft(secret)

		secret = setValue(secret, "password", secondValue)

		expectPassword("supplied-user", secondValue, firstValue)
		letTheManagerSee()
		expectAsLeft(secret)
		Expect(stored(namespace, secret.Name).OwnerReferences).To(BeEmpty())
	})

	It("serves every user that names it", func() {
		const namespace = "supplied-shared"
		ref := suppliedSetup(namespace, "shared-one", "shared-two")
		secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
		userFrom(namespace, "shared-one", secret.Name, "password", ref)
		userFrom(namespace, "shared-two", secret.Name, "password", ref)
		expectPassword("shared-one", firstValue)
		expectPassword("shared-two", firstValue)

		secret = setValue(secret, "password", secondValue)

		expectPassword("shared-one", secondValue, firstValue)
		expectPassword("shared-two", secondValue, firstValue)
		letTheManagerSee()
		expectAsLeft(secret)
	})

	It("is followed when another object controls it", func() {
		const namespace = "supplied-controlled"
		ref := suppliedSetup(namespace, "controlled-user")
		controller := true
		secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue},
			metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner",
				Controller: &controller})
		userFrom(namespace, "controlled-user", secret.Name, "password", ref)
		expectPassword("controlled-user", firstValue)

		secret = setValue(secret, "password", secondValue)

		expectPassword("controlled-user", secondValue, firstValue)
		letTheManagerSee()
		expectAsLeft(secret)
	})

	It("is applied at startup when it changed while the operator was stopped", func() {
		const namespace = "supplied-stopped"
		cluster := onSeparateCluster()
		var manager *runningManager
		// Stopped after everything the spec creates has been cleaned up.
		DeferCleanup(func() { manager.stop() })
		setup := managerSetup{adminNamespace: namespace, leftRunning: true}
		manager = cluster.start(setup)

		ref := suppliedSetup(namespace, "stopped-user")
		secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
		user := userFrom(namespace, "stopped-user", secret.Name, "password", ref)
		expectPassword("stopped-user", firstValue)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			g.Expect(user.Status.AuthenticationResourceVersion).To(Equal(secret.ResourceVersion))
		}, waitFor, pollEvery).Should(Succeed())

		manager.stop()
		secret = setValue(secret, "password", secondValue)
		Expect(canLogIn("stopped-user", firstValue)).To(Succeed())
		manager = cluster.start(setup)

		expectPassword("stopped-user", secondValue, firstValue)
		expectAsLeft(secret)
	})

	It("is applied once the server will take it", func() {
		const namespace = "supplied-refused"
		var refusing atomic.Bool
		proxy := startProxy(func(statement string) string {
			if refusing.Load() && strings.HasPrefix(statement, "ALTER USER") {
				return "ALTER USER BOGUS"
			}
			return statement
		})
		ref := suppliedSetup(namespace, "refused-change")
		admin := &mysqlv2alpha1.AdminConnection{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: ref.Name}}
		update(admin, func(admin *mysqlv2alpha1.AdminConnection) {
			admin.Spec.Host, admin.Spec.Port = "localhost", proxy.port()
		})
		letTheManagerSee()
		secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
		user := userFrom(namespace, "refused-change", secret.Name, "password", ref)
		expectPassword("refused-change", firstValue)

		refusing.Store(true)
		changed := setValue(secret, "password", secondValue)
		altered := func() bool {
			for _, statement := range proxy.statements() {
				if strings.HasPrefix(statement, "ALTER USER") {
					return true
				}
			}
			return false
		}
		Eventually(altered, waitFor, pollEvery).Should(BeTrue())
		Expect(canLogIn("refused-change", firstValue)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		Expect(user.Status.AuthenticationResourceVersion).ToNot(Equal(changed.ResourceVersion))

		refusing.Store(false)
		expectPassword("refused-change", secondValue, firstValue)
		expectAsLeft(changed)
	})

	It("is followed to another Secret", func() {
		const namespace = "supplied-moved"
		ref := suppliedSetup(namespace, "moved-user")
		first := suppliedSecret(namespace, "first", map[string]string{"password": firstValue})
		second := suppliedSecret(namespace, "second", map[string]string{"password": secondValue})
		user := userFrom(namespace, "moved-user", first.Name, "password", ref)
		expectPassword("moved-user", firstValue)

		update(user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.Authentication.SecretRef.Name = second.Name
		})

		expectPassword("moved-user", secondValue, firstValue)
		letTheManagerSee()
		expectAsLeft(first)
		expectAsLeft(second)
	})

	It("is followed to another of its keys", func() {
		const namespace = "supplied-rekeyed"
		ref := suppliedSetup(namespace, "rekeyed-user")
		secret := suppliedSecret(namespace, "password",
			map[string]string{"old": firstValue, "new": secondValue})
		user := userFrom(namespace, "rekeyed-user", secret.Name, "old", ref)
		expectPassword("rekeyed-user", firstValue)

		update(user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.Authentication.SecretRef.Key = "new"
		})

		expectPassword("rekeyed-user", secondValue, firstValue)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			g.Expect(user.Status.Authentication.SecretRef.Key).To(Equal("new"))
		}, waitFor, pollEvery).Should(Succeed())
		expectAsLeft(secret)
	})

	It("concerns only the users of its own namespace", func() {
		const namespace = "supplied-own"
		const elsewhere = "supplied-elsewhere"
		cluster := onSeparateCluster()
		counted := &countedGets{}
		cluster.start(managerSetup{adminNamespace: namespace, client: counted.wrap})
		ref := suppliedSetup(namespace, "own-namespace-user")
		createNamespace(elsewhere)
		secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
		namesake := suppliedSecret(elsewhere, "password", map[string]string{"password": firstValue})
		user := userFrom(namespace, "own-namespace-user", secret.Name, "password", ref)
		expectPassword("own-namespace-user", firstValue)
		// Until the passes its creation brings are done.
		Eventually(func() int {
			before := counted.of(user)
			time.Sleep(2 * time.Second)
			return counted.of(user) - before
		}, waitFor, pollEvery).Should(BeZero())
		settled := counted.of(user)

		setValue(namesake, "password", secondValue)
		Consistently(func() int { return counted.of(user) }, 3*time.Second, pollEvery).Should(Equal(settled))
		Expect(canLogIn("own-namespace-user", firstValue)).To(Succeed())

		// The same count does move for the Secret it names.
		setValue(secret, "password", secondValue)
		Eventually(func() int { return counted.of(user) }, waitFor, pollEvery).Should(BeNumerically(">", settled))
		expectPassword("own-namespace-user", secondValue, firstValue)
	})

	DescribeTable("that holds no password leaves the account as it is",
		func(namespace string, spoil func(*v1.Secret)) {
			username := namespace + "-user"
			ref := suppliedSetup(namespace, username)
			plugin := "caching_sha2_password"
			if strings.Contains(serverVersion(serverDB()), "MariaDB") {
				plugin = "mysql_native_password"
			}
			secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
			user := userFrom(namespace, username, secret.Name, "password", ref)
			// Naming the plugin alone on the server would clear the password.
			update(user, func(user *mysqlv2alpha1.DatabaseUser) {
				user.Spec.Authentication.Plugin = plugin
			})
			expectPassword(username, firstValue)
			letTheManagerSee()

			update(secret.DeepCopy(), spoil)
			spoiled := stored(namespace, secret.Name)

			Eventually(func(g Gomega) {
				condition, message := validCondition(g, user)
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(mysqlv2alpha1.DatabaseUserReasonPasswordMissing))
				g.Expect(message).To(Equal(messagePasswordNotApplied))
			}, waitFor, pollEvery).Should(Succeed())
			Expect(canLogIn(username, firstValue)).To(Succeed())
			Expect(canLogIn(username, "")).ToNot(Succeed())
			Expect(user.Status.AuthenticationResourceVersion).ToNot(Equal(spoiled.ResourceVersion))
			expectAsLeft(spoiled)

			restored := stored(namespace, secret.Name)
			update(restored, func(secret *v1.Secret) {
				secret.Data = map[string][]byte{"password": []byte(secondValue)}
			})
			expectPassword(username, secondValue, firstValue)
			Eventually(func(g Gomega) {
				condition, _ := validCondition(g, user)
				g.Expect(condition).To(BeNil())
				g.Expect(user.Status.AuthenticationResourceVersion).To(
					Equal(stored(namespace, secret.Name).ResourceVersion))
			}, waitFor, pollEvery).Should(Succeed())
		},
		Entry("an empty value", "empty-value", func(secret *v1.Secret) {
			secret.Data["password"] = []byte{}
		}),
		Entry("no such key", "missing-key", func(secret *v1.Secret) {
			secret.Data = map[string][]byte{"other": []byte("value")}
		}),
	)

	It("that has no password yet gets no account until it has", func() {
		const namespace = "supplied-blank"
		ref := suppliedSetup(namespace, "blank-user")
		secret := suppliedSecret(namespace, "password", map[string]string{"password": ""})
		user := userFrom(namespace, "blank-user", secret.Name, "password", ref)

		Eventually(func(g Gomega) {
			condition, _ := validCondition(g, user)
			g.Expect(condition).ToNot(BeNil())
			g.Expect(condition.Reason).To(Equal(mysqlv2alpha1.DatabaseUserReasonPasswordMissing))
		}, waitFor, pollEvery).Should(Succeed())
		server := serverDB()
		Consistently(func() bool { return userOnServer(server, "blank-user") }, 3*time.Second, pollEvery).
			Should(BeFalse())

		setValue(secret, "password", firstValue)
		expectPassword("blank-user", firstValue)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			g.Expect(meta.FindStatusCondition(user.Status.Conditions, mysqlv2alpha1.DatabaseUserValid)).To(BeNil())
			g.Expect(user.Status.Message).To(Equal("Created user"))
		}, waitFor, pollEvery).Should(Succeed())
	})
})

var _ = Describe("A generated password Secret", func() {

	It("belongs to the DatabaseUser from the moment it exists, and is not written again", func() {
		const namespace = "generated-owned"
		ref := suppliedSetup(namespace, "owned-user")
		watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).ToNot(HaveOccurred())
		events, err := watcher.Watch(ctx, &v1.SecretList{}, client.InNamespace(namespace))
		Expect(err).ToNot(HaveOccurred())
		defer events.Stop()

		user, secret := generatedUser(namespace, "owned-user", ref)

		var created watch.Event
		Eventually(events.ResultChan(), waitFor).Should(Receive(&created))
		Expect(created.Type).To(Equal(watch.Added))
		first := created.Object.(*v1.Secret)
		Expect(first.Name).To(Equal(secret.Name))
		Expect(metav1.IsControlledBy(first, user)).To(BeTrue())
		Expect(first.OwnerReferences).To(HaveLen(1))
		Expect(*first.OwnerReferences[0].BlockOwnerDeletion).To(BeTrue())
		Consistently(events.ResultChan(), 3*time.Second).ShouldNot(Receive())
	})

	It("that appears while it is being created is used as it is", func() {
		const username = "raced-user"
		user := isolatedUser(username)
		user.Spec.Authentication = &mysqlv2alpha1.DatabaseUserAuthentication{
			SecretRef: &v1.SecretKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: "raced"}, Key: "password",
			},
		}
		cluster := newIsolatedCluster(user)
		theirs := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: isolatedNamespace, Name: "raced"},
			Data:       map[string][]byte{"password": []byte(firstValue)},
		}
		cluster.users.Client = &raced{Client: cluster.client, first: theirs}
		server := serverDB()
		DeferCleanup(forgetOnServer, server, []string{}, []string{username})

		Expect(cluster.reconcile(user)).To(Succeed())

		Expect(canLogIn(username, firstValue)).To(Succeed())
		kept := &v1.Secret{}
		Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(theirs), kept)).To(Succeed())
		Expect(kept.Data).To(Equal(theirs.Data))
		Expect(kept.OwnerReferences).To(BeEmpty())
	})
})

// raced has someone else create the Secret just before the operator does.
type raced struct {
	client.Client
	first *v1.Secret
}

func (c *raced) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	if _, ok := object.(*v1.Secret); ok {
		if err := c.Client.Create(ctx, c.first.DeepCopy()); err != nil {
			return err
		}
	}
	return c.Client.Create(ctx, object, options...)
}
