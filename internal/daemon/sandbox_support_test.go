package daemon

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func sandboxTestFS(t *testing.T) (*sandboxFS, func(string, string)) {
	t.Helper()
	dir := t.TempDir()
	fs := &sandboxFS{sys: dir, proc: dir, profiles: dir, copyDir: func(string) string { return dir }, rootOwned: sandboxRootOwned}
	write := func(path, contents string) { runtimeTestWrite(t, path, []byte(contents)) }
	write(filepath.Join(dir, "module/apparmor/parameters/enabled"), "Y\n")
	return fs, write
}

func sandboxTestBinaries(t *testing.T, self string) (*sandboxFS, string, string, func(bool)) {
	t.Helper()
	fs, write := sandboxTestFS(t)
	write(filepath.Join(fs.proc, "sys/kernel/apparmor_restrict_unprivileged_userns"), "1")
	src, copyPath := filepath.Join(t.TempDir(), "agy"), filepath.Join(fs.profiles, "agy")
	for _, bin := range []string{src, copyPath} {
		if err := copyFilePreserve(self, bin); err != nil {
			t.Fatal(err)
		}
	}
	fs.rootOwned = func(path string) bool { return path == copyPath }
	profile := filepath.Join(fs.profiles, "kite-antigravity")
	return fs, src, copyPath, func(enabled bool) {
		t.Helper()
		body := ""
		if enabled {
			body = sandboxProfileText("antigravity", copyPath)
		}
		write(profile, body)
	}
}

func TestSandboxSupportDetect(t *testing.T) {
	const agent, systemTrue = "antigravity", "/usr/bin/true"
	if runtime.GOOS == "linux" {
		t.Run("detect", func(t *testing.T) {
			for _, tc := range []struct {
				name, restrict, clone, profile, src, want string
				stale                                     bool
			}{
				{name: "off", restrict: "0"},
				{name: "missing_restriction"},
				{name: "disabled_userns", restrict: "1", clone: "0"},
				{name: "missing_profile", restrict: "1", want: "none"},
				{name: "match", restrict: "1", profile: "match", want: "grant"},
				{name: "edited_profile", restrict: "1", profile: "edited", want: "none"},
				{name: "missing_newline", restrict: "1", profile: "trimmed", want: "none"},
				{name: "user_owned", restrict: "1", profile: "local", want: "none"},
				{name: "stale", restrict: "1", profile: "match", src: "true", want: "none", stale: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fs, write := sandboxTestFS(t)
					if tc.restrict != "" {
						write(filepath.Join(fs.proc, "sys/kernel/apparmor_restrict_unprivileged_userns"), tc.restrict)
					}
					write(filepath.Join(fs.proc, "sys/kernel/unprivileged_userns_clone"), tc.clone)
					src, copyPath := systemTrue, systemTrue
					if tc.src != "" {
						src = filepath.Join(t.TempDir(), tc.src)
						write(src, "abc")
					}
					if tc.profile == "local" {
						copyPath = filepath.Join(fs.profiles, "true")
						if err := copyFilePreserve(systemTrue, copyPath); err != nil {
							t.Fatal(err)
						}
					}
					fs.copyDir = func(string) string { return filepath.Dir(copyPath) }
					if tc.profile != "" {
						body := sandboxProfileText(agent, copyPath)
						switch tc.profile {
						case "edited":
							body = "x" + body[1:]
						case "trimmed":
							body = body[:len(body)-1]
						}
						write(filepath.Join(fs.profiles, "kite-"+agent), body)
					}
					got := fs.detectSandboxSupport(agent, src)
					fingerprint, _, _ := strings.Cut(got.fingerprint, ":")
					if fingerprint != tc.want || got.stale != tc.stale {
						t.Fatalf("detection=%+v want=%q stale=%t", got, tc.want, tc.stale)
					}
				})
			}
		})
	}
	t.Run("templates", func(t *testing.T) {
		fs, write := sandboxTestFS(t)
		write(filepath.Join(fs.proc, "sys/kernel/apparmor_restrict_unprivileged_userns"), "1")
		src := filepath.Join(t.TempDir(), "agy")
		write(src, "abc")
		cfg := &Config{AgentBins: map[string]AgentSpec{agent: {Bin: src}}}
		prior := sandboxTemplateLink.Swap(&RelayLink{cfg: cfg})
		defer sandboxTemplateLink.Store(prior)
		args := map[string]string{"agent": agent}
		enable, _ := adminTemplateByName("sandbox_userns_enable")
		disable, _ := adminTemplateByName("sandbox_userns_disable")
		const wantEnable = "6d68a005740de575b678dcaad3066b1e9b6f1fb6cc67731b85b6b02057aaa933"
		const wantDisable = "f782c51ee5deb63aa9b934178a4659901d9b18f5ad1e8013cc1fbf6e1b051447"
		for _, tc := range []struct {
			template adminTemplate
			script   string
			timeout  time.Duration
		}{{enable, wantEnable, 120 * time.Second}, {disable, wantDisable, 30 * time.Second}} {
			if fmt.Sprintf("%x", sha256.Sum256([]byte(tc.template.script))) != tc.script || tc.template.timeout != tc.timeout ||
				tc.template.noPasswordTrial || !slices.Equal(tc.template.platforms, []string{"linux"}) {
				t.Fatalf("unexpected registration for %s", tc.template.name)
			}
		}
		if runtime.GOOS != "linux" {
			return
		}
		const profile = "abi <abi/4.0>,\ninclude <tunables/global>\n\nprofile kite-antigravity /usr/local/lib/kite/sandbox/antigravity/agy flags=(unconfined) {\n  userns,\n  include if exists <local/kite-antigravity>\n}\n"
		got, err := enable.derive(args)
		want := []string{agent, src, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", "agy", profile}
		if err != nil || validateAdminPositional(got, false) != nil || !slices.Equal(got.positional, want) ||
			!slices.Equal(enable.params[0].values(), []string{agent}) {
			t.Fatalf("enable parameters: %+v, %v", got, err)
		}
		if got, err := disable.derive(args); err != nil || !slices.Equal(got.positional, []string{agent}) {
			t.Fatalf("disable parameters: %+v, %v", got, err)
		}
		for _, name := range []string{"has space", "bad'agy", "bad\u0024(agy"} {
			bin := filepath.Join(filepath.Dir(src), name)
			write(bin, "abc")
			cfg.AgentBins[agent] = AgentSpec{Bin: bin}
			if _, err := enable.derive(args); adminTemplateReason(err) != "src_rejected" ||
				fs.detectSandboxSupport(agent, bin).sandboxState(true) != nil {
				t.Fatalf("source %q accepted: %v", bin, err)
			}
		}
		cfg.AgentBins[agent] = AgentSpec{Bin: filepath.Join(filepath.Dir(src), "missing")}
		if got := enable.params[0].values(); len(got) != 0 {
			t.Fatalf("uninstalled agent available: %v", got)
		}
	})
}
