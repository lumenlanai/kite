package relay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

func TestConfigKeySnapshot(t *testing.T) {
	writeSnapshot(t, "../../contracts/relay-core-config-keys.json", "UPDATE_CORE_CONFIG_KEYS", testfixture.ConfigKeys(t, ".", "relay"))
	t.Run("default addon directory keeps legacy and falls back to user state", testDefaultAddonDirKeepsLegacyAndFallsBackToUserState)
	t.Run("unreadable addon preload directory warns without blocking startup", testUnreadableAddonPreloadDirWarns)
}

func testUnreadableAddonPreloadDirWarns(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode 000 directory")
	}
	t.Run("preload directory unreadable", func(t *testing.T) {
		root := t.TempDir()
		exe := filepath.Join(root, "bin", "kite-relay")
		preload := filepath.Join(root, "bin", "addons", "preload")
		if err := os.MkdirAll(preload, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(preload, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(preload, 0o755) })
		_, readErr := os.ReadDir(preload)
		if readErr == nil {
			t.Fatal("expected unreadable preload directory")
		}
		got, warning := defaultAddonPreloadDirWithWarning(exe, t.TempDir())
		if got != "" {
			t.Fatalf("unreadable preload dir = %q, want empty", got)
		}
		if !strings.Contains(warning, preload) || !strings.Contains(warning, readErr.Error()) {
			t.Fatalf("warning = %q, want full path %q and error %q", warning, preload, readErr)
		}
		checkAddonPreloadWarning(t, warning, preload)
	})
	t.Run("parent addons directory unreadable", func(t *testing.T) {
		root := t.TempDir()
		exe := filepath.Join(root, "bin", "kite-relay")
		addons := filepath.Join(root, "bin", "addons")
		preload := filepath.Join(addons, "preload")
		if err := os.MkdirAll(preload, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(addons, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(addons, 0o755) })
		_, statErr := os.Stat(preload)
		if statErr == nil {
			t.Fatal("expected os.Stat permission error under unreadable addons directory")
		}
		if !errors.Is(statErr, os.ErrPermission) {
			t.Fatalf("stat error = %v, want permission error", statErr)
		}
		got, warning := defaultAddonPreloadDirWithWarning(exe, t.TempDir())
		if got != "" {
			t.Fatalf("unreadable addons parent dir = %q, want empty", got)
		}
		if !strings.Contains(warning, preload) || !strings.Contains(warning, statErr.Error()) {
			t.Fatalf("warning = %q, want full path %q and error %q", warning, preload, statErr)
		}
		checkAddonPreloadWarning(t, warning, preload)
	})
}

func checkAddonPreloadWarning(t *testing.T, warning, preload string) {
	t.Helper()
	core, logs := observer.New(zap.WarnLevel)
	app := NewAppWithDeps(&Config{addonPreloadWarning: warning}, zap.New(core), AppDeps{})
	if app == nil {
		t.Fatal("unreadable preload directory blocked startup")
	}
	entries := logs.All()
	if len(entries) == 0 {
		t.Fatal("unreadable preload directory produced no warning log")
	}
	found := false
	for _, entry := range entries {
		if strings.Contains(entry.Message, preload) || strings.Contains(entry.Message, warning) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("warning log does not name %q: %+v", preload, entries)
	}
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
	if got, warning := defaultAddonPreloadDirWithWarning(packagedExe, want); got != preload || warning != "" {
		t.Fatalf("read-only preload dir = %q, warning=%q, want %q and no warning", got, warning, preload)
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
