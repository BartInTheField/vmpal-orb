// Package service keeps the orb provider token in the Keychain and runs the provider as a LaunchAgent.
//
// A LaunchAgent, not a LaunchDaemon: vmpal must run as the user logged in to the Mac.
package service

import (
	"bytes"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	Label           = "com.github.bartinthefield.vmpal-orb"
	keychainService = "vmpal-orb"
	keychainAccount = "amp-orb-provider-token"
)

var tokenPattern = regexp.MustCompile(`^aop_[A-Za-z0-9_-]+$`)

// ValidToken reports whether s looks like an orb provider token (aop_live_…).
func ValidToken(s string) bool { return tokenPattern.MatchString(s) }

// StoreToken saves the provider token in the login Keychain.
// It goes to `security -i` on standard input, so it never shows in a process list.
func StoreToken(token string) error {
	if !ValidToken(token) {
		return errors.New("that isn't an orb provider token: it starts with aop_ (Amp Settings → Orbs → Add Orb Provider)")
	}
	cmd := exec.Command("/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -l %q -w %s\n",
		keychainService, keychainAccount, "vmpal-orb Amp orb provider token", token))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("saving the token in the Keychain: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// LoadToken returns the provider token: $AMP_ORB_PROVIDER_TOKEN, else the one in the Keychain.
func LoadToken() (string, error) {
	if t := os.Getenv("AMP_ORB_PROVIDER_TOKEN"); t != "" {
		return t, nil
	}
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", keychainService, "-a", keychainAccount, "-w").Output()
	if err != nil {
		return "", errors.New("no provider token: run `vmpal-orb token set`, or set AMP_ORB_PROVIDER_TOKEN")
	}
	return strings.TrimSpace(string(out)), nil
}

// DeleteToken removes the provider token from the Keychain.
func DeleteToken() error {
	out, err := exec.Command("/usr/bin/security", "delete-generic-password", "-s", keychainService, "-a", keychainAccount).CombinedOutput()
	if err != nil {
		return fmt.Errorf("removing the token: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// SearchPath is the PATH the provider runs with: launchd's own is too bare to find vmpal or amp.
func SearchPath() string {
	home, _ := os.UserHomeDir()
	return strings.Join([]string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".amp", "bin"),
		"/usr/local/bin", "/opt/homebrew/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin",
	}, ":")
}

// FindAmp finds the amp CLI.
func FindAmp() (string, error) {
	if p, err := exec.LookPath("amp"); err == nil {
		return p, nil
	}
	for _, dir := range filepath.SplitList(SearchPath()) {
		p := filepath.Join(dir, "amp")
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("amp not found: install it with `curl -fsSL https://ampcode.com/install.sh | bash`")
}

// Paths returns the LaunchAgent's plist and log file.
func Paths() (plist, logFile string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist"),
		filepath.Join(home, "Library", "Logs", "vmpal-orb", "provider.log"), nil
}

// Install writes the LaunchAgent that runs `<exe> serve` at login, keeps it running, and loads it now.
// VMPAL_ORB_* variables set now are kept in it.
func Install(exe string) (plist, logFile string, err error) {
	plist, logFile, err = Paths()
	if err != nil {
		return
	}
	if err = os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return
	}
	if err = os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return
	}
	env := map[string]string{"PATH": SearchPath()}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "VMPAL_ORB_") {
			env[k] = v
		}
	}
	if err = os.WriteFile(plist, []byte(plistXML(exe, logFile, env)), 0o644); err != nil {
		return
	}
	unload()
	err = launchctl("bootstrap", domain(), plist)
	return
}

// unload stops the LaunchAgent if it's loaded and waits until launchd lets it go: bootstrapping
// it again while the old one still stops fails with an I/O error.
func unload() {
	target := domain() + "/" + Label
	_ = launchctl("bootout", target) // not loaded is fine
	for range 60 {
		if exec.Command("/bin/launchctl", "print", target).Run() != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// Uninstall unloads the LaunchAgent and removes its plist.
func Uninstall() error {
	plist, _, err := Paths()
	if err != nil {
		return err
	}
	unload()
	if err := os.Remove(plist); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Status returns launchd's view of the LaunchAgent.
func Status() (string, error) {
	out, err := exec.Command("/bin/launchctl", "print", domain()+"/"+Label).CombinedOutput()
	if err != nil {
		return "", errors.New("the provider service isn't loaded: run `vmpal-orb service install`")
	}
	var keep []string
	for line := range strings.SplitSeq(string(out), "\n") {
		t := strings.TrimSpace(line)
		for _, p := range []string{"state =", "pid =", "runs =", "last exit code =", "path ="} {
			if strings.HasPrefix(t, p) {
				keep = append(keep, t)
				break
			}
		}
	}
	return strings.Join(keep, "\n"), nil
}

func domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func launchctl(args ...string) error {
	out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

func plistXML(exe, logFile string, env map[string]string) string {
	esc := html.EscapeString
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var envXML strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&envXML, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", esc(k), esc(env[k]))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>serve</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
%s	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ProcessType</key>
	<string>Background</string>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, Label, esc(exe), envXML.String(), esc(logFile), esc(logFile))
}
