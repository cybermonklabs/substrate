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

package usernamespaces

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"go.ate.dev/substrate/api/ateapi/v1"
	atev1 "go.ate.dev/substrate/api/infra/k8s/ate/v1"
	"go.ate.dev/substrate/internal/e2e"
	"go.ate.dev/substrate/internal/nodepath"
	"go.ate.dev/substrate/internal/ocispec"
	"go.ate.dev/substrate/internal/preview"
	"go.ate.dev/substrate/internal/resources"
)

// The templates in usernamespaces-templates.yaml.tmpl.
const (
	usernsTemplate  = "userns"
	defaultTemplate = "userns-default"
)

// The WorkerPools the suite checks. usernsPool is the fixture's, on the
// install's SandboxConfig. flippedPool runs a copy of that config whose
// default version lists resources.UserNamespacesCapability exactly when the
// original does not.
const (
	usernsPool  = "userns"
	flippedPool = "userns-flipped"
)

// volumeFile is a file the userns actor writes on its durable volume "data".
const volumeFile = "/data/owned"

// TestUserNamespaces runs an actor with hostUsers: false and an unmasked
// /proc beside one with neither, and checks inside the sandbox what the
// fields changed, before and after a suspend and resume. It also checks the
// file owners the node records, the snapshot's required capabilities and
// which workers declare user namespaces.
//
// It needs the UserNamespaces preview gate. On microVM the actors run only
// when the default version of the install's SandboxConfig lists
// user-namespaces-v1, for a guest whose kata-agent can create a container in
// a user namespace, which the stock Kata 4.4.0 guest cannot. Pass
// --microvm-guest-user-namespaces to say whether it does:
//
//	hack/run-e2e.sh ./internal/e2e/suites/usernamespaces -v -args --preview=UserNamespaces --microvm-guest-user-namespaces=true
func TestUserNamespaces(t *testing.T) {
	e2e.RequirePreview(t, preview.GateUserNamespaces)
	if _, err := e2e.CheckEnv("KO_DOCKER_REPO"); err != nil {
		t.Fatalf("CheckEnv failed: %v", err)
	}
	ctx := context.Background()
	clients := e2e.GetClients()

	atespace, created := e2e.DeploySubstrateFixture(t, ctx, clients, e2e.SubstrateFixtureManifests{
		Pool:     "internal/e2e/fixtures/usernamespaces/usernamespaces.yaml.tmpl",
		Template: "internal/e2e/fixtures/usernamespaces/usernamespaces-templates.yaml.tmpl",
	}, "usernamespaces", nil, e2e.WithGoldenSnapshotDisabled()) // a golden snapshot needs a worker that can run the template
	config := poolSandboxConfig(t, ctx, clients, atespace)
	caps := defaultVersionCapabilities(t, config)
	listed := slices.Contains(caps, resources.UserNamespacesCapability)
	canRun := e2e.MicroVMGuestUserNamespaces(t, caps)
	// Its worker starts while the actors run. The declared capabilities
	// subtest checks it.
	createFlippedPool(t, ctx, clients, atespace, config)

	t.Run("unmasked /proc needs hostUsers false", func(t *testing.T) {
		i := slices.IndexFunc(created, func(tmpl *ateapi.ActorTemplate) bool { return tmpl.GetMetadata().GetName() == usernsTemplate })
		if i < 0 {
			t.Fatalf("fixture has no template %q", usernsTemplate)
		}
		tmpl := proto.Clone(created[i]).(*ateapi.ActorTemplate)
		tmpl.Metadata = &ateapi.ResourceMetadata{Atespace: atespace, Name: "userns-host-users"}
		tmpl.Status = nil
		tmpl.HostUsers = nil
		_, err := clients.SubstrateAPI.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl})
		if err == nil {
			_, _ = clients.SubstrateAPI.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{ActorTemplate: &ateapi.ObjectRef{Atespace: atespace, Name: tmpl.GetMetadata().GetName()}})
		}
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "proc_mount") {
			t.Errorf("CreateActorTemplate with PROC_MOUNT_TYPE_UNMASKED and host_users unset: %v, want InvalidArgument on proc_mount", err)
		}
	})

	// A microVM worker declares user namespaces for its default runtime when
	// the default version of its pool's SandboxConfig lists them. A gVisor
	// worker always declares them.
	t.Run("declared capabilities", func(t *testing.T) {
		for _, pool := range []struct {
			name   string
			listed bool
		}{{usernsPool, listed}, {flippedPool, !listed}} {
			want := pool.listed || !e2e.IsMicroVM()
			for _, w := range activeWorkers(t, ctx, clients, atespace, pool.name) {
				if got := declares(w, resources.UserNamespacesCapability); got != want {
					t.Errorf("worker %s of pool %s declares %s: %v, want %v", w.GetMetadata().GetName(), pool.name, resources.UserNamespacesCapability, got, want)
				}
			}
		}
	})
	if !canRun {
		t.Log("the default version of the install's microVM SandboxConfig does not list " + resources.UserNamespacesCapability + ", so no worker can run the userns actor")
		return
	}

	rc, err := e2e.NewRouterClient(t, ctx)
	if err != nil {
		t.Fatalf("NewRouterClient: %v", err)
	}
	defer rc.Close()

	control := newProbe(t, ctx, clients, rc, atespace, defaultTemplate)
	userns := newProbe(t, ctx, clients, rc, atespace, usernsTemplate)

	if got := userns.get(t, "/writefile", volumeFile); got["error"] != "" {
		t.Fatalf("writing %s: %s", volumeFile, got["error"])
	}
	checkUserNamespace(t, control, userns)

	userns.suspend(t)
	if e2e.IsMicroVM() {
		// Only a worker whose virtiofsd translates the IDs may restore the
		// memory of an actor in a user namespace.
		t.Run("memory snapshot requires user namespaces", func(t *testing.T) {
			snap := userns.latestSnapshot(t)
			if snap.GetFidelity() != ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY || !slices.Contains(snap.GetCapabilities().GetRequired(), resources.UserNamespacesCapability) {
				t.Errorf("userns actor's snapshot has fidelity %v and requires %v, want MEMORY requiring %s", snap.GetFidelity(), snap.GetCapabilities().GetRequired(), resources.UserNamespacesCapability)
			}
		})
	}
	userns.resume(t)
	t.Run("after suspend and resume", func(t *testing.T) {
		checkUserNamespace(t, control, userns)
	})
}

// checkUserNamespace compares the userns actor with the control actor, which
// runs the same probe without the fields.
func checkUserNamespace(t *testing.T, control, userns *probe) {
	t.Helper()

	// On microVM the container gets its own user namespace, and the guest
	// kernel's IDs below ocispec.UserNamespaceHostID stay outside it. On
	// gVisor the containers keep the Sentry's IDs.
	controlMap := uidMap(t, control)
	usernsMap := uidMap(t, userns)
	if e2e.IsMicroVM() {
		if want := []string{"0", "0", "4294967295"}; !slices.Equal(controlMap, want) {
			t.Errorf("control actor's uid_map = %v, want the guest kernel's %v", controlMap, want)
		}
		if want := []string{"0", strconv.Itoa(ocispec.UserNamespaceHostID), strconv.Itoa(ocispec.UserNamespaceSize)}; !slices.Equal(usernsMap, want) {
			t.Errorf("userns actor's uid_map = %v, want %v", usernsMap, want)
		}
	} else if !slices.Equal(usernsMap, controlMap) {
		t.Errorf("userns actor's uid_map = %v, want the Sentry's %v", usernsMap, controlMap)
	}

	// A nested container runtime creates user namespaces of its own.
	if got := userns.get(t, "/userns", ""); got["error"] != "" || !slices.Equal(strings.Fields(got["uidMap"]), []string{"0", "0", "1"}) {
		t.Errorf("creating a user namespace in the userns actor: uid_map %q, error %q; want 0 0 1", got["uidMap"], got["error"])
	}

	// Files show the owners the node records, in both actors: on microVM
	// virtiofsd shifts them into the namespace. /etc/passwd is in the
	// image's rootfs and /data is the durable volume.
	for _, path := range []string{"/etc/passwd", "/data"} {
		want := control.stat(t, path)
		if got := userns.stat(t, path); got.UID != want.UID || got.GID != want.GID {
			t.Errorf("%s in the userns actor is owned by %d:%d, want %d:%d as in the control actor", path, got.UID, got.GID, want.UID, want.GID)
		}
	}
	// virtiofsd stores what root writes in the userns actor as the node's
	// root. Without its translation the node would record
	// ocispec.UserNamespaceHostID, and the actor would still read 0.
	if e2e.IsMicroVM() {
		if uid, gid := userns.hostOwner(t, filepath.Base(volumeFile)); uid != 0 || gid != 0 {
			t.Errorf("%s, written by root in the userns actor, is owned by %d:%d on the node, want 0:0", volumeFile, uid, gid)
		}
	}

	// A nested container runtime, such as rootless Docker's runc, needs a
	// cgroup mount. On microVM it is read-only. On gVisor runsc bind-mounts
	// the Sentry's own cgroup controllers there, and they stay writable.
	if got := cgroupMounts(t, userns); len(got) == 0 {
		t.Error("userns actor has no cgroup mount at /sys/fs/cgroup")
	} else if e2e.IsMicroVM() {
		for _, m := range got {
			if !slices.Contains(strings.Split(m[3], ","), "ro") {
				t.Errorf("userns actor's cgroup mount %v is writable, want ro", m)
			}
		}
	}
	if got := cgroupMounts(t, control); len(got) != 0 {
		t.Errorf("control actor has cgroup mounts %v, want none", got)
	}

	// gVisor's procfs has no /proc/interrupts and runsc applies no masks. On
	// microVM the control actor's /proc/interrupts reads empty under its mask.
	if e2e.IsMicroVM() {
		if got := userns.get(t, "/readfile", "/proc/interrupts"); got["error"] != "" || got["content"] == "" {
			t.Errorf("reading /proc/interrupts in the userns actor: content %q, error %q; want the kernel's interrupts", got["content"], got["error"])
		}
		if got := control.get(t, "/readfile", "/proc/interrupts"); got["error"] != "" || got["content"] != "" {
			t.Errorf("reading /proc/interrupts in the control actor: content %q, error %q; want empty", got["content"], got["error"])
		}
	}
}

// uidMap returns the fields of the actor's /proc/self/uid_map.
func uidMap(t *testing.T, p *probe) []string {
	t.Helper()
	got := p.get(t, "/readfile", "/proc/self/uid_map")
	if got["error"] != "" {
		t.Fatalf("reading /proc/self/uid_map in %s: %s", p.actor, got["error"])
	}
	return strings.Fields(got["content"])
}

// cgroupMounts returns the fields of each cgroup mount at or under
// /sys/fs/cgroup in the actor's /proc/self/mounts.
func cgroupMounts(t *testing.T, p *probe) [][]string {
	t.Helper()
	got := p.get(t, "/readfile", "/proc/self/mounts")
	if got["error"] != "" {
		t.Fatalf("reading /proc/self/mounts in %s: %s", p.actor, got["error"])
	}
	var out [][]string
	for line := range strings.Lines(got["content"]) {
		f := strings.Fields(line)
		if len(f) >= 4 && (f[1] == "/sys/fs/cgroup" || strings.HasPrefix(f[1], "/sys/fs/cgroup/")) && strings.HasPrefix(f[2], "cgroup") {
			out = append(out, f)
		}
	}
	return out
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

func (p *probe) getActor(t *testing.T) *ateapi.Actor {
	t.Helper()
	actor, err := p.clients.SubstrateAPI.GetActor(p.ctx, &ateapi.GetActorRequest{Actor: p.ref()})
	if err != nil {
		t.Fatalf("GetActor %q: %v", p.actor, err)
	}
	return actor
}

// latestSnapshot returns the snapshot the actor's latest suspend took.
func (p *probe) latestSnapshot(t *testing.T) *ateapi.Snapshot {
	t.Helper()
	status := p.getActor(t).GetStatus()
	for _, snap := range status.GetSnapshots() {
		if snap.GetGeneration() == status.GetLastAssignedGeneration() {
			return snap
		}
	}
	t.Fatalf("actor %q has no snapshot at generation %d: %v", p.actor, status.GetLastAssignedGeneration(), status.GetSnapshots())
	return nil
}

// hostOwner returns the owner the node records for name, a file at the top of
// the actor's durable volume "data". atelet keeps the volume in the actor's
// directory on the node.
func (p *probe) hostOwner(t *testing.T, name string) (uid, gid uint32) {
	t.Helper()
	actor := p.getActor(t)
	w := actor.GetStatus().GetWorkerAssignment()
	if w.GetWorkerPod() == "" {
		t.Fatalf("actor %q has no worker pod: %v", p.actor, w)
	}
	path := filepath.Join(nodepath.ActorsDir, actor.GetMetadata().GetUid(), "durable-dir", "data", name)
	return e2e.WorkerNodeFileOwner(p.ctx, t, p.clients, w.GetWorkerNamespace(), w.GetWorkerPod(), path)
}

// poolSandboxConfig returns the SandboxConfig usernsPool runs.
func poolSandboxConfig(t *testing.T, ctx context.Context, clients *e2e.Clients, namespace string) *atev1.SandboxConfig {
	t.Helper()
	wp, err := clients.SubstrateK8s.AteV1().WorkerPools(namespace).Get(ctx, usernsPool, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting WorkerPool %s/%s: %v", namespace, usernsPool, err)
	}
	name := wp.ResolvedSandboxConfig()
	if name == "" {
		t.Fatalf("WorkerPool %s/%s has resolved no SandboxConfig", namespace, usernsPool)
	}
	config, err := clients.SubstrateK8s.AteV1().SandboxConfigs().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting SandboxConfig %s: %v", name, err)
	}
	return config
}

// defaultVersionCapabilities returns the capabilities the default version of
// config lists.
func defaultVersionCapabilities(t *testing.T, config *atev1.SandboxConfig) []string {
	t.Helper()
	v, ok := config.Spec.DefaultVersionConfig()
	if !ok {
		t.Fatalf("SandboxConfig %s has no default version %q", config.Name, config.Spec.DefaultVersion)
	}
	return v.Capabilities
}

// createFlippedPool creates flippedPool in namespace: one worker like the
// fixture pool's, without its labels, so no template selects it. It runs a
// copy of config whose default version lists
// resources.UserNamespacesCapability exactly when config's does not.
func createFlippedPool(t *testing.T, ctx context.Context, clients *e2e.Clients, namespace string, config *atev1.SandboxConfig) {
	t.Helper()
	flipped := &atev1.SandboxConfig{
		ObjectMeta: metav1.ObjectMeta{Name: flippedPool + "-" + namespace},
		Spec:       *config.Spec.DeepCopy(),
	}
	for i := range flipped.Spec.Versions {
		v := &flipped.Spec.Versions[i]
		if v.Name != flipped.Spec.DefaultVersion {
			continue
		}
		if slices.Contains(v.Capabilities, resources.UserNamespacesCapability) {
			v.Capabilities = slices.DeleteFunc(v.Capabilities, func(c string) bool { return c == resources.UserNamespacesCapability })
		} else {
			v.Capabilities = append(v.Capabilities, resources.UserNamespacesCapability)
		}
	}
	configs := clients.SubstrateK8s.AteV1().SandboxConfigs()
	if _, err := configs.Create(ctx, flipped, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating SandboxConfig %s: %v", flipped.Name, err)
	}
	t.Cleanup(func() {
		_ = configs.Delete(context.Background(), flipped.Name, metav1.DeleteOptions{})
	})

	pools := clients.SubstrateK8s.AteV1().WorkerPools(namespace)
	wp, err := pools.Get(ctx, usernsPool, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting WorkerPool %s/%s: %v", namespace, usernsPool, err)
	}
	classes := slices.Clone(wp.Spec.SandboxClasses)
	for i := range classes {
		classes[i].ConfigRef = &atev1.SandboxConfigReference{Name: flipped.Name}
	}
	if _, err := pools.Create(ctx, &atev1.WorkerPool{
		ObjectMeta: metav1.ObjectMeta{Name: flippedPool, Namespace: namespace},
		Spec: atev1.WorkerPoolSpec{
			Replicas:       1,
			WorkerImage:    wp.Spec.WorkerImage,
			SandboxClasses: classes,
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating WorkerPool %s/%s: %v", namespace, flippedPool, err)
	}
	t.Cleanup(func() {
		_ = pools.Delete(context.Background(), flippedPool, metav1.DeleteOptions{})
	})
}

// activeWorkers returns the ACTIVE workers of pool in namespace, waiting up
// to three minutes for one.
func activeWorkers(t *testing.T, ctx context.Context, clients *e2e.Clients, namespace, pool string) []*ateapi.Worker {
	t.Helper()
	var active []*ateapi.Worker
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		resp, err := clients.SubstrateAPI.ListWorkers(ctx, &ateapi.ListWorkersRequest{})
		if err != nil {
			lastErr = err
			return false, nil
		}
		active = nil
		for _, w := range resp.GetWorkers() {
			if w.GetWorkerNamespace() == namespace && w.GetWorkerPool() == pool && w.GetStatus().GetState() == ateapi.WorkerState_WORKER_STATE_ACTIVE {
				active = append(active, w)
			}
		}
		return len(active) > 0, nil
	})
	if err != nil {
		t.Fatalf("pool %s/%s has no ACTIVE worker after three minutes: %v (last ListWorkers error: %v)", namespace, pool, err, lastErr)
	}
	return active
}

// declares reports whether w declares the capability token for a new actor:
// for a sandbox class, or for the class's default runtime.
func declares(w *ateapi.Worker, token string) bool {
	return slices.ContainsFunc(w.GetStatus().GetSandboxClasses(), func(c *ateapi.WorkerSandboxClass) bool {
		return slices.Contains(c.GetDeclaredCapabilities().GetSupported(), token) ||
			slices.Contains(c.GetDefaultRuntime().GetCapabilities().GetSupported(), token)
	})
}

// get calls a probe endpoint that takes a path and answers with strings.
func (p *probe) get(t *testing.T, endpoint, path string) map[string]string {
	t.Helper()
	var out map[string]string
	p.getJSON(t, endpoint, path, &out)
	return out
}

// statResult is the probe's /stat answer.
type statResult struct {
	UID   uint32 `json:"uid"`
	GID   uint32 `json:"gid"`
	Error string `json:"error"`
}

func (p *probe) stat(t *testing.T, path string) statResult {
	t.Helper()
	var out statResult
	p.getJSON(t, "/stat", path, &out)
	if out.Error != "" {
		t.Fatalf("stat %s in %s: %s", path, p.actor, out.Error)
	}
	return out
}

func (p *probe) getJSON(t *testing.T, endpoint, path string, out any) {
	t.Helper()
	if path != "" {
		endpoint += "?path=" + url.QueryEscape(path)
	}
	resp, err := p.rc.Get(p.ctx, resources.ActorRef{Atespace: p.atespace, Name: p.actor}, endpoint)
	if err != nil {
		t.Fatalf("GET %s in %s: %v", endpoint, p.actor, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s in %s: status %d, body %q", endpoint, p.actor, resp.StatusCode, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decoding %s from %s: %v", endpoint, p.actor, err)
	}
}
