package relay

import (
	"context"
	"encoding/json"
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
	for _, row := range []struct{ scope, owner, want string }{
		{"kite:mcp.operate", "userA", wire.RemoteStatusOK},
		{"kite:mcp.operate", "userB", "machine_denied"},
		{"kite:mcp.read", "userA", "scope_denied"},
	} {
		t.Run("remote "+row.scope+" "+row.owner, func(t *testing.T) {
			a := newTestApp()
			dc := seedOwnedMachine(a, row.owner, "hub-target", "")
			a.crossAuthz.AddDelegation(Delegation{Owner: "userA", ControllerMachine: "hub", TargetMachine: "hub-target"})
			credential := agentCredential{ID: "hub", Owner: "userA", Source: "lumenlanmcp", Scopes: []string{row.scope}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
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
