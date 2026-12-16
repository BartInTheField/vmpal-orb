// Package dispatch implements Amp's self-hosted orb dispatch contract on top of VMPal.
//
// `amp orb provider <program>` runs the program once per job, with the job in environment
// variables (https://ampcode.com/docs/orbs/self-hosted):
//
//	ORB_OPERATION    spawn, pause or delete
//	ORB_ID           the orb, e.g. amp-<thread id>; used as the VM's name
//	ORB_IMAGE        spawn only; ignored, since orbs here are VMs cloned from a template
//	ORB_SNAPSHOT_ID  the project snapshot to boot from (spawn) or save (pause), if any
//	ORB_TYPE         spawn only; the orb type the thread picked, which sets a new orb's size
//	ORB_TOKEN        spawn only; the orb's credential, passed to `amp orb bootstrap`
//	AMP_URL          spawn only; the Amp server, if not ampcode.com
//
// Each operation is idempotent and finishes within five minutes.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/BartInTheField/vmpal-orb/internal/config"
	"github.com/BartInTheField/vmpal-orb/internal/vmpal"
)

// Deadline is how long one job may take. Amp allows five minutes.
const Deadline = 4*time.Minute + 45*time.Second

// BootstrapUnit is the systemd unit in the template that runs `amp orb bootstrap`.
const BootstrapUnit = "amp-orb-bootstrap.service"

// VMs is the part of vmpal that dispatch uses.
type VMs interface {
	Info(ctx context.Context, vm string) (*vmpal.Info, error)
	List(ctx context.Context) ([]vmpal.Info, error)
	Clone(ctx context.Context, src, name string) error
	Set(ctx context.Context, vm string, args ...string) error
	Start(ctx context.Context, vm string, timeout time.Duration) error
	Wait(ctx context.Context, vm, until string, timeout time.Duration) error
	Stop(ctx context.Context, vm string, force bool, timeout time.Duration) error
	Suspend(ctx context.Context, vm string) error
	Delete(ctx context.Context, vm string) error
	Exec(ctx context.Context, vm string, opts vmpal.ExecOptions, command ...string) error
}

var _ VMs = (*vmpal.Client)(nil)

// Job is one lifecycle job from the orb provider.
type Job struct {
	Operation  string
	OrbID      string
	Image      string
	SnapshotID string
	Type       string // ORB_TYPE: the orb type the thread picked, if the provider has types
	HasToken   bool   // ORB_TOKEN is set; its value stays in the environment, never in arguments
	HasAmpURL  bool
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// JobFromEnv reads the job from the environment.
func JobFromEnv() (Job, error) {
	j := Job{
		Operation:  os.Getenv("ORB_OPERATION"),
		OrbID:      os.Getenv("ORB_ID"),
		Image:      os.Getenv("ORB_IMAGE"),
		SnapshotID: os.Getenv("ORB_SNAPSHOT_ID"),
		Type:       os.Getenv("ORB_TYPE"),
		HasToken:   os.Getenv("ORB_TOKEN") != "",
		HasAmpURL:  os.Getenv("AMP_URL") != "",
	}
	return j, j.validate()
}

func (j Job) validate() error {
	switch j.Operation {
	case "spawn", "pause", "delete":
	case "":
		return errors.New("ORB_OPERATION is not set: this program is run by `amp orb provider`")
	default:
		return fmt.Errorf("unknown ORB_OPERATION %q", j.Operation)
	}
	if !safeName.MatchString(j.OrbID) {
		return fmt.Errorf("ORB_ID %q is not a usable VM name", j.OrbID)
	}
	if j.SnapshotID != "" && !safeName.MatchString(j.SnapshotID) {
		return fmt.Errorf("ORB_SNAPSHOT_ID %q is not a usable VM name", j.SnapshotID)
	}
	if j.Operation == "spawn" && !j.HasToken {
		return errors.New("ORB_TOKEN is not set for spawn")
	}
	return nil
}

// Dispatcher runs jobs against VMPal.
type Dispatcher struct {
	VMs VMs
	Cfg config.Config
	Log io.Writer
}

// Run runs one job, holding a lock on its orb so jobs for one orb never overlap.
func (d *Dispatcher) Run(ctx context.Context, j Job) error {
	if err := j.validate(); err != nil {
		return err
	}
	unlock, err := d.lock(ctx, j.OrbID)
	if err != nil {
		return err
	}
	defer unlock()

	d.logf("%s %s (snapshot %q)", j.Operation, j.OrbID, j.SnapshotID)
	switch j.Operation {
	case "spawn":
		return d.spawn(ctx, j)
	case "pause":
		return d.pause(ctx, j)
	default:
		return d.delete(ctx, j)
	}
}

// SnapshotVM is the name of the VM that keeps a project snapshot.
func (d *Dispatcher) SnapshotVM(id string) string { return d.Cfg.SnapshotPrefix + id }

// spawn starts the orb's VM, cloning it first if it doesn't exist, and starts `amp orb bootstrap` in it.
func (d *Dispatcher) spawn(ctx context.Context, j Job) error {
	info, err := d.VMs.Info(ctx, j.OrbID)
	if err != nil {
		return err
	}
	if info == nil {
		size, err := d.size(j.Type)
		if err != nil {
			return err
		}
		src := d.Cfg.Template
		if j.SnapshotID != "" {
			snap, err := d.VMs.Info(ctx, d.SnapshotVM(j.SnapshotID))
			if err != nil {
				return err
			}
			if snap != nil {
				src = d.SnapshotVM(j.SnapshotID)
			} else {
				d.logf("no VM for snapshot %s; cloning the template, so the project's setup runs", j.SnapshotID)
			}
		}
		if j.Image != "" {
			d.logf("ignoring ORB_IMAGE %s: orbs are cloned from the VM %s", j.Image, src)
		}
		d.logf("cloning %s as %s", src, j.OrbID)
		if err := d.VMs.Clone(ctx, src, j.OrbID); err != nil {
			return fmt.Errorf("cloning %s (it must exist and be shut down; see `vmpal-orb template create`): %w", src, err)
		}
		if err := d.applySize(ctx, j.OrbID, size); err != nil {
			return err
		}
	}

	d.logf("starting %s", j.OrbID)
	if err := d.VMs.Start(ctx, j.OrbID, 3*time.Minute); err != nil {
		// Already running VMs, or a start that raced another, end up here: ready is all that matters.
		if werr := d.VMs.Wait(ctx, j.OrbID, "ready", 2*time.Minute); werr != nil {
			return fmt.Errorf("starting %s: %w", j.OrbID, errors.Join(err, werr))
		}
	}

	d.logf("starting amp orb bootstrap in %s", j.OrbID)
	env := []string{"ORB_ID", "ORB_TOKEN"}
	if j.HasAmpURL {
		env = append(env, "AMP_URL")
	}
	opts := vmpal.ExecOptions{Admin: true, Env: env, Timeout: 30 * time.Second}
	// Right after a suspended VM resumes, VMPal Tools can drop the first command; the script is safe to repeat.
	for attempt := range 3 {
		if attempt > 0 {
			d.logf("retrying: %v", err)
			time.Sleep(time.Second)
		}
		if err = d.VMs.Exec(ctx, j.OrbID, opts, "/bin/sh", "-c", bootstrapScript); err == nil {
			return nil
		}
	}
	return fmt.Errorf("starting amp orb bootstrap in %s: %w", j.OrbID, err)
}

// bootstrapScript runs as root in the orb. The token arrives in the environment (vmpal exec --env NAME),
// so it never shows on a command line, and lands in a root-only file the bootstrap unit reads.
//
// The agent, its terminals and services run as children of the bootstrap. KillMode=process keeps
// them running when a spawn restarts the unit on a resumed orb. It's set here, not in the template,
// so orbs cloned from snapshots of older templates get it too.
const bootstrapScript = `set -eu
dropin=/etc/systemd/system/` + BootstrapUnit + `.d/vmpal-orb.conf
if [ ! -f "$dropin" ]; then
  mkdir -p "$(dirname "$dropin")"
  printf '[Service]\nKillMode=process\n' > "$dropin"
  systemctl daemon-reload
fi
umask 077
mkdir -p /etc/amp-orb
{
  printf 'ORB_TOKEN=%s\n' "$ORB_TOKEN"
  if [ -n "${AMP_URL:-}" ]; then printf 'AMP_URL=%s\n' "$AMP_URL"; fi
} > /etc/amp-orb/env.new
mv /etc/amp-orb/env.new /etc/amp-orb/env
hostnamectl set-hostname "$(printf %s "$ORB_ID" | tr -c 'A-Za-z0-9-' '-' | cut -c1-63)" || true
systemctl reset-failed ` + BootstrapUnit + ` 2>/dev/null || true
systemctl restart ` + BootstrapUnit + `
`

// pauseScript runs as root in the orb before it shuts down: the token doesn't outlive the
// session, and a clone made from the disk gets a machine ID of its own (and so its own DHCP lease).
const pauseScript = `systemctl stop ` + BootstrapUnit + ` || true
rm -f /etc/amp-orb/env
: > /etc/machine-id
sync
`

// suspendScript runs as root in the orb before it's suspended. It leaves the agent's processes
// running, since keeping them is the point of suspending; the next spawn brings a new token.
const suspendScript = `rm -f /etc/amp-orb/env
sync
`

// size returns the hardware for an orb type; no type means "default". A thread keeps its type
// for life, so only a new orb's size is set.
func (d *Dispatcher) size(orbType string) (config.Size, error) {
	if orbType == "" {
		orbType = "default"
	}
	s, ok := d.Cfg.Types[orbType]
	if !ok && orbType == "default" {
		return config.Size{CPUs: d.Cfg.CPUs, MemoryGB: d.Cfg.MemoryGB}, nil
	}
	if !ok {
		return s, fmt.Errorf("unknown ORB_TYPE %q: add it to VMPAL_ORB_TYPES as %s=cpus:memoryGB", orbType, orbType)
	}
	return s, nil
}

func (d *Dispatcher) applySize(ctx context.Context, vm string, s config.Size) error {
	var args []string
	if s.CPUs > 0 {
		args = append(args, "--cpus", fmt.Sprint(s.CPUs))
	}
	if s.MemoryGB > 0 {
		args = append(args, "--memory", fmt.Sprint(s.MemoryGB))
	}
	if len(args) == 0 {
		return nil
	}
	return d.VMs.Set(ctx, vm, args...)
}

// pause suspends the orb's VM, keeping its memory and disk. To save a snapshot it shuts the VM
// down instead, since only a shut-down VM can be cloned, and keeps a clone of it.
func (d *Dispatcher) pause(ctx context.Context, j Job) error {
	info, err := d.VMs.Info(ctx, j.OrbID)
	if err != nil {
		return err
	}
	if info == nil {
		d.logf("%s doesn't exist; nothing to pause", j.OrbID)
		return nil
	}
	if j.SnapshotID == "" {
		if info.State == "stopped" || info.State == "suspended" {
			return nil
		}
		return d.suspend(ctx, j.OrbID)
	}
	if info.State == "suspended" {
		// Start it to shut it down properly: a clone of it must boot fresh.
		if err := d.VMs.Start(ctx, j.OrbID, 3*time.Minute); err != nil {
			return fmt.Errorf("starting suspended %s to save a snapshot: %w", j.OrbID, err)
		}
		info.State = "running"
	}
	if info.State != "stopped" {
		if err := d.shutDown(ctx, j.OrbID); err != nil {
			return err
		}
	}

	snap := d.SnapshotVM(j.SnapshotID)
	old, err := d.VMs.Info(ctx, snap)
	if err != nil {
		return err
	}
	if old != nil {
		d.logf("replacing snapshot %s", snap)
		if err := d.VMs.Delete(ctx, snap); err != nil {
			return err
		}
	}
	d.logf("saving snapshot %s from %s", snap, j.OrbID)
	if err := d.VMs.Clone(ctx, j.OrbID, snap); err != nil {
		return err
	}
	d.pruneSnapshots(ctx, j.SnapshotID, info)
	return nil
}

// pruneSnapshots deletes the snapshot VMs this one replaces. Amp names a project's snapshots
// snap-<project>-<version>, and a refresh gets a new version, so older ones would pile up. Each
// orb type has snapshots of its own; a snapshot keeps the hardware of the orb it was cloned
// from, so only snapshots with the same hardware are replaced. Failures only get logged:
// the new snapshot is saved either way.
func (d *Dispatcher) pruneSnapshots(ctx context.Context, id string, orb *vmpal.Info) {
	i := strings.LastIndex(id, "-")
	if i <= 0 {
		return
	}
	project := d.SnapshotVM(id[:i+1])
	vms, err := d.VMs.List(ctx)
	if err != nil {
		d.logf("not deleting older snapshots: %v", err)
		return
	}
	for _, vm := range vms {
		if !strings.HasPrefix(vm.Name, project) || vm.Name == d.SnapshotVM(id) ||
			vm.CPUs != orb.CPUs || vm.MemoryGB != orb.MemoryGB {
			continue
		}
		d.logf("deleting older snapshot %s", vm.Name)
		if err := d.VMs.Delete(ctx, vm.Name); err != nil {
			d.logf("deleting %s: %v", vm.Name, err)
		}
	}
}

// suspend saves a running VM's memory to disk, falling back to shutting it down.
func (d *Dispatcher) suspend(ctx context.Context, vm string) error {
	cleanCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	if err := d.VMs.Exec(cleanCtx, vm, vmpal.ExecOptions{Admin: true, Timeout: 30 * time.Second}, "/bin/sh", "-c", suspendScript); err != nil {
		d.logf("cleanup in %s skipped: %v", vm, err)
	}
	cancel()

	d.logf("suspending %s", vm)
	err := d.VMs.Suspend(ctx, vm)
	if err == nil {
		return nil
	}
	d.logf("%s didn't suspend (%v); shutting it down", vm, err)
	return d.shutDown(ctx, vm)
}

// shutDown cleans up in a VM and stops it.
func (d *Dispatcher) shutDown(ctx context.Context, vm string) error {
	cleanCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	if err := d.VMs.Exec(cleanCtx, vm, vmpal.ExecOptions{Admin: true, Timeout: 30 * time.Second}, "/bin/sh", "-c", pauseScript); err != nil {
		d.logf("cleanup in %s skipped: %v", vm, err)
	}
	cancel()

	d.logf("shutting %s down", vm)
	err := d.VMs.Stop(ctx, vm, false, 2*time.Minute)
	if err == nil {
		return nil
	}
	if werr := d.VMs.Wait(ctx, vm, "stopped", 10*time.Second); werr == nil {
		return nil
	}
	d.logf("%s didn't shut down (%v); turning it off", vm, err)
	return d.VMs.Stop(ctx, vm, true, time.Minute)
}

// delete removes the orb's VM and its disk.
func (d *Dispatcher) delete(ctx context.Context, j Job) error {
	info, err := d.VMs.Info(ctx, j.OrbID)
	if err != nil {
		return err
	}
	if info == nil {
		d.logf("%s doesn't exist; nothing to delete", j.OrbID)
		return nil
	}
	return d.VMs.Delete(ctx, j.OrbID)
}

// lock takes an exclusive lock on the orb, waiting for other jobs on it until ctx ends.
func (d *Dispatcher) lock(ctx context.Context, orb string) (func(), error) {
	dir := filepath.Join(d.Cfg.StateDir, "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, orb+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", orb, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("waiting for another job on %s: %w", orb, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (d *Dispatcher) logf(format string, args ...any) {
	if d.Log != nil {
		fmt.Fprintf(d.Log, "vmpal-orb: "+format+"\n", args...)
	}
}
