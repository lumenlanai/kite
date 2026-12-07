//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// Starts only new isolated PTYs; never submits model input or resumes an existing session.
func TestRealCLIMemberPromptDraftProtection(t *testing.T) {
	requireRealCLI(t)
	// The host agent exports NO_COLOR=1; normal colored TUI layouts must be
	// tested without that harness-only setting. No-color refusal has its own unit case.
	previous, present := os.LookupEnv("NO_COLOR")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("NO_COLOR", previous)
		} else {
			_ = os.Unsetenv("NO_COLOR")
		}
	})
	for _, vendor := range []string{"claude-code", "codex"} {
		t.Run(vendor, func(t *testing.T) {
			name := vendor
			if name == "claude-code" {
				name = "claude"
			}
			bin, ok := resolveAgentBin(name)
			if !ok {
				t.Skip("vendor not installed")
			}
			sup := NewProcSupervisor(context.Background(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
			spec := ttySpecFor(vendor)
			var err error
			// Codex 0.159 stops a fresh directory on its "Trust this folder?" prompt, and Codex has no
			// menu detector to answer it here. Use the repository working tree (already trusted), as the
			// other real Codex gates do, instead of writing a trust entry into ~/.codex/config.toml.
			ws := t.TempDir()
			if vendor == "codex" {
				if ws, err = os.Getwd(); err != nil {
					t.Fatal(err)
				}
			}
			sess, err := startPTYSession(sup, "s-ad-input-only", spec, bin, spec.startupArgs, ws, nil, 120, 40)
			if err != nil {
				t.Fatal(err)
			}
			ps := sess.(*ptySession)
			t.Cleanup(func() { _ = ps.Close() })
			go ps.Run()
			deadline := time.Now().Add(20 * time.Second)
			trusted := false
			var raw []byte
			for time.Now().Before(deadline) {
				raw, _, _, _ = ps.Snapshot()
				if deliveryTestScreen(vendor, raw) == "ready" {
					break
				}
				if !trusted && spec.menuDetect != nil {
					if menu, found := spec.menuDetect(raw); found && strings.Contains(strings.ToLower(menu.prompt), "trust") {
						if err := ps.WriteInput([]byte("\r")); err != nil {
							t.Fatal(err)
						}
						trusted = true
					}
				}
				time.Sleep(200 * time.Millisecond)
			}
			if got := deliveryTestScreen(vendor, raw); got != "ready" {
				// Keep the last non-blank rows: a classic-renderer prompt can sit far above the bottom.
				var lines []string
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.TrimSpace(stripANSI([]byte(line))) != "" {
						lines = append(lines, line)
					}
				}
				if len(lines) > 12 {
					lines = lines[len(lines)-12:]
				}
				t.Fatalf("empty native prompt not recognized (%s), tail=%q", got, strings.Join(lines, "\n"))
			}
			if err := ps.WriteInput([]byte("ad-unsubmitted-draft")); err != nil {
				t.Fatal(err)
			}
			echoDeadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(echoDeadline) {
				raw, _, _, _ = ps.Snapshot()
				if strings.Contains(string(raw), "ad-unsubmitted-draft") {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !strings.Contains(string(raw), "ad-unsubmitted-draft") {
				t.Fatal("native input has not echoed the draft; cannot verify")
			}
			// 回显先到、底栏后画（Codex 0.166 实测）：重绘到一半的那一帧认不出输入框，等它画完再判。
			got := deliveryTestScreen(vendor, raw)
			for settle := time.Now().Add(5 * time.Second); got != "draft" && time.Now().Before(settle); {
				time.Sleep(100 * time.Millisecond)
				raw, _, _, _ = ps.Snapshot()
				got = deliveryTestScreen(vendor, raw)
			}
			if got != "draft" {
				t.Fatalf("native draft not protected: %s, screen=%q", got, string(raw))
			}
			t.Log("native empty input and unsent draft verified; no model turn submitted")
		})
	}
}

// Opt-in, two tiny real model turns per vendor. Uses the product supervisor and
// official completion hooks; an identity gate is a failure, never auto-approved.
func TestRealCLIMemberCompletionAndNotice(t *testing.T) {
	requireRealCLI(t)
	if os.Getenv("KITE_REAL_CLI_FLAG_REFUSAL") == "1" {
		t.Run("flag_refusal", func(t *testing.T) {
			const vendor = "claude-code"
			const probeArg = "--kite-probe-unknown"
			if _, found := resolveAgentBin("claude"); !found {
				t.Fatal("Claude Code is required for the startup refusal check")
			}
			base, _ := rowFor(vendor)
			row := base
			row.tty.startupArgs = append(slices.Clone(row.tty.startupArgs), probeArg)
			row.flagGates = append(slices.Clone(row.flagGates), flagGate{
				arg: probeArg, unapplied: "probe", refused: []*regexp.Regexp{unknownClaudeFlag},
			})
			agentRows[vendor] = row
			t.Cleanup(func() { agentRows[vendor] = base })
			t.Setenv("KITE_DAEMON_FLAG_REFUSAL_RETRY", "1")
			t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
			t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
			t.Setenv("ANTHROPIC_API_KEY", modelStopLocalAPIKey)
			t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:9")
			t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
			t.Setenv("DISABLE_AUTOUPDATER", "1")

			r := startRealDeliveryRigWith(t, vendor, nil, func(r *realDeliveryRig) {
				root := t.TempDir()
				modelStopWriteClaudeConfig(t, root, r.ws)
				t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
			})
			r.mu.Lock()
			defer r.mu.Unlock()
			want := wire.UnappliedDetail{Code: "probe", Reason: "unknown_option"}
			if len(r.unapplied) != 1 || r.unapplied[0].SessionID != r.sid || !slices.Contains(r.unapplied[0].UnappliedDetails, want) {
				t.Fatalf("unexpected late startup option notice: %+v", r.unapplied)
			}
			if r.ps.replacement.Load() == nil || strings.Contains(stripANSI(r.raw()), probeArg) {
				t.Fatal("startup retry must replace the PTY and erase the refused argument")
			}
		})
		return
	}
	if os.Getenv("KITE_REAL_MEMBER_COMPLETION") == "" {
		t.Skip("set KITE_REAL_MEMBER_COMPLETION=1 for real model completion/notice sample")
	}
	previous, present := os.LookupEnv("NO_COLOR")
	_ = os.Unsetenv("NO_COLOR")
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("NO_COLOR", previous)
		} else {
			_ = os.Unsetenv("NO_COLOR")
		}
	})
	daemonBin := realCLIDaemonBin(context.Background(), t, t.TempDir()) // ubuntu 只执行、不编译
	for _, vendor := range []string{"claude-code", "codex"} {
		t.Run(vendor, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			outcomes := make(chan wire.Frame, 32)
			sup := NewProcSupervisor(ctx, &Config{Workspace: t.TempDir(), ClaudeBin: "claude"}, func(f wire.Frame) {
				if f.Type == wire.TypeTurnDone || f.Type == wire.TypeSessionBlocked {
					select {
					case outcomes <- f:
					default:
					}
				}
			}, nil, zap.NewNop())
			sup.daemonBin = daemonBin
			agent := vendor
			if vendor == "claude-code" {
				agent = "claude"
			}
			sid, err := sup.StartAgent(wire.SessionStart{Agent: agent, Cols: 120, Rows: 40})
			if err != nil {
				t.Fatal(err)
			}
			ps, _ := sup.reviewInjectTarget(sid)
			if ps == nil {
				t.Fatal("no native PTY")
			}
			t.Cleanup(func() { _ = ps.Close() })
			deadline := time.Now().Add(25 * time.Second)
			trusted := false
			for time.Now().Before(deadline) {
				raw, _, _, _ := ps.Snapshot()
				if deliveryTestScreen(vendor, raw) == "ready" {
					break
				}
				spec := ttySpecFor(vendor)
				if !trusted && spec.menuDetect != nil {
					if menu, found := spec.menuDetect(raw); found && strings.Contains(strings.ToLower(menu.prompt), "trust") {
						_ = ps.WriteInput([]byte("\r"))
						trusted = true
					}
				}
				time.Sleep(200 * time.Millisecond)
			}
			raw, _, _, _ := ps.Snapshot()
			if deliveryTestScreen(vendor, raw) != "ready" {
				t.Fatal("native prompt unavailable; model sample not run")
			}
			// The first painted prompt can precede the native TUI input handler. Let
			// startup settle; the feature under test is the notice after a real completion.
			time.Sleep(time.Second)
			if err := sup.Prompt(wire.SessionPrompt{SessionID: sid, Text: "Reply exactly AD_READY. Do not use tools, read files, or change anything."}); err != nil {
				t.Fatal(err)
			}
			awaitDone := func() {
				until := time.Now().Add(90 * time.Second)
				for time.Now().Before(until) {
					select {
					case f := <-outcomes:
						if f.Type == wire.TypeTurnDone {
							var d wire.TurnDone
							_ = f.Decode(&d)
							if d.Code == "completed" {
								return
							}
						}
					default:
					}
					raw, _, _, _ := ps.Snapshot()
					if strings.Contains(strings.ToLower(string(raw)), "identity verification") {
						t.Fatal("vendor Identity verification blocks real completion; not bypassed")
					}
					time.Sleep(200 * time.Millisecond)
				}
				raw, _, _, _ := ps.Snapshot()
				lines := splitVisibleLines(raw)
				var screen strings.Builder
				for _, line := range lines {
					screen.WriteString(line.text)
					screen.WriteByte('\n')
				}
				t.Logf("isolated sample final screen: %s", screen.String())
				t.Fatal("no official completed outcome within 90s; real completion unverified")
			}
			awaitDone()
			started := time.Now()
			// 与生产同一形态：relay 先盖好这一轮的标记（Generation）再派；不带标记 daemon 只回「可写」握手、不写字节。
			status := "busy"
			for time.Since(started) < 10*time.Second {
				status = sup.injectMemberNotice(wire.MemberNotice{SessionID: sid, NoticeID: "native-ad-1", Generation: "g-native-ad-1", Text: "Controlled member event sample: reply exactly AD_ACK. Do not use tools or change files."}, nil)
				if status == "injected" {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			if status != "injected" {
				t.Fatalf("completed empty prompt did not admit notice: %s", status)
			}
			t.Logf("real native completion admitted member notice after %s", time.Since(started))
			awaitDone()
		})
	}
}
