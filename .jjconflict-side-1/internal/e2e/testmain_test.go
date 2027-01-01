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
	"testing"

	"k8s.io/utils/ptr"
)

func TestExternalVolumeClassRequired(t *testing.T) {
	for _, tc := range []struct {
		name, ci, require string
		want              bool
	}{
		{name: "neither set", want: false},
		{name: "CI", ci: "true", want: true},
		{name: "REQUIRE_EXTERNAL_VOLUME_CLASS", require: "true", want: true},
		{name: "both", ci: "true", require: "true", want: true},
		{name: "not true", ci: "1", require: "yes", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CI", tc.ci)
			t.Setenv("REQUIRE_EXTERNAL_VOLUME_CLASS", tc.require)
			if got := ExternalVolumeClassRequired(); got != tc.want {
				t.Errorf("ExternalVolumeClassRequired() = %v, want %v", got, tc.want)
			}
		})
	}
}

// CI must pass --microvm-guest-user-namespaces, and it must agree with the
// install's SandboxConfig, so a microVM lane cannot skip the user namespace
// tests by leaving it out or run them against a guest that cannot.
func TestGuestUserNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ci      string
		require string
		value   *bool
		listed  bool
		want    bool
		wantErr bool
	}{
		{name: "unset locally, not listed"},
		{name: "unset locally, listed", listed: true, want: true},
		{name: "unset with REQUIRE_MICROVM_GUEST_USER_NAMESPACES", require: "true", wantErr: true},
		{name: "unset in CI", ci: "true", listed: true, wantErr: true},
		{name: "false in CI, not listed", ci: "true", value: ptr.To(false)},
		{name: "true in CI, listed", ci: "true", value: ptr.To(true), listed: true, want: true},
		{name: "true, not listed", value: ptr.To(true), wantErr: true},
		{name: "false, listed", value: ptr.To(false), listed: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CI", tc.ci)
			t.Setenv("REQUIRE_MICROVM_GUEST_USER_NAMESPACES", tc.require)

			got, err := guestUserNamespaces(ptr.Deref(tc.value, false), tc.value != nil, tc.listed)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("guestUserNamespaces() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("guestUserNamespaces() = %v, want %v", got, tc.want)
			}
		})
	}
}
