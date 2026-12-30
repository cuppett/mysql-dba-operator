//go:build e2e
// +build e2e

/*
Copyright 2026 Stephen Cuppett.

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

package e2e

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	operatorNamespace = "mysql-dba-operator-system"
	adminNamespace    = "mysql-dba-operator-admin"
	serverNamespace   = "e2e-db"
	tenantNamespace   = "e2e-tenant"
	otherNamespace    = "e2e-other"
	// serverHost is the in-cluster MariaDB Service name the AdminConnection dials.
	serverHost = "mariadb.e2e-db.svc.cluster.local"
	// rootPassword is a throwaway e2e credential with an explicit stopword.
	rootPassword = "e2e-test-root-passw0rd"
)

// jsonpath reads one field of a cluster object.
func jsonpath(args ...string) string {
	out, err := run("kubectl", append([]string{"get"}, args...)...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
	return out
}

// eventuallyField polls a jsonpath until it reports want (or fails after 3 minutes).
func eventuallyField(what, want string, args ...string) {
	GinkgoHelper()
	deadline := time.Now().Add(3 * time.Minute)
	var last string
	for time.Now().Before(deadline) {
		out, err := run("kubectl", append([]string{"get"}, args...)...)
		last = out
		if err == nil && out == want {
			return
		}
		time.Sleep(2 * time.Second)
	}
	Fail(fmt.Sprintf("%s: timed out waiting for %q, last value was %q", what, want, last))
}

var _ = Describe("MySQL DBA Operator end to end", Ordered, func() {
	BeforeAll(func() {
		By("deploying the default install with the freshly built image")
		out, err := makeRun("deploy", fmt.Sprintf("IMG=%s", managerImage))
		Expect(err).NotTo(HaveOccurred(), "make deploy failed: %s", out)

		// The shipped Deployment uses imagePullPolicy: Always; the e2e image
		// was side-loaded into Kind and has no registry behind it.
		By("letting the manager use the side-loaded image without a registry pull")
		out, err = run("kubectl", "patch", "deployment", "mysql-dba-operator-controller-manager",
			"-n", operatorNamespace, "--type=strategic",
			"-p", `{"spec":{"template":{"spec":{"containers":[{"name":"manager","imagePullPolicy":"IfNotPresent"}]}}}}`)
		Expect(err).NotTo(HaveOccurred(), "patching imagePullPolicy failed: %s", out)

		By("waiting for the controller-manager pod to be Ready")
		eventuallyField("controller-manager Ready", "True",
			"-n", operatorNamespace, "pod", "-l", "control-plane=controller-manager",
			"-o", "jsonpath={.items[0].status.conditions[?(@.type=='Ready')].status}")

		By("starting an in-cluster MariaDB server")
		serverManifests := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: Secret
metadata:
  name: mariadb-root
  namespace: %[1]s
type: Opaque
stringData:
  password: %[2]s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mariadb
  namespace: %[1]s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: mariadb
  template:
    metadata:
      labels:
        app: mariadb
    spec:
      containers:
      - name: mariadb
        image: %[3]s
        env:
        - name: MARIADB_ROOT_PASSWORD
          valueFrom:
            secretKeyRef:
              name: mariadb-root
              key: password
        ports:
        - name: mysql
          containerPort: 3306
        readinessProbe:
          exec:
            command: ["healthcheck.sh", "--connect", "--innodb_initialized"]
          initialDelaySeconds: 5
          periodSeconds: 5
          failureThreshold: 24
---
apiVersion: v1
kind: Service
metadata:
  name: mariadb
  namespace: %[1]s
spec:
  selector:
    app: mariadb
  ports:
  - name: mysql
    port: 3306
    targetPort: 3306
`, serverNamespace, rootPassword, mysqlImage)
		out, err = kubectlApply(serverManifests)
		Expect(err).NotTo(HaveOccurred(), "applying in-cluster MariaDB failed: %s", out)

		for _, ns := range []string{tenantNamespace, otherNamespace} {
			byName := fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", ns)
			out, err = kubectlApply(byName)
			Expect(err).NotTo(HaveOccurred(), "creating namespace %s failed: %s", ns, out)
		}

		By("waiting for MariaDB to become available")
		eventuallyField("mariadb available", "1",
			"-n", serverNamespace, "deployment", "mariadb",
			"-o", "jsonpath={.status.availableReplicas}")

		By("creating the admin credentials Secret in the admin namespace")
		encode := base64.StdEncoding.EncodeToString([]byte(rootPassword))
		creds := fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: mysql-admin
  namespace: %[1]s
type: Opaque
data:
  password: %[2]s
`, adminNamespace, encode)
		out, err = kubectlApply(creds)
		Expect(err).NotTo(HaveOccurred(), "creating the admin credentials Secret failed: %s", out)

		By("declaring the central AdminConnection")
		adminConnection := fmt.Sprintf(`apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: AdminConnection
metadata:
  name: db1
  namespace: %[1]s
spec:
  host: %[2]s
  adminPassword:
    secretKeyRef:
      name: mysql-admin
      key: password
  allowedNamespaces:
  - %[3]s
`, adminNamespace, serverHost, tenantNamespace)
		out, err = kubectlApply(adminConnection)
		Expect(err).NotTo(HaveOccurred(), "applying the AdminConnection failed: %s", out)

		eventuallyField("AdminConnection Ready", "True",
			"-n", adminNamespace, "adminconnection", "db1",
			"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
	})

	AfterAll(func() {
		// Delete the custom resources while the manager is still running so
		// their finalizers are processed. `make undeploy` removes the manager
		// and the CRDs together; if a CR is still around its finalizer can
		// never be cleared and kubectl delete blocks until the test timeout.
		By("removing the provisioned resources")
		for _, args := range [][]string{
			{"-n", tenantNamespace, "connection", "orders-app"},
			{"-n", tenantNamespace, "databaseuser", "orders-app"},
			{"-n", tenantNamespace, "database", "orders"},
			{"-n", otherNamespace, "database", "refused"},
			{"-n", adminNamespace, "adminconnection", "db1"},
		} {
			_, _ = run("kubectl", append([]string{"delete", "--ignore-not-found", "--timeout=60s"}, args...)...)
		}

		By("undeploying the manager")
		_, _ = makeRun("undeploy", "ignore-not-found=true")
		for _, ns := range []string{serverNamespace, tenantNamespace, otherNamespace, adminNamespace} {
			_, _ = run("kubectl", "delete", "namespace", ns, "--ignore-not-found", "--wait=false")
		}
	})

	It("provisions a Database, DatabaseUser and Connection, and writes the Connection Secret", func() {
		By("declaring the Database, DatabaseUser and Connection in the permitted namespace")
		manifests := fmt.Sprintf(`apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: Database
metadata:
  name: orders
  namespace: %[1]s
spec:
  adminConnection:
    name: db1
    namespace: %[2]s
  name: orders
---
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: DatabaseUser
metadata:
  name: orders-app
  namespace: %[1]s
spec:
  adminConnection:
    name: db1
    namespace: %[2]s
  username: orders_app
  authentication:
    secretRef:
      name: orders-app-password
      key: password
    generate:
      length: 20
  databasePermissions:
  - name: orders
    grants:
    - SELECT
    - INSERT
    - UPDATE
    - DELETE
---
apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: Connection
metadata:
  name: orders-app
  namespace: %[1]s
spec:
  adminConnection:
    name: db1
    namespace: %[2]s
  databaseUser: orders-app
  database: orders
`, tenantNamespace, adminNamespace)
		out, err := kubectlApply(manifests)
		Expect(err).NotTo(HaveOccurred(), "applying the tenant objects failed: %s", out)

		eventuallyField("Database Valid", "True",
			"-n", tenantNamespace, "database", "orders",
			"-o", "jsonpath={.status.conditions[?(@.type=='Valid')].status}")
		// DatabaseUser reports PermissionsGranted rather than a Valid condition.
		eventuallyField("DatabaseUser PermissionsGranted", "True",
			"-n", tenantNamespace, "databaseuser", "orders-app",
			"-o", "jsonpath={.status.conditions[?(@.type=='PermissionsGranted')].status}")
		eventuallyField("Connection Ready", "True",
			"-n", tenantNamespace, "connection", "orders-app",
			"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")

		By("checking the synthesized Connection Secret")
		keys := jsonpath("-n", tenantNamespace, "secret", "orders-app",
			"-o", "jsonpath={.data}")
		for _, key := range []string{"host", "port", "database", "username", "password", "uri", "jdbc-uri"} {
			Expect(keys).To(ContainSubstring(key), "Connection Secret is missing key %s", key)
		}
		username := jsonpath("-n", tenantNamespace, "secret", "orders-app", "-o", "jsonpath={.data.username}")
		decoded, err := base64.StdEncoding.DecodeString(username)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(decoded)).To(Equal("orders_app"))
	})

	It("refuses a namespace the AdminConnection does not permit", func() {
		By("declaring a Database in a namespace left out of allowedNamespaces")
		manifests := fmt.Sprintf(`apiVersion: mysql.apps.cuppett.dev/v2alpha1
kind: Database
metadata:
  name: refused
  namespace: %[1]s
spec:
  adminConnection:
    name: db1
    namespace: %[2]s
  name: refused
`, otherNamespace, adminNamespace)
		out, err := kubectlApply(manifests)
		Expect(err).NotTo(HaveOccurred(), "applying the refused Database failed: %s", out)

		eventuallyField("refused Database Valid", "False",
			"-n", otherNamespace, "database", "refused",
			"-o", "jsonpath={.status.conditions[?(@.type=='Valid')].status}")
		reason := jsonpath("-n", otherNamespace, "database", "refused",
			"-o", "jsonpath={.status.conditions[?(@.type=='Valid')].reason}")
		Expect(strings.TrimSpace(reason)).To(Equal("NamespaceNotPermitted"))
	})
})
