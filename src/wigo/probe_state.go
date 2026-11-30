package wigo

import (
	"fmt"
	"os"
	"path/filepath"
)

// ProbesStateEnv tells Wigo::Probe where to keep its state between runs.
const ProbesStateEnv = "WIGO_PROBE_STATE_DIR"

// ProbesStatePath is ProbesStateDirectory, or "state" next to the database
// when unset, so a config that predates the setting keeps working.
func (this *GeneralConfig) ProbesStatePath() string {
	if this.ProbesStateDirectory != "" {
		return this.ProbesStateDirectory
	}
	return filepath.Join(filepath.Dir(this.Database), "state")
}

// prepareProbesStateDirectory creates the directory only this wigo can write
// probe state to, drops the state left by the previous run and hands its path
// to the probes.
func prepareProbesStateDirectory(dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("probes state directory %s : %w", dir, err)
	}

	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("cannot create the probes state directory : %w", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("probes state directory : %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("probes state directory %s is not a directory", dir)
	}

	// An existing directory may predate this and be open to others.
	if err := os.Chmod(dir, 0700); err != nil {
		return fmt.Errorf("probes state directory : %w", err)
	}

	stale, _ := filepath.Glob(filepath.Join(dir, "*.wigo"))
	for _, path := range stale {
		os.Remove(path)
	}

	return os.Setenv(ProbesStateEnv, dir)
}
