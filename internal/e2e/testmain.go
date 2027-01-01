// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e

import (
	"context"
	goflag "flag"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/spf13/pflag"

	"go.ate.dev/substrate/internal/resources"
)

var (
	RunE2E              bool
	KubeConfig          string
	KubeContext         string
	ExternalVolumeClass string

	// microVMGuestUserNamespaces says the default version of the install's
	// microVM SandboxConfig lists resources.UserNamespacesCapability, for a
	// guest whose kata-agent can create a container in a user namespace. The
	// stock Kata 4.4.0 guest cannot.
	microVMGuestUserNamespaces bool
)

// ExternalVolumeClassRequired reports whether a missing --external-volume-class
// fails the external-volume tests rather than skipping them. CI installs the
// NFS CSI driver and registers its class, so a skip there would pass having
// checked nothing. Set REQUIRE_EXTERNAL_VOLUME_CLASS=true to get the same
// behavior locally.
func ExternalVolumeClassRequired() bool {
	return os.Getenv("CI") == "true" || os.Getenv("REQUIRE_EXTERNAL_VOLUME_CLASS") == "true"
}

var (
	suiteCleanupsMu sync.Mutex
	suiteCleanups   []func()
)

func RegisterSuiteCleanup(fn func()) {
	suiteCleanupsMu.Lock()
	defer suiteCleanupsMu.Unlock()
	suiteCleanups = append(suiteCleanups, fn)
}

func runSuiteCleanups() {
	suiteCleanupsMu.Lock()
	fns := suiteCleanups
	suiteCleanups = nil
	suiteCleanupsMu.Unlock()

	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

// guestUserNamespacesRequired reports whether --microvm-guest-user-namespaces
// must be passed on microVM. A lane that forgets it would run the microVM
// user namespace tests only if its SandboxConfig happens to list the
// capability, so CI must say which it installed. Set
// REQUIRE_MICROVM_GUEST_USER_NAMESPACES=true to get the same check locally.
func guestUserNamespacesRequired() bool {
	return os.Getenv("CI") == "true" || os.Getenv("REQUIRE_MICROVM_GUEST_USER_NAMESPACES") == "true"
}

// guestUserNamespaces returns whether microVM actors can run in a user
// namespace. listed reports whether the default version of the pool's
// SandboxConfig lists resources.UserNamespacesCapability; value is the
// --microvm-guest-user-namespaces flag, and set whether it was passed. The
// flag must agree with listed.
func guestUserNamespaces(value, set, listed bool) (bool, error) {
	if !set {
		if guestUserNamespacesRequired() {
			return false, fmt.Errorf("--microvm-guest-user-namespaces must be passed on microVM when CI or REQUIRE_MICROVM_GUEST_USER_NAMESPACES is true: true when the install's SandboxConfig lists %s on its default version, false when it does not", resources.UserNamespacesCapability)
		}
		return listed, nil
	}
	if value != listed {
		return false, fmt.Errorf("--microvm-guest-user-namespaces=%v, but the default version of the install's SandboxConfig lists %s: %v", value, resources.UserNamespacesCapability, listed)
	}
	return value, nil
}

// MicroVMGuestUserNamespaces reports whether the suite's actors can run in a
// user namespace: always on gVisor, and on microVM when capabilities, the
// default version's of the SandboxConfig the suite's pool runs, list
// resources.UserNamespacesCapability. On microVM it fails t when
// --microvm-guest-user-namespaces disagrees, or is missing in CI.
func MicroVMGuestUserNamespaces(t testing.TB, capabilities []string) bool {
	t.Helper()
	if !IsMicroVM() {
		return true
	}
	can, err := guestUserNamespaces(microVMGuestUserNamespaces, pflag.CommandLine.Changed("microvm-guest-user-namespaces"), slices.Contains(capabilities, resources.UserNamespacesCapability))
	if err != nil {
		t.Fatal(err)
	}
	return can
}

func bindFlags() {
	pflag.BoolVar(&RunE2E, "e2e", false, "run e2e tests")
	pflag.BoolVar(&NoColor, "no-color", false, "disable colors in output")
	pflag.StringVar(&KubeConfig, "kube-config", "", "Location of the kubeconfig")
	pflag.StringVar(&KubeContext, "kube-context", "", "Kubernetes context to use")
	pflag.StringVar(&ExternalVolumeClass, "external-volume-class", "csi-nfs", "ExternalVolumeClass to use for external volume tests")
	pflag.StringVar(&previewFlag, "preview", "", `Preview gates the install under test enabled, as in ATE_PREVIEW ("ALL" for all, "" for none); required in CI`)
	pflag.BoolVar(&microVMGuestUserNamespaces, "microvm-guest-user-namespaces", false, "Whether the default version of the install's microVM SandboxConfig lists "+resources.UserNamespacesCapability+"; the suite fails when it does not agree. Required on microVM in CI")
}

// RunTestMain should be used to run your e2e test suite.
func RunTestMain(m *testing.M) int {
	bindFlags()
	pflag.CommandLine.AddGoFlagSet(goflag.CommandLine)
	pflag.Parse()
	if err := pflag.ParseSkippedFlags(os.Args[1:], goflag.CommandLine); err != nil {
		fmt.Printf("Failed to parse Go test flags: %v\n", err)
		return 1
	}

	if !RunE2E {
		fmt.Println(Colorf(`
        <yellow>This is an e2e test suite and does not run by default.
        Run with "go test ./internal/e2e/... -args --e2e"</yellow>`))
		fmt.Println()
		return 0
	}

	if err := initPreview(); err != nil {
		fmt.Println(Colorf("<red>%v</red>\n", err))
		return 1
	}

	return runAndCleanup(m)
}

func runAndCleanup(m *testing.M) int {
	ctx := context.Background()
	clients, err := NewClients(ctx)
	if err != nil {
		fmt.Printf("Failed to initialize E2E clients: %v\n", err)
		return 1
	}
	sharedClients = clients
	defer func() {
		sharedClients.Close()
		sharedClients = nil
	}()

	if err := PreflightChecks(); err != nil {
		fmt.Println(Colorf("<red>Preflight checks FAILED: %v</red>\n", err))
		return 1
	}

	// Namespaces are deleted only on success. A failed run keeps them: the actor
	// lives in a worker pod there, and its worker logs (for a micro-VM worker, the
	// guest's console tail too) are the only record of why it failed. Deleting the
	// namespace takes those pods with it before anyone — a developer or CI's
	// post-failure log dump — can read them.
	code := m.Run()
	runSuiteCleanups()
	if code != 0 {
		RetainNamespaces()
		return code
	}
	CleanupNamespaces()
	return code
}
