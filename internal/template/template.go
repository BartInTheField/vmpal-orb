// Package template makes and updates the VM that orbs are cloned from.
package template

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/BartInTheField/vmpal-orb/internal/vmpal"
)

//go:embed provision.sh
var ProvisionScript []byte

// Options say how to make the template.
type Options struct {
	Name       string
	System     string // a system ID from `vmpal systems`
	CPUs       int
	MemoryGB   int
	DiskGB     int
	ScratchDir string // where the provisioning script is written before it's copied in
}

// Ensure makes the template VM if it doesn't exist, provisions it, and shuts it down.
// Running it on an existing template updates the template.
func Ensure(ctx context.Context, c *vmpal.Client, o Options, log io.Writer) error {
	exists, err := c.Exists(ctx, o.Name)
	if err != nil {
		return err
	}
	if exists {
		fmt.Fprintf(log, "==> Starting %s\n", o.Name)
		if err := c.Start(ctx, o.Name, 10*time.Minute); err != nil {
			if werr := c.Wait(ctx, o.Name, "ready", 5*time.Minute); werr != nil {
				return err
			}
		}
	} else {
		fmt.Fprintf(log, "==> Creating %s from %s (this can take a while the first time)\n", o.Name, o.System)
		err := c.Create(ctx, o.System, vmpal.CreateOptions{
			Name: o.Name, User: "user", CPUs: o.CPUs, MemoryGB: o.MemoryGB, DiskGB: o.DiskGB,
			TerminalOnly: true, Timeout: 2 * time.Hour,
		})
		if err != nil {
			return err
		}
	}

	if err := isolate(ctx, c, o.Name, log); err != nil {
		return err
	}
	if err := Provision(ctx, c, o.Name, o.ScratchDir); err != nil {
		return err
	}

	fmt.Fprintf(log, "==> Shutting %s down, ready to clone\n", o.Name)
	return c.Stop(ctx, o.Name, false, 5*time.Minute)
}

// isolate keeps the Mac out of the template's reach, and so out of every orb's: an agent
// runs commands in orbs, and VMPal shares ~/Downloads and the clipboard with new VMs.
func isolate(ctx context.Context, c *vmpal.Client, vm string, log io.Writer) error {
	info, err := c.Info(ctx, vm)
	if err != nil {
		return err
	}
	args := []string{"--clipboard", "off", "--drag-and-drop", "off"}
	for _, f := range info.Settings.SharedFolders {
		fmt.Fprintf(log, "==> Unsharing %s (%s) from %s\n", f.Name, f.Path, vm)
		args = append(args, "--unshare", f.Path)
	}
	return c.Set(ctx, vm, args...)
}

// Provision copies the provisioning script into a running VM and runs it as root.
func Provision(ctx context.Context, c *vmpal.Client, vm, scratch string) error {
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return err
	}
	local := filepath.Join(scratch, "amp-orb-provision.sh")
	if err := os.WriteFile(local, ProvisionScript, 0o755); err != nil {
		return err
	}
	defer os.Remove(local)

	remote := "/tmp/amp-orb-provision.sh"
	if err := c.Copy(ctx, true, local, vm+":"+remote); err != nil {
		return err
	}
	return c.Exec(ctx, vm, vmpal.ExecOptions{Admin: true, Timeout: 45 * time.Minute}, "/bin/bash", remote)
}
