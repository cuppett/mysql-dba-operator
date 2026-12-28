/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// createConnection creates a Connection and removes it afterwards.
func createConnection(namespace, name string, spec mysqlv2alpha1.ConnectionSpec) *mysqlv2alpha1.Connection {
	GinkgoHelper()
	connection := &mysqlv2alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       spec,
	}
	Expect(k8sClient.Create(ctx, connection)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(connection) })
	return connection
}

// deleteSecretIfExists removes a Secret by name and waits for it to be gone.
func deleteSecretIfExists(namespace, name string) {
	GinkgoHelper()
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	Eventually(func() error {
		err := k8sClient.Delete(ctx, secret)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("Secret %s/%s still exists", namespace, name)
	}, waitFor, pollEvery).Should(Succeed())
}

// connectionSecret waits for the named output Secret and removes it afterwards.
func connectionSecret(namespace, name string) *v1.Secret {
	GinkgoHelper()
	secret := &v1.Secret{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)).To(Succeed())
	}, waitFor, pollEvery).Should(Succeed())
	DeferCleanup(deleteSecretIfExists, namespace, name)
	return secret
}

// waitForConnectionReady waits for both Connection conditions to be True.
func waitForConnectionReady(connection *mysqlv2alpha1.Connection) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(connection), connection)).To(Succeed())
		for _, conditionType := range []string{mysqlv2alpha1.ConnectionReady, mysqlv2alpha1.ConnectionValid} {
			condition := meta.FindStatusCondition(connection.Status.Conditions, conditionType)
			g.Expect(condition).ToNot(BeNil(), conditionType)
			g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), conditionType)
			g.Expect(condition.Reason).To(Equal(mysqlv2alpha1.ConnectionReasonReady), conditionType)
		}
	}, waitFor, pollEvery).Should(Succeed())
}

// waitForConnectionFailure waits for both Connection conditions to report the
// given reason as False.
func waitForConnectionFailure(connection *mysqlv2alpha1.Connection, reason string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(connection), connection)).To(Succeed())
		for _, conditionType := range []string{mysqlv2alpha1.ConnectionReady, mysqlv2alpha1.ConnectionValid} {
			condition := meta.FindStatusCondition(connection.Status.Conditions, conditionType)
			g.Expect(condition).ToNot(BeNil(), conditionType)
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse), conditionType)
			g.Expect(condition.Reason).To(Equal(reason), conditionType+": "+condition.Message)
		}
	}, waitFor, pollEvery).Should(Succeed())
}

// waitForUsername waits for the DatabaseUser to report the applied user name.
func waitForUsername(user *mysqlv2alpha1.DatabaseUser, username string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		g.Expect(user.Status.Username).To(Equal(username))
		g.Expect(meta.IsStatusConditionFalse(user.Status.Conditions,
			mysqlv2alpha1.DatabaseUserValid)).To(BeFalse())
	}, waitFor, pollEvery).Should(Succeed())
}

// generatedConnectionUser creates a DatabaseUser asking the operator to
// generate its password.
func generatedConnectionUser(namespace, username string,
	ref mysqlv2alpha1.AdminConnectionRef) (*mysqlv2alpha1.DatabaseUser, *v1.Secret) {
	GinkgoHelper()
	secretRef := &v1.SecretKeySelector{
		LocalObjectReference: v1.LocalObjectReference{Name: username + "-generated"},
		Key:                  "password",
	}
	user := &mysqlv2alpha1.DatabaseUser{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: ref,
			Username:        username,
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
				SecretRef: secretRef,
				Generate:  &mysqlv2alpha1.PasswordGenerate{},
			},
		},
	}
	Expect(k8sClient.Create(ctx, user)).To(Succeed())
	DeferCleanup(func() { deleteAndWait(user) })
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: secretRef.Name}}
	DeferCleanup(deleteSecretIfExists, namespace, secretRef.Name)
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		g.Expect(secret.Data["password"]).ToNot(BeEmpty())
		g.Expect(userOnServer(serverDB(), username)).To(BeTrue())
	}, waitFor, pollEvery).Should(Succeed())
	return user, secret
}

// endpointHostPort returns a loopback host different from host where possible
// and the port of the front, which listens on 127.0.0.1.
func endpointHostPort(front *tcpFront, host string) (string, int32, error) {
	_, portText, err := net.SplitHostPort(front.listener.Addr().String())
	if err != nil {
		return "", 0, err
	}
	number, err := strconv.Atoi(portText)
	if err != nil {
		return "", 0, err
	}
	alternative := "127.0.0.1"
	if host == "127.0.0.1" {
		alternative = "localhost"
	}
	return alternative, int32(number), nil
}

func serverEndpoint() string {
	return net.JoinHostPort(ServerAdminConnection.Spec.Host,
		strconv.Itoa(int(ServerAdminConnection.Spec.Port)))
}

var _ = Describe("Connection", func() {

	It("projects a supplied password into an owned Secret with no admin credentials", func(ctx SpecContext) {
		const namespace = "conn-supplied"
		const adminUser = "conn-supplied-admin"
		const adminPass = "Admin-Secret-Value-9"
		const appUser = "conn-supplied-app"
		const dbName = "conn_supplied_orders"
		server := serverDB()
		createNamespace(namespace)
		serverAdministrator(server, adminUser, adminPass)
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{appUser})

		admin, _ := credentialsFrom(namespace, adminUser, adminPass)
		waitForMessage(admin, messagePinged)
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		user := createUser(namespace, appUser, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)

		secret := connectionSecret(namespace, "orders-app-connection")
		hostPort := net.JoinHostPort(admin.Spec.Host, strconv.Itoa(int(admin.Spec.Port)))
		expectedURI := fmt.Sprintf("mysql://%s:%s@%s/%s?parseTime=true", appUser, testPassword, hostPort, dbName)
		expectedJDBC := fmt.Sprintf("jdbc:mysql://%s/%s?useSSL=false", hostPort, dbName)
		want := map[string]string{
			"host":     admin.Spec.Host,
			"port":     strconv.Itoa(int(admin.Spec.Port)),
			"database": dbName,
			"username": appUser,
			"password": testPassword,
			"uri":      expectedURI,
			"jdbc-uri": expectedJDBC,
		}
		Expect(secret.Data).To(HaveLen(len(want)))
		for key, value := range want {
			Expect(string(secret.Data[key])).To(Equal(value), key)
		}

		// No admin credential value may appear anywhere in the output.
		for key, value := range secret.Data {
			Expect(string(value)).ToNot(ContainSubstring(adminUser), key)
			Expect(string(value)).ToNot(ContainSubstring(adminPass), key)
		}

		// The output is owned by the Connection, as the controller owner with
		// blockOwnerDeletion; envtest has no garbage collector, cleanup deletes
		// both explicitly.
		Expect(metav1.IsControlledBy(secret, connection)).To(BeTrue())
		controllerRef := metav1.GetControllerOf(secret)
		Expect(controllerRef).ToNot(BeNil())
		Expect(controllerRef.Kind).To(Equal("Connection"))
		Expect(controllerRef.UID).To(Equal(connection.UID))
		Expect(controllerRef.BlockOwnerDeletion).ToNot(BeNil())
		Expect(*controllerRef.BlockOwnerDeletion).To(BeTrue())

		Expect(connection.Spec.IncludeJdbcUri).ToNot(BeNil())
		Expect(*connection.Spec.IncludeJdbcUri).To(BeTrue())
		Expect(connection.Status.SecretName).To(Equal("orders-app-connection"))
		Expect(connection.Status.Username).To(Equal(appUser))
		Expect(connection.Status.Database).To(Equal(dbName))
		Expect(connection.Status.Host).To(Equal(admin.Spec.Host))
		Expect(connection.Status.Port).To(Equal(admin.Spec.Port))
		source := &v1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: appUser + "-password"},
			source)).To(Succeed())
		Expect(connection.Status.AuthenticationResourceVersion).To(Equal(source.ResourceVersion))
	}, NodeTimeout(90*time.Second))

	It("uses the generated password without creating another", func(ctx SpecContext) {
		const namespace = "conn-generated"
		const username = "conn-generated-user"
		const dbName = "conn_generated_orders"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user, source := generatedConnectionUser(namespace, username, refTo(admin))

		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		Expect(string(out.Data["password"])).To(Equal(string(source.Data["password"])))
		Expect(string(out.Data["username"])).To(Equal(username))

		// Only the DatabaseUser's generated Secret and the Connection's output
		// exist: no second generated password.
		secrets := &v1.SecretList{}
		Expect(k8sClient.List(ctx, secrets, client.InNamespace(namespace))).To(Succeed())
		var names []string
		for _, item := range secrets.Items {
			names = append(names, item.Name)
		}
		Expect(names).To(ConsistOf(username+"-generated", "orders-app-connection"))
	}, NodeTimeout(90*time.Second))

	It("follows a username rename to the applied name", func(ctx SpecContext) {
		const namespace = "conn-rename"
		const oldName = "conn-renamed-a"
		const newName = "conn-renamed-b"
		const dbName = "conn_rename_orders"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{oldName, newName})
		user := createUser(namespace, oldName, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		Expect(string(out.Data["username"])).To(Equal(oldName))

		update(user, func(user *mysqlv2alpha1.DatabaseUser) { user.Spec.Username = newName })
		waitForUsername(user, newName)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), out)).To(Succeed())
			g.Expect(string(out.Data["username"])).To(Equal(newName))
			g.Expect(string(out.Data["uri"])).To(ContainSubstring("mysql://" + newName + ":"))
			for _, value := range out.Data {
				g.Expect(string(value)).ToNot(ContainSubstring(oldName))
			}
		}, waitFor, pollEvery).Should(Succeed())
	}, NodeTimeout(90*time.Second))

	It("follows an inline AdminConnection endpoint change", func(ctx SpecContext) {
		const namespace = "conn-endpoint-inline"
		const username = "conn-inline-user"
		const dbName = "conn_inline_orders"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		Expect(string(out.Data["host"])).To(Equal(admin.Spec.Host))

		// AdminConnection.spec.host is validated as a hostname, so localhost is
		// the alternate endpoint. The listener binds the same name so whichever
		// loopback address localhost resolves to answers.
		listener, err := net.Listen("tcp", net.JoinHostPort("localhost", "0"))
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = listener.Close() })
		target := serverEndpoint()
		go func() {
			for {
				incoming, err := listener.Accept()
				if err != nil {
					return
				}
				outgoing, err := net.Dial("tcp", target)
				if err != nil {
					_ = incoming.Close()
					continue
				}
				go func() { _, _ = io.Copy(outgoing, incoming); _ = outgoing.Close() }()
				go func() { _, _ = io.Copy(incoming, outgoing); _ = incoming.Close() }()
			}
		}()
		_, portText, err := net.SplitHostPort(listener.Addr().String())
		Expect(err).ToNot(HaveOccurred())
		frontNumber, err := strconv.Atoi(portText)
		Expect(err).ToNot(HaveOccurred())
		const newHost = "localhost"
		newPort := int32(frontNumber)
		update(admin, func(admin *mysqlv2alpha1.AdminConnection) {
			admin.Spec.Host, admin.Spec.Port = newHost, newPort
		})
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), out)).To(Succeed())
			g.Expect(string(out.Data["host"])).To(Equal(newHost))
			g.Expect(string(out.Data["port"])).To(Equal(strconv.Itoa(int(newPort))))
			g.Expect(string(out.Data["uri"])).To(ContainSubstring(
				net.JoinHostPort(newHost, strconv.Itoa(int(newPort)))))
		}, waitFor, pollEvery).Should(Succeed())
	}, NodeTimeout(90*time.Second))

	It("follows a ConfigMap endpoint edit and keeps the last good Secret when resolution fails", func(ctx SpecContext) {
		const namespace = "conn-endpoint-cm"
		const username = "conn-cm-user"
		const dbName = "conn_cm_orders"
		server := serverDB()
		createNamespace(namespace)
		configMap := endpointConfigMap(namespace)
		admin := configMapAdminConnection(namespace)
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		Expect(string(out.Data["host"])).To(Equal(ServerAdminConnection.Spec.Host))

		// Edit only the endpoint ConfigMap. The AdminConnection's status does
		// not change for a different reachable endpoint, so only the direct
		// ConfigMap watch brings the Connection a new pass.
		front := newTCPFront(serverEndpoint())
		newHost, newPort, err := endpointHostPort(front, ServerAdminConnection.Spec.Host)
		Expect(err).ToNot(HaveOccurred())
		Expect(newHost).ToNot(Equal(ServerAdminConnection.Spec.Host))
		update(configMap, func(configMap *v1.ConfigMap) {
			configMap.Data["db-host"] = newHost
			configMap.Data["db-port"] = strconv.Itoa(int(newPort))
		})
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), out)).To(Succeed())
			g.Expect(string(out.Data["host"])).To(Equal(newHost))
			g.Expect(string(out.Data["port"])).To(Equal(strconv.Itoa(int(newPort))))
		}, waitFor, pollEvery).Should(Succeed())
		waitForReady(admin, metav1.ConditionTrue, mysqlv2alpha1.AdminConnectionReasonReady)

		// Breaking the ConfigMap leaves the last good Secret untouched.
		version := out.ResourceVersion
		update(configMap, func(configMap *v1.ConfigMap) { configMap.Data["db-port"] = "not-a-port" })
		waitForConnectionFailure(connection, mysqlv2alpha1.ConnectionReasonInvalid)
		Consistently(func(g Gomega) {
			fresh := &v1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), fresh)).To(Succeed())
			g.Expect(fresh.ResourceVersion).To(Equal(version))
			g.Expect(string(fresh.Data["host"])).To(Equal(newHost))
			g.Expect(string(fresh.Data["port"])).To(Equal(strconv.Itoa(int(newPort))))
		}, 3*time.Second, pollEvery).Should(Succeed())

		// Restore the real endpoint before cleanup so the DatabaseUser's
		// finalizer can still reach the server and drop its account.
		update(configMap, func(configMap *v1.ConfigMap) {
			configMap.Data["db-host"] = ServerAdminConnection.Spec.Host
			configMap.Data["db-port"] = strconv.Itoa(int(ServerAdminConnection.Spec.Port))
		})
		waitForReady(admin, metav1.ConditionTrue, mysqlv2alpha1.AdminConnectionReasonReady)
	}, NodeTimeout(120*time.Second))

	It("publishes a rotated password only after the account has applied it", func(ctx SpecContext) {
		const namespace = "conn-rotate"
		const username = "conn-rotate-user"
		const dbName = "conn_rotate_orders"
		const rotated = "Rot@t3d:p/s%w0rd!"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		source := &v1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: username + "-password"},
			source)).To(Succeed())

		// Rewriting the source Secret starts a rotation. The Connection must
		// not publish the new value until the DatabaseUser reports it applied.
		update(source, func(secret *v1.Secret) { secret.Data["password"] = []byte(rotated) })
		waitForUsername(user, username)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			g.Expect(user.Status.AuthenticationResourceVersion).To(Equal(source.ResourceVersion))
		}, waitFor, pollEvery).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), out)).To(Succeed())
			g.Expect(string(out.Data["password"])).To(Equal(rotated))
			hostPort := net.JoinHostPort(admin.Spec.Host, strconv.Itoa(int(admin.Spec.Port)))
			g.Expect(string(out.Data["uri"])).To(Equal(
				"mysql://" + username + ":Rot%40t3d%3Ap%2Fs%25w0rd%21@" + hostPort + "/" + dbName + "?parseTime=true"))
		}, waitFor, pollEvery).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(connection), connection)).To(Succeed())
			g.Expect(connection.Status.AuthenticationResourceVersion).To(Equal(source.ResourceVersion))
		}, waitFor, pollEvery).Should(Succeed())
	}, NodeTimeout(90*time.Second))

	It("does not rewrite the output Secret when nothing changed", func(ctx SpecContext) {
		const namespace = "conn-noop"
		const username = "conn-noop-user"
		const dbName = "conn_noop_orders"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		version := out.ResourceVersion

		trigger(connection)
		letTheManagerSee()
		Consistently(func(g Gomega) {
			fresh := &v1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), fresh)).To(Succeed())
			g.Expect(fresh.ResourceVersion).To(Equal(version))
		}, 3*time.Second, pollEvery).Should(Succeed())
	}, NodeTimeout(90*time.Second))

	It("recreates the output Secret after a manual deletion", func(ctx SpecContext) {
		const namespace = "conn-recreate"
		const username = "conn-recreate-user"
		const dbName = "conn_recreate_orders"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		oldUID := out.UID

		deleteSecretIfExists(namespace, "orders-app-connection")
		Eventually(func(g Gomega) {
			recreated := &v1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "orders-app-connection"},
				recreated)).To(Succeed())
			g.Expect(recreated.UID).ToNot(Equal(oldUID))
			g.Expect(string(recreated.Data["username"])).To(Equal(username))
		}, waitFor, pollEvery).Should(Succeed())
	}, NodeTimeout(90*time.Second))

	DescribeTable("reports a deleted dependency and keeps the last good Secret",
		func(namespace, reason string, remove func(*mysqlv2alpha1.DatabaseUser, *mysqlv2alpha1.Database)) {
			username := namespace + "-user"
			dbName := strings.ReplaceAll(namespace, "-", "_") + "_db"
			server := serverDB()
			createNamespace(namespace)
			admin := createAdminConnection(namespace, "server")
			db := createDatabase(namespace, "orders", dbName, refTo(admin))
			DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
			user := createUser(namespace, username, refTo(admin), allOn("orders"))
			waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
			connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
				AdminConnection: refTo(admin),
				DatabaseUser:    user.Name,
				Database:        db.Name,
			})
			waitForConnectionReady(connection)
			out := connectionSecret(namespace, "orders-app-connection")
			version := out.ResourceVersion

			remove(user, db)
			waitForConnectionFailure(connection, reason)
			Consistently(func(g Gomega) {
				fresh := &v1.Secret{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), fresh)).To(Succeed())
				g.Expect(fresh.ResourceVersion).To(Equal(version))
			}, 3*time.Second, pollEvery).Should(Succeed())

			// envtest has no garbage collector: deleting the Connection leaves
			// the Secret behind, so delete it explicitly.
			deleteAndWait(connection)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), out)).To(Succeed())
		},
		Entry("Database deleted", "conn-db-gone", mysqlv2alpha1.ConnectionReasonDatabaseNotFound,
			func(_ *mysqlv2alpha1.DatabaseUser, database *mysqlv2alpha1.Database) { deleteAndWait(database) }),
		Entry("DatabaseUser deleted", "conn-user-gone", mysqlv2alpha1.ConnectionReasonDatabaseUserNotFound,
			func(user *mysqlv2alpha1.DatabaseUser, _ *mysqlv2alpha1.Database) { deleteAndWait(user) }),
	)

	It("writes a passwordless Secret for a plugin which needs no password", func(ctx SpecContext) {
		const namespace = "conn-plugin"
		const username = "conn-plugin-user"
		const dbName = "conn_plugin_db"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		plugin := passwordlessPlugins(server)[0]

		user := &mysqlv2alpha1.DatabaseUser{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: username},
			Spec: mysqlv2alpha1.DatabaseUserSpec{
				AdminConnection: refTo(admin),
				Username:        username,
				Authentication:  &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: plugin},
			},
		}
		Expect(k8sClient.Create(ctx, user)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(user) })
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			g.Expect(user.Status.Username).To(Equal(username))
			g.Expect(user.Status.Authentication).ToNot(BeNil())
			g.Expect(strings.EqualFold(user.Status.Authentication.Plugin, plugin)).To(BeTrue())
			g.Expect(meta.IsStatusConditionFalse(user.Status.Conditions,
				mysqlv2alpha1.DatabaseUserValid)).To(BeFalse())
		}, waitFor, pollEvery).Should(Succeed())

		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		Expect(out.Data).ToNot(HaveKey("password"))
		hostPort := net.JoinHostPort(admin.Spec.Host, strconv.Itoa(int(admin.Spec.Port)))
		Expect(string(out.Data["uri"])).To(Equal(
			"mysql://" + username + "@" + hostPort + "/" + dbName + "?parseTime=true"))
		Expect(string(out.Data["jdbc-uri"])).To(Equal(
			"jdbc:mysql://" + hostPort + "/" + dbName + "?useSSL=false"))
		Expect(connection.Status.AuthenticationResourceVersion).To(BeEmpty())
	}, NodeTimeout(90*time.Second))

	It("refuses a namespace not permitted to use the AdminConnection", func(ctx SpecContext) {
		const namespace = "conn-forbidden"
		const dbName = "conn_forbidden_db"
		createNamespace(namespace)
		// An AdminConnection in the admin namespace which does not list the
		// tenant namespace.
		admin := createAdminConnection(adminNamespace, "conn-forbidden-admin")
		db := newDatabase(namespace, "orders", dbName, refTo(admin))
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "conn-forbidden-password"},
			Data:       map[string][]byte{"password": []byte(testPassword)},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(deleteSecretIfExists, namespace, secret.Name)
		user := &mysqlv2alpha1.DatabaseUser{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "conn-forbidden-user"},
			Spec: mysqlv2alpha1.DatabaseUserSpec{
				AdminConnection: refTo(admin),
				Username:        "conn-forbidden-user",
				Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{
					SecretRef: &v1.SecretKeySelector{
						LocalObjectReference: v1.LocalObjectReference{Name: secret.Name},
						Key:                  "password",
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, user)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(user) })

		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionFailure(connection, mysqlv2alpha1.ConnectionReasonNamespaceNotPermitted)
		Consistently(func() bool {
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "orders-app-connection"},
				&v1.Secret{})
			return apierrors.IsNotFound(err)
		}, 3*time.Second, pollEvery).Should(BeTrue())
	}, NodeTimeout(60*time.Second))

	It("honours secretName and includeJdbcUri false", func(ctx SpecContext) {
		const namespace = "conn-options"
		const username = "conn-options-user"
		const dbName = "conn_options_db"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		include := false
		connection := createConnection(namespace, "options-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
			SecretName:      "custom-output",
			IncludeJdbcUri:  &include,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "custom-output")
		Expect(out.Data).ToNot(HaveKey("jdbc-uri"))
		Expect(string(out.Data["database"])).To(Equal(dbName))
		Expect(connection.Status.SecretName).To(Equal("custom-output"))
		Expect(connection.Spec.IncludeJdbcUri).ToNot(BeNil())
		Expect(*connection.Spec.IncludeJdbcUri).To(BeFalse())
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "options-connection"},
			&v1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	}, NodeTimeout(90*time.Second))

	DescribeTable("refuses a conflicting pre-existing Secret",
		func(namespace string, ownedByOther bool) {
			username := namespace + "-user"
			dbName := strings.ReplaceAll(namespace, "-", "_") + "_db"
			server := serverDB()
			createNamespace(namespace)
			admin := createAdminConnection(namespace, "server")
			db := createDatabase(namespace, "orders", dbName, refTo(admin))
			DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
			user := createUser(namespace, username, refTo(admin), allOn("orders"))
			waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)

			existing := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "orders-app-connection"},
				Data:       map[string][]byte{"sentinel": []byte("do-not-touch")},
			}
			if ownedByOther {
				controller := true
				block := true
				existing.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: types.UID("other-uid"),
					Controller: &controller, BlockOwnerDeletion: &block,
				}}
			}
			Expect(k8sClient.Create(ctx, existing)).To(Succeed())
			DeferCleanup(deleteSecretIfExists, namespace, existing.Name)
			original := existing.DeepCopy()

			connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
				AdminConnection: refTo(admin),
				DatabaseUser:    user.Name,
				Database:        db.Name,
			})
			waitForConnectionFailure(connection, mysqlv2alpha1.ConnectionReasonSecretConflict)
			Consistently(func(g Gomega) {
				fresh := &v1.Secret{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(existing), fresh)).To(Succeed())
				g.Expect(fresh.Data).To(Equal(original.Data))
				g.Expect(fresh.OwnerReferences).To(Equal(original.OwnerReferences))
				g.Expect(fresh.ResourceVersion).To(Equal(existing.ResourceVersion))
			}, 3*time.Second, pollEvery).Should(Succeed())
			gExpectConnectionStatusEmpty(connection)
		},
		Entry("owned by another controller", "conn-conflict-owned", true),
		Entry("unowned", "conn-conflict-unowned", false),
	)

	It("marks the output Secret for garbage collection and deletes it explicitly", func(ctx SpecContext) {
		const namespace = "conn-gc"
		const username = "conn-gc-user"
		const dbName = "conn_gc_db"
		server := serverDB()
		createNamespace(namespace)
		admin := createAdminConnection(namespace, "server")
		db := createDatabase(namespace, "orders", dbName, refTo(admin))
		DeferCleanup(forgetOnServer, server, []string{dbName}, []string{username})
		user := createUser(namespace, username, refTo(admin), allOn("orders"))
		waitForPermissions(user, mysqlv2alpha1.DatabaseUserReasonPermissionsApplied)
		connection := createConnection(namespace, "orders-app-connection", mysqlv2alpha1.ConnectionSpec{
			AdminConnection: refTo(admin),
			DatabaseUser:    user.Name,
			Database:        db.Name,
		})
		waitForConnectionReady(connection)
		out := connectionSecret(namespace, "orders-app-connection")
		controllerRef := metav1.GetControllerOf(out)
		Expect(controllerRef).ToNot(BeNil())
		Expect(controllerRef.Kind).To(Equal("Connection"))
		Expect(controllerRef.Name).To(Equal(connection.Name))
		Expect(controllerRef.UID).To(Equal(connection.UID))
		Expect(controllerRef.BlockOwnerDeletion).ToNot(BeNil())
		Expect(*controllerRef.BlockOwnerDeletion).To(BeTrue())

		// envtest runs no garbage collector, so deletion of the owner is not
		// observed to remove the Secret; both are deleted explicitly.
		deleteAndWait(connection)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(out), out)).To(Succeed())
		deleteSecretIfExists(namespace, "orders-app-connection")
	}, NodeTimeout(90*time.Second))
})

func gExpectConnectionStatusEmpty(connection *mysqlv2alpha1.Connection) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(connection), connection)).To(Succeed())
	Expect(connection.Status.Username).To(BeEmpty())
	Expect(connection.Status.Database).To(BeEmpty())
	Expect(connection.Status.Host).To(BeEmpty())
	Expect(connection.Status.Port).To(BeZero())
	Expect(connection.Status.AuthenticationResourceVersion).To(BeEmpty())
}

// fakeConnectionClient builds a fake client for the Connection reconciler.
func fakeConnectionClient(objects ...client.Object) (client.Client, *ConnectionReconciler) {
	c := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&mysqlv2alpha1.Connection{}, &mysqlv2alpha1.DatabaseUser{}).
		WithObjects(objects...).
		Build()
	return c, &ConnectionReconciler{Client: c, Scheme: scheme.Scheme, AdminNamespace: "admin"}
}

const fakeConnectionNamespace = "tenant"

func fakeAdminConnection(name string) *mysqlv2alpha1.AdminConnection {
	return &mysqlv2alpha1.AdminConnection{
		ObjectMeta: metav1.ObjectMeta{Namespace: fakeConnectionNamespace, Name: name},
		Spec:       mysqlv2alpha1.AdminConnectionSpec{Host: "db.example.invalid", Port: 3306},
	}
}

func fakeConnection(name, adminName string) *mysqlv2alpha1.Connection {
	return &mysqlv2alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: fakeConnectionNamespace, Name: name, UID: types.UID("conn-" + name)},
		Spec: mysqlv2alpha1.ConnectionSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: adminName},
			DatabaseUser:    "app",
			Database:        "orders",
		},
	}
}

func fakeReadyDatabase(adminName string) *mysqlv2alpha1.Database {
	return &mysqlv2alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: fakeConnectionNamespace, Name: "orders", UID: types.UID("database-orders"),
		},
		Spec: mysqlv2alpha1.DatabaseSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: adminName},
			Name:            "app_orders",
		},
		Status: mysqlv2alpha1.DatabaseStatus{Name: "app_orders"},
	}
}

// fakeDatabaseConfigMap is the output ConfigMap the Database controller writes
// once the server has the database; the Connection treats it as the readiness
// proof.
func fakeDatabaseConfigMap(database *mysqlv2alpha1.Database) *v1.ConfigMap {
	controller := true
	return &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: database.Namespace, Name: database.Name,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: mysqlv2alpha1.GroupVersion.String(), Kind: "Database",
				Name: database.Name, UID: database.UID, Controller: &controller,
			}},
		},
		Data: map[string]string{
			"database": database.Status.Name,
			"host":     "db.example.invalid",
			"port":     "3306",
		},
	}
}

func fakePasswordUser(adminName, username, secretName string) *mysqlv2alpha1.DatabaseUser {
	ref := &v1.SecretKeySelector{
		LocalObjectReference: v1.LocalObjectReference{Name: secretName},
		Key:                  "password",
	}
	return &mysqlv2alpha1.DatabaseUser{
		ObjectMeta: metav1.ObjectMeta{Namespace: fakeConnectionNamespace, Name: "app"},
		Spec: mysqlv2alpha1.DatabaseUserSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: adminName},
			Username:        username,
			Authentication:  &mysqlv2alpha1.DatabaseUserAuthentication{SecretRef: ref},
		},
		Status: mysqlv2alpha1.DatabaseUserStatus{
			Username:       username,
			Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{SecretRef: ref.DeepCopy()},
		},
	}
}

var _ = Describe("Connection reconciler (fake client)", func() {

	It("does not publish a rotated password until the DatabaseUser has applied it", func(ctx SpecContext) {
		connection := fakeConnection("orders", "server")
		admin := fakeAdminConnection("server")
		database := fakeReadyDatabase("server")
		user := fakePasswordUser("server", "app-user", "password-secret")
		source := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: fakeConnectionNamespace, Name: "password-secret"},
			Data:       map[string][]byte{"password": []byte("new-password")},
		}
		controller := true
		output := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: fakeConnectionNamespace, Name: "orders",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: mysqlv2alpha1.GroupVersion.String(), Kind: "Connection",
					Name: connection.Name, UID: connection.UID, Controller: &controller,
				}},
			},
			Data: map[string][]byte{
				"password": []byte("old-password"),
				"uri":      []byte("mysql://app-user:old-password@db.example.invalid:3306/app_orders?parseTime=true"),
			},
		}
		c, reconciler := fakeConnectionClient(connection, admin, database, fakeDatabaseConfigMap(database),
			user, source, output)
		Expect(c.Get(ctx, client.ObjectKeyFromObject(source), source)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		user.Status.AuthenticationResourceVersion = "stale-version"
		Expect(c.Status().Update(ctx, user)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(output), output)).To(Succeed())
		oldVersion := output.ResourceVersion

		_, err := reconciler.Reconcile(ctx, requestFor(connection))
		Expect(err).ToNot(HaveOccurred())
		fresh := &v1.Secret{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(output), fresh)).To(Succeed())
		Expect(string(fresh.Data["password"])).To(Equal("old-password"))
		Expect(fresh.ResourceVersion).To(Equal(oldVersion))
		stored := &mysqlv2alpha1.Connection{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
		condition := meta.FindStatusCondition(stored.Status.Conditions, mysqlv2alpha1.ConnectionValid)
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied))

		// Once the DatabaseUser records the source Secret's version, the new
		// password is published.
		Expect(c.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
		user.Status.AuthenticationResourceVersion = source.ResourceVersion
		Expect(c.Status().Update(ctx, user)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, requestFor(connection))
		Expect(err).ToNot(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(output), fresh)).To(Succeed())
		Expect(string(fresh.Data["password"])).To(Equal("new-password"))
		Expect(string(fresh.Data["uri"])).To(ContainSubstring("app-user:new-password@"))
		Expect(fresh.ResourceVersion).ToNot(Equal(oldVersion))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(stored.Status.Conditions,
			mysqlv2alpha1.ConnectionReady)).To(BeTrue())
		Expect(stored.Status.AuthenticationResourceVersion).To(Equal(source.ResourceVersion))
	})

	It("writes a passwordless Secret for a plugin which needs no password", func(ctx SpecContext) {
		connection := fakeConnection("orders", "server")
		admin := fakeAdminConnection("server")
		database := fakeReadyDatabase("server")
		user := &mysqlv2alpha1.DatabaseUser{
			ObjectMeta: metav1.ObjectMeta{Namespace: fakeConnectionNamespace, Name: "app"},
			Spec: mysqlv2alpha1.DatabaseUserSpec{
				AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
				Username:        "app",
				Authentication:  &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: "unix_socket"},
			},
			Status: mysqlv2alpha1.DatabaseUserStatus{
				Username:       "app",
				Authentication: &mysqlv2alpha1.DatabaseUserAuthentication{Plugin: "unix_socket"},
			},
		}
		c, reconciler := fakeConnectionClient(connection, admin, database, fakeDatabaseConfigMap(database), user)
		_, err := reconciler.Reconcile(ctx, requestFor(connection))
		Expect(err).ToNot(HaveOccurred())
		out := &v1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Namespace: fakeConnectionNamespace, Name: "orders"},
			out)).To(Succeed())
		Expect(out.Data).ToNot(HaveKey("password"))
		Expect(string(out.Data["uri"])).To(Equal(
			"mysql://app@db.example.invalid:3306/app_orders?parseTime=true"))
		stored := &mysqlv2alpha1.Connection{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(stored.Status.Conditions,
			mysqlv2alpha1.ConnectionReady)).To(BeTrue())
		Expect(stored.Status.AuthenticationResourceVersion).To(BeEmpty())
	})

	DescribeTable("writes no Secret when there is no password source to publish",
		func(auth *mysqlv2alpha1.DatabaseUserAuthentication, statusAuth *mysqlv2alpha1.DatabaseUserAuthentication) {
			connection := fakeConnection("orders", "server")
			admin := fakeAdminConnection("server")
			database := fakeReadyDatabase("server")
			user := fakePasswordUser("server", "app", "password-secret")
			user.Spec.Authentication = auth
			user.Status.Authentication = statusAuth
			c, reconciler := fakeConnectionClient(connection, admin, database, fakeDatabaseConfigMap(database), user)
			_, err := reconciler.Reconcile(ctx, requestFor(connection))
			Expect(err).ToNot(HaveOccurred())
			stored := &mysqlv2alpha1.Connection{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
			for _, conditionType := range []string{mysqlv2alpha1.ConnectionReady, mysqlv2alpha1.ConnectionValid} {
				condition := meta.FindStatusCondition(stored.Status.Conditions, conditionType)
				Expect(condition).ToNot(BeNil(), conditionType)
				Expect(condition.Status).To(Equal(metav1.ConditionFalse), conditionType)
				Expect(condition.Reason).To(Equal(mysqlv2alpha1.ConnectionReasonAuthenticationNotApplied), conditionType)
			}
			err = c.Get(ctx, client.ObjectKey{Namespace: fakeConnectionNamespace, Name: "orders"},
				&v1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		},
		Entry("no authentication at all", nil, nil),
		Entry("server password plugin without secretRef",
			&mysqlv2alpha1.DatabaseUserAuthentication{Plugin: "caching_sha2_password"},
			&mysqlv2alpha1.DatabaseUserAuthentication{Plugin: "caching_sha2_password"}),
		Entry("passwordless plugin with a retained password ref in status",
			&mysqlv2alpha1.DatabaseUserAuthentication{Plugin: "unix_socket"},
			&mysqlv2alpha1.DatabaseUserAuthentication{
				Plugin: "unix_socket",
				SecretRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: "old-password"},
					Key:                  "password",
				},
			}),
	)

	DescribeTable("refuses missing references and mismatched AdminConnections",
		func(objects func(connection *mysqlv2alpha1.Connection) []client.Object, reason string) {
			connection := fakeConnection("orders", "server")
			all := append([]client.Object{connection}, objects(connection)...)
			c, reconciler := fakeConnectionClient(all...)
			_, err := reconciler.Reconcile(ctx, requestFor(connection))
			Expect(err).ToNot(HaveOccurred())
			stored := &mysqlv2alpha1.Connection{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
			for _, conditionType := range []string{mysqlv2alpha1.ConnectionReady, mysqlv2alpha1.ConnectionValid} {
				condition := meta.FindStatusCondition(stored.Status.Conditions, conditionType)
				Expect(condition).ToNot(BeNil(), conditionType)
				Expect(condition.Status).To(Equal(metav1.ConditionFalse), conditionType)
				Expect(condition.Reason).To(Equal(reason), conditionType)
			}
			err = c.Get(ctx, client.ObjectKey{Namespace: fakeConnectionNamespace, Name: "orders"},
				&v1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		},
		Entry("DatabaseUser missing",
			func(*mysqlv2alpha1.Connection) []client.Object {
				return []client.Object{fakeAdminConnection("server"), fakeReadyDatabase("server")}
			}, mysqlv2alpha1.ConnectionReasonDatabaseUserNotFound),
		Entry("Database missing",
			func(*mysqlv2alpha1.Connection) []client.Object {
				return []client.Object{fakeAdminConnection("server"),
					fakePasswordUser("server", "app", "password-secret")}
			}, mysqlv2alpha1.ConnectionReasonDatabaseNotFound),
		Entry("AdminConnection missing",
			func(*mysqlv2alpha1.Connection) []client.Object {
				return []client.Object{fakeReadyDatabase("server"),
					fakePasswordUser("server", "app", "password-secret")}
			}, mysqlv2alpha1.ConnectionReasonAdminConnectionNotFound),
		Entry("AdminConnection mismatch in the DatabaseUser",
			func(*mysqlv2alpha1.Connection) []client.Object {
				return []client.Object{fakeAdminConnection("server"), fakeReadyDatabase("server"),
					fakePasswordUser("other", "app", "password-secret")}
			}, mysqlv2alpha1.ConnectionReasonAdminConnectionMismatch),
		Entry("AdminConnection mismatch in the Database",
			func(*mysqlv2alpha1.Connection) []client.Object {
				return []client.Object{fakeAdminConnection("server"), fakeReadyDatabase("other"),
					fakePasswordUser("server", "app", "password-secret")}
			}, mysqlv2alpha1.ConnectionReasonAdminConnectionMismatch),
		Entry("AdminConnection mismatch in the Connection",
			func(connection *mysqlv2alpha1.Connection) []client.Object {
				connection.Spec.AdminConnection.Name = "other"
				return []client.Object{fakeAdminConnection("server"), fakeReadyDatabase("server"),
					fakePasswordUser("server", "app", "password-secret")}
			}, mysqlv2alpha1.ConnectionReasonAdminConnectionMismatch),
		Entry("AdminConnection namespace not permitted",
			func(connection *mysqlv2alpha1.Connection) []client.Object {
				connection.Spec.AdminConnection.Namespace = "other"
				database := fakeReadyDatabase("server")
				database.Spec.AdminConnection.Namespace = "other"
				user := fakePasswordUser("server", "app", "password-secret")
				user.Spec.AdminConnection.Namespace = "other"
				return []client.Object{database, user}
			}, mysqlv2alpha1.ConnectionReasonNamespaceNotPermitted),
	)

	// Status.Name is set before databaseCreate runs, so it alone cannot prove
	// the database exists on the server; the Database's owned output ConfigMap
	// is written only after the server confirmed it.
	DescribeTable("gates the output Secret on the Database's owned output ConfigMap",
		func(uncontrolled bool) {
			connection := fakeConnection("orders", "server")
			admin := fakeAdminConnection("server")
			database := fakeReadyDatabase("server")
			user := fakePasswordUser("server", "app-user", "password-secret")
			source := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: fakeConnectionNamespace, Name: "password-secret"},
				Data:       map[string][]byte{"password": []byte("app-password")},
			}
			objects := []client.Object{connection, admin, database, user, source}
			if uncontrolled {
				stray := fakeDatabaseConfigMap(database)
				stray.OwnerReferences = nil
				objects = append(objects, stray)
			}
			c, reconciler := fakeConnectionClient(objects...)
			Expect(c.Get(ctx, client.ObjectKeyFromObject(source), source)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(user), user)).To(Succeed())
			user.Status.AuthenticationResourceVersion = source.ResourceVersion
			Expect(c.Status().Update(ctx, user)).To(Succeed())

			assertNotReady := func() {
				GinkgoHelper()
				stored := &mysqlv2alpha1.Connection{}
				Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
				for _, conditionType := range []string{mysqlv2alpha1.ConnectionReady, mysqlv2alpha1.ConnectionValid} {
					condition := meta.FindStatusCondition(stored.Status.Conditions, conditionType)
					Expect(condition).ToNot(BeNil(), conditionType)
					Expect(condition.Status).To(Equal(metav1.ConditionFalse), conditionType)
					Expect(condition.Reason).To(Equal(mysqlv2alpha1.ConnectionReasonDatabaseNotReady), conditionType)
				}
			}

			// Status.Name is set and the password is applied, but without the
			// owned output ConfigMap no Secret may be written.
			_, err := reconciler.Reconcile(ctx, requestFor(connection))
			Expect(err).ToNot(HaveOccurred())
			assertNotReady()
			err = c.Get(ctx, client.ObjectKey{Namespace: fakeConnectionNamespace, Name: "orders"}, &v1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			// The owned output ConfigMap appears; the next pass writes the Secret.
			projection := fakeDatabaseConfigMap(database)
			if uncontrolled {
				stray := &v1.ConfigMap{}
				Expect(c.Get(ctx, client.ObjectKeyFromObject(projection), stray)).To(Succeed())
				stray.OwnerReferences = projection.OwnerReferences
				Expect(c.Update(ctx, stray)).To(Succeed())
			} else {
				Expect(c.Create(ctx, projection)).To(Succeed())
			}
			_, err = reconciler.Reconcile(ctx, requestFor(connection))
			Expect(err).ToNot(HaveOccurred())
			out := &v1.Secret{}
			Expect(c.Get(ctx, client.ObjectKey{Namespace: fakeConnectionNamespace, Name: "orders"}, out)).To(Succeed())
			Expect(string(out.Data["database"])).To(Equal("app_orders"))
			Expect(string(out.Data["password"])).To(Equal("app-password"))
			stored := &mysqlv2alpha1.Connection{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(connection), stored)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(stored.Status.Conditions, mysqlv2alpha1.ConnectionReady)).To(BeTrue())

			// Losing the ConfigMap goes back to DatabaseNotReady and leaves the
			// last good Secret untouched.
			published := out.DeepCopy()
			Expect(c.Delete(ctx, &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: database.Namespace, Name: database.Name,
			}})).To(Succeed())
			_, err = reconciler.Reconcile(ctx, requestFor(connection))
			Expect(err).ToNot(HaveOccurred())
			assertNotReady()
			fresh := &v1.Secret{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(published), fresh)).To(Succeed())
			Expect(fresh.ResourceVersion).To(Equal(published.ResourceVersion))
			Expect(fresh.Data).To(Equal(published.Data))
		},
		Entry("no output ConfigMap yet", false),
		Entry("output ConfigMap not controlled by the Database", true),
	)
})

var _ = Describe("Connection ConfigMap mapping (fake client)", func() {

	// The ConfigMap watch is metadata only, so the mapper receives partial
	// metadata rather than a whole ConfigMap.
	configMapMetadata := func(namespace, name string) client.Object {
		return &metav1.PartialObjectMetadata{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		}
	}

	It("enqueues the Connections whose Database bears the ConfigMap's name", func(ctx SpecContext) {
		connection := fakeConnection("orders-connection", "server")
		otherDatabase := fakeConnection("billing-connection", "server")
		otherDatabase.Spec.Database = "billing"
		elsewhere := fakeConnection("elsewhere-connection", "server")
		elsewhere.Namespace = "other"
		_, reconciler := fakeConnectionClient(connection, otherDatabase, elsewhere)
		requests := reconciler.findConnectionsForConfigMap(ctx,
			configMapMetadata(fakeConnectionNamespace, "orders"))
		Expect(requests).To(ConsistOf(requestFor(connection)))
	})

	It("keeps mapping endpoint ConfigMaps to Connections in any namespace", func(ctx SpecContext) {
		admin := fakeAdminConnection("server")
		admin.Spec.EndpointConfigMap = mysqlv2alpha1.EndpointConfigMapRef{
			Name: "endpoints", HostKey: "db-host", PortKey: "db-port",
		}
		local := fakeConnection("local-connection", "server")
		remote := fakeConnection("remote-connection", "server")
		remote.Namespace = "other"
		remote.Spec.AdminConnection.Namespace = fakeConnectionNamespace
		_, reconciler := fakeConnectionClient(admin, local, remote)
		requests := reconciler.findConnectionsForConfigMap(ctx,
			configMapMetadata(fakeConnectionNamespace, "endpoints"))
		Expect(requests).To(ConsistOf(requestFor(local), requestFor(remote)))
	})

	It("enqueues a Connection once when both mappings match", func(ctx SpecContext) {
		admin := fakeAdminConnection("server")
		admin.Spec.EndpointConfigMap = mysqlv2alpha1.EndpointConfigMapRef{
			Name: "orders", HostKey: "db-host", PortKey: "db-port",
		}
		connection := fakeConnection("orders-connection", "server")
		_, reconciler := fakeConnectionClient(admin, connection)
		requests := reconciler.findConnectionsForConfigMap(ctx,
			configMapMetadata(fakeConnectionNamespace, "orders"))
		Expect(requests).To(ConsistOf(requestFor(connection)))
	})

	It("lists Connections cluster-wide only when an AdminConnection reads the ConfigMap", func(ctx SpecContext) {
		connection := fakeConnection("orders-connection", "server")
		elsewhere := fakeConnection("elsewhere-connection", "server")
		elsewhere.Namespace = "other"
		elsewhere.Spec.AdminConnection.Namespace = fakeConnectionNamespace
		var connectionListNamespaces []string
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(connection, elsewhere).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList,
					options ...client.ListOption) error {
					if _, ok := list.(*mysqlv2alpha1.ConnectionList); ok {
						applied := &client.ListOptions{}
						applied.ApplyOptions(options)
						connectionListNamespaces = append(connectionListNamespaces, applied.Namespace)
					}
					return inner.List(ctx, list, options...)
				},
			}).Build()
		reconciler := &ConnectionReconciler{Client: c, Scheme: scheme.Scheme, AdminNamespace: "admin"}

		// No AdminConnection reads this ConfigMap, so only the ConfigMap's own
		// namespace is listed and only the projection match is returned.
		requests := reconciler.findConnectionsForConfigMap(ctx,
			configMapMetadata(fakeConnectionNamespace, "orders"))
		Expect(requests).To(ConsistOf(requestFor(connection)))
		Expect(connectionListNamespaces).To(Equal([]string{fakeConnectionNamespace}))

		// An endpoint ConfigMap still brings the cluster-wide list, for the
		// Connections in other namespaces it serves.
		admin := fakeAdminConnection("server")
		admin.Spec.EndpointConfigMap = mysqlv2alpha1.EndpointConfigMapRef{
			Name: "endpoints", HostKey: "db-host", PortKey: "db-port",
		}
		Expect(c.Create(ctx, admin)).To(Succeed())
		connectionListNamespaces = nil
		requests = reconciler.findConnectionsForConfigMap(ctx,
			configMapMetadata(fakeConnectionNamespace, "endpoints"))
		Expect(requests).To(ConsistOf(requestFor(connection), requestFor(elsewhere)))
		Expect(connectionListNamespaces).To(Equal([]string{""}))
	})
})

var _ = Describe("Connection admission (CEL)", func() {

	validSpec := func() mysqlv2alpha1.ConnectionSpec {
		return mysqlv2alpha1.ConnectionSpec{
			AdminConnection: mysqlv2alpha1.AdminConnectionRef{Name: "server"},
			DatabaseUser:    "orders-app",
			Database:        "orders",
		}
	}

	DescribeTable("validates fields",
		func(spec func() mysqlv2alpha1.ConnectionSpec, accepted bool) {
			connection := &mysqlv2alpha1.Connection{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "admission-check"},
				Spec:       spec(),
			}
			err := k8sClient.Create(ctx, connection, client.DryRunAll)
			if accepted {
				Expect(err).ToNot(HaveOccurred())
			} else {
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			}
		},
		Entry("minimal valid spec", validSpec, true),
		Entry("secretName and includeJdbcUri false", func() mysqlv2alpha1.ConnectionSpec {
			spec := validSpec()
			include := false
			spec.SecretName = "orders.app-connection"
			spec.IncludeJdbcUri = &include
			return spec
		}, true),
		Entry("missing DatabaseUser", func() mysqlv2alpha1.ConnectionSpec {
			spec := validSpec()
			spec.DatabaseUser = ""
			return spec
		}, false),
		Entry("missing Database", func() mysqlv2alpha1.ConnectionSpec {
			spec := validSpec()
			spec.Database = ""
			return spec
		}, false),
		Entry("DatabaseUser with invalid characters", func() mysqlv2alpha1.ConnectionSpec {
			spec := validSpec()
			spec.DatabaseUser = "Orders_App"
			return spec
		}, false),
		Entry("Database with invalid characters", func() mysqlv2alpha1.ConnectionSpec {
			spec := validSpec()
			spec.Database = "orders.app"
			return spec
		}, false),
		Entry("secretName with invalid characters", func() mysqlv2alpha1.ConnectionSpec {
			spec := validSpec()
			spec.SecretName = "Orders_Secret"
			return spec
		}, false),
	)

	It("defaults includeJdbcUri to true and keeps an explicit false", func(ctx SpecContext) {
		byDefault := &mysqlv2alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "default-jdbc-uri"},
			Spec:       validSpec(),
		}
		Expect(k8sClient.Create(ctx, byDefault)).To(Succeed())
		DeferCleanup(deleteAndWait, byDefault)
		Expect(byDefault.Spec.IncludeJdbcUri).ToNot(BeNil())
		Expect(*byDefault.Spec.IncludeJdbcUri).To(BeTrue())

		include := false
		explicit := &mysqlv2alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "explicit-jdbc-uri"},
			Spec:       validSpec(),
		}
		explicit.Spec.IncludeJdbcUri = &include
		Expect(k8sClient.Create(ctx, explicit)).To(Succeed())
		DeferCleanup(deleteAndWait, explicit)
		fresh := &mysqlv2alpha1.Connection{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(explicit), fresh)).To(Succeed())
		Expect(fresh.Spec.IncludeJdbcUri).ToNot(BeNil())
		Expect(*fresh.Spec.IncludeJdbcUri).To(BeFalse())
	})

	It("makes secretName immutable", func(ctx SpecContext) {
		withName := &mysqlv2alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "immutable-secret-name"},
			Spec:       validSpec(),
		}
		withName.Spec.SecretName = "fixed-secret"
		Expect(k8sClient.Create(ctx, withName)).To(Succeed())
		DeferCleanup(deleteAndWait, withName)

		withoutName := &mysqlv2alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "unset-secret-name"},
			Spec:       validSpec(),
		}
		Expect(k8sClient.Create(ctx, withoutName)).To(Succeed())
		DeferCleanup(deleteAndWait, withoutName)

		immutable := func(object *mysqlv2alpha1.Connection, change func(*mysqlv2alpha1.Connection)) {
			Eventually(func(g Gomega) {
				fresh := &mysqlv2alpha1.Connection{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(object), fresh)).To(Succeed())
				change(fresh)
				err := k8sClient.Update(ctx, fresh)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("secretName is immutable"))
			}, waitFor, pollEvery).Should(Succeed())
		}
		immutable(withName, func(c *mysqlv2alpha1.Connection) { c.Spec.SecretName = "moved-secret" })
		immutable(withoutName, func(c *mysqlv2alpha1.Connection) { c.Spec.SecretName = "new-secret" })

		// Another spec field remains editable.
		Eventually(func(g Gomega) {
			fresh := &mysqlv2alpha1.Connection{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(withoutName), fresh)).To(Succeed())
			include := false
			fresh.Spec.IncludeJdbcUri = &include
			g.Expect(k8sClient.Update(ctx, fresh)).To(Succeed())
		}, waitFor, pollEvery).Should(Succeed())
	})
})
