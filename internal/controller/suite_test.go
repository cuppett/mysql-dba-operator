/*
Copyright 2021.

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
	"crypto/tls"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	. "github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/wait"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	// +kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var cfg *rest.Config
var k8sClient client.Client
var testEnv *envtest.Environment
var ctx context.Context
var cancel context.CancelFunc

var ServerAdminConnection *mysqlv2alpha1.AdminConnection
var mysqlContainer *MySQLContainer

// operatorNamespace is where the suite runs the operator, matching the
// NAMESPACE the default install sets through the Downward API.
const operatorNamespace = "mysql-dba-operator-system"

// testClusterID is the fixed cluster identity the suite's reconcilers use, so
// every ledger row the suite writes is scoped to it. UUID-shaped, as a real one.
const testClusterID = "11111111-2222-3333-4444-555555555555"

// defaultOperatorNamespace is what a managerSetup gets when it sets none of
// its own.
const defaultOperatorNamespace = operatorNamespace

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)
	if err := os.Setenv("NAMESPACE", operatorNamespace); err != nil {
		t.Fatalf("setting NAMESPACE: %v", err)
	}

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	ctx, cancel = context.WithCancel(context.TODO())
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = mysqlv2alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// The default install's namespaces: the operator's own and its admin
	// namespace.
	createNamespace(operatorNamespace)
	createNamespace(adminNamespace)

	metricsOptions := metricsServer.Options{
		BindAddress:   "0",
		SecureServing: false,
		TLSOpts:       []func(*tls.Config){},
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:         scheme.Scheme,
		Client:         ClientOptions(),
		Cache:          CacheOptions(adminNamespace, operatorNamespace, nil),
		LeaderElection: false,
		Metrics:        metricsOptions,
	})
	Expect(err).ToNot(HaveOccurred())

	var connectionCache = make(map[types.UID]*orm.ConnectionDefinition)

	// The ledger signer and verifier set every reconciler in the suite uses.
	priv, err := orm.GenerateLedgerKey()
	Expect(err).NotTo(HaveOccurred())
	signer, err := orm.NewES256Signer(priv)
	Expect(err).NotTo(HaveOccurred())
	verifiers := orm.NewVerifierSet()
	Expect(verifiers.Add(&priv.PublicKey)).To(Succeed())
	orm.SetLedgerSigner(signer)
	orm.SetLedgerVerifier(verifiers)

	err = (&AdminConnectionReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		OperatorNamespace: operatorNamespace,
		ClusterID:         testClusterID,
	}).SetupWithManager(mgr)
	Expect(err).ToNot(HaveOccurred())

	err = (&DatabaseReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		AdminNamespace:    adminNamespace,
		OperatorNamespace: operatorNamespace,
		ClusterID:         testClusterID,
	}).SetupWithManager(mgr)
	Expect(err).ToNot(HaveOccurred())

	err = (&DatabaseUserReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		AdminNamespace:    adminNamespace,
		OperatorNamespace: operatorNamespace,
		ClusterID:         testClusterID,
	}).SetupWithManager(mgr)
	Expect(err).ToNot(HaveOccurred())

	err = (&ConnectionReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		AdminNamespace:    adminNamespace,
		OperatorNamespace: operatorNamespace,
	}).SetupWithManager(mgr)
	Expect(err).ToNot(HaveOccurred())

	err = (&OwnershipGrantReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Connections:       connectionCache,
		AdminNamespace:    adminNamespace,
		OperatorNamespace: operatorNamespace,
		ClusterID:         testClusterID,
	}).SetupWithManager(mgr)
	Expect(err).ToNot(HaveOccurred())

	go func() {
		defer GinkgoRecover()
		err = mgr.Start(ctx)
		Expect(err).ToNot(HaveOccurred(), "failed to run manager")
	}()

	image, ok := os.LookupEnv("MYSQL_IMAGE")
	if !ok {
		image = "ghcr.io/cuppett/mariadb:11.4"
	}

	mysqlContainer, err = Run(ctx, image,
		WithUsername("root"), WithPassword(""),
		testcontainers.WithConfigModifier(func(config *container.Config) {
			config.Env = []string{"MYSQL_ALLOW_EMPTY_PASSWORD=true"}
		}),
		testcontainers.WithWaitStrategy(wait.ForLog(": ready for connections.").WithOccurrence(2).WithStartupTimeout(time.Minute*5)),
	)
	Expect(err).NotTo(HaveOccurred())

	hostname, err := mysqlContainer.Host(ctx)
	Expect(err).NotTo(HaveOccurred())
	port, err := mysqlContainer.MappedPort(ctx, "3306")
	Expect(err).NotTo(HaveOccurred())
	// network.Port no longer carries an Int() method; parse the numeric part.
	portNumber, err := strconv.Atoi(strings.Split(port.Port(), "/")[0])
	Expect(err).NotTo(HaveOccurred())

	ServerAdminConnection = &mysqlv2alpha1.AdminConnection{
		Name:      "test",
		Namespace: adminNamespace,
		Spec: mysqlv2alpha1.AdminConnectionSpec{
			Host: hostname,
			Port: int32(portNumber),
		},
	}
	err = k8sClient.Create(ctx, ServerAdminConnection)
	Expect(err).NotTo(HaveOccurred())

	// Create a secret for the secret helper tests.
	secret := v1.Secret{
		Name:      "test",
		Namespace: "default",
		Data: map[string][]byte{
			"key": []byte("value"),
		},
	}
	err = k8sClient.Create(ctx, &secret)
	Expect(err).ToNot(HaveOccurred())
})

var _ = AfterSuite(func() {
	if mysqlContainer != nil {
		err := mysqlContainer.Terminate(ctx)
		Expect(err).NotTo(HaveOccurred())
	}
	if ServerAdminConnection != nil {
		err := k8sClient.Delete(ctx, ServerAdminConnection)
		Expect(err).NotTo(HaveOccurred())
		ServerAdminConnection = nil
	}

	cancel()
	By("tearing down the test environment")
	if separate != nil {
		Expect(separate.env.Stop()).To(Succeed())
	}
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})
