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
	preload := filepath.Join(packaged, "preload")
	if err := os.MkdirAll(preload, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := defaultAddonPreloadDir(packagedExe, want); got != preload {
		t.Fatalf("read-only preload dir = %q, want %q", got, preload)
	}
	layoutRoot := t.TempDir()
	layoutExe := filepath.Join(layoutRoot, "bin", "kite-relay")
	layout := filepath.Join(layoutRoot, "bin", "addons")
	for _, name := range []string{"packages", "data"} {
		if err := os.MkdirAll(filepath.Join(layout, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(packaged, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(layout, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(packaged, 0o755)
			_ = os.Chmod(layout, 0o755)
		})
		if got := defaultAddonDir(packagedExe); got != want {
			t.Fatalf("read-only packaged addon dir = %q, want %q", got, want)
		}
		if got := defaultAddonDir(layoutExe); got != layout {
			t.Fatalf("addon dir with writable packages and data = %q, want %q", got, layout)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exeAddons := filepath.Join(filepath.Dir(executable), "addons")
	exePreload := filepath.Join(exeAddons, "preload")
	if _, err := os.Stat(exeAddons); !os.IsNotExist(err) {
		t.Fatalf("test executable already has an addons directory: %v", err)
	}
	if err := os.MkdirAll(exePreload, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(exeAddons) })
	customDir := t.TempDir()
	cfg := Config{}
	if err := cfg.loadMCPConfig(func(key, fallback string) string {
		if key == "KITE_ADDON_DIR" {
			return customDir
		}
		return fallback
	}, mcpPrivateUpstreamPolicy{}); err != nil {
		t.Fatal(err)
	}
	if cfg.addonDir != customDir {
		t.Fatalf("custom addon dir = %q, want %q", cfg.addonDir, customDir)
	}
	if cfg.addonPreloadDir != exePreload {
		t.Fatalf("preload dir with custom addon dir = %q, want %q", cfg.addonPreloadDir, exePreload)
	}
}
