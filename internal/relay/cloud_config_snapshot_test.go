package relay

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

func TestConfigKeySnapshot(t *testing.T) {
	writeSnapshot(t, "../../contracts/relay-core-config-keys.json", "UPDATE_CORE_CONFIG_KEYS", testfixture.ConfigKeys(t, ".", "relay"))
	t.Run("default addon directory keeps legacy and falls back to user state", testDefaultAddonDirKeepsLegacyAndFallsBackToUserState)
}

func testDefaultAddonDirKeepsLegacyAndFallsBackToUserState(t *testing.T) {
	root := t.TempDir()
	legacyExe := filepath.Join(root, "bin", "kite-relay")
	legacy := filepath.Join(root, "bin", "addons")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := defaultAddonDir(legacyExe); got != legacy {
		t.Fatalf("legacy addon dir = %q, want %q", got, legacy)
	}
	fresh := t.TempDir()
	exe := filepath.Join(fresh, "bin", "kite-relay")
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	want := filepath.Join(state, "kite-relay", "addons")
	if got := defaultAddonDir(exe); got != want {
		t.Fatalf("fallback addon dir = %q, want %q", got, want)
	}
	packagedRoot := t.TempDir()
	packagedExe := filepath.Join(packagedRoot, "bin", "kite-relay")
	packaged := filepath.Join(packagedRoot, "bin", "addons")
	if err := os.MkdirAll(filepath.Join(packaged, "preload"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(packaged, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(packaged, 0o755) })
	if got := defaultAddonDir(packagedExe); got != want {
		t.Fatalf("read-only packaged addon dir = %q, want %q", got, want)
	}
}
