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

package devices

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/e2e"
	"go.ate.dev/substrate/internal/preview"
	"go.ate.dev/substrate/internal/resources"
)

// devicePaths are the devices the "devices" template asks for.
var devicePaths = []string{"/dev/fuse", "/dev/net/tun"}

// TestContainerDevices runs an actor whose container asks for /dev/fuse and
// /dev/net/tun beside one that asks for neither, and checks that the first
// can open both, before and after a suspend and resume. It needs the
// ContainerDevices preview gate:
//
//	hack/run-e2e.sh ./internal/e2e/suites/devices -v -args --preview=ContainerDevices
func TestContainerDevices(t *testing.T) {
	e2e.RequirePreview(t, preview.GateContainerDevices)
	if _, err := e2e.CheckEnv("KO_DOCKER_REPO"); err != nil {
		t.Fatalf("CheckEnv failed: %v", err)
	}
	ctx := context.Background()
	clients := e2e.GetClients()

	atespace, _ := e2e.DeploySubstrateFixture(t, ctx, clients, e2e.SubstrateFixtureManifests{
		Pool:     "internal/e2e/fixtures/devices/devices.yaml.tmpl",
		Template: "internal/e2e/fixtures/devices/devices-templates.yaml.tmpl",
	}, "devices", nil)

	rc, err := e2e.NewRouterClient(t, ctx)
	if err != nil {
		t.Fatalf("NewRouterClient: %v", err)
	}
	defer rc.Close()

	control := newProbe(t, ctx, clients, rc, atespace, "devices-control")
	devices := newProbe(t, ctx, clients, rc, atespace, "devices")
	checkDevices(t, control, devices)

	devices.suspend(t)
	devices.resume(t)
	t.Run("after suspend and resume", func(t *testing.T) {
		checkDevices(t, control, devices)
	})
}

// checkDevices checks that the devices actor can open each device. On
// microVM, whose containers get no device they did not ask for, the control
// actor cannot. gVisor may give every container some devices, so it has no
// control.
func checkDevices(t *testing.T, control, devices *probe) {
	t.Helper()
	for _, dev := range devicePaths {
		if got := devices.get(t, "/open", dev); got["error"] != "" {
			t.Errorf("opening %s in the devices actor: %s", dev, got["error"])
		}
		if e2e.IsMicroVM() {
			if got := control.get(t, "/open", dev); got["error"] == "" {
				t.Errorf("opened %s in the control actor, which did not ask for it", dev)
			}
		}
	}
}

// probe is a running actor of one of the fixture's templates.
type probe struct {
	ctx      context.Context
	clients  *e2e.Clients
	rc       *e2e.RouterClient
	atespace string
	actor    string
}

// newProbe creates and resumes an actor of template, and deletes it when the
// test ends.
func newProbe(t *testing.T, ctx context.Context, clients *e2e.Clients, rc *e2e.RouterClient, atespace, template string) *probe {
	t.Helper()
	p := &probe{ctx: ctx, clients: clients, rc: rc, atespace: atespace, actor: template + "-actor"}
	ref := p.ref()
	if _, err := clients.SubstrateAPI.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: atespace, Name: p.actor},
		ActorTemplate: &ateapi.ObjectRef{Atespace: atespace, Name: template},
	}}); err != nil {
		t.Fatalf("CreateActor %q: %v", p.actor, err)
	}
	t.Cleanup(func() {
		// DeleteActor requires the actor to be suspended.
		_, _ = clients.SubstrateAPI.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: ref})
		_, _ = clients.SubstrateAPI.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref})
	})
	p.resume(t)
	return p
}

func (p *probe) ref() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: p.atespace, Name: p.actor}
}

func (p *probe) resume(t *testing.T) {
	t.Helper()
	if _, err := e2e.ResumeActorAwaitCapacity(t, p.ctx, p.clients, &ateapi.ResumeActorRequest{Actor: p.ref()}); err != nil {
		t.Fatalf("ResumeActor %q: %v", p.actor, err)
	}
	p.waitForState(t, ateapi.ActorState_ACTOR_STATE_RUNNING)
}

func (p *probe) suspend(t *testing.T) {
	t.Helper()
	if _, err := p.clients.SubstrateAPI.SuspendActor(p.ctx, &ateapi.SuspendActorRequest{
		Actor:   p.ref(),
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS},
	}); err != nil {
		t.Fatalf("SuspendActor %q: %v", p.actor, err)
	}
	p.waitForState(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED)
}

func (p *probe) waitForState(t *testing.T, want ateapi.ActorState) {
	t.Helper()
	var got ateapi.ActorState
	err := wait.PollUntilContextTimeout(p.ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		resp, err := p.clients.SubstrateAPI.GetActor(ctx, &ateapi.GetActorRequest{Actor: p.ref()})
		if err != nil {
			return false, nil
		}
		got = resp.GetStatus().GetState()
		return got == want, nil
	})
	if err != nil {
		t.Fatalf("actor %q is %v after a minute, want %v: %v", p.actor, got, want, err)
	}
}

// get calls a probe endpoint that takes a path and answers with strings.
func (p *probe) get(t *testing.T, endpoint, path string) map[string]string {
	t.Helper()
	endpoint += "?path=" + url.QueryEscape(path)
	resp, err := p.rc.Get(p.ctx, resources.ActorRef{Atespace: p.atespace, Name: p.actor}, endpoint)
	if err != nil {
		t.Fatalf("GET %s in %s: %v", endpoint, p.actor, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s in %s: status %d, body %q", endpoint, p.actor, resp.StatusCode, body)
	}
	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding %s from %s: %v", endpoint, p.actor, err)
	}
	return out
}
