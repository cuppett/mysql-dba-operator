package controller

// A password Secret that goes away after its password was applied is replaced
// only where spec.authentication.generate asks for one.

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// secretExists reports whether there is a Secret of the name.
func secretExists(namespace string, name string) bool {
	GinkgoHelper()
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &v1.Secret{})
	if apierrors.IsNotFound(err) {
		return false
	}
	Expect(err).ToNot(HaveOccurred())
	return true
}

func waitForMissingSecret(user *mysqlv2alpha1.DatabaseUser) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		condition, message := validCondition(g, user)
		g.Expect(condition).ToNot(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(condition.Reason).To(Equal(mysqlv2alpha1.DatabaseUserReasonSecretNotFound))
		g.Expect(message).To(Equal(messagePasswordNotApplied))
	}, waitFor, pollEvery).Should(Succeed())
}

// appliedUser is a DatabaseUser whose supplied password is on the server.
func appliedUser(namespace string, username string, ref mysqlv2alpha1.AdminConnectionRef,
	generate *mysqlv2alpha1.PasswordGenerate) (*mysqlv2alpha1.DatabaseUser, *v1.Secret) {
	GinkgoHelper()
	secret := suppliedSecret(namespace, "password", map[string]string{"password": firstValue})
	user := userFrom(namespace, username, secret.Name, "password", ref)
	if generate != nil {
		update(user, func(user *mysqlv2alpha1.DatabaseUser) { user.Spec.Authentication.Generate = generate })
	}
	waitForApplied(user, secret)
	expectPassword(username, firstValue)
	return user, secret
}

// waitForApplied waits for the status to record the Secret's password.
func waitForApplied(user *mysqlv2alpha1.DatabaseUser, secret *v1.Secret) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		g.Expect(user.Status.AuthenticationResourceVersion).To(Equal(secret.ResourceVersion))
		g.Expect(user.Status.Authentication.SecretRef).ToNot(BeNil())
		g.Expect(user.Status.Authentication.SecretRef.Name).To(Equal(secret.Name))
	}, waitFor, pollEvery).Should(Succeed())
}

var _ = Describe("A password Secret that goes missing", func() {

	It("is not replaced unasked, and is applied when it returns", func() {
		const namespace = "missing-kept"
		ref := suppliedSetup(namespace, "kept-user")
		server := serverDB()
		database := createDatabase(namespace, "kept", "missing_kept", ref)
		DeferCleanup(forgetOnServer, server, []string{"missing_kept"}, []string{})
		user, secret := appliedUser(namespace, "kept-user", ref, nil)
		update(user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.DatabasePermissions = []mysqlv2alpha1.DatabasePermission{allOn("kept")}
		})
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

		deleteAndWait(secret.DeepCopy())

		waitForMissingSecret(user)
		Expect(user.Status.Authentication.SecretRef.Name).To(Equal(secret.Name))
		Consistently(func() bool { return secretExists(namespace, secret.Name) }, 3*time.Second, pollEvery).
			Should(BeFalse())
		Expect(canLogIn("kept-user", firstValue)).To(Succeed())

		// Grants are still kept right. A change to the Database brings a pass.
		execSQL(server, "GRANT SELECT ON `unlisted`.* TO 'kept-user'")
		trigger(database)
		Eventually(func() []string { return grantPatterns(server, "kept-user") }, waitFor, pollEvery).
			Should(ConsistOf(`missing\_kept`))

		// Nor is the account made again without its password.
		execSQL(server, "DROP USER 'kept-user'")
		trigger(database)
		Consistently(func() bool { return userOnServer(server, "kept-user") }, 3*time.Second, pollEvery).
			Should(BeFalse())
		Expect(secretExists(namespace, secret.Name)).To(BeFalse())

		returned := suppliedSecret(namespace, secret.Name, map[string]string{"password": secondValue})

		expectPassword("kept-user", secondValue, firstValue)
		waitForApplied(user, returned)
		Eventually(func(g Gomega) {
			condition, _ := validCondition(g, user)
			g.Expect(condition).To(BeNil())
		}, waitFor, pollEvery).Should(Succeed())
		expectAsLeft(returned)
	})

	It("is applied with a different password when it is created again", func() {
		const namespace = "missing-recreated"
		ref := suppliedSetup(namespace, "recreated-user")
		user, secret := appliedUser(namespace, "recreated-user", ref, nil)

		deleteAndWait(secret.DeepCopy())
		waitForMissingSecret(user)
		returned := suppliedSecret(namespace, secret.Name, map[string]string{"password": secondValue})

		expectPassword("recreated-user", secondValue, firstValue)
		waitForApplied(user, returned)
		expectAsLeft(returned)
	})

	It("is replaced where generate asks for it", func() {
		const namespace = "missing-generated"
		ref := suppliedSetup(namespace, "regenerated-user")
		user, secret := appliedUser(namespace, "regenerated-user", ref,
			&mysqlv2alpha1.PasswordGenerate{Length: 20})
		DeferCleanup(deleteAndWait, secret.DeepCopy())

		Expect(k8sClient.Delete(ctx, secret.DeepCopy())).To(Succeed())

		var password string
		Eventually(func(g Gomega) {
			replacement := &v1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), replacement)).To(Succeed())
			g.Expect(replacement.UID).ToNot(Equal(secret.UID))
			g.Expect(metav1.IsControlledBy(replacement, user)).To(BeTrue())
			password = string(replacement.Data["password"])
			g.Expect(password).To(HaveLen(20))
			g.Expect(canLogIn("regenerated-user", password)).To(Succeed())
		}, waitFor, pollEvery).Should(Succeed())
		Expect(canLogIn("regenerated-user", firstValue)).ToNot(Succeed())
	})

	DescribeTable("is generated when the DatabaseUser first asks for it",
		func(namespace string, generate *mysqlv2alpha1.PasswordGenerate, length int) {
			username := namespace + "-user"
			ref := suppliedSetup(namespace, username)
			secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "password"}}
			DeferCleanup(deleteAndWait, secret)
			user := &mysqlv2alpha1.DatabaseUser{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username},
				Spec: mysqlv2alpha1.DatabaseUserSpec{
					AdminConnection: ref,
					Username:        username,
					Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
						SecretRef: &v1.SecretKeySelector{
							LocalObjectReference: v1.LocalObjectReference{Name: secret.Name}, Key: "password",
						},
						Generate: generate,
					},
				},
			}
			Expect(k8sClient.Create(ctx, user)).To(Succeed())
			DeferCleanup(deleteAndWait, user)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
				g.Expect(secret.Data["password"]).To(HaveLen(length))
				g.Expect(canLogIn(username, string(secret.Data["password"]))).To(Succeed())
			}, waitFor, pollEvery).Should(Succeed())
			Expect(metav1.IsControlledBy(secret, user)).To(BeTrue())
		},
		Entry("with a generate policy", "first-with-policy", &mysqlv2alpha1.PasswordGenerate{Length: 30}, 30),
		Entry("without one", "first-without-policy", nil, 24),
	)

	It("is generated when secretRef is pointed at one that does not exist yet", func() {
		const namespace = "missing-moved"
		ref := suppliedSetup(namespace, "moved-on-user")
		user, secret := appliedUser(namespace, "moved-on-user", ref, nil)
		fresh := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "fresh"}}
		DeferCleanup(deleteAndWait, fresh)

		update(user, func(user *mysqlv2alpha1.DatabaseUser) {
			user.Spec.Authentication.SecretRef.Name = fresh.Name
		})

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fresh), fresh)).To(Succeed())
			g.Expect(canLogIn("moved-on-user", string(fresh.Data["password"]))).To(Succeed())
		}, waitFor, pollEvery).Should(Succeed())
		expectAsLeft(secret)
	})
})
