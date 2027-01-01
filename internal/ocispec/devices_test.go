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

package ocispec

import (
	"slices"
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"
	"go.ate.dev/substrate/internal/proto/ateworkerpb"
)

// kernelDevices are the devices a container may ask for, with the numbers
// Linux assigns them in Documentation/admin-guide/devices.txt. The guest
// kernel and the Sentry use the same numbers.
var kernelDevices = []struct {
	path         string
	major, minor int64
}{
	{"/dev/fuse", 10, 229},
	{"/dev/net/tun", 10, 200},
}

// kvm is a misc device (10:232) that no container may ask for.
const kvmMinor = 232

// deviceAccess reports whether rules, applied in order as the device cgroup
// applies them, leave read and write access to the character device
// major:minor. The last rule that matches the device decides.
func deviceAccess(rules []specs.LinuxDeviceCgroup, major, minor int64) bool {
	allowed := false
	for _, r := range rules {
		if r.Type != "" && r.Type != "a" && r.Type != "c" {
			continue
		}
		if (r.Major != nil && *r.Major != major) || (r.Minor != nil && *r.Minor != minor) {
			continue
		}
		if r.Access != "" && !(slices.Contains([]rune(r.Access), 'r') && slices.Contains([]rune(r.Access), 'w')) {
			continue
		}
		allowed = r.Allow
	}
	return allowed
}

// Each device a container asks for becomes a world-usable character device
// owned by the container's root, with the numbers Linux gives it.
func TestBuild_Devices(t *testing.T) {
	for _, want := range kernelDevices {
		spec := Build(Options{Container: &ateworkerpb.Container{ContainerSpec: &ateworkerpb.ContainerSpec{Args: []string{"/app"}, Devices: []string{want.path}}}})
		if len(spec.Linux.Devices) != 1 {
			t.Fatalf("%s: Devices = %+v, want one", want.path, spec.Linux.Devices)
		}
		d := spec.Linux.Devices[0]
		if d.Path != want.path || d.Type != "c" || d.Major != want.major || d.Minor != want.minor {
			t.Errorf("device = %s %s %d:%d, want %s c %d:%d", d.Path, d.Type, d.Major, d.Minor, want.path, want.major, want.minor)
		}
		if d.FileMode == nil || *d.FileMode != 0o666 || d.UID == nil || *d.UID != 0 || d.GID == nil || *d.GID != 0 {
			t.Errorf("%s: mode %v, owner %v:%v; want 0666, owned by root", want.path, d.FileMode, d.UID, d.GID)
		}
	}
}

// The guest's device cgroup leaves a container access to the device it asks
// for, and to no other device: not the other allowed one, and not /dev/kvm.
func TestShapeMicroVM_AllowsDevices(t *testing.T) {
	for _, asked := range kernelDevices {
		t.Run(asked.path, func(t *testing.T) {
			spec := Build(Options{Container: &ateworkerpb.Container{ContainerSpec: &ateworkerpb.ContainerSpec{Args: []string{"/app"}, Devices: []string{asked.path}}}})
			if err := ShapeMicroVM(spec, MicroVMOptions{ActorDirs: parityActorDirs, ContainerName: "app"}); err != nil {
				t.Fatalf("ShapeMicroVM() = %v", err)
			}
			rules := spec.Linux.Resources.Devices
			for _, d := range kernelDevices {
				if got := deviceAccess(rules, d.major, d.minor); got != (d.path == asked.path) {
					t.Errorf("%s (%d:%d) accessible = %v, want %v; rules %+v", d.path, d.major, d.minor, got, d.path == asked.path, rules)
				}
			}
			if deviceAccess(rules, 10, kvmMinor) {
				t.Errorf("/dev/kvm (10:%d) accessible, want not; rules %+v", kvmMinor, rules)
			}
		})
	}
}
