//go:build !windows

package daemon

import (
	"context"

	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// This gate consumes the actual CLI-created file, never stdout usage or a JSONL
// fixture. The ordinary minimal classifier disables Claude persistence, so only
// that switch is removed here; tools, hooks and user configuration stay disabled.
func TestRealCLIUsageLedger(t *testing.T) {
	requireRealCLI(t)
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			bin, ok := resolveAgentBin(agent)
			if !ok {
				t.Skipf("%s is not installed; DM real CLI gate remains unverified", agent)
			}
			workspace := t.TempDir()
			sid := "dm-real-" + newUUID()
			nativeID, origin := newUUID(), newCodexProcessOrigin(sid)
			marker := "DM_" + strings.ReplaceAll(newUUID(), "-", "")
			vendor := wire.VendorOf(agent)
			argv, ok := remoteAgentArgv(vendor, "Reply exactly "+marker+". Do not use tools or read/write any files.")
			if !ok {
				t.Fatal("product headless argv unavailable")
			}
			argv, ok = minimalRemoteAgentArgv(vendor, argv)
			if !ok {
				t.Fatal("product minimal context unavailable")
			}
			if agent == "claude" {
				argv = slices.DeleteFunc(argv, func(arg string) bool { return arg == "--no-session-persistence" })
				argv = append(argv, "--session-id", nativeID)
			}
			permission, permissionEnv, ok := headlessPermissionArgs(vendor, headlessPermissionReadOnly)
			if !ok {
				t.Fatal("product read-only permission unavailable")
			}
			argv, kind, ok := assembleHeadlessArgv(vendor, argv, headlessArgvParts{permission: permission})
			if !ok {
				t.Fatalf("cannot assemble product %s arguments", kind)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			cmd := agentExecCmd(ctx, bin, argv)
			cmd.Dir = workspace
			setProcGroup(cmd)
			cmd.Cancel = func() error { killProcGroup(cmd); return nil }
			cmd.WaitDelay = 2 * time.Second
			cmd.Env = append(cmd.Env, permissionEnv...)
			if agent == "codex" {
				cmd.Env = codexProcessEnvironment(cmd.Env, origin)
			}
			started := time.Now()
			output, err := cmd.CombinedOutput() // Exactly one model call; no retry or resume.
			if err != nil {
				t.Fatalf("%s minimal invocation failed: %v", agent, err)
			}
			if !strings.Contains(string(output), marker) {
				t.Fatal("real invocation did not return this call's unique marker")
			}

			var path string
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if agent == "claude" {
					path, _ = locateClaudeTranscript(workspace, nativeID)
				} else {
					path = codexRolloutPathForOrigin(started, workspace, origin)
					if path != "" {
						nativeID = codexRolloutIDFromFilename(path)
					}
				}
				if path != "" {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if path == "" || nativeID == "" {
				t.Fatal("successful CLI did not create its own identifiable native record")
			}

			l := newDMTestLink(t)
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(filepath.Dir(l.eventOutboxPath), "daemon.env"))
			sup := NewProcSupervisor(ctx, l.cfg, l.emit, nil, zap.NewNop())
			l.sup = sup
			sup.SetCriticalEmitter(l.emitCritical)
			l.dmUsage.summaryCap.Store(true)
			var drain func()
			source := "claude.transcript"
			if agent == "claude" {
				tail := &claudeTodoTailer{sup: sup, sessionID: sid, workspace: workspace, transcript: nativeID, nativeTail: nativeTail{path: path}}
				drain = tail.drainUsageLedger
			} else {
				source = "codex.rollout"
				tail := &codexPanelTailer{sup: sup, sessionID: sid, workspace: workspace, nativeUsageID: nativeID, root: path, nativeTail: nativeTail{path: path}}
				drain = tail.drainUsageLedger
			}
			var report wire.SessionUsageReport
			deadline = time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				drain() // Production tail -> native_usage parser -> emitNativeUsageCursor -> ledger.
				l.dmUsage.mu.Lock()
				if record := l.dmUsage.disk.Records[nativeID]; record != nil {
					report = record.Report
				}
				l.dmUsage.mu.Unlock()
				if report.Tokens.Input > 0 && report.Tokens.Output > 0 {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if report.SessionID != sid || report.NativeSessionID != nativeID || report.Source != source || report.Tokens.Input <= 0 || report.Tokens.Output <= 0 {
				t.Fatalf("native record did not reach this session's ledger with positive input/output: %+v", report)
			}
			if l.eventOutbox.Len() != 0 {
				t.Fatal("final summary queued before session end")
			}
			if !sup.emitTerminal(mustDaemonFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid})) {
				t.Fatal("session end did not commit its final batch")
			}
			for i := 0; i < 2; i++ {
				drain() // EOF re-read and writer retries must not queue another final summary.
				l.flushDMUsage(time.Now().Add(time.Duration(i+1) * 30 * time.Second))
			}
			l.eventOutbox.mu.Lock()
			entries := append([]eventOutboxEntry(nil), l.eventOutbox.disk.Entries...)
			l.eventOutbox.mu.Unlock()
			if len(entries) != 2 || entries[0].Frame.Type != wire.TypeSessionUsageSummary || entries[1].Frame.Type != wire.TypeSessionDone {
				t.Fatalf("expected exactly one summary followed by one done, got %d entries", len(entries))
			}
			var final wire.SessionUsageReport
			if err := entries[0].Frame.Decode(&final); err != nil {
				t.Fatal(err)
			}
			if !final.Final || final.Mode != "absolute" || final.SessionID != sid || final.NativeSessionID != nativeID || final.Source != source || final.Tokens != report.Tokens || entries[0].Frame.SessionSeq+1 != entries[1].Frame.SessionSeq {
				t.Fatalf("final summary lost native usage or ordering: %+v", final)
			}
			disk, err := readUsageLedger(l.dmUsage.path)
			if err != nil {
				t.Fatal(err)
			}
			record := disk.Records[nativeID]
			if record == nil || !record.Report.Final || record.Report.Tokens != report.Tokens || record.Cursor == nil || record.Cursor.PathHash != usagePathHash(path) || record.Cursor.Offset <= 0 {
				t.Fatal("native usage and its actual record cursor were not durably checkpointed")
			}
			t.Logf("%s native=%s record=%s input=%d output=%d finalSummaries=1", agent, nativeID, path, final.Tokens.Input, final.Tokens.Output)
		})
	}
}
