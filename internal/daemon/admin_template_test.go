//go:build linux

package daemon

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func registerTestAdminTemplate(t *testing.T, tmpl adminTemplate) {
	registerAdminTemplate(tmpl)
	t.Cleanup(func() {
		adminTemplatesMu.Lock()
		defer adminTemplatesMu.Unlock()
		delete(adminTemplates, tmpl.name)
	})
}

func TestAdminTemplateArgv(t *testing.T) {
	tmpl := adminTemplate{
		name: "test_argv", platforms: []string{"linux"}, timeout: time.Second,
		script: `printf '%s' "$1" "$2" "$3"`, initiators: adminWeb | adminAgent,
		summary: map[string]string{"zh": "测试", "en": "Test"},
		derive:  func(map[string]string) (adminDerived, error) { return adminDerived{}, nil },
	}
	registerTestAdminTemplate(t, tmpl)
	derived := adminDerived{
		positional:      []string{"'; rm -rf / #", "$(id)", "space here"},
		positionalNames: []string{"first", "second", "third"},
	}
	if err := validateAdminPositional(derived, false); err != nil {
		t.Fatal(err)
	}
	for _, trial := range []bool{false, true} {
		head := []string{"/usr/bin/sudo", "-k", "-p", "prompt"}
		if trial {
			head = []string{"/usr/bin/sudo", "-n", "-k"}
		}
		want := append(head, "--", "/bin/sh", "-euc",
			"printf '\\033]7799;kite-admin;%s\\007' \"$1\"; shift\nprintf '%s' \"$1\" \"$2\" \"$3\"",
			"kite-admin", "nonce", "'; rm -rf / #", "$(id)", "space here")
		if got := buildAdminArgv(tmpl, derived, "prompt", "nonce", trial); !slices.Equal(got, want) {
			t.Fatalf("argv = %#v, want %#v", got, want)
		}
	}
	for _, rejected := range []string{"two\nlines", "\x00", "\xff"} {
		if err := validateAdminPositional(adminDerived{positional: []string{rejected}, positionalNames: []string{"text"}}, false); err == nil {
			t.Fatalf("accepted %q", rejected)
		}
	}
	for _, alter := range []func(*adminTemplate){
		func(t *adminTemplate) { t.name = "Bad!" },
		func(t *adminTemplate) { t.timeout = 11 * time.Minute },
		func(t *adminTemplate) { t.script = `eval "$1"` },
	} {
		func() {
			bad := tmpl
			bad.name = "test_invalid"
			alter(&bad)
			defer func() {
				if recover() == nil {
					t.Errorf("registered invalid template: %+v", bad)
				}
			}()
			registerAdminTemplate(bad)
		}()
	}
	t.Run("availability", func(t *testing.T) {
		dir := t.TempDir()
		write := func(name, data string) string {
			t.Helper()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(data), 0700); err != nil {
				t.Fatal(err)
			}
			return path
		}
		cfg := &Config{AllowShell: true}
		userOwned := write("user-sudo", "#!/bin/sh\nexit 0\n")
		if got := adminAvailability(cfg, userOwned, "/bin/sh", dir).Reason; got != "sudo_missing" {
			t.Fatalf("user sudo availability = %s", got)
		}
		if got := adminAvailability(cfg, "/bin/sh", "/bin/sh", dir).Reason; got != "sudo_missing" {
			t.Fatalf("non-setuid sudo availability = %s", got)
		}
		write("sudo", "@include common-auth\n")
		write("common-auth", "auth sufficient pam_fprintd.so\n")
		if got := adminAvailability(cfg, adminSudo, adminShell, dir).Reason; got != "extra_auth" {
			t.Fatalf("included PAM module: availability = %q", got)
		}
	})
	t.Run("finished_hook", func(t *testing.T) {
		want := []string{"succeeded", "auth_failed", "cancelled", "stale"}
		args := map[string]string{"mode": "test"}
		var called []string
		hook := tmpl
		hook.name = "test_finished_hook"
		hook.onFinished = func(got map[string]string, outcome string) {
			if !maps.Equal(got, args) {
				t.Errorf("callback args = %v", got)
			}
			called = append(called, outcome)
		}
		registerTestAdminTemplate(t, hook)
		for _, outcome := range want {
			fireAdminTemplateFinished(hook.name, args, outcome)
		}
		if !slices.Equal(called, want) {
			t.Fatalf("finished callbacks = %v, want %v", called, want)
		}
	})
}
