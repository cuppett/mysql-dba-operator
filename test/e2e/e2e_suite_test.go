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

// Package e2e runs the operator against a real Kind cluster: the built manager
// image, the default install, and a MariaDB server running in-cluster.
package e2e

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	// managerImage is the image under test, built locally and loaded into Kind.
	managerImage = "example.com/mysql-dba-operator:e2e"
	// mysqlImage is the database server the suite provisions objects in.
	mysqlImage = "docker.io/library/mariadb:11.4"
	// containerTool builds the manager image (podman or docker).
	containerTool = "podman"
)

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// TestE2E runs the end-to-end suite against the Kind cluster make
// setup-test-e2e created.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting mysql-dba-operator e2e test suite\n")
	RunSpecs(t, "e2e suite")
}

// run executes a command in the repository root, returning combined output.
func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// makeRun runs a repository-root Makefile target; `go test` starts in the
// package directory, so make needs -C to find the top-level Makefile.
func makeRun(args ...string) (string, error) {
	return run("make", append([]string{"-C", repoRoot()}, args...)...)
}

// repoRoot returns the repository root (go test starts in this package's directory).
func repoRoot() string {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	Expect(err).NotTo(HaveOccurred())
	return root
}

// runStream is run with output mirrored to the Ginkgo writer, for long
// subprocesses whose progress should be visible in the test log.
func runStream(name string, args ...string) (string, error) {
	var buf bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout = io.MultiWriter(&buf, GinkgoWriter)
	cmd.Stderr = cmd.Stdout
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

// kubectl applies a manifest passed on standard input.
func kubectlApply(manifest string, args ...string) (string, error) {
	all := append([]string{"apply", "-f", "-"}, args...)
	cmd := exec.Command("kubectl", all...)
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

var _ = BeforeSuite(func() {
	managerImage = envOr("E2E_MANAGER_IMAGE", managerImage)
	mysqlImage = envOr("E2E_MYSQL_IMAGE", mysqlImage)
	containerTool = envOr("CONTAINER_TOOL", containerTool)

	// The CI workflow builds the image in its own step so the build log is
	// visible; set E2E_SKIP_BUILD=true to reuse that image.
	if os.Getenv("E2E_SKIP_BUILD") != "true" {
		By("building the manager image")
		out, err := runStream("make", "-C", repoRoot(), "docker-build",
			fmt.Sprintf("IMG=%s", managerImage), fmt.Sprintf("CONTAINER_TOOL=%s", containerTool))
		Expect(err).NotTo(HaveOccurred(), "Failed to build the manager image: %s", out)
	}

	// E2E_SKIP_LOAD=true: the image was loaded out of band (for example with
	// `kind load image-archive` ahead of the test run).
	if os.Getenv("E2E_SKIP_LOAD") != "true" {
		By("loading the manager image into the Kind cluster")
		cluster := envOr("KIND_CLUSTER", "mysql-dba-operator-test-e2e")
		out, err := run("kind", "load", "docker-image", managerImage, "--name", cluster)
		Expect(err).NotTo(HaveOccurred(), "Failed to load the manager image into Kind: %s", out)
	}

	By("installing the CRDs")
	out, err := makeRun("install")
	Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs: %s", out)
})

var _ = AfterSuite(func() {
	By("removing the CRDs")
	_, _ = makeRun("uninstall", "ignore-not-found=true")
})
