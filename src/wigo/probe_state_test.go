package wigo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareProbesStateDirectory(t *testing.T) {
	t.Setenv(ProbesStateEnv, "")

	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "ifstat.wigo")
	kept := filepath.Join(dir, "other")
	for _, path := range []string{stale, kept} {
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := prepareProbesStateDirectory(dir); err != nil {
		t.Fatalf("prepareProbesStateDirectory : %s", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0700 {
		t.Errorf("mode = %o, expected 700", info.Mode().Perm())
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the previous run's state must be dropped")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("only *.wigo files are dropped : %s", err)
	}
	if os.Getenv(ProbesStateEnv) != dir {
		t.Errorf("%s = %q, expected %q", ProbesStateEnv, os.Getenv(ProbesStateEnv), dir)
	}
}

func TestPrepareProbesStateDirectoryCreatesIt(t *testing.T) {
	t.Setenv(ProbesStateEnv, "")

	dir := filepath.Join(t.TempDir(), "lib", "state")
	if err := prepareProbesStateDirectory(dir); err != nil {
		t.Fatalf("prepareProbesStateDirectory : %s", err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("%s was not created : %v", dir, err)
	}
}

func TestPrepareProbesStateDirectoryRefusesAFile(t *testing.T) {
	t.Setenv(ProbesStateEnv, "")

	path := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareProbesStateDirectory(path); err == nil {
		t.Fatalf("a file must not be taken as the state directory")
	}
}

func TestProbesStatePathDefaultsNextToTheDatabase(t *testing.T) {
	config := &GeneralConfig{Database: "/srv/wigo/wigo.db"}
	if got := config.ProbesStatePath(); got != "/srv/wigo/state" {
		t.Errorf("Got %s, expected /srv/wigo/state", got)
	}

	config.ProbesStateDirectory = "/run/wigo"
	if got := config.ProbesStatePath(); got != "/run/wigo" {
		t.Errorf("Got %s, expected /run/wigo", got)
	}
}
