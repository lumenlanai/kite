package relay

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// changedScopeAuthn 让定起会话范围（effectiveScope）读到原设置，其后的读取读到改过的设置。
type changedScopeAuthn struct {
	*memAuthn
	later MachineScope
}

func (c changedScopeAuthn) ScopeOfChecked(machineID string) (MachineScope, bool, error) {
	caller := ""
	if pc, _, _, ok := runtime.Caller(2); ok {
		caller = runtime.FuncForPC(pc).Name()
	}
	if strings.HasSuffix(caller, ".effectiveScope") {
		return c.memAuthn.ScopeOfChecked(machineID)
	}
	return c.later, true, nil
}

// 网页通道新开对话：按所选的审批方式启动，不能用时给出拒绝码、不开对话。
func TestWebStartUsesSelectedApprovalMode(t *testing.T) {
	const (
		ownerWeb    = "owner web login"
		ownerTicket = "owner delegated ticket"
		grantee     = "shared member"
	)
	modes := map[string][]string{
		"claude":    {"attended", "manual", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions"},
		"codex":     {"attended", "manual", "auto", "plan", "readOnly", "fullAccess"},
		"opencode":  {"allow", "ask", "attended"},
		"qwen-code": {"attended", "plan", "auto"},
	}
	vendors := map[string]string{"claude": "claude-code", "codex": "codex", "opencode": "opencode", "qwen-code": "qwen-code"}
	const denied, invalid = "permission_mode_not_allowed", "permission_mode_invalid"
	// reread：定起会话范围之后、核对机主设置之前默认档被改了，后一次读到 ownerNow。
	for _, row := range []struct {
		actor, agent, configured string
		requested, sent          wire.PermissionMode
		code                     string
		noCaps                   bool
		reread                   bool
		ownerNow                 string
	}{
		{actor: ownerTicket, agent: "claude", configured: "auto", requested: "manual", sent: "manual"},
		{actor: ownerTicket, agent: "claude", requested: "manual", sent: "manual"},
		{actor: ownerTicket, agent: "claude", configured: "auto", requested: "plan", sent: "plan"},
		{actor: ownerTicket, agent: "claude", configured: "auto", requested: "bypassPermissions", code: denied},
		{actor: ownerTicket, agent: "claude", configured: "manual", requested: "acceptEdits", code: denied},
		{actor: ownerTicket, agent: "claude", configured: "bypassPermissions", requested: "auto", sent: "auto"},
		{actor: ownerTicket, agent: "claude", configured: "plan", requested: "manual", code: denied},
		{actor: ownerTicket, agent: "claude", configured: "plan", requested: "attended", code: denied},
		{actor: ownerTicket, agent: "claude", configured: "manual", sent: "manual"},
		{actor: ownerTicket, agent: "claude", requested: "default", sent: "default"},
		{actor: ownerTicket, agent: "claude", requested: "bogus", code: invalid},
		{actor: ownerTicket, agent: "claude", requested: "manual", code: invalid, noCaps: true},
		{actor: ownerWeb, agent: "claude", configured: "manual", requested: "bypassPermissions", sent: "bypassPermissions"},
		{actor: grantee, agent: "claude", requested: "manual", sent: "manual"},
		{actor: grantee, agent: "claude", requested: "bypassPermissions", code: denied},
		{actor: grantee, agent: "claude", configured: "manual", requested: "auto", code: denied},
		{actor: grantee, agent: "claude", configured: "bypassPermissions", requested: "bypassPermissions", code: denied},
		{actor: grantee, agent: "claude", configured: "manual", sent: ""},
		{actor: grantee, agent: "claude", requested: "default", sent: "default"},
		{actor: ownerTicket, agent: "codex", requested: "manual", sent: "manual"},
		{actor: grantee, agent: "codex", requested: "fullAccess", code: denied},
		{actor: ownerTicket, agent: "opencode", requested: "ask", sent: "ask"},
		{actor: grantee, agent: "opencode", configured: "allow", requested: "ask", sent: "ask"},
		{actor: grantee, agent: "opencode", requested: "allow", code: denied},
		{actor: grantee, agent: "opencode", configured: "ask", requested: "attended", sent: "attended"},
		{actor: ownerTicket, agent: "claude", configured: "manual", requested: "bypassPermissions", code: denied, reread: true},
		{actor: ownerTicket, agent: "claude", configured: "plan", requested: "auto", code: denied, reread: true, ownerNow: "bypassPermissions"},
		{actor: ownerTicket, agent: "claude", configured: "plan", requested: "default", code: denied, reread: true},
		{actor: ownerTicket, agent: "qwen-code", configured: "plan", requested: "attended", code: denied},
		{actor: ownerTicket, agent: "qwen-code", configured: "auto", requested: "attended", sent: "attended"},
	} {
		name := row.actor + "/" + row.agent + "/default=" + row.configured + "/selected=" + string(row.requested)
		t.Run(name, func(t *testing.T) {
			a := newTestApp()
			scope := MachineScope{}
			if row.configured != "" {
				scope.AgentPermissions = map[string]string{row.agent: row.configured}
			}
			daemon := seedSharedMachine(a, "userA", "userB", "m-mode", scope, MachineScope{})
			info := AgentInfo{Name: row.agent, Vendor: vendors[row.agent], Installed: true, State: AgentIdle}
			if !row.noCaps {
				info.Caps = &wire.AgentCaps{PermissionModes: slices.Clone(modes[row.agent])}
			}
			a.registry.Connect("m-mode", "fixture", "~/work", []AgentInfo{info}, scope)
			if row.reread {
				later := MachineScope{}
				if row.ownerNow != "" {
					later.AgentPermissions = map[string]string{row.agent: row.ownerNow}
				}
				a.authn = changedScopeAuthn{a.authn.(*memAuthn), later}
			}
			actor := "userA"
			if row.actor == grantee {
				actor = "userB"
			}
			web := fakeWebConn(actor, false)
			web.userWeb = row.actor != ownerTicket
			web.delegated = row.actor == ownerTicket
			a.hub.addWeb(web)
			a.handleWebCommandCtx(actor, "", "", web, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{
				RequestID: "start-mode", MachineID: "m-mode", Agent: row.agent, Workspace: "~/work", PermissionMode: row.requested,
			}))
			var started []wire.SessionStart
			for _, frame := range collectDaemonFrames(daemon) {
				var start wire.SessionStart
				if frame.Type == wire.TypeSessionStart && frame.Decode(&start) == nil {
					started = append(started, start)
				}
			}
			var code, message string
			for _, frame := range collectDaemonFrames(web) {
				var failure wire.SessionError
				if frame.Type == wire.TypeSessionError && frame.Decode(&failure) == nil {
					code, message = failure.Code, failure.Message
				}
			}
			if row.code != "" {
				if len(started) != 0 || code != row.code || (code == denied) != (message != "") {
					t.Fatalf("started=%+v code=%q message=%q, want refusal %q", started, code, message, row.code)
				}
				return
			}
			if len(started) != 1 || started[0].PermissionMode != row.sent || code != "" {
				t.Fatalf("started=%+v code=%q, want mode %q", started, code, row.sent)
			}
		})
	}
}

// 机主设的默认审批方式只出现在机主自己的机群视图里。
func TestSharedFleetViewOmitsOwnerApprovalDefaults(t *testing.T) {
	a := newTestApp()
	scope := MachineScope{AgentPermissions: map[string]string{"claude": "acceptEdits"}}
	seedSharedMachine(a, "userA", "userB", "m-view", scope, MachineScope{})
	for actor, want := range map[string]string{"userA": "acceptEdits", "userB": ""} {
		machines := a.webFleetSnapshotFor(fakeWebConn(actor, false), nil).Machines
		if len(machines) != 1 || machines[0].AgentPermissions["claude"] != want {
			t.Fatalf("%s view: %+v, want default %q", actor, machines, want)
		}
	}
}
