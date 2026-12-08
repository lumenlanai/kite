package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// C17-c：工具面不再递出裸命令，远程命令也不许停 / 重启云鸢接入程序（11-09 事故的两头都钉住）。
func TestAgentToolsDoNotOfferDaemonRestartCommand(t *testing.T) {
	read := agentCredential{Scopes: []string{"kite:mcp.read"}}
	operate := agentCredential{Scopes: []string{"kite:mcp.operate"}}
	if agentToolAllowed(read, "kite_run_remote_shell") || !agentToolAllowed(operate, "kite_run_remote_shell") || agentToolAllowed(operate, "kite_request_secret") {
		t.Fatal("hub scope widened existing operation gates")
	}
	for _, row := range []struct {
		name, credentialScope, owner, want string
		scope                              MachineScope
	}{
		{"explicit grant", "kite:mcp.operate", "userA", wire.RemoteStatusOK, MachineScope{Agents: []string{"claude", wire.ScopeAgentShell}}},
		{"empty scope", "kite:mcp.operate", "userA", "agent_shell_not_allowed", MachineScope{}},
		{"legacy shell", "kite:mcp.operate", "userA", "agent_shell_not_allowed", MachineScope{Agents: []string{"shell"}}},
		{"foreign machine", "kite:mcp.operate", "userB", "machine_denied", MachineScope{}},
		{"read-only credential", "kite:mcp.read", "userA", "scope_denied", MachineScope{}},
	} {
		t.Run("remote "+row.name, func(t *testing.T) {
			a := newTestApp()
			dc := seedOwnedMachineScoped(a, row.owner, "hub-target", row.scope)
			a.crossAuthz.AddDelegation(Delegation{Owner: "userA", ControllerMachine: "hub", TargetMachine: "hub-target"})
			credential := agentCredential{ID: "hub", Owner: "userA", Source: "lumenlanmcp", Scopes: []string{row.credentialScope}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if row.want == wire.RemoteStatusOK || row.want == "agent_shell_not_allowed" {
				origin := seedOwnedMachineScoped(a, "userA", "daemon-origin", MachineScope{})
				a.crossAuthz.AddDelegation(Delegation{Owner: "userA", ControllerMachine: "daemon-origin", TargetMachine: "hub-target"})
				a.handleRemoteExecRequest("daemon-origin", mustFrame(t, wire.TypeRemoteExecRequest, wire.RemoteExecRequest{
					ReqID: "scope-test", TargetMachineID: "hub-target", Command: "uname -sr",
				}))
				frames := collectDaemonFrames(dc)
				forwarded := slices.ContainsFunc(frames, func(f wire.Frame) bool { return f.Type == wire.TypeRemoteExecRequest })
				if row.want == wire.RemoteStatusOK {
					if !forwarded {
						t.Fatal("daemon command did not reach target")
					}
					a.handleRemoteResponse("hub-target", mustFrame(t, wire.TypeRemoteExecResponse,
						wire.RemoteExecResponse{ReqID: "scope-test", Status: wire.RemoteStatusOK}))
				} else {
					select {
					case message := <-origin.send:
						var got wire.RemoteExecResponse
						if message.json.Type != wire.TypeRemoteExecResponse || message.json.Decode(&got) != nil ||
							got.Status != wire.RemoteStatusDenied || got.Error != row.want {
							t.Fatalf("daemon denial: %+v", got)
						}
					default:
						t.Fatal("missing daemon denial")
					}
					if forwarded {
						t.Fatal("denied daemon command was forwarded")
					}
				}
			}
			forwarded := make(chan wire.RemoteExecRequest, 1)
			go func() {
				select {
				case message := <-dc.send:
					var req wire.RemoteExecRequest
					if message.json.Type == wire.TypeRemoteExecRequest && message.json.Decode(&req) == nil {
						forwarded <- req
						frame, _ := wire.NewFrame(wire.TypeRemoteExecResponse, wire.RemoteExecResponse{ReqID: req.ReqID, Status: wire.RemoteStatusOK, Stdout: "hub-forwarded"})
						a.handleRemoteResponse("hub-target", frame)
					}
				case <-ctx.Done():
				}
			}()
			out, err := a.agentToolCall(ctx, credential, "kite_run_remote_shell", json.RawMessage(`{"machineId":"hub-target","command":"uname -sr"}`))
			if row.want == "agent_shell_not_allowed" {
				result, _ := out.(map[string]any)
				if err != nil || result["status"] != wire.RemoteStatusDenied || result["error"] != row.want || len(forwarded) != 0 || len(dc.send) != 0 {
					t.Fatalf("hub shell denial: out=%v err=%v forwarded=%d", out, err, len(forwarded))
				}
				return
			}
			if row.want != wire.RemoteStatusOK {
				if err == nil || err.Error() != row.want || len(forwarded) != 0 {
					t.Fatalf("hub denial %s: out=%v err=%v forwarded=%d", row.want, out, err, len(forwarded))
				}
				return
			}
			if err != nil || out.(map[string]any)["status"] != wire.RemoteStatusOK || out.(map[string]any)["stdout"] != "hub-forwarded" || len(forwarded) != 1 {
				t.Fatalf("hub command not forwarded: out=%v err=%v forwarded=%d", out, err, len(forwarded))
			}
			if req := <-forwarded; req.TargetMachineID != "hub-target" || req.Command != "uname -sr" || req.OriginMachineID != "hub" {
				t.Fatalf("wrong hub forwarding: %+v", req)
			}
		})
	}

	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	raw, _ := json.Marshal(map[string]any{"machineId": "m1", "mode": "now"})
	out, err := a.workbenchToolCall(context.Background(), "userA", "user", nil, sessiontools.PreviewMachineRestart, raw)
	if err != nil {
		t.Fatalf("preview_machine_restart: %v", err)
	}
	preview := out.(map[string]any)
	if _, present := preview["manualSteps"]; present {
		t.Fatal("预览还在递出裸命令 manualSteps")
	}
	if preview["manualRequired"] != true {
		t.Fatalf("manual 模式应回 manualRequired=true: %+v", preview)
	}
	if reason, _ := preview["reason"].(string); reason == "" || strings.Contains(reason, " ") {
		t.Fatalf("manual 原因应是码: %q", reason)
	}
	control := []string{
		"systemctl --user restart kite-daemon",
		"sudo systemctl stop kite-daemon.service",
		"systemctl kill kite-launcher",
		"launchctl kickstart -k gui/501/com.lumenlan.kite.daemon",
		"launchctl bootout gui/501/com.lumenlan.kite",
		"pkill -f kite-daemon",
		"kill -9 $(pgrep -f kite-daemon)",
		"taskkill /F /IM kite-daemon.exe",
	}
	for _, cmd := range control {
		if !isDaemonControlCommand(cmd, nil) {
			t.Fatalf("控制命令没被识别：%q", cmd)
		}
		var status, errMsg string
		a.dispatchRemoteWrite(remoteWriteReq{
			reqID: "req-daemon-guard", originMachine: "m1", target: "m1", claimedActor: "userA",
			action: wire.RemoteActionExec, command: cmd, auditKind: AuditRemoteExec, deniedOp: "remote.exec",
			reply: func(s, e string) { status, errMsg = s, e },
		})
		if status != wire.RemoteStatusDenied || errMsg != "daemon_control_refused" {
			t.Fatalf("%q: reply = %q / %q", cmd, status, errMsg)
		}
	}
	for _, cmd := range []string{"systemctl status kite-daemon", "journalctl -u kite-daemon --no-pager", "systemctl --user status kite-daemon"} {
		if isDaemonControlCommand(cmd, nil) {
			t.Fatalf("只读排查被误伤：%q", cmd)
		}
	}
	found := false
	for _, row := range a.audit.Query(AuditQuery{Kind: AuditRemoteExec, Result: "denied", MaxRows: 100}) {
		found = found || strings.Contains(row.Detail, "daemon_control_refused")
	}
	if !found {
		t.Fatal("拒绝没有写审计")
	}
}
