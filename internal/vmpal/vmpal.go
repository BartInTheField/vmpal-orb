// Package vmpal wraps the vmpal command-line tool (https://vmpal.com/docs/command-line).
package vmpal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// AppBinary is the helper inside VMPal.app that `vmpal` is normally a symlink to.
// Called directly, it needs --cli before the command.
const AppBinary = "/Applications/VMPal.app/Contents/Helpers/VMPalMachine.app/Contents/MacOS/VMPalMachine"

// ExitError is returned when vmpal exits with a non-zero status.
type ExitError struct {
	Args   []string
	Code   int
	Output string
}

// Error names the command and the line of output that says what went wrong: the first for a
// wrong command line (exit 2, followed by usage), else the last.
func (e *ExitError) Error() string {
	out := strings.TrimSpace(e.Output)
	if e.Code == 2 {
		out, _, _ = strings.Cut(out, "\n")
	} else if i := strings.LastIndex(out, "\n"); i >= 0 {
		out = out[i+1:]
	}
	return fmt.Sprintf("vmpal %s: exit %d: %s", strings.Join(e.Args, " "), e.Code, out)
}

// ExecFunc runs vmpal with args, writing its combined output to out, and returns its exit code.
type ExecFunc func(ctx context.Context, args []string, out io.Writer) (int, error)

// Client runs vmpal commands.
type Client struct {
	// Log receives the output of every command as it runs. May be nil.
	Log  io.Writer
	exec ExecFunc
}

// New returns a client that runs the vmpal binary at bin, putting base before each command.
func New(bin string, base []string, log io.Writer) *Client {
	return &Client{Log: log, exec: processExec(bin, base)}
}

// NewWithExec returns a client that runs commands through fn. For tests.
func NewWithExec(fn ExecFunc, log io.Writer) *Client {
	return &Client{Log: log, exec: fn}
}

// Locate finds the vmpal binary: $VMPAL_ORB_VMPAL, then vmpal on PATH, then the helper inside VMPal.app.
// It returns the binary and the arguments that go before each command.
func Locate() (string, []string, error) {
	if bin := os.Getenv("VMPAL_ORB_VMPAL"); bin != "" {
		if bin == AppBinary {
			return bin, []string{"--cli"}, nil
		}
		return bin, nil, nil
	}
	if bin, err := exec.LookPath("vmpal"); err == nil {
		return bin, nil, nil
	}
	if _, err := os.Stat(AppBinary); err == nil {
		return AppBinary, []string{"--cli"}, nil
	}
	return "", nil, errors.New("vmpal not found: install VMPal, or link its CLI (https://vmpal.com/docs/command-line)")
}

func processExec(bin string, base []string) ExecFunc {
	return func(ctx context.Context, args []string, out io.Writer) (int, error) {
		cmd := exec.CommandContext(ctx, bin, append(append([]string{}, base...), args...)...)
		cmd.Stdout = out
		cmd.Stderr = out
		cmd.WaitDelay = 5 * time.Second
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		if err != nil {
			return -1, err
		}
		return 0, nil
	}
}

// Run runs a vmpal command, streaming its output to Log, and returns that output.
func (c *Client) Run(ctx context.Context, args ...string) (string, error) {
	var buf bytes.Buffer
	var out io.Writer = &buf
	if c.Log != nil {
		out = io.MultiWriter(&buf, c.Log)
	}
	code, err := c.exec(ctx, args, out)
	if err != nil {
		return buf.String(), fmt.Errorf("vmpal %s: %w", strings.Join(args, " "), err)
	}
	if code != 0 {
		return buf.String(), &ExitError{Args: args, Code: code, Output: buf.String()}
	}
	return buf.String(), nil
}

// quiet runs a command without streaming its output to Log.
func (c *Client) quiet(ctx context.Context, args ...string) (string, error) {
	q := *c
	q.Log = nil
	return q.Run(ctx, args...)
}

// Info is the part of `vmpal info --json` that vmpal-orb uses.
type Info struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"` // e.g. running, stopped
	CPUs     int    `json:"cpuCount"`
	MemoryGB int    `json:"memoryGB"`
	Settings struct {
		SharedFolders []struct {
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"sharedFolders"`
	} `json:"settings"`
}

// Info describes a VM. It returns nil, nil when VMPal has no such VM.
func (c *Client) Info(ctx context.Context, vm string) (*Info, error) {
	out, err := c.quiet(ctx, "info", vm, "--json")
	if err != nil {
		var ee *ExitError
		if errors.As(err, &ee) && strings.Contains(out, "has no VM") {
			return nil, nil
		}
		return nil, err
	}
	var info Info
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return nil, fmt.Errorf("vmpal info %s: %w", vm, err)
	}
	return &info, nil
}

// List describes every VM.
func (c *Client) List(ctx context.Context) ([]Info, error) {
	out, err := c.quiet(ctx, "list", "--json")
	if err != nil {
		return nil, err
	}
	var list struct {
		VMs []Info `json:"vms"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("vmpal list: %w", err)
	}
	return list.VMs, nil
}

// Exists reports whether VMPal has a VM by this name or ID.
func (c *Client) Exists(ctx context.Context, vm string) (bool, error) {
	info, err := c.Info(ctx, vm)
	return info != nil, err
}

// Clone clones a shut-down VM under a new name. The clone is shut down.
func (c *Client) Clone(ctx context.Context, src, name string) error {
	_, err := c.Run(ctx, "clone", src, "--name", name)
	return err
}

// Set changes a VM's settings, e.g. Set(ctx, vm, "--cpus", "4").
func (c *Client) Set(ctx context.Context, vm string, args ...string) error {
	_, err := c.Run(ctx, append([]string{"set", vm}, args...)...)
	return err
}

// Start starts a VM without its window and waits until it can run commands.
func (c *Client) Start(ctx context.Context, vm string, timeout time.Duration) error {
	_, err := c.Run(ctx, "start", vm, "--wait", "--background", "--timeout", dur(timeout))
	return err
}

// Wait waits until the VM is ready, running, stopped or installed.
func (c *Client) Wait(ctx context.Context, vm, until string, timeout time.Duration) error {
	_, err := c.Run(ctx, "wait", vm, "--until", until, "--timeout", dur(timeout))
	return err
}

// Stop shuts a VM down and waits until it's off. force turns it off at once.
func (c *Client) Stop(ctx context.Context, vm string, force bool, timeout time.Duration) error {
	args := []string{"stop", vm, "--timeout", dur(timeout)}
	if force {
		args = append(args, "--force")
	}
	_, err := c.Run(ctx, args...)
	return err
}

// Suspend saves a running VM's memory to disk and closes it. Start picks up where it left off.
func (c *Client) Suspend(ctx context.Context, vm string) error {
	_, err := c.Run(ctx, "suspend", vm)
	return err
}

// Delete deletes a VM for good, turning it off first if it runs.
func (c *Client) Delete(ctx context.Context, vm string) error {
	_, err := c.Run(ctx, "delete", vm, "--force", "--permanently")
	return err
}

// ExecOptions are options for Exec.
type ExecOptions struct {
	Admin   bool
	Env     []string // NAME passes this process's value of NAME; NAME=value sets it
	Timeout time.Duration
}

// Exec runs a command in a running VM.
func (c *Client) Exec(ctx context.Context, vm string, opts ExecOptions, command ...string) error {
	args := []string{"exec", vm}
	if opts.Admin {
		args = append(args, "--admin")
	}
	for _, e := range opts.Env {
		args = append(args, "--env", e)
	}
	if opts.Timeout > 0 {
		args = append(args, "--timeout", dur(opts.Timeout))
	}
	args = append(append(args, "--"), command...)
	_, err := c.Run(ctx, args...)
	return err
}

// Copy copies a file or folder into or out of a running VM. One side is <VM>:<path>.
func (c *Client) Copy(ctx context.Context, admin bool, from, to string) error {
	args := []string{"cp"}
	if admin {
		args = append(args, "--admin")
	}
	_, err := c.Run(ctx, append(args, from, to)...)
	return err
}

// CreateOptions are options for Create.
type CreateOptions struct {
	Name         string
	User         string
	CPUs         int
	MemoryGB     int
	DiskGB       int
	TerminalOnly bool
	Timeout      time.Duration
}

// Create installs a new VM from a system ID (see `vmpal systems`) and waits until it can run commands.
func (c *Client) Create(ctx context.Context, system string, o CreateOptions) error {
	args := []string{"create", system, "--wait"}
	if o.Name != "" {
		args = append(args, "--name", o.Name)
	}
	if o.User != "" {
		args = append(args, "--user", o.User)
	}
	if o.CPUs > 0 {
		args = append(args, "--cpus", fmt.Sprint(o.CPUs))
	}
	if o.MemoryGB > 0 {
		args = append(args, "--memory", fmt.Sprint(o.MemoryGB))
	}
	if o.DiskGB > 0 {
		args = append(args, "--disk", fmt.Sprint(o.DiskGB))
	}
	if o.TerminalOnly {
		args = append(args, "--terminal-only")
	}
	if o.Timeout > 0 {
		args = append(args, "--timeout", dur(o.Timeout))
	}
	_, err := c.Run(ctx, args...)
	return err
}

// dur formats a duration the way vmpal's --timeout takes it: whole seconds.
func dur(d time.Duration) string {
	return fmt.Sprintf("%ds", max(1, int(d.Round(time.Second)/time.Second)))
}
