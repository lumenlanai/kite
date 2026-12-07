package relay

import (
	"context"
	"database/sql"
	"runtime"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/schedule"
)

func TestTeamWorkspaceLostDeadline(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	core := newTestApp()
	provider := &relaytest.ContainerProvider{}
	held := true
	config := ext.TeamWorkspaceRuntime{
		HoldLost: func(context.Context, ext.ContainerRecord) bool { return held },
	}
	core.InstallWorkspaceRuntime(pg.db, provider, config)
	t.Run("reinstall while probing deadlines", func(t *testing.T) {
		for _, item := range scheduleRegistry.items {
			if item.lane != "ca1" || item.build == nil {
				continue
			}
			spec, run := item.build(core)
			if spec.Name != "ca1.container.deadlines" {
				continue
			}
			probeStarted := make(chan struct{}, 1)
			start := make(chan struct{})
			probed := make(chan bool, 1)
			probe := spec.Probe
			spec.Probe = func(ctx context.Context) (bool, error) {
				select {
				case probeStarted <- struct{}{}:
				default:
				}
				select {
				case <-start:
				case <-ctx.Done():
					return false, ctx.Err()
				}
				var due bool
				var err error
				for range 64 {
					due, err = probe(ctx)
					if due || err != nil {
						break
					}
					runtime.Gosched()
				}
				select {
				case probed <- due:
				default:
				}
				return due, err
			}
			scheduler := schedule.New(nil)
			handle, err := scheduler.Register(spec, run)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer func() {
				cancel()
				scheduler.Wait()
			}()
			scheduler.Start(ctx)
			handle.Kick()
			select {
			case <-probeStarted:
			case <-ctx.Done():
				t.Fatal("scheduler did not start the deadline probe")
			}
			// Release both sides without ordering any probe after an installation.
			close(start)
			for range 64 {
				core.InstallWorkspaceRuntime(pg.db, provider, config)
				runtime.Gosched()
			}
			select {
			case due := <-probed:
				if due {
					t.Fatal("empty workspace runtime reported a due deadline")
				}
			case <-ctx.Done():
				t.Fatal("scheduler did not probe workspace deadlines")
			}
			return
		}
		t.Fatal("workspace deadline schedule was not registered")
	})
	store := core.TeamWorkspaceForTest().Service.store
	for _, tc := range []struct {
		id, state, code string
		hold            bool
	}{
		{"dc_offline_deadline", "running", "", true},
		{"dc_online_deadline", "stopped", ContainerLost, false},
	} {
		held = tc.hold
		now := time.Now().UnixMilli()
		v := ext.ContainerRecord{ID: tc.id, Owner: tc.id, Name: tc.id, Agent: "deepseek-harness",
			Channel: "team", Purpose: "interactive", Spec: "1c2g", Provider: "docker", State: "running",
			MachineID: sql.NullString{String: "m_" + tc.id, Valid: true}, ProviderRef: `{"groupId":"old-instance"}`,
			CreatedAtMS: now, UpdatedAtMS: now}
		if err := store.create(ctx, v); err != nil {
			t.Fatal(err)
		}
		defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM dsh_containers WHERE id=?", v.ID)
		if err := core.runContainerDeadline(ctx, core.loadContainerState(), containerDeadline{id: v.ID, kind: "lost"}); err != nil {
			t.Fatal(err)
		}
		if current, err := store.getByID(ctx, v.ID); err != nil || current.State != tc.state || current.LastCode != tc.code {
			t.Fatalf("lost deadline: state=%s lastCode=%s err=%v", current.State, current.LastCode, err)
		}
	}
}
