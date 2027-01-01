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

package scheduling

import (
	"testing"

	"go.ate.dev/substrate/api/ateapi/v1"
)

func TestCapabilityRequirement(t *testing.T) {
	t.Run("empty and normalization", func(t *testing.T) {
		var zero CapabilityRequirement
		if !zero.Empty() {
			t.Errorf("zero.Empty() = false, want true")
		}

		empty := NewCapabilityRequirement([]string{})
		if !empty.Empty() {
			t.Errorf("empty.Empty() = false, want true")
		}

		req := NewCapabilityRequirement([]string{"erofs-v2", "erofs-v1", "erofs-v2"})
		if req.Empty() {
			t.Errorf("req.Empty() = true, want false")
		}
		if !req.SatisfiedBy([]string{"erofs-v1", "erofs-v2"}) {
			t.Errorf("duplicate required tokens should deduplicate before length check")
		}
	})

	tests := []struct {
		name      string
		required  []string
		supported []string
		want      bool
	}{
		{
			name:      "empty requirement matches nil supported",
			required:  nil,
			supported: nil,
			want:      true,
		},
		{
			name:      "empty requirement matches non-empty supported",
			required:  nil,
			supported: []string{"erofs-v1"},
			want:      true,
		},
		{
			name:      "exact match",
			required:  []string{"erofs-v1"},
			supported: []string{"erofs-v1"},
			want:      true,
		},
		{
			name:      "subset match with multi-subversion tokens",
			required:  []string{"erofs-v1", "csi-v2"},
			supported: []string{"csi-v1", "csi-v2", "csi-v3", "erofs-v1", "erofs-v2"},
			want:      true,
		},
		{
			name:      "unsorted supported still matches",
			required:  []string{"cap-a-v1", "cap-b-v1"},
			supported: []string{"cap-b-v1", "cap-c-v1", "cap-a-v1"},
			want:      true,
		},
		{
			name:      "missing capability",
			required:  []string{"erofs-v1", "block-v1"},
			supported: []string{"erofs-v1"},
			want:      false,
		},
		{
			name:      "wrong subversion",
			required:  []string{"erofs-v2"},
			supported: []string{"erofs-v1"},
			want:      false,
		},
		{
			name:      "nil supported fails non-empty requirement",
			required:  []string{"erofs-v1"},
			supported: nil,
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := NewCapabilityRequirement(tt.required)
			if got := req.SatisfiedBy(tt.supported); got != tt.want {
				t.Errorf("SatisfiedBy(%v) = %v, want %v", tt.supported, got, tt.want)
			}

			var caps *ateapi.WorkerCapabilities
			if tt.supported != nil {
				caps = &ateapi.WorkerCapabilities{Supported: tt.supported}
			}
			class := &ateapi.WorkerSandboxClass{SandboxClass: "gvisor", DeclaredCapabilities: caps}
			if got := req.RuntimeMatches(class, nil); got != tt.want {
				t.Errorf("RuntimeMatches() = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("worker without a sandbox class", func(t *testing.T) {
		req := NewCapabilityRequirement([]string{"erofs-v1"})
		if req.RuntimeMatches(nil, nil) {
			t.Errorf("RuntimeMatches(nil) = true, want false")
		}
		var empty CapabilityRequirement
		if !empty.RuntimeMatches(nil, nil) {
			t.Errorf("empty.RuntimeMatches(nil) = false, want true")
		}
	})

	t.Run("counts the capabilities of the runtime the actor runs under", func(t *testing.T) {
		req := NewCapabilityRequirement([]string{"erofs-v1", "guest-v1"})
		class := &ateapi.WorkerSandboxClass{
			SandboxClass:         "microvm",
			DeclaredCapabilities: &ateapi.WorkerCapabilities{Supported: []string{"erofs-v1"}},
		}
		capable := &ateapi.WorkerSandboxRuntime{Capabilities: &ateapi.WorkerCapabilities{Supported: []string{"guest-v1"}}}
		if !req.RuntimeMatches(class, capable) {
			t.Errorf("RuntimeMatches(capable runtime) = false, want true")
		}
		if req.RuntimeMatches(class, &ateapi.WorkerSandboxRuntime{}) {
			t.Errorf("RuntimeMatches(runtime without guest-v1) = true, want false")
		}
	})
}
