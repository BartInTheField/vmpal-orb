// vmpal-orb runs Amp self-hosted orbs (https://ampcode.com/docs/orbs/self-hosted) as VMPal VMs on this Mac.
//
// It is both the orb provider's dispatch program, run by `amp orb provider` with the job in
// ORB_* variables, and the tool that sets everything up around it.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/BartInTheField/vmpal-orb/internal/config"
	"github.com/BartInTheField/vmpal-orb/internal/dispatch"
	"github.com/BartInTheField/vmpal-orb/internal/service"
	"github.com/BartInTheField/vmpal-orb/internal/template"
	"github.com/BartInTheField/vmpal-orb/internal/vmpal"
)

var version = "dev"

const usage = `vmpal-orb runs Amp self-hosted orbs as VMPal VMs on this Mac.

Setup:
  vmpal-orb template create   Make the VM orbs are cloned from (Ubuntu Server, Amp CLI, bootstrap unit)
  vmpal-orb token set         Save the orb provider token (aop_live_…) in the Keychain
  vmpal-orb service install   Run the orb provider at login, kept alive by launchd
  vmpal-orb doctor            Check vmpal, amp, the template and the token

Running:
  vmpal-orb serve             Run the orb provider in the foreground (amp orb provider <this program>)
  vmpal-orb dispatch          Handle one job from ORB_* variables; the provider runs this with no arguments
  vmpal-orb list              List orb and snapshot VMs
  vmpal-orb template update   Start the template, re-run its provisioning (updates packages and amp), shut it down
  vmpal-orb service status    Show the provider service's state
  vmpal-orb service logs      Follow the provider's log
  vmpal-orb service uninstall Stop and remove the provider service
  vmpal-orb token delete      Remove the token from the Keychain
  vmpal-orb version

Settings (environment; service install keeps those set when it runs):
  VMPAL_ORB_TEMPLATE         VM orbs are cloned from (default amp-orb-template)
  VMPAL_ORB_CPUS             CPUs per orb (default: the template's)
  VMPAL_ORB_MEMORY           GB of memory per orb (default: the template's)
  VMPAL_ORB_TYPES            size per orb type, as name=cpus:memoryGB (default default=4:8,large=8:16)
  VMPAL_ORB_SNAPSHOT_PREFIX  name prefix of project snapshot VMs (default amp-snapshot-)
  VMPAL_ORB_VMPAL            the vmpal binary (default: vmpal on PATH, else the one in VMPal.app)
  VMPAL_ORB_STATE_DIR        locks (default ~/Library/Application Support/vmpal-orb)
  AMP_ORB_PROVIDER_TOKEN     the provider token, over the one in the Keychain
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	args := os.Args[1:]
	// `amp orb provider` runs the dispatch program with no arguments.
	if len(args) == 0 && os.Getenv("ORB_OPERATION") != "" {
		args = []string{"dispatch"}
	}
	if err := run(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, "vmpal-orb:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "dispatch":
		return runDispatch(ctx)
	case "serve":
		return runServe()
	case "template":
		return runTemplate(ctx, rest)
	case "token":
		return runToken(rest)
	case "service":
		return runService(rest)
	case "list":
		return runList(ctx)
	case "doctor":
		return runDoctor(ctx)
	case "version", "--version", "-v":
		fmt.Println("vmpal-orb", version)
		return nil
	case "help", "--help", "-h":
		fmt.Print(usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q (vmpal-orb help lists them)", cmd)
	}
}

func client(log io.Writer) (*vmpal.Client, error) {
	bin, base, err := vmpal.Locate()
	if err != nil {
		return nil, err
	}
	return vmpal.New(bin, base, log), nil
}

func runDispatch(ctx context.Context) error {
	job, err := dispatch.JobFromEnv()
	if err != nil {
		return err
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	c, err := client(os.Stdout)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dispatch.Deadline)
	defer cancel()
	d := &dispatch.Dispatcher{VMs: c, Cfg: cfg, Log: os.Stdout}
	return d.Run(ctx, job)
}

func runServe() error {
	token, err := service.LoadToken()
	if err != nil {
		return err
	}
	if _, err := config.FromEnv(); err != nil {
		return err
	}
	if _, _, err := vmpal.Locate(); err != nil {
		return err
	}
	os.Setenv("PATH", os.Getenv("PATH")+":"+service.SearchPath())
	amp, err := service.FindAmp()
	if err != nil {
		return err
	}
	self, err := executable()
	if err != nil {
		return err
	}
	env := append(os.Environ(), "AMP_ORB_PROVIDER_TOKEN="+token)
	fmt.Fprintf(os.Stderr, "vmpal-orb %s: running %s orb provider %s\n", version, amp, self)
	// Replace this process, so launchd and Ctrl-C deal with the provider directly.
	return syscall.Exec(amp, []string{amp, "orb", "provider", self}, env)
}

func runTemplate(ctx context.Context, args []string) error {
	if len(args) == 0 || (args[0] != "create" && args[0] != "update") {
		return errors.New("usage: vmpal-orb template create|update [flags]")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("template "+args[0], flag.ContinueOnError)
	o := template.Options{ScratchDir: filepath.Join(cfg.StateDir, "tmp")}
	fs.StringVar(&o.Name, "name", cfg.Template, "the template VM's name")
	fs.StringVar(&o.System, "system", "baseOS:Ubuntu Server 26.04.1 LTS", "system ID to install, from `vmpal systems` (create only)")
	fs.IntVar(&o.CPUs, "cpus", 4, "CPUs (create only)")
	fs.IntVar(&o.MemoryGB, "memory", 8, "GB of memory (create only)")
	fs.IntVar(&o.DiskGB, "disk", 32, "GB of disk (create only)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	c, err := client(os.Stdout)
	if err != nil {
		return err
	}
	if args[0] == "update" {
		ok, err := c.Exists(ctx, o.Name)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no VM %q: run `vmpal-orb template create` first", o.Name)
		}
	}
	if err := template.Ensure(ctx, c, o, os.Stdout); err != nil {
		return err
	}
	fmt.Printf("\nTemplate %s is ready. New orbs clone it; existing ones keep their own disk.\n", o.Name)
	return nil
}

func runToken(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: vmpal-orb token set|delete")
	}
	switch args[0] {
	case "set":
		token, err := readToken()
		if err != nil {
			return err
		}
		if err := service.StoreToken(token); err != nil {
			return err
		}
		fmt.Println("Token saved in the login Keychain.")
		return nil
	case "delete":
		return service.DeleteToken()
	default:
		return errors.New("usage: vmpal-orb token set|delete")
	}
}

// readToken reads the token from standard input, without echoing it when that's a terminal.
func readToken() (string, error) {
	tty := false
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		tty = true
		fmt.Fprint(os.Stderr, "Orb provider token (aop_live_…, from Amp Settings → Orbs): ")
		if err := stty("-echo"); err == nil {
			defer func() { stty("echo"); fmt.Fprintln(os.Stderr) }()
		}
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if tty {
			return "", err
		}
		return "", errors.New("pipe the token in, e.g. `pbpaste | vmpal-orb token set`")
	}
	return strings.TrimSpace(line), nil
}

func stty(arg string) error {
	cmd := exec.Command("/bin/stty", arg)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func runService(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: vmpal-orb service install|uninstall|status|logs")
	}
	switch args[0] {
	case "install":
		if _, err := service.LoadToken(); err != nil {
			return err
		}
		self, err := executable()
		if err != nil {
			return err
		}
		plist, logFile, err := service.Install(self)
		if err != nil {
			return err
		}
		fmt.Printf("Provider service installed and started.\n  plist: %s\n  log:   %s\n", plist, logFile)
		return nil
	case "uninstall":
		if err := service.Uninstall(); err != nil {
			return err
		}
		fmt.Println("Provider service stopped and removed.")
		return nil
	case "status":
		s, err := service.Status()
		if err != nil {
			return err
		}
		fmt.Println(s)
		return nil
	case "logs":
		_, logFile, err := service.Paths()
		if err != nil {
			return err
		}
		return syscall.Exec("/usr/bin/tail", []string{"tail", "-n", "100", "-F", logFile}, os.Environ())
	default:
		return errors.New("usage: vmpal-orb service install|uninstall|status|logs")
	}
}

func runList(ctx context.Context) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	c, err := client(nil)
	if err != nil {
		return err
	}
	out, err := c.Run(ctx, "list")
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	found := false
	for i, line := range lines {
		if i == 0 && strings.HasPrefix(line, "NAME") {
			fmt.Println(line)
			continue
		}
		if strings.HasPrefix(line, "amp-") || strings.HasPrefix(line, cfg.SnapshotPrefix) || strings.HasPrefix(line, cfg.Template) {
			fmt.Println(line)
			found = true
		}
	}
	if !found {
		fmt.Println("No orb VMs.")
	}
	return nil
}

func runDoctor(ctx context.Context) error {
	ok := true
	check := func(name string, err error, detail string) {
		if err != nil {
			ok = false
			fmt.Printf("✗ %s: %v\n", name, err)
			return
		}
		fmt.Printf("✓ %s %s\n", name, detail)
	}

	cfg, err := config.FromEnv()
	check("settings", err, "")
	if err != nil {
		return errors.New("fix the settings above")
	}

	bin, _, err := vmpal.Locate()
	check("vmpal", err, bin)
	if err == nil {
		c, _ := client(nil)
		exists, err := c.Exists(ctx, cfg.Template)
		if err == nil && !exists {
			err = errors.New("missing: run `vmpal-orb template create`")
		}
		check("template "+cfg.Template, err, "")
	}

	os.Setenv("PATH", os.Getenv("PATH")+":"+service.SearchPath())
	amp, err := service.FindAmp()
	check("amp", err, amp)

	_, err = service.LoadToken()
	check("provider token", err, "")

	if s, err := service.Status(); err != nil {
		fmt.Printf("· provider service: not installed (vmpal-orb service install)\n")
	} else {
		fmt.Printf("✓ provider service\n    %s\n", strings.ReplaceAll(s, "\n", "\n    "))
	}
	if !ok {
		return errors.New("some checks failed")
	}
	return nil
}

func executable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}
