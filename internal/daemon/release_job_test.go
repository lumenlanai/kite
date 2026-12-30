//go:build linux

package daemon

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"

	"github.com/gorilla/websocket"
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

// 登记文件坏着不建任务目录；改好后，同一次连接的 hello 就声明能力。
func testReleaseRegistryOnReconnect(t *testing.T) {
	conf := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(conf, "daemon.env"))
	file := filepath.Join(conf, releaseEntriesFile)
	_ = os.WriteFile(file, []byte("{"), 0o600) // 写不成时下面的断言会红
	caps := make(chan []string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var frame wire.Frame
		var hello wire.Hello
		if ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
			defer ws.Close()
			_ = ws.ReadJSON(&frame)
			_ = frame.Decode(&hello) // 读不到时 caps 为空
			caps <- hello.Caps
		}
	}))
	defer server.Close()
	link := NewRelayLink(t.Context(), &Config{MachineID: "m", RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"), Workspace: t.TempDir(), ReleaseCheckoutRoot: conf, Heartbeat: time.Second}, zap.NewNop())
	if _, err := os.Stat(filepath.Join(conf, releaseJobsDirName)); link.jobs == nil || !os.IsNotExist(err) {
		t.Fatalf("bad registry: manager=%v jobs dir err=%v", link.jobs, err)
	}
	_ = os.WriteFile(file, []byte(fmt.Sprintf(`{"kite":%q}`, filepath.Join(conf, "release.sh"))), 0o600)
	_ = link.ConnectOnce(t.Context())
	if got := <-caps; !slices.Contains(got, wire.CapReleaseJobV1) {
		t.Fatalf("hello caps = %v", got)
	}
}

// 入口从登记里删掉后：同号仍答得出；重启接回的任务按记下的工作树继续互斥。
func testReleaseJobOutlivesEntry(t *testing.T, m *releaseJobManager, req wire.JobStart) {
	entries := m.registered()
	m.setEntries(nil)
	if st := m.Start(req); st.State != wire.JobStateRunning {
		t.Fatalf("lookup without entries: %+v", st)
	}
	again := newReleaseJobManager(m.root, nil, m.checkoutRoot, nil, &recordingReleaseJobLauncher{}, nil)
	t.Cleanup(again.Close)
	again.Resume()
	again.setEntries(entries)
	req.JobID = "rj_second"
	if st := again.Start(req); st.RejectCode != wire.JobRejectBusy {
		t.Fatalf("same tree after restart: %+v", st)
	}
}

func TestReleaseJobStartVerifiesCheckout(t *testing.T) {
	t.Run("registry_on_reconnect", testReleaseRegistryOnReconnect)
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
			const oldBody = "#!/bin/sh\n# 旧提交\nexit 0\n"
			const rcBody = "#!/bin/sh\n# 候选提交\nexit 0\n"
			checkout, work, entry, oldHead, git := releaseJobTestRepo(t, oldBody)
			writeEntry := func(body string) {
				t.Helper()
				if err := os.WriteFile(entry, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeEntry(rcBody)
			git(work, "commit", "-am", "RC entry")
			rcHead := git(work, "rev-parse", "HEAD")
			const version, rc = "v1.2.3", "v1.2.3-rc1"
			tagHead := rcHead
			if tc.name == "rc_mismatch" {
				tagHead = oldHead
			}
			git(work, "tag", rc, tagHead)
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
			req := wire.JobStart{JobID: "rj_checkout", Entry: "kite", Mode: wire.JobModeRehearse,
				Version: version, RC: rc, SourceCommit: rcHead, ScriptSHA256: digest}
			status := manager.Start(req)
			if tc.name == "registered_in_file" {
				defer testReleaseJobOutlivesEntry(t, manager, req)
			}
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
	t.Run("finished_entry_released_before_poll", testReleaseJobReleasesFinishedEntryBeforePoll)
	t.Run("rollback_tag_fetched_when_head_matches", func(t *testing.T) {
		const oldBody = "#!/bin/sh\n# 旧提交\nexit 0\n"
		checkout, work, entry, head, git := releaseJobTestRepo(t, oldBody)
		git(work, "tag", "v1.2.2", head)
		git(work, "push", "origin", "main", "refs/tags/v1.2.2")
		git(work, "tag", "-d", "v1.2.2")
		launcher := &recordingReleaseJobLauncher{}
		manager := newReleaseJobManager(filepath.Join(checkout, "jobs"), map[string]string{"kite": entry}, work, nil, launcher, nil)
		t.Cleanup(manager.Close)
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(oldBody)))
		req := wire.JobStart{JobID: "rj_rollback_tag", Entry: "kite", Mode: wire.JobModeRollback,
			Version: "v1.2.3", To: "v1.2.2", SourceCommit: head, ScriptSHA256: digest}
		status := manager.Start(req)
		if status.State != wire.JobStateRunning || len(launcher.calls) != 1 {
			t.Fatalf("expected the rollback job to start at the current commit, status=%+v launches=%+v", status, launcher.calls)
		}
		if got := strings.TrimSpace(git(work, "rev-parse", "--verify", "refs/tags/v1.2.2^{commit}")); got != head {
			t.Fatalf("rollback tag = %q, want %s", got, head)
		}
	})
	t.Run("rollback_tag_missing_on_origin", func(t *testing.T) {
		const oldBody = "#!/bin/sh\n# 旧提交\nexit 0\n"
		checkout, work, entry, head, _ := releaseJobTestRepo(t, oldBody)
		launcher := &recordingReleaseJobLauncher{}
		manager := newReleaseJobManager(filepath.Join(checkout, "jobs"), map[string]string{"kite": entry}, work, nil, launcher, nil)
		t.Cleanup(manager.Close)
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(oldBody)))
		req := wire.JobStart{JobID: "rj_rollback_missing", Entry: "kite", Mode: wire.JobModeRollback,
			Version: "v1.2.3", To: "v1.2.2", SourceCommit: head, ScriptSHA256: digest}
		status := manager.Start(req)
		if status.State != wire.JobStateRejected || status.RejectCode != wire.JobRejectRollbackTagNotFound || len(launcher.calls) != 0 {
			t.Fatalf("expected %q and no launch, status=%+v launches=%+v", wire.JobRejectRollbackTagNotFound, status, launcher.calls)
		}
	})
}

func releaseJobTestRepo(t *testing.T, body string) (checkout, work, entry, head string, git func(string, ...string) string) {
	t.Helper()
	root := t.TempDir()
	checkout, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	origin, work := filepath.Join(checkout, "origin.git"), filepath.Join(checkout, "work")
	git = func(dir string, args ...string) string {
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
	entry = filepath.Join(work, "release.sh")
	if err := os.WriteFile(entry, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "release.sh")
	git(work, "commit", "-m", "entry")
	git(work, "remote", "add", "origin", origin)
	return checkout, work, entry, git(work, "rev-parse", "HEAD"), git
}

// A finished probe is released to the next start at once, even before the job
// watcher has ticked; a job that is still running still blocks the tree.
func testReleaseJobReleasesFinishedEntryBeforePoll(t *testing.T) {
	const body = "#!/bin/sh\nexit 0\n"
	checkout, work, entry, head, _ := releaseJobTestRepo(t, body)
	launcher := &recordingReleaseJobLauncher{}
	manager := newReleaseJobManager(filepath.Join(checkout, "jobs"), map[string]string{"kite": entry}, work, nil, launcher, nil)
	t.Cleanup(manager.Close)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	base := wire.JobStart{Entry: "kite", SourceCommit: head, ScriptSHA256: digest, Version: "v1.0.0"}
	probe, first, second := base, base, base
	probe.JobID, probe.Mode = "flow_probe_one", wire.JobModeProbe
	first.JobID, first.Mode = "flow_first", wire.JobModeDeploy
	second.JobID, second.Mode = "flow_second", wire.JobModeDeploy
	if st := manager.Start(probe); st.State != wire.JobStateRunning || len(launcher.calls) != 1 {
		t.Fatalf("probe start = %+v, launches = %d", st, len(launcher.calls))
	}
	manager.mu.Lock()
	tree := manager.running[probe.JobID]
	manager.mu.Unlock()
	if manager.acquireTree(probe.JobID, tree) {
		t.Fatal("an occupied job id must not be acquired again")
	}
	if st := manager.Start(first); st.RejectCode != wire.JobRejectBusy {
		t.Fatalf("running probe should block the entry: %+v", st)
	}
	// The script has ended and left its exit code, but the watcher has not ticked yet.
	if err := os.WriteFile(filepath.Join(manager.root, probe.JobID, releaseJobExitFile), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := manager.Start(first); st.State != wire.JobStateRunning || len(launcher.calls) != 2 {
		t.Fatalf("formal start after finished probe = %+v, launches = %d", st, len(launcher.calls))
	}
	if got := manager.Running(); !slices.Equal(got, []string{first.JobID}) {
		t.Fatalf("running after probe release = %v", got)
	}
	if st := manager.Start(second); st.RejectCode != wire.JobRejectBusy {
		t.Fatalf("running formal job should still block the entry: %+v", st)
	}
}
