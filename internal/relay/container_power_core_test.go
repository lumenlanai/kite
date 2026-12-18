package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type containerRuntimeSignerFixture struct{}

func (containerRuntimeSignerFixture) SignPut(context.Context, string, int64, string, time.Time) (string, map[string]string, error) {
	return "https://objects.invalid/snapshot", nil, nil
}
func (containerRuntimeSignerFixture) SignGet(context.Context, string, time.Time) (string, error) {
	return "https://objects.invalid/snapshot", nil
}

type coreContainerTargets struct{ store *containerStore }

func (coreContainerTargets) ContainersAvailable() bool { return true }

func (f coreContainerTargets) ContainerStartTarget(ctx context.Context, owner, machine string) (string, error) {
	row, err := f.store.forMachine(ctx, machine)
	if err != nil || row.Owner != owner || row.Purpose != "interactive" {
		return "", err
	}
	return row.ID, nil
}

type coreSavedContainerKey struct{ app *App }

func (f coreSavedContainerKey) ContainerSavedKeyPlan(ctx context.Context, owner, _ string) (ext.DSHPlan, error) {
	if err := f.app.agentKeys.Recheck(ctx, owner, true); err != nil {
		return ext.DSHPlan{}, err
	}
	return ext.DSHPlan{Source: wire.AgentKeySourceSaved, Version: f.app.agentKeys.answer(owner).KeyVersion}, nil
}

func coreContainerStartFixture(t *testing.T, db *MySQLStore, channels ...string) (*App, ext.ContainerRecord, *relaytest.ContainerProvider) {
	t.Helper()
	a := newTestApp()
	a.cfg.DSHContainersEnabled = true
	a.containerStorage = &containerStorageService{}
	provider := &relaytest.ContainerProvider{}
	containers := &containerService{store: &containerStore{db: db.db}, provider: provider,
		platformEnabled: func(context.Context) (bool, error) { return true, nil },
		admit:           func(context.Context, ext.ContainerRecord) error { return nil },
		byokReady:       func(context.Context, string, string) bool { return true },
		image:           func(string) string { return "registry.invalid/fixture" },
		bootstrap:       func(context.Context, ext.ContainerRecord) (map[string]string, error) { return nil, nil }}
	a.containerState.Store(&containerRuntimeState{
		service: containers,
		control: newContainerRuntime(),
		ready:   true,
	})
	a.containerTargets = coreContainerTargets{containers.store}
	a.containerSessions = &containerSessionEngine{host: a, savedKeys: coreSavedContainerKey{a}}
	channel := "byok"
	if len(channels) != 0 {
		channel = channels[0]
	}
	if channel == "team" {
		a.Operations().providerName, a.Operations().teamGatewayReady = "docker", true
	}
	row, err := a.Operations().createContainer(t.Context(), "core-start-"+uuid.NewString(), "deepseek-harness", channel, "fixture", "interactive")
	if err != nil {
		t.Fatal(err)
	}
	return a, row, provider
}
func TestContainerPowerKeepsMachineAndChecksBeforeReopen(t *testing.T) {
	db, _ := historyTestMySQL(t)
	for _, scenario := range []string{"native-record-present", "native-record-missing", "charge-refused"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			a, v, _ := coreContainerStartFixture(t, db)
			machine := "m-stable-" + uuid.NewString()
			oldPeer := seedOwnedMachine(a, v.Owner, machine, "")
			oldToken, err := issueOwnedMachineToken(a.authn, machine, v.Owner, MachineScope{Agents: []string{"deepseek"}, Workspaces: []string{"/workspace"}})
			if err != nil {
				t.Fatal(err)
			}
			const sid = "s_00000000-0000-4000-8000-0000000000c1"
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: sid, MachineID: machine, StartedBy: v.Owner,
				Agent: "deepseek", Vendor: "deepseek-harness", Workspace: "/workspace", Transport: wire.SessionTransportACP})
			a.Operations().admit = func(context.Context, ext.ContainerRecord) error { return nil }
			a.Operations().parkMachine = a.Containers().ParkContainerMachine
			a.Operations().retireMachine = func(context.Context, ext.ContainerRecord) error {
				a.registry.Remove(machine)
				return nil
			}
			a.Operations().publish = a.Containers().BroadcastContainerState
			a.Operations().save = func(_ context.Context, v ext.ContainerRecord) (ext.ContainerSnapshot, error) {
				return ext.ContainerSnapshot{Seq: v.SavedSeq + 1, Bytes: 1, AtMS: time.Now().UnixMilli()}, nil
			}
			if _, err := a.Operations().startForSession(ctx, v.Owner, v.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Operations().store.mutate(ctx, v.Owner, v.ID, func(v *ext.ContainerRecord) error {
				v.MachineID = sql.NullString{String: machine, Valid: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Operations().transition(ctx, v.Owner, v.ID, "ready_idle"); err != nil {
				t.Fatal(err)
			}
			web := fakeWebConn(v.Owner, false)
			a.hub.addWeb(web)
			stopped, err := a.Operations().saveAndRelease(ctx, v.Owner, v.ID, "stop")
			m, found := a.registry.Get(machine)
			if err != nil || stopped.State != "stopped" || stopped.MachineID.String != machine || !found || m.Power != "off" {
				t.Fatalf("stopped machine was not retained: state=%s same=%v found=%v power=%s err=%v", stopped.State, stopped.MachineID.String == machine, found, m.Power, err)
			}
			if s, _ := a.sessions.Get(sid); s.EndedAt == nil || s.Code != "container_stopped" {
				t.Fatalf("shutdown did not close the session: %s/%s", s.Phase, s.Code)
			}
			phasePublished := false
			for _, f := range collectDaemonFrames(web) {
				var phase wire.SessionPhase
				if f.Type == wire.TypeSessionPhase && f.Decode(&phase) == nil && phase.SessionID == sid && phase.Phase == wire.PhaseEnded {
					phasePublished = true
				}
			}
			if !phasePublished {
				t.Fatal("shutdown did not publish the ended phase")
			}
			if _, err := a.authn.Verify(oldToken.Token); err == nil {
				t.Fatal("previous instance credential still valid")
			}
			a.hub.removeDaemon(machine, oldPeer)

			router := gin.New()
			router.POST("/v1/sessions/:id/reopen", func(c *gin.Context) { c.Set("actor", v.Owner); a.reopenSession(c) })
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sid+"/reopen", nil))
			started, err := a.Operations().store.get(ctx, v.Owner, v.ID)
			if err != nil || started.MachineID.String != machine || started.State != "starting" || rec.Code != http.StatusAccepted {
				t.Fatalf("reopen did not power on the same machine: state=%s same=%v HTTP=%d err=%v", started.State, started.MachineID.String == machine, rec.Code, err)
			}

			enrollment, _ := gin.CreateTestContext(httptest.NewRecorder())
			enrollment.Request = httptest.NewRequest(http.MethodPost, "/v1/machines/enroll-code", nil)
			var req enrollRequest
			ok, err := a.prepareContainerEnrollment(enrollment, claimedServerCode{Owner: v.Owner, TargetID: v.ID}, &req)
			if err != nil || !ok || req.MachineID != machine {
				t.Fatalf("enrollment changed the machine: found=%v err=%v", ok, err)
			}
			scope, err := a.containerEnrollmentScope(ctx, v.Owner, machine, MachineScope{})
			if err != nil || !scope.AllowsAgent("deepseek") || !scope.AllowsWorkspace("/workspace") || scope.AllowsWorkspace("/different") {
				t.Fatal("saved workspace scope lost on enrollment", err)
			}
			newToken, err := issueOwnedMachineToken(a.authn, req.MachineID, v.Owner, scope)
			if err != nil || newToken.Token == oldToken.Token {
				t.Fatal("re-enrollment did not issue a fresh credential", err)
			}
			peer := fakeDaemonConn()
			peer.daemonOwner, peer.containerMode, peer.sessionResumeCheckCap, peer.workspaceJailCap = v.Owner, true, true, true
			a.registry.Connect(machine, "dc-fixture", "/workspace", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle}}, scope)
			a.hub.addDaemon(machine, peer)
			a.agentKeys.kt = &agentKeyStub{state: agentKeyState("rb_containerfixture", 1, true)}
			if plan, err := (coreSavedContainerKey{a}).ContainerSavedKeyPlan(ctx, v.Owner, "deepseek"); err != nil || plan.Version == nil {
				t.Fatal("fixture's saved key is not ready")
			}
			a.containerStorage.signer = containerRuntimeSignerFixture{}
			a.containerStorage.snapshot = func(_ context.Context, _ ext.ContainerRecord, req wire.ContainerSnapshotRequest) (wire.ContainerSnapshotResult, error) {
				if req.Op != "restore" || req.Seq != stopped.SavedSeq {
					t.Errorf("unexpected restore request: op=%s seq=%d", req.Op, req.Seq)
				}
				return wire.ContainerSnapshotResult{Status: "ok"}, nil
			}
			a.Timers().mu.Lock()
			a.Timers().created[v.ID] = true
			a.Timers().mu.Unlock()
			if scenario == "charge-refused" {
				a.Operations().charge = func(context.Context, ext.ContainerRecord) error {
					return &ext.ContainerRefusal{Code: "edition_refusal_fixture"}
				}
				a.noteContainerDaemonOnline(ctx, v.Owner, machine)
				if got, err := a.Operations().store.get(ctx, v.Owner, v.ID); err != nil || got.State != "usage_limited" || got.LastCode != "edition_refusal_fixture" {
					t.Fatalf("online refusal: state=%s code=%s err=%v", got.State, got.LastCode, err)
				}
				return
			}
			a.noteContainerDaemonOnline(ctx, v.Owner, machine)
			take := func(conn *wsConn, kind wire.Type) wire.Frame {
				t.Helper()
				timeout := time.NewTimer(5 * time.Second)
				defer timeout.Stop()
				for {
					select {
					case msg := <-conn.send:
						if msg.json.Type == kind {
							return msg.json
						}
						if kind == wire.TypeSessionResumeCheck && msg.json.Type == wire.TypeSessionResume {
							t.Fatal("resume preceded the native check")
						}
					case <-timeout.C:
						for _, f := range collectDaemonFrames(web) {
							var refusal wire.SessionError
							if f.Type == wire.TypeSessionError && f.Decode(&refusal) == nil {
								t.Logf("resume error: %s", refusal.Code)
							}
						}
						session, _ := a.sessions.Get(sid)
						t.Fatalf("missing frame %s; session=%s/%s", kind, session.Phase, session.Code)
					}
				}
			}
			var check wire.SessionResumeCheck
			if take(peer, wire.TypeSessionResumeCheck).Decode(&check) != nil || check.SessionID != sid {
				t.Fatal("post-boot check targeted the wrong session")
			}
			idle, err := a.Operations().store.get(ctx, v.Owner, v.ID)
			if err != nil || idle.State != "idle" {
				t.Fatal("resume check began before the container reached idle", err)
			}
			available := scenario == "native-record-present"
			reason := wire.ContinueReasonNativeMissing
			if available {
				reason = ""
			}
			a.handleDaemonFrame(machine, relaytest.Frame(t, wire.TypeSessionResumeCheckResult, wire.SessionResumeCheckResult{
				SessionID: sid, RequestID: check.RequestID, Available: available, Reason: reason,
			}))
			if available {
				var resume wire.SessionResume
				if take(peer, wire.TypeSessionResume).Decode(&resume) != nil || resume.SessionID != sid {
					t.Fatal("original session was not resumed")
				}
			} else {
				var refused wire.SessionResumeCheckResult
				if take(web, wire.TypeSessionResumeCheckResult).Decode(&refused) != nil || refused.Available || refused.SessionID != sid || refused.Reason != reason {
					t.Fatal("web did not receive the failed check")
				}
				for _, f := range collectDaemonFrames(peer) {
					if f.Type == wire.TypeSessionResume {
						t.Fatal("a failed check allowed a daemon resume")
					}
				}
			}
		})
	}
}

func TestContainerGatewayEventStopsAtUsageLimit(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	for _, event := range []string{"balance_exhausted", "usage_limit_reached"} {
		t.Run(event, func(t *testing.T) {
			a, v, _ := coreContainerStartFixture(t, db, "platform")
			machine := "m-gateway-" + uuid.NewString()
			peer := seedOwnedMachine(a, v.Owner, machine, "")
			peer.containerMode = true
			state := a.loadContainerState()
			service := state.service
			if _, err := service.store.mutate(ctx, v.Owner, v.ID, func(row *ext.ContainerRecord) error {
				row.State = "running"
				row.MachineID = sql.NullString{String: machine, Valid: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			saves := 0
			service.save = func(_ context.Context, row ext.ContainerRecord) (ext.ContainerSnapshot, error) {
				saves++
				return ext.ContainerSnapshot{Seq: row.SavedSeq + 1, Bytes: 1, AtMS: row.UpdatedAtMS}, nil
			}
			state.tickets = &containerTicketService{store: service.store, containers: service}
			a.containerState.Store(&state)
			frame := relaytest.Frame(t, wire.TypeContainerGatewayEvent, wire.ContainerGatewayEvent{ContainerID: v.ID, Event: event})
			a.onContainerGatewayEvent(ctx, machine, frame)
			if got, err := service.store.get(ctx, v.Owner, v.ID); err != nil || got.State != "stopped" || saves != 1 {
				t.Fatalf("gateway stop: state=%s saves=%d err=%v", got.State, saves, err)
			}
		})
	}
}

func TestContainerStartByMachineID(t *testing.T) {
	db, _ := historyTestMySQL(t)
	ctx := context.Background()
	a, v, provider := coreContainerStartFixture(t, db)
	a.Operations().admit = func(context.Context, ext.ContainerRecord) error { return nil }
	machine := "m-start-" + uuid.NewString()
	seedOwnedMachine(a, v.Owner, machine, "")
	a.registry.setContainerMachineState(machine, v.ID, v.Name, "off", v.Channel)
	if _, err := a.Operations().store.mutate(ctx, v.Owner, v.ID, func(v *ext.ContainerRecord) error {
		v.MachineID = sql.NullString{String: machine, Valid: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	web := fakeWebConn(v.Owner, false)
	a.hub.addWeb(web)
	a.handleWebCommandCtx(v.Owner, "", "", web, relaytest.Frame(t, wire.TypeSessionStart, wire.SessionStart{MachineID: machine, RequestID: "machine-only"}))
	row, err := a.Operations().store.get(ctx, v.Owner, v.ID)
	if err != nil || row.State != "starting" || provider.Creates() != 1 {
		t.Fatalf("machine-only web start did not power on: state=%s creates=%d err=%v", row.State, provider.Creates(), err)
	}
	for _, frame := range collectDaemonFrames(web) {
		if frame.Type == wire.TypeSessionError {
			t.Fatal("machine-only start returned a session error")
		}
	}
}

func TestContainerMemberStartReleasesPendingReservation(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	a, first, _ := coreContainerStartFixture(t, db)
	owner := first.Owner
	store, service := a.Operations().store, a.Operations()
	check := func(ok bool, facts ...any) {
		t.Helper()
		if !ok {
			t.Fatal(facts...)
		}
	}
	second, err := service.createContainer(ctx, owner, "deepseek-harness", "byok", "second", "interactive")
	if err != nil {
		t.Fatal(err)
	}
	reused := wire.ContainerState{ContainerID: first.ID}
	secondView := wire.ContainerState{ContainerID: second.ID}
	a.InitContainerRuntimeForTest()
	caller := agentCredential{ID: "kat-fixture", Owner: owner, Hash: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", ExpiresAt: time.Now().Add(time.Hour)}
	check(a.agentAuth.createCredential(ctx, caller) == nil, "register credential")
	preview, err := a.agentStart(ctx, caller, json.RawMessage(`{"containerId":"`+secondView.ContainerID+`","idempotencyKey":"preview"}`))
	before, _ := store.get(ctx, owner, secondView.ContainerID)
	check(!(err != nil || before.State != "stopped"), "stopped preview", preview, err, before)
	_, err = a.agentStart(ctx, caller, json.RawMessage(`{"containerId":"`+secondView.ContainerID+`","model":"custom"}`))
	check(!(err == nil), "container accepted model override")
	card, _ := decodeJournalResult(preview)["decisionId"].(string)
	_, _, err = a.finishDecision(ctx, owner, card, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web")
	started, _ := a.approvalOf(card)
	check(!(err != nil || started.Outcome == nil || started.Outcome.Status != "started"), "container approval", started.Outcome, err)
	// Failure releases the pending start before the next container takes the slot.
	_, err = service.transition(ctx, owner, secondView.ContainerID, "start_failed")
	check(!(err != nil), err)
	seedOwnedMachine(a, owner, "member-host", "member-host-session")
	task := AgentTask{ID: "tk_" + uuid.NewString(), Owner: owner, MainSessionID: "member-host-session", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	err = a.tasks.CreateTask(ctx, task)
	check(!(err != nil), err)
	sessionMutationOK(a.sessions.SetTask(task.MainSessionID, task.ID, taskRoleMain))
	caller.ID = "session:" + task.MainSessionID
	approval, err := a.agentStart(ctx, caller, json.RawMessage(`{"containerId":"`+reused.ContainerID+`","idempotencyKey":"member"}`))
	check(!(err != nil), "container member approval", err)
	decision := approval.(map[string]any)["decisionId"].(string)
	ap, ok := a.approvalOf(decision)
	check(a.approvalViewOf(decision).Agent == "deepseek", "container approval agent")
	out, settled := a.executeStartApproval(ctx, AgentDecision{ID: decision, Owner: owner}, ap, false)
	check(!(!ok || !settled || out.Status != "applied"), "approved container start", out)
	pending := a.Timers().pending[reused.ContainerID]
	check(!(pending == nil || pending.member == nil || pending.member.TaskID != task.ID), "lost pending member attribution")
	check(pending.run(ctx) != nil, "resume accepted before readiness")
	err = a.runContainerDeadline(ctx, a.loadContainerState(), containerDeadline{id: pending.member.SessionID, kind: "member_release"})
	check(!(err != nil), err)
	reservation, found, err := a.actionGrants.reservationOf(ctx, pending.member.SessionID)
	check(!(err != nil || !found || reservation.State != reservationReleased), "container reservation leaked", reservation, err)
}

func TestContainerFirstChargeFollowsReadiness(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	// first-turn：带首句发起时第一轮在计费落账前就把空间切成 running（N07），对话不得被结束。
	// team-idle：团队版没有价目，空闲空间开对话走团队版起始钩子（记启动时间），不触达云端计费（N07 rc3）。
	for _, scenario := range []string{"not-ready", "ready", "insufficient", "first-turn", "team-idle"} {
		t.Run(scenario, func(t *testing.T) {
			channel := "byok"
			if scenario == "team-idle" {
				channel = "team"
			}
			a, v, _ := coreContainerStartFixture(t, db, channel)
			v.State = "starting"
			v.UpdatedAtMS = time.Now().Add(-3 * time.Minute).UnixMilli()
			v.MachineID = sql.NullString{String: "m_" + uuid.NewString(), Valid: true}
			if _, err := a.Operations().store.mutate(ctx, v.Owner, v.ID, func(row *ext.ContainerRecord) error { *row = v; return nil }); err != nil {
				t.Fatal(err)
			}
			peer := seedOwnedMachine(a, v.Owner, v.MachineID.String, "")
			peer.containerMode = true
			a.registry.setContainerProjection(v.MachineID.String, v.ID, v.Channel)
			a.Timers().ready[v.ID] = true
			want := map[string]string{"not-ready": "start_failed", "ready": "running", "insufficient": "usage_limited", "first-turn": "running", "team-idle": "running"}[scenario]
			charges, teamStarts := 0, 0
			var during func()
			a.Operations().charge = func(_ context.Context, row ext.ContainerRecord) error {
				if scenario == "team-idle" {
					teamStarts++
					return nil
				}
				if scenario == "insufficient" {
					return &ext.ContainerRefusal{Code: "edition_refusal_fixture"}
				}
				if during != nil {
					during()
				}
				charges++
				a.Timers().push(containerDeadline{id: row.ID, kind: "charge", at: time.Now().Add(time.Hour).UnixMilli()})
				return nil
			}

			charged := scenario == "ready" || scenario == "first-turn"
			start := wire.SessionStart{RequestedSessionID: "s_" + uuid.NewString(), RequestID: "start", MachineID: v.MachineID.String, Agent: v.Agent, Workspace: "/workspace", StartedBy: v.Owner}
			if _, _, _, err := a.preparePhaseStart(v.MachineID.String, relaytest.Frame(t, wire.TypeSessionStart, start)); err != nil {
				t.Fatal(err)
			}
			event := wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, MachineID: v.MachineID.String, Agent: v.Agent, Vendor: v.Agent, StartedBy: v.Owner, TUI: true, AwaitReady: true}
			if err := a.sessions.Start(event); err != nil {
				t.Fatal(err)
			}
			a.onContainerConversationStarted(ctx, v.MachineID.String, event)
			if charges != 0 {
				t.Fatal("registration charged before readiness")
			}
			if scenario == "first-turn" || scenario == "team-idle" {
				if _, err := a.Operations().store.mutate(ctx, v.Owner, v.ID, func(c *ext.ContainerRecord) error { c.State = "idle"; return nil }); err != nil {
					t.Fatal(err)
				}
				a.Timers().machines[v.MachineID.String] = v.ID
			}
			if scenario == "first-turn" {
				during = func() {
					if _, _, err := a.sessions.transitionPhase(event.SessionID, phaseTurnStarted, "", "gen-first", nil); err != nil {
						t.Error(err)
					}
					a.observeContainerSessions(v.MachineID.String)
					for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
						if current, err := a.Operations().store.get(ctx, v.Owner, v.ID); err == nil && current.State == "running" {
							return
						}
					}
				}
			}
			if scenario == "not-ready" {
				core, logs := observer.New(zap.WarnLevel)
				a.log = zap.New(core)
				if _, err := a.Operations().store.mutate(ctx, v.Owner, v.ID, func(c *ext.ContainerRecord) error {
					c.ProviderRef = `{"groupId":"eci-deadline","eipId":"eip-deadline"}`
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := a.runContainerDeadline(ctx, a.loadContainerState(), containerDeadline{id: v.ID, kind: "start", epoch: v.UpdatedAtMS, at: v.UpdatedAtMS + 120000}); err != nil {
					t.Fatal(err)
				}
				if ended, ok := a.sessions.Get(event.SessionID); !ok || ended.Running || ended.EndedAt == nil {
					t.Fatalf("conversation outlived its failed container: %+v", ended)
				}
				entries := logs.FilterMessage("container start deadline reached").All()
				if len(entries) != 1 || entries[0].ContextMap()["groupStatus"] != "Running" || entries[0].ContextMap()["enrolled"] != true || entries[0].ContextMap()["waitedSec"].(int64) < 120 || !reflect.DeepEqual(entries[0].ContextMap()["events"], []containerprovider.Event{{Type: "Warning", Reason: "Failed", Message: "fixture pull failed"}}) {
					t.Fatalf("deadline diagnosis %v", logs.All())
				}
			} else {
				ready := wire.SessionReady{SessionID: event.SessionID, RequestID: start.RequestID}
				frame, err := wire.NewFrame(wire.TypeSessionReady, ready)
				if err != nil {
					t.Fatal(err)
				}
				frame.MachineID, frame.DeliveryID, frame.SessionSeq = v.MachineID.String, uuid.NewString(), 2
				inbox := TerminalInboxEvent{MachineID: frame.MachineID, DeliveryID: frame.DeliveryID, SessionID: ready.SessionID, SessionSeq: frame.SessionSeq, Type: frame.Type, Frame: frame}
				readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
				defer cancelReady()
				a.SetBackgroundContext(readyCtx)
				for i := 0; i < 2; i++ {
					if err := a.applyTerminalInboxEvent(readyCtx, inbox); err != nil {
						t.Fatal(err)
					}
				}
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					current, err := a.Operations().store.get(readyCtx, v.Owner, v.ID)
					if err != nil {
						t.Fatal(err)
					}
					if current.State == want {
						break
					}
					select {
					case <-readyCtx.Done():
						t.Fatalf("%s: container state %s, want %s after session.ready", scenario, current.State, want)
					case <-ticker.C:
					}
				}
				// The hook also holds this lock when recording the ledger debit.
				unlock, err := a.Timers().onlineLocks.LockCtx(readyCtx, v.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			got, err := a.Operations().store.get(ctx, v.Owner, v.ID)
			if err != nil || got.State != want || charges != map[bool]int{true: 1}[charged] ||
				scenario == "insufficient" && got.LastCode != "edition_refusal_fixture" {
				t.Fatalf("%s: state=%s code=%s blocks=%d err=%v", scenario, got.State, got.LastCode, charges, err)
			}
			if charged {
				runtime := a.Timers()
				runtime.mu.Lock()
				deadlines := slices.Clone(runtime.deadlines)
				runtime.mu.Unlock()
				scheduled := false
				for _, deadline := range deadlines {
					if deadline.id != v.ID || deadline.kind != "charge" {
						continue
					}
					scheduled = true
					break
				}
				if !scheduled {
					t.Fatal("next charge missing from the installed container runtime")
				}
			}
			if scenario == "team-idle" && teamStarts != 1 {
				t.Fatalf("team start hook calls %d, want 1", teamStarts)
			}
			if peer, _ := a.containerPeer(v.MachineID.String, v.Owner); (scenario == "first-turn" || scenario == "team-idle") && peer != nil {
				for _, frame := range collectDaemonFrames(peer) {
					if frame.Type == wire.TypeSessionKill {
						t.Fatalf("the conversation started with a message was ended: %s", event.SessionID)
					}
				}
			}
		})
	}
}
