package relay

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// rawPayloadHasRunID 报告帧的原始 JSON 里有没有 runId 键，以及它的值。
func rawPayloadHasRunID(t *testing.T, f wire.Frame) (string, bool) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(f.Payload, &m); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	raw, ok := m["runId"]
	if !ok {
		return "", false
	}
	var id string
	_ = json.Unmarshal(raw, &id)
	return id, true
}

// R1：同一台机器上，agent 报了 runIdEcho 就是非 legacy 且下发 runId；改成缺失后变成 legacy 且不下发。
func TestPhaseStartLegacyFollowsRunIDEcho(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	dc.initialDeliveryCap = true
	dc.agentKeyV2 = true
	a.agentKeys.cacheAnswer("userA", ext.AgentKeyAnswer{Check: "not_found", CheckedAt: a.agentKeys.now()})
	if err := a.agentKeys.Recheck(context.Background(), "userA", false); err != nil {
		t.Fatal(err)
	}

	startOnce := func(requestID string) (Session, wire.Frame) {
		t.Helper()
		drain(dc)
		frame := mustFrame(t, wire.TypeSessionStart, wire.SessionStart{RequestID: requestID, Agent: "deepseek", Transport: wire.SessionTransportACP, StartedBy: "userA"})
		if route := a.routeSessionStart("m1", frame); !route.Routed {
			t.Fatalf("start not routed: %+v", route)
		}
		var sent wire.Frame
		var start wire.SessionStart
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeSessionStart {
				sent = f
				if err := f.Decode(&start); err != nil {
					t.Fatal(err)
				}
			}
		}
		// 发出前在派发边界按密钥计划改写来源：账号答复 not_found（A0）→ 用本机密钥。
		if start.KeySource != wire.AgentKeySourceLocal {
			t.Fatalf("%s: key source = %q, want the plan's local source", requestID, start.KeySource)
		}
		// 账号语言在拿机器锁之前读好，随起会话带下去。
		if start.AgentLocale != string(a.accountAgentLocale("userA")) {
			t.Fatalf("%s: agent locale = %q, want the account locale", requestID, start.AgentLocale)
		}
		s, ok := a.sessions.Get(start.RequestedSessionID)
		if !ok {
			t.Fatalf("no prepared session for %s", requestID)
		}
		return s, sent
	}

	a.registry.ApplyReportedAgents("m1", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
	a.registry.SetDaemonVersion("m1", startRunIDEchoDaemon, "")
	s, sent := startOnce("req-echo")
	id, present := rawPayloadHasRunID(t, sent)
	if s.PhaseLegacy || !present || id == "" || id != s.RunID {
		t.Fatalf("echoing agent: PhaseLegacy=%v runId=%q present=%v session.RunID=%q", s.PhaseLegacy, id, present, s.RunID)
	}

	// 的 daemon 声明了 runIdEcho，但新建会话不回带 runId：按版本降级为 legacy。
	for _, v := range []string{"0.26.14", ""} {
		a.registry.SetDaemonVersion("m1", v, "")
		s, sent = startOnce("req-old-daemon-" + v)
		if _, present := rawPayloadHasRunID(t, sent); present || !s.PhaseLegacy {
			t.Fatalf("daemon %q claiming runIdEcho: PhaseLegacy=%v runId present=%v", v, s.PhaseLegacy, present)
		}
	}
	a.registry.SetDaemonVersion("m1", startRunIDEchoDaemon, "")

	a.registry.ApplyReportedAgents("m1", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle}}, MachineScope{})
	s, sent = startOnce("req-legacy")
	if _, present := rawPayloadHasRunID(t, sent); present || !s.PhaseLegacy {
		t.Fatalf("agent without runIdEcho: PhaseLegacy=%v runId present=%v payload=%s", s.PhaseLegacy, present, sent.Payload)
	}
	for _, tc := range []struct {
		name, agent               string
		machine, agentACP, legacy bool
		wantTransport             wire.SessionTransport
	}{
		{name: "negotiated transport", agent: "qoder", machine: true, agentACP: true, wantTransport: wire.SessionTransportACP},
		{name: "unavailable agent transport", agent: "qoder", machine: true},
		{name: "older daemon", agent: "qoder", agentACP: true, legacy: true},
		{name: "older DeepSeek daemon", agent: "deepseek", legacy: true, wantTransport: wire.SessionTransportACP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drain(dc)
			dc.agentACPCap, dc.dshACPCap = tc.machine, tc.legacy
			a.registry.ApplyReportedAgents("m1", []AgentInfo{{Name: tc.agent, Installed: true, State: AgentIdle, Caps: &wire.AgentCaps{ACP: tc.agentACP}}}, MachineScope{})
			frame := mustFrame(t, wire.TypeSessionStart, wire.SessionStart{RequestID: tc.name, Agent: tc.agent, StartedBy: "userA"})
			if route := a.routeSessionStart("m1", frame); !route.Routed {
				t.Fatalf("start not routed: %+v", route)
			}
			for _, f := range collectDaemonFrames(dc) {
				if f.Type != wire.TypeSessionStart {
					continue
				}
				var start wire.SessionStart
				if err := f.Decode(&start); err != nil || start.Transport != tc.wantTransport {
					t.Fatalf("start transport = %q, want %q (decode %v)", start.Transport, tc.wantTransport, err)
				}
				if tc.machine && tc.agentACP {
					vendor := wire.VendorOf(start.Agent)
					if err := a.sessions.Start(wire.SessionStarted{SessionID: start.RequestedSessionID, MachineID: "m1", Agent: start.Agent, Vendor: vendor, Transport: start.Transport, RunID: start.RunID}); err != nil {
						t.Fatal(err)
					}
					session, reason := a.deliverySession(start.StartedBy, start.RequestedSessionID, true)
					if reason != "" || session.TUI {
						t.Fatalf("ACP session without a terminal cannot accept delivery: %q", reason)
					}
					req := wire.PermissionRequest{SessionID: session.ID, ReqID: tc.name, Command: "fixture command"}
					a.handleDaemonFrame("m1", mustFrame(t, wire.TypePermissionReq, req))
					waits, err := a.sessions.repo.LoadSessionWaits(session.ID)
					if err != nil || len(waits) != 1 || waits[0].Carrier != "acp" || waits[0].WaitID != req.ReqID {
						t.Fatalf("permission wait did not use the ACP carrier: %+v, %v", waits, err)
					}
					pending, err := a.loadCommonPendingPermissions()
					if err != nil || !slices.ContainsFunc(pending, func(entry PendingApproval) bool {
						return entry.Req.SessionID == session.ID && entry.Req.ReqID == req.ReqID && entry.Req.Vendor == vendor
					}) {
						t.Fatalf("ACP permission not visible for %s: %+v, %v", vendor, pending, err)
					}
				}
				return
			}
			t.Fatal("no session start frame")
		})
	}
}

// T3 checks the resume and reconcile entry points with and without protocol support.
func TestResumeRunIDEchoUsesDaemonVersion(t *testing.T) {
	for _, version := range []string{"0.26.14", "0.26.13"} {
		t.Run(version, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			a.registry.SetDaemonVersion(resumeTestMachine, version, "")
			a.registry.ApplyReportedAgents(resumeTestMachine, []AgentInfo{{Name: "claude", Installed: true}}, MachineScope{})
			_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
			request := sendResumeFixture(t, a, conn)
			modern := version == "0.26.14"
			if (request.RunID != "") != modern {
				t.Fatalf("resume runId = %q", request.RunID)
			}
			if _, _, err := a.sessions.DoneDurable(resumeTestSID, reconcileAbsentCode, true); err != nil {
				t.Fatal(err)
			}
			a.resumeRuns.advance(resumeTestSID, request.RunID, resumeRunTerminal, time.Time{})
			if !a.reconcileDaemonSessions(resumeTestMachine, wire.Hello{HasRunningSessions: true, RunningSessions: []string{resumeTestSID}}, a.helloStartingFor(resumeTestMachine, wire.Hello{HasRunningSessions: true, RunningSessions: []string{resumeTestSID}}), false, 0) {
				t.Fatal("reconciliation failed")
			}
			if current, _ := a.sessions.Get(resumeTestSID); current.PhaseLegacy == modern || current.RunID == "" || current.EndedAt != nil {
				t.Fatalf("reconciled lifecycle = %+v", current)
			}
		})
	}
}
