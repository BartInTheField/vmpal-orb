package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BartInTheField/vmpal-orb/internal/config"
	"github.com/BartInTheField/vmpal-orb/internal/vmpal"
)

// fakeVMs keeps VMs in memory and records each call.
type fakeVMs struct {
	mu           sync.Mutex
	vms          map[string]string // name → state
	hw           map[string][2]int // name → CPUs, GB of memory; missing is 4, 8
	calls        []string
	startErr     error
	stopErr      error
	suspendErr   error
	execErr      error
	execFailures int // when > 0, only that many execs fail with execErr
	execAdmin    []bool
	execEnv      [][]string
}

func newFake(vms map[string]string) *fakeVMs {
	if vms == nil {
		vms = map[string]string{}
	}
	return &fakeVMs{vms: vms, hw: map[string][2]int{}}
}

func (f *fakeVMs) info(vm string) vmpal.Info {
	hw, ok := f.hw[vm]
	if !ok {
		hw = [2]int{4, 8}
	}
	return vmpal.Info{Name: vm, State: f.vms[vm], CPUs: hw[0], MemoryGB: hw[1]}
}

func (f *fakeVMs) List(_ context.Context) ([]vmpal.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var list []vmpal.Info
	for vm := range f.vms {
		list = append(list, f.info(vm))
	}
	return list, nil
}

func (f *fakeVMs) record(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeVMs) Info(_ context.Context, vm string) (*vmpal.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.vms[vm]; !ok {
		return nil, nil
	}
	info := f.info(vm)
	return &info, nil
}

func (f *fakeVMs) Clone(_ context.Context, src, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("clone %s %s", src, name)
	if f.vms[src] != "stopped" {
		return errors.New("clone needs a shut-down VM")
	}
	if _, ok := f.vms[name]; ok {
		return errors.New("name taken")
	}
	f.vms[name] = "stopped"
	if hw, ok := f.hw[src]; ok {
		f.hw[name] = hw
	}
	return nil
}

func (f *fakeVMs) Set(_ context.Context, vm string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("set %s %s", vm, strings.Join(args, " "))
	return nil
}

func (f *fakeVMs) Start(_ context.Context, vm string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start %s", vm)
	if f.startErr != nil {
		return f.startErr
	}
	f.vms[vm] = "running"
	return nil
}

func (f *fakeVMs) Wait(_ context.Context, vm, until string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("wait %s %s", vm, until)
	switch {
	case until == "ready" && f.vms[vm] == "running", until == "stopped" && f.vms[vm] == "stopped":
		return nil
	}
	return errors.New("timed out")
}

func (f *fakeVMs) Stop(_ context.Context, vm string, force bool, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("stop %s force=%v", vm, force)
	if f.stopErr != nil && !force {
		return f.stopErr
	}
	f.vms[vm] = "stopped"
	return nil
}

func (f *fakeVMs) Suspend(_ context.Context, vm string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("suspend %s", vm)
	if f.suspendErr != nil {
		return f.suspendErr
	}
	f.vms[vm] = "suspended"
	return nil
}

func (f *fakeVMs) Delete(_ context.Context, vm string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("delete %s", vm)
	delete(f.vms, vm)
	return nil
}

func (f *fakeVMs) Exec(_ context.Context, vm string, opts vmpal.ExecOptions, command ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("exec %s", vm)
	f.execAdmin = append(f.execAdmin, opts.Admin)
	f.execEnv = append(f.execEnv, opts.Env)
	if f.vms[vm] != "running" {
		return errors.New("not running")
	}
	if f.execFailures > 0 {
		f.execFailures--
		if f.execFailures == 0 {
			defer func() { f.execErr = nil }()
		}
	}
	return f.execErr
}

func newDispatcher(t *testing.T, f *fakeVMs) *Dispatcher {
	t.Helper()
	return &Dispatcher{VMs: f, Cfg: config.Config{
		Template:       "tmpl",
		SnapshotPrefix: "amp-snapshot-",
		StateDir:       t.TempDir(),
	}}
}

func spawnJob(id string) Job {
	return Job{Operation: "spawn", OrbID: id, HasToken: true}
}

func TestSpawnClonesTemplateAndBootstraps(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped"})
	d := newDispatcher(t, f)
	if err := d.Run(context.Background(), spawnJob("amp-T-1")); err != nil {
		t.Fatal(err)
	}
	want := []string{"clone tmpl amp-T-1", "start amp-T-1", "exec amp-T-1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
	if !f.execAdmin[0] {
		t.Error("bootstrap must run as root to write /etc/amp-orb/env")
	}
	if !slices.Contains(f.execEnv[0], "ORB_TOKEN") {
		t.Errorf("env %q: the token must be passed by name, not value", f.execEnv[0])
	}
	if slices.Contains(f.execEnv[0], "AMP_URL") {
		t.Error("AMP_URL passed though it isn't set")
	}
}

func TestSpawnPassesAmpURLWhenSet(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped"})
	j := spawnJob("amp-T-1")
	j.HasAmpURL = true
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.execEnv[0], "AMP_URL") {
		t.Errorf("env %q lacks AMP_URL", f.execEnv[0])
	}
}

func TestSpawnAppliesSize(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped"})
	d := newDispatcher(t, f)
	d.Cfg.CPUs, d.Cfg.MemoryGB = 6, 12
	if err := d.Run(context.Background(), spawnJob("amp-T-1")); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "set amp-T-1 --cpus 6 --memory 12") {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestSpawnSizesNewOrbByType(t *testing.T) {
	types, err := config.ParseTypes(config.DefaultTypes)
	if err != nil {
		t.Fatal(err)
	}
	for orbType, want := range map[string]string{
		"large":   "set amp-T-1 --cpus 8 --memory 16",
		"default": "set amp-T-1 --cpus 4 --memory 8",
		"":        "set amp-T-1 --cpus 4 --memory 8",
	} {
		f := newFake(map[string]string{"tmpl": "stopped"})
		d := newDispatcher(t, f)
		d.Cfg.Types = types
		j := spawnJob("amp-T-1")
		j.Type = orbType
		if err := d.Run(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(f.calls, want) {
			t.Errorf("type %q: calls = %q, want %q", orbType, f.calls, want)
		}
	}
}

func TestSpawnOfUnknownTypeFailsBeforeCloning(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped"})
	j := spawnJob("amp-T-1")
	j.Type = "gpu"
	err := newDispatcher(t, f).Run(context.Background(), j)
	if err == nil || !strings.Contains(err.Error(), "VMPAL_ORB_TYPES") {
		t.Fatalf("err = %v, want a hint to add the type", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls = %q, want none", f.calls)
	}
}

func TestSpawnResumesExistingOrb(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped", "amp-T-1": "stopped"})
	if err := newDispatcher(t, f).Run(context.Background(), spawnJob("amp-T-1")); err != nil {
		t.Fatal(err)
	}
	want := []string{"start amp-T-1", "exec amp-T-1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestSpawnOfRunningOrbFallsBackToWait(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped", "amp-T-1": "running"})
	f.startErr = errors.New("running already")
	if err := newDispatcher(t, f).Run(context.Background(), spawnJob("amp-T-1")); err != nil {
		t.Fatal(err)
	}
	want := []string{"start amp-T-1", "wait amp-T-1 ready", "exec amp-T-1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestSpawnFromSnapshot(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped", "amp-snapshot-s1": "stopped"})
	j := spawnJob("amp-T-1")
	j.SnapshotID = "s1"
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "clone amp-snapshot-s1 amp-T-1" {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestSpawnFromMissingSnapshotUsesTemplate(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped"})
	j := spawnJob("amp-T-1")
	j.SnapshotID = "gone"
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "clone tmpl amp-T-1" {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestSpawnWithoutTemplateFails(t *testing.T) {
	f := newFake(nil)
	err := newDispatcher(t, f).Run(context.Background(), spawnJob("amp-T-1"))
	if err == nil || !strings.Contains(err.Error(), "template create") {
		t.Fatalf("err = %v, want a hint to create the template", err)
	}
}

func TestSpawnBootstrapFailureFails(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped"})
	f.execErr = errors.New("unit not found")
	if err := newDispatcher(t, f).Run(context.Background(), spawnJob("amp-T-1")); err == nil {
		t.Fatal("want an error")
	}
}

func TestPauseSuspendsRunningOrb(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "running"})
	if err := newDispatcher(t, f).Run(context.Background(), Job{Operation: "pause", OrbID: "amp-T-1"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"exec amp-T-1", "suspend amp-T-1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestPauseShutsDownWhenSuspendFails(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "running"})
	f.suspendErr = errors.New("can't suspend")
	if err := newDispatcher(t, f).Run(context.Background(), Job{Operation: "pause", OrbID: "amp-T-1"}); err != nil {
		t.Fatal(err)
	}
	if f.vms["amp-T-1"] != "stopped" {
		t.Fatalf("state = %s, want stopped; calls = %q", f.vms["amp-T-1"], f.calls)
	}
}

func TestPauseIsIdempotent(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "stopped", "amp-T-2": "suspended"})
	d := newDispatcher(t, f)
	for _, id := range []string{"amp-T-1", "amp-T-2", "amp-T-missing"} {
		if err := d.Run(context.Background(), Job{Operation: "pause", OrbID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls = %q, want none", f.calls)
	}
}

func TestSnapshotOfSuspendedOrbBootsFresh(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "suspended"})
	j := Job{Operation: "pause", OrbID: "amp-T-1", SnapshotID: "s1"}
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	want := []string{"start amp-T-1", "exec amp-T-1", "stop amp-T-1 force=false", "clone amp-T-1 amp-snapshot-s1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestSpawnRetriesBootstrapAfterResume(t *testing.T) {
	f := newFake(map[string]string{"tmpl": "stopped", "amp-T-1": "suspended"})
	f.execErr = errors.New("VMPal Tools disconnected")
	f.execFailures = 1
	if err := newDispatcher(t, f).Run(context.Background(), spawnJob("amp-T-1")); err != nil {
		t.Fatal(err)
	}
	want := []string{"start amp-T-1", "exec amp-T-1", "exec amp-T-1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestSnapshotReplacesOlderOnesOfSameProjectAndType(t *testing.T) {
	f := newFake(map[string]string{
		"amp-T-1":                        "running",
		"amp-snapshot-snap-proj-old":     "stopped", // same project and type: replaced
		"amp-snapshot-snap-proj-large":   "stopped", // same project, large type: kept
		"amp-snapshot-snap-other-old":    "stopped", // other project: kept
		"amp-snapshot-snap-project2-old": "stopped", // shares the prefix "snap-proj": kept
	})
	f.hw["amp-snapshot-snap-proj-large"] = [2]int{8, 16}
	j := Job{Operation: "pause", OrbID: "amp-T-1", SnapshotID: "snap-proj-new"}
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	var left []string
	for vm := range f.vms {
		left = append(left, vm)
	}
	slices.Sort(left)
	want := []string{"amp-T-1", "amp-snapshot-snap-other-old", "amp-snapshot-snap-proj-large", "amp-snapshot-snap-proj-new", "amp-snapshot-snap-project2-old"}
	if !slices.Equal(left, want) {
		t.Fatalf("VMs = %q, want %q", left, want)
	}
}

func TestPauseForcesOffWhenShutDownFails(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "running"})
	f.stopErr = errors.New("timed out")
	j := Job{Operation: "pause", OrbID: "amp-T-1", SnapshotID: "s1"}
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "stop amp-T-1 force=true") {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestPauseSavesSnapshotReplacingOld(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "running", "amp-snapshot-s1": "stopped"})
	j := Job{Operation: "pause", OrbID: "amp-T-1", SnapshotID: "s1"}
	if err := newDispatcher(t, f).Run(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	want := []string{"exec amp-T-1", "stop amp-T-1 force=false", "delete amp-snapshot-s1", "clone amp-T-1 amp-snapshot-s1"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	f := newFake(map[string]string{"amp-T-1": "running"})
	d := newDispatcher(t, f)
	for range 2 {
		if err := d.Run(context.Background(), Job{Operation: "delete", OrbID: "amp-T-1"}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(f.calls, []string{"delete amp-T-1"}) {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestValidate(t *testing.T) {
	bad := []Job{
		{},
		{Operation: "reboot", OrbID: "amp-T-1"},
		{Operation: "delete", OrbID: ""},
		{Operation: "delete", OrbID: "../etc"},
		{Operation: "delete", OrbID: "amp T 1"},
		{Operation: "pause", OrbID: "amp-T-1", SnapshotID: "a/b"},
		{Operation: "spawn", OrbID: "amp-T-1"}, // no token
	}
	for _, j := range bad {
		if err := j.validate(); err == nil {
			t.Errorf("%+v: want an error", j)
		}
	}
	if err := spawnJob("amp-T-0199a2b3-c4d5").validate(); err != nil {
		t.Error(err)
	}
}

func TestJobsForOneOrbDontOverlap(t *testing.T) {
	d := newDispatcher(t, newFake(nil))
	unlock, err := d.lock(context.Background(), "amp-T-1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := d.lock(ctx, "amp-T-1"); err == nil {
		t.Fatal("second lock on the same orb succeeded")
	}
	other, err := d.lock(context.Background(), "amp-T-2")
	if err != nil {
		t.Fatalf("lock on another orb: %v", err)
	}
	other()
	unlock()
	again, err := d.lock(context.Background(), "amp-T-1")
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	again()
}
