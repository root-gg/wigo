package wigo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wigo.conf")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("Fail to write the configuration file : %s", err)
	}
	return path
}

func TestLoadConfigRefusesASyntaxError(t *testing.T) {
	path := writeConfig(t, `
[Http]
Address = "127.0.0.1"
Login = "admin"
Password = "secret"

[Notifications]
EmailFromName = unquoted
`)

	config, err := LoadConfig(path)
	if err == nil {
		t.Fatalf("expected an error, got a config with Login %q on %s", config.Http.Login, config.Http.Address)
	}
	if config != nil {
		t.Errorf("a config must not be returned with the error")
	}
}

// The decoder stops at the first bad key in map order, so a partial result must never be used.
func TestLoadConfigRefusesAWrongTypeInAnotherTable(t *testing.T) {
	path := writeConfig(t, `
[Http]
Address = "127.0.0.1"
Login = "admin"
Password = "secret"

[Notifications]
EmailEnabled = true
`)

	for i := 0; i < 20; i++ {
		if _, err := LoadConfig(path); err == nil {
			t.Fatalf("load %d : expected an error for a mistyped EmailEnabled", i)
		}
	}
}

func TestLoadConfigRefusesAMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.conf")
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected an error naming %s, got %v", path, err)
	}
}

func TestLoadConfigReadsTheShippedFiles(t *testing.T) {
	for _, name := range []string{"etc/wigo.conf", "etc/wigo-dev.conf", "build/docker/master.conf", "build/docker/client.conf"} {
		path := filepath.Join("..", "..", name)
		config, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("%s : %s", name, err)
		}
		if config.Global.ConfigFile != path {
			t.Errorf("%s : ConfigFile = %s", name, config.Global.ConfigFile)
		}
	}
}
