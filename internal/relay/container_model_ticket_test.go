package relay

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func TestContainerChannelAdmission(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	owner := "channel-" + uuid.NewString()
	var platform, binding bool
	service := &containerService{provider: &relaytest.ContainerProvider{}, store: &containerStore{db: db.db},
		platformEnabled: func(context.Context) (bool, error) { return platform, nil },
		byokReady:       func(context.Context, string, string) bool { return binding },
		admit:           func(context.Context, ext.ContainerRecord) error { return nil },
	}
	for _, row := range []struct {
		agent, channel    string
		platform, binding bool
		code              string
	}{{"opencode", "platform", true, true, ext.ContainerChannelUnsupported}, {"deepseek-harness", "platform", false, true, ext.ContainerChannelUnavailable}, {"deepseek-harness", "byok", false, false, ext.ContainerKeyMissing}, {"opencode", "byok", false, false, ext.ContainerKeyMissing}, {"deepseek-harness", "byok", false, true, ""}, {"opencode", "byok", false, true, ""}, {"deepseek-harness", "platform", true, false, ""}} {
		t.Run(row.agent+"/"+row.channel+"/"+row.code, func(t *testing.T) {
			platform, binding = row.platform, row.binding
			v, err := service.createContainer(ctx, owner, row.agent, row.channel, "fixture", "interactive")
			if row.code != "" {
				if err == nil || err.Error() != row.code {
					t.Fatalf("expected %s got %+v %v", row.code, v, err)
				}
			} else if err != nil || v.State != "stopped" {
				t.Fatalf("channel admission %+v %v", v, err)
			}
			if row.code == "" && row.agent == "deepseek-harness" && row.channel == "byok" {
				reusable := v
				if reusable.ID == "" {
					t.Fatal("missing reusable container fixture")
				}
				if _, err := service.store.mutate(ctx, owner, reusable.ID, func(v *ext.ContainerRecord) error { v.State = "running"; return nil }); err != nil {
					t.Fatal(err)
				}
				binding = false
				if _, err := service.startForSession(ctx, owner, reusable.ID); err == nil || err.Error() != ext.ContainerKeyMissing {
					t.Fatal("active container bypassed revoked key", err)
				}
				if _, err := service.store.mutate(ctx, owner, reusable.ID, func(v *ext.ContainerRecord) error { v.State = "stopped"; return nil }); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Run("capability rows", func(t *testing.T) {
		capabilities := containerAgentsCapability()
		if len(capabilities) != len(containerspec.Specs) {
			t.Fatal("capability rows differ")
		}
		for i, spec := range containerspec.Specs {
			if capabilities[i].Agent != spec.Agent || capabilities[i].HostedRun != spec.HostedRun || len(capabilities[i].Channels) != len(spec.Channels) {
				t.Fatal("dispatch capability differs")
			}
		}
	})
}

func TestContainerTicketChannel(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	owner := "channel-" + uuid.NewString()
	now := time.Unix(1700000000, 0)
	enabled := false
	flags := containerPlatformEnabledFunc(func(context.Context) (bool, error) { return enabled, nil })
	service := &containerService{provider: &relaytest.ContainerProvider{}, store: &containerStore{db: db.db}, platformEnabled: flags.platformEnabled}
	record := ext.ContainerRecord{ID: "dc_" + uuid.NewString(), Owner: owner, Name: "ticket fixture", Agent: "deepseek-harness", Channel: "platform", Purpose: "interactive", Spec: "1c2g", State: "running", MachineID: sql.NullString{String: "m_ticketfixture", Valid: true}, Provider: "aliyuneci", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()}
	store := &containerStore{db: db.db}
	if err := store.create(ctx, record); err != nil {
		t.Fatal(err)
	}
	if _, err := service.startForSession(ctx, owner, record.ID); err == nil || err.Error() != ext.ContainerChannelUnavailable {
		t.Fatal("active container bypassed platform switch", err)
	}
	sent := 0
	ticketService := &containerTicketService{store: store, flags: flags, issuer: containerTicketSourceFunc(func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
		return ext.ContainerModelTicket{Ticket: "fixture-ticket", BaseURL: "https://broker.invalid/v1", ExpiresAt: now.Add(5 * time.Minute).UnixMilli()}, nil
	}), now: func() time.Time { return now }, send: func(_ context.Context, gotOwner, machine string, _ uint64, frame wire.Frame) bool {
		sent++
		if gotOwner != owner || machine != record.MachineID.String || frame.Type != wire.TypeContainerModelTicket {
			t.Error("ticket sent outside its daemon channel")
		}
		var value wire.ContainerModelTicket
		if frame.Decode(&value) != nil || value.ContainerID != record.ID || value.ExpiresAt != now.Add(5*time.Minute).UnixMilli() {
			t.Error("invalid ticket frame")
		}
		return true
	}}
	if err := ticketService.issueTicket(ctx, owner, record.ID); err == nil || sent != 0 {
		t.Fatal("closed platform issued a ticket")
	}
	enabled = true
	root, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := ticketService.startRefresh(root, owner, record.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(4 * time.Minute)
	ticks := make(chan time.Time, 1)
	ticks <- now
	close(ticks)
	if err := ticketService.refreshLoop(ctx, owner, record.ID, ticks); err != nil || sent != 2 {
		t.Fatal("four-minute refresh", sent, err)
	}
	ticketService.onPlatformSwitchOff()
	enabled = false
	if err := ticketService.issueTicket(ctx, owner, record.ID); err == nil || sent != 2 {
		t.Fatal("switch-off continued issuing tickets")
	}
	snapshots := 0
	ticketService.containers = &containerService{store: store, now: func() time.Time { return now }, save: func(_ context.Context, v ext.ContainerRecord) (ext.ContainerSnapshot, error) {
		snapshots++
		return ext.ContainerSnapshot{Seq: v.SavedSeq + 1, Bytes: 1, AtMS: now.UnixMilli()}, nil
	}}
	if err := ticketService.onGatewayUsageLimit(ctx, owner, record.ID); err != nil || snapshots != 1 {
		t.Fatal("usage-limit stop did not save", snapshots, err)
	}
	stopped, err := store.get(ctx, owner, record.ID)
	if err != nil || stopped.State != "stopped" {
		t.Fatal("usage-limit stop", stopped, err)
	}
}

func TestContainerPlatformChannelProjectsNoKeyActions(t *testing.T) {
	db, _ := historyTestMySQL(t)
	a, v, _ := coreContainerStartFixture(t, db, "platform")
	v, err := a.Operations().store.mutate(context.Background(), v.Owner, v.ID, func(row *ext.ContainerRecord) error {
		row.MachineID = sql.NullString{String: "m-project", Valid: true}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m := Machine{ID: v.MachineID.String, ContainerID: v.ID}
	m.SupportedAgents = append(m.SupportedAgents, SupportedAgentView{Vendor: "deepseek-harness"})
	a.enrichAgentKeyMachine(v.Owner, &m)
	got := m.SupportedAgents[0]
	if got.KeySupport != nil || got.KeyResult == nil || got.KeyResult.Code != "none_needed" || len(got.KeyResult.Actions) != 0 {
		t.Fatalf("platform key projection = %+v", got.KeyResult)
	}
}

type containerTicketSourceFunc func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error)

func (s containerTicketSourceFunc) Issue(ctx context.Context, request ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
	return s(ctx, request)
}

func TestContainerChannelRefreshAfterFirstFailure(t *testing.T) {
	db, _ := historyTestMySQL(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, v, _ := coreContainerStartFixture(t, db, "platform")
	a.SetBackgroundContext(ctx)
	now := time.Unix(1700000000, 0)
	machine := "m-ticket-" + uuid.NewString()
	peer := seedOwnedMachine(a, v.Owner, machine, "")
	peer.containerMode = true
	a.registry.setContainerProjection(machine, v.ID, v.Channel)
	v, err := a.Operations().store.mutate(ctx, v.Owner, v.ID, func(row *ext.ContainerRecord) error {
		row.State = "running"
		row.MachineID = sql.NullString{String: machine, Valid: true}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.WarnLevel)
	calls := 0
	state := a.loadContainerState()
	tickets := &containerTicketService{
		store: a.Operations().store, flags: containerPlatformEnabledFunc(func(context.Context) (bool, error) { return true, nil }), peer: a.containerPeer, now: func() time.Time { return now }, log: zap.New(core),
		issuer: containerTicketSourceFunc(func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
			calls++
			if calls < 3 {
				return ext.ContainerModelTicket{}, ext.ContainerTicketFailure("broker_503")
			}
			return ext.ContainerModelTicket{Ticket: "test-ticket", BaseURL: "https://broker.invalid/v1", ExpiresAt: now.Add(5 * time.Minute).UnixMilli()}, nil
		}),
		send: func(_ context.Context, _, machine string, gen uint64, f wire.Frame) bool {
			_, err := a.hub.sendToDaemonCheckedGen(machine, f, gen)
			return err == nil
		},
	}
	state.tickets = tickets
	a.containerState.Store(&state)
	a.noteContainerDaemonOnline(ctx, v.Owner, machine)
	tickets.mu.Lock()
	lease := tickets.loops[v.ID]
	tickets.mu.Unlock()
	if lease == nil || tickets.nextInterval(v.ID) != 30*time.Second {
		t.Fatal("first failure did not schedule the initial retry")
		return
	}
	lease.cancel()
	if got := logs.FilterField(zap.String("reason", "broker_503")).Len(); got != 1 {
		t.Fatalf("broker failure diagnostics = %d", got)
	}
	start := relaytest.Frame(t, wire.TypeSessionStart, wire.SessionStart{ContainerID: v.ID, Agent: "deepseek", StartedBy: v.Owner})
	if err := a.hub.SendToDaemonChecked(machine, start); err == nil || err.Error() != ext.ContainerChannelUnavailable || len(collectDaemonFrames(peer)) != 0 {
		t.Fatalf("session reached daemon without a ticket: %v", err)
	}
	if tickets.nextInterval(v.ID) != time.Minute {
		t.Fatal("second failure did not advance backoff")
	}
	now = now.Add(time.Minute)
	ticks := make(chan time.Time, 1)
	ticks <- now
	close(ticks)
	if err := tickets.refreshLoop(ctx, v.Owner, v.ID, ticks); err != nil {
		t.Fatal(err)
	}
	if err := a.hub.SendToDaemonChecked(machine, start); err != nil {
		t.Fatal(err)
	}
	frames := collectDaemonFrames(peer)
	if len(frames) != 2 || frames[0].Type != wire.TypeContainerModelTicket || frames[1].Type != wire.TypeSessionStart || calls != 3 {
		t.Fatalf("unexpected credential/start sequence: frames=%d broker calls=%d", len(frames), calls)
	}
	a.onContainerGatewayEvent(ctx, machine, relaytest.Frame(t, wire.TypeContainerGatewayEvent, wire.ContainerGatewayEvent{
		ContainerID: v.ID, Event: "ticket_rejected:gateway_start_failed", Detail: "lock limit 65536 bytes at https://objects.invalid/?Signature=signed-secret"}))
	rejected := logs.FilterField(zap.String("reason", "ticket_rejected:gateway_start_failed")).All()
	if len(rejected) != 1 || rejected[0].ContextMap()["detail"] != "lock limit 65536 bytes at [address]" {
		t.Fatalf("gateway start failure logged without its cause: %v", rejected)
	}
}
