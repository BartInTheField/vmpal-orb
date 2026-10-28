// Package config reads vmpal-orb's settings from the environment.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const (
	DefaultTemplate       = "amp-orb-template"
	DefaultSnapshotPrefix = "amp-snapshot-"
)

// Config holds vmpal-orb's settings. Each comes from a VMPAL_ORB_* variable, so the
// dispatch program, which `amp orb provider` runs with no arguments, sees the same ones.
type Config struct {
	Template       string // VMPAL_ORB_TEMPLATE: the shut-down VM each orb is cloned from
	SnapshotPrefix string // VMPAL_ORB_SNAPSHOT_PREFIX: name prefix of VMs kept as project snapshots
	CPUs           int    // VMPAL_ORB_CPUS: CPUs per orb; 0 keeps the template's
	MemoryGB       int    // VMPAL_ORB_MEMORY: GB of memory per orb; 0 keeps the template's
	StateDir       string // VMPAL_ORB_STATE_DIR: locks and logs
}

// FromEnv reads the settings, filling in defaults.
func FromEnv() (Config, error) {
	c := Config{
		Template:       envOr("VMPAL_ORB_TEMPLATE", DefaultTemplate),
		SnapshotPrefix: envOr("VMPAL_ORB_SNAPSHOT_PREFIX", DefaultSnapshotPrefix),
		StateDir:       os.Getenv("VMPAL_ORB_STATE_DIR"),
	}
	var err error
	if c.CPUs, err = envInt("VMPAL_ORB_CPUS"); err != nil {
		return c, err
	}
	if c.MemoryGB, err = envInt("VMPAL_ORB_MEMORY"); err != nil {
		return c, err
	}
	if c.StateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return c, err
		}
		c.StateDir = filepath.Join(home, "Library", "Application Support", "vmpal-orb")
	}
	return c, nil
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s=%q: want a whole number", name, v)
	}
	return n, nil
}
