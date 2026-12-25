//go:build linux

package daemon

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

type recordingReleaseJobLauncher struct {
	calls []releaseJobLaunch
}

func (l *recordingReleaseJobLauncher) Launch(spec releaseJobLaunch) error {
	l.calls = append(l.calls, spec)
	return nil
}

func (*recordingReleaseJobLauncher) State(string) releaseUnitState { return unitActive }
func (*recordingReleaseJobLauncher) Stop(string) error             { return nil }

func TestReleaseJobStartVerifiesCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, wantReject string
		wantSwitch       bool
		registry         os.FileMode // 非 0：入口经本机登记文件生效，值是文件权限
	}{
		{name: "matching_digest", wantSwitch: true},
		{name: "digest_mismatch", wantReject: wire.JobRejectDigest, wantSwitch: true},
		{name: "dirty_checkout", wantReject: wire.JobRejectCheckoutDirty},
		{name: "rc_mismatch", wantReject: wire.JobRejectRCMismatch},
		{name: "registered_in_file", wantSwitch: true, registry: 0o600},
		{name: "file_digest_mismatch", wantReject: wire.JobRejectDigest, wantSwitch: true, registry: 0o600},
		{name: "file_readable_by_others", wantReject: wire.JobRejectUnsupported, registry: 0o644},
		{name: "file_entry_outside_root", wantReject: wire.JobRejectUnsupported, registry: 0o600},
		{name: "file_is_symlink", wantReject: wire.JobRejectUnsupported, registry: 0o600},
		{name: "environment_wins", wantSwitch: true, registry: 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			checkout, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			origin, work := filepath.Join(checkout, "origin.git"), filepath.Join(checkout, "work")
			git := func(dir string, args ...string) string {
				t.Helper()
				out, err := syncGit(t.Context(), dir, true, args...)
				if err != nil {
					t.Fatalf("git %v: %v (%s)", args, err, out)
				}
				return out
			}
			git(checkout, "init", "--bare", "--initial-branch=main", origin)
			git(checkout, "init", "--initial-branch=main", work)
			git(work, "config", "user.name", "Release Test")
			git(work, "config", "user.email", "release-test@example.invalid")
			git(work, "config", "commit.gpgsign", "false")
			entry := filepath.Join(work, "release.sh")
			writeEntry := func(body string) {
				t.Helper()
				if err := os.WriteFile(entry, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			const oldBody = "#!/bin/sh\n# 旧提交\nexit 0\n"
			const rcBody = "#!/bin/sh\n# 候选提交\nexit 0\n"
			writeEntry(oldBody)
			git(work, "add", "release.sh")
			git(work, "commit", "-m", "old entry")
			oldHead := git(work, "rev-parse", "HEAD")
			writeEntry(rcBody)
			git(work, "commit", "-am", "RC entry")
			rcHead := git(work, "rev-parse", "HEAD")
			const version, rc = "v1.2.3", "v1.2.3-rc1"
			tagHead := rcHead
			if tc.name == "rc_mismatch" {
				tagHead = oldHead
			}
			git(work, "tag", rc, tagHead)
			git(work, "remote", "add", "origin", origin)
			git(work, "push", "origin", "main", "refs/tags/"+rc)
			git(work, "checkout", "--detach", oldHead)
			if tc.name == "dirty_checkout" {
				writeEntry("#!/bin/sh\n# 本地改动\nexit 0\n")
			}

			launcher := &recordingReleaseJobLauncher{}
			manager := newReleaseJobManager(filepath.Join(checkout, "jobs"), map[string]string{"kite": entry}, work, nil, launcher, nil)
			t.Cleanup(manager.Close)
			if tc.registry != 0 {
				conf := t.TempDir()
				t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(conf, "daemon.env"))
				env, listed := map[string]string(nil), entry
				switch tc.name {
				case "file_entry_outside_root":
					listed = filepath.Join(conf, "release.sh")
				case "environment_wins":
					env, listed = map[string]string{"kite": entry}, filepath.Join(work, "missing.sh")
				}
				file := filepath.Join(conf, releaseEntriesFile)
				if tc.name == "file_is_symlink" {
					target := filepath.Join(conf, "target.json")
					if err := os.Symlink(target, file); err != nil {
						t.Fatal(err)
					}
					file = target
				}
				if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"kite":%q}`, listed)), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(file, tc.registry); err != nil {
					t.Fatal(err)
				}
				manager.setEntries(nil)
				link := &RelayLink{cfg: &Config{ReleaseEntries: env, ReleaseCheckoutRoot: work}, jobs: manager, log: zap.NewNop()}
				link.reloadReleaseEntries()
			}
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(rcBody)))
			if strings.HasSuffix(tc.name, "digest_mismatch") {
				digest = fmt.Sprintf("%x", sha256.Sum256([]byte(oldBody)))
			}
			status := manager.Start(wire.JobStart{JobID: "rj_checkout", Entry: "kite", Mode: wire.JobModeRehearse,
				Version: version, RC: rc, SourceCommit: rcHead, ScriptSHA256: digest})
			if tc.wantReject == "" {
				if status.State != wire.JobStateRunning || len(launcher.calls) != 1 || launcher.calls[0].Script != entry {
					t.Fatalf("expected one launch of %s, status=%+v launches=%+v", entry, status, launcher.calls)
				}
			} else if status.State != wire.JobStateRejected || status.RejectCode != tc.wantReject || len(launcher.calls) != 0 {
				t.Fatalf("expected %q and no launch, status=%+v launches=%+v", tc.wantReject, status, launcher.calls)
			}
			wantHead := oldHead
			if tc.wantSwitch {
				wantHead = rcHead
				if s := status.CheckoutSync; s == nil || s.FromCommit != oldHead || s.ToCommit != rcHead || s.RC != rc {
					t.Fatalf("unexpected checkout receipt: %+v", s)
				}
			} else if status.CheckoutSync != nil {
				t.Fatalf("unexpected checkout receipt: %+v", status.CheckoutSync)
			}
			if head := strings.TrimSpace(git(work, "rev-parse", "HEAD")); head != wantHead {
				t.Fatalf("HEAD = %s, want %s", head, wantHead)
			}
		})
	}
}
