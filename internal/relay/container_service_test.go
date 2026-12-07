package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func TestContainerLifecycle(t *testing.T) {
	t.Run("database lifecycle follows the state table for both agent rows", func(t *testing.T) {
		_ = mysqlDSN(t)
		db, _ := historyTestMySQL(t)
		ctx := context.Background()
		store := &containerStore{db: db.db}
		now := time.Unix(1700000000, 0)
		for _, spec := range containerspec.Specs {
			t.Run(spec.Agent, func(t *testing.T) {
				provider := &relaytest.ContainerProvider{}
				charges, saves := 0, 0
				service := &containerService{store: store, provider: provider, now: func() time.Time { return now }, admit: func(context.Context, containerRecord) error { return nil }, byokReady: func(context.Context, string, string) bool { return true }, platformEnabled: func(context.Context) (bool, error) { return true, nil }, image: func(string) string { return "registry.invalid/agent@sha256:" + strings.Repeat("1", 64) }, bootstrap: func(context.Context, containerRecord) (map[string]string, error) { return nil, nil }, charge: func(_ context.Context, v containerRecord) error {
					if v.State != "starting" {
						t.Error("first charge before readiness")
					}
					charges++
					return nil
				}, save: func(_ context.Context, v containerRecord) (containerSnapshot, error) {
					saves++
					if v.State != "saving" {
						t.Error("snapshot outside saving")
					}
					return containerSnapshot{Seq: v.SavedSeq + 1, Bytes: 100, AtMS: now.UnixMilli()}, nil
				}, export: func(context.Context, containerRecord) (string, error) { return "one-time-export", nil }, releaseSnapshot: func(context.Context, containerRecord) error { return nil }}
				owner := "lifecycle-" + uuid.NewString()
				v, err := service.createContainer(ctx, owner, spec.Agent, "byok", "fixture", "interactive")
				if err != nil {
					t.Fatal(err)
				}
				v, err = service.startForSession(ctx, owner, v.ID)
				if err != nil || v.State != "starting" || charges != 0 {
					t.Fatalf("starting charged: %+v %v charges=%d", v, err, charges)
				}
				v, err = service.online(ctx, owner, v.ID, "machine-fixture")
				if err != nil || v.State != "running" || charges != 1 {
					t.Fatalf("readiness %+v %v charges=%d", v, err, charges)
				}
				if _, err = service.releaseInstance(ctx, v); err == nil || provider.Deletes() != 0 {
					t.Fatal("running resource deleted without save")
				}
				v, err = service.onTurnState(ctx, owner, v.ID, false)
				if err != nil || v.State != "idle" || v.IdleDeadlineMS != now.Add(time.Hour).UnixMilli() {
					t.Fatalf("idle %+v %v", v, err)
				}
				v, err = service.onTurnState(ctx, owner, v.ID, true)
				if err != nil || v.State != "running" || v.IdleDeadlineMS != 0 {
					t.Fatalf("resume %+v %v", v, err)
				}
				_, _ = service.onTurnState(ctx, owner, v.ID, false)
				now = now.Add(time.Hour)
				if err = service.idleTick(ctx, owner); err != nil {
					t.Fatal(err)
				}
				v, err = store.get(ctx, owner, v.ID)
				if err != nil || v.State != "stopped" || v.SavedSeq != 1 || v.ProviderRef != "" || saves != 1 || provider.Deletes() != 1 {
					t.Fatalf("saved release %+v %v saves=%d deletes=%d", v, err, saves, provider.Deletes())
				}
				if link, err := service.exportSnapshot(ctx, owner, v.ID); err != nil || link != "one-time-export" {
					t.Fatal("export", link, err)
				}
				v, err = service.transition(ctx, owner, v.ID, "archive")
				if err != nil || v.ArchiveDeadlineMS != now.Add(30*24*time.Hour).UnixMilli() {
					t.Fatal("archive", v, err)
				}
				now = now.Add(30 * 24 * time.Hour)
				if err = service.archiveSweep(ctx, owner); err != nil {
					t.Fatal(err)
				}
				v, err = store.get(ctx, owner, v.ID)
				if err != nil || v.State != "released" {
					t.Fatal("archive expiry", v, err)
				}
			})
		}
		for _, row := range []struct{ from, event, to, code string }{{"starting", "stock", "out_of_stock", ContainerOutOfStock}, {"starting", "start_failed", "start_failed", ext.ContainerStartFailed}, {"stopped", "usage_refused", "usage_limited", "edition_refusal_fixture"}, {"idle", "usage_limit_reached", "saving", "container_usage_limit_reached"}, {"usage_limited", "start", "starting", ""}, {"running", "key_revoked", "saving", "container_key_revoked"}, {"saving", "save_failed", "stopped", ext.ContainerSaveFailed}, {"saving", "quota", "archived", ext.ContainerQuotaExceeded}, {"archived", "restore", "stopped", ""}, {"running", "lost", "stopped", ContainerLost}, {"idle", "lost", "stopped", ContainerLost}} {
			t.Run(row.from+"/"+row.event, func(t *testing.T) {
				stamp := now.UnixMilli()
				v := containerRecord{ID: "dc_" + uuid.NewString(), Owner: "edge-" + uuid.NewString(), Name: "fixture", Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: "1c2g", State: row.from, Provider: "aliyuneci", CreatedAtMS: stamp, UpdatedAtMS: stamp}
				if err := store.create(ctx, v); err != nil {
					t.Fatal(err)
				}
				service := &containerService{store: store, now: func() time.Time { return now }}
				got, err := service.transitionWithCode(ctx, v.Owner, v.ID, row.event, row.code)
				if err != nil || got.State != row.to || got.LastCode != row.code {
					t.Fatalf("%+v %v", got, err)
				}
			})
		}
		t.Log("MySQL lifecycle state transitions passed for both dispatch rows")
	})
	t.Run("rows written by earlier releases read under current names", func(t *testing.T) {
		db, ctx := historyTestMySQL(t)
		store := &containerStore{db: db.db}
		provider := &relaytest.ContainerProvider{}
		service := &containerService{store: store, provider: provider}
		owner, idA, idB := "legacy-"+uuid.NewString(), "dc_"+uuid.NewString(), "dc_"+uuid.NewString()
		stamp := time.Now().UnixMilli()
		if _, err := db.db.ExecContext(ctx, `INSERT INTO dsh_containers
			(id,owner,name,agent,channel,purpose,spec,state,last_code,provider,provider_ref,created_at_ms,updated_at_ms) VALUES
			(?,?,'fixture','deepseek-harness','byok','interactive','1c2g',?,?,'aliyuneci',?,?,?),
			(?,?,'fixture','deepseek-harness','byok','interactive','1c2g','saving',?,'aliyuneci','',?,?)`,
			idA, owner, "insufficient_balance", "edition_refusal_fixture", `{"groupId":"eci-legacy-fixture"}`, stamp, stamp,
			idB, owner+"-saving", "container_balance_exhausted", stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if got, err := store.get(ctx, owner, idA); err != nil || got.State != "usage_limited" || got.LastCode != "edition_refusal_fixture" {
			t.Fatalf("get legacy state: state=%s code=%s err=%v", got.State, got.LastCode, err)
		}
		if rows, err := store.list(ctx, owner); err != nil || len(rows) != 1 || rows[0].State != "usage_limited" || rows[0].LastCode != "edition_refusal_fixture" {
			t.Fatalf("list legacy state: rows=%+v err=%v", rows, err)
		}
		if owners, err := store.sweepOwners(ctx, "release", stamp); err != nil || !slices.Contains(owners, owner) {
			t.Fatalf("release sweep did not select legacy owner %q: %v", owner, err)
		}
		if err := service.releaseSweep(ctx, owner); err != nil || provider.Deletes() != 1 {
			t.Fatalf("release legacy provider: deletes=%d err=%v", provider.Deletes(), err)
		}
		var state string
		if err := db.db.QueryRowContext(ctx, `SELECT state FROM dsh_containers WHERE id=?`, idA).Scan(&state); err != nil || state != "usage_limited" {
			t.Fatalf("release did not write current state: state=%s err=%v", state, err)
		}
		if got, err := service.transition(ctx, owner, idA, "start"); err != nil || got.State != "starting" {
			t.Fatalf("start after release: state=%s err=%v", got.State, err)
		}
		if got, err := store.get(ctx, owner+"-saving", idB); err != nil || got.LastCode != "container_usage_limit_reached" {
			t.Fatalf("get legacy code: code=%s err=%v", got.LastCode, err)
		}
	})
	t.Run("admission refusal persists its code", func(t *testing.T) {
		db, ctx := historyTestMySQL(t)
		a, v, _ := coreContainerStartFixture(t, db)
		service := a.Operations()
		refusal := &ext.ContainerRefusal{Code: "edition_refusal_fixture"}
		service.admit = func(context.Context, containerRecord) error { return refusal }
		_, startErr := service.startForSession(ctx, v.Owner, v.ID)
		if got, err := service.store.get(ctx, v.Owner, v.ID); err != nil || got.State != "usage_limited" || got.LastCode != "edition_refusal_fixture" || startErr != refusal {
			t.Fatalf("start refusal: state=%s code=%s startErr=%v readErr=%v", got.State, got.LastCode, startErr, err)
		}
	})
	t.Run("quota archived workspace expires", func(t *testing.T) {
		pg, ctx := historyTestMySQL(t)
		now := time.Unix(1700000000, 0)
		store := &containerStore{db: pg.db}
		service := &containerService{store: store, now: func() time.Time { return now },
			releaseSnapshot: func(context.Context, containerRecord) error { return nil }}
		record := containerRecord{ID: "dc_expired_quota_fixture", Owner: "expired-quota-fixture", Name: "Quota workspace",
			Channel: "byok", Agent: "deepseek-harness", Purpose: "interactive", Provider: "aliyuneci", Spec: "1c2g",
			State: "archived", ArchiveDeadlineMS: now.Add(30 * 24 * time.Hour).UnixMilli(),
			CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()}
		if err := store.create(ctx, record); err != nil {
			t.Fatal(err)
		}
		defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM dsh_containers WHERE id=?", record.ID)
		now = now.Add(30 * 24 * time.Hour)
		if err := service.archiveSweep(ctx, record.Owner); err != nil {
			t.Fatal(err)
		}
		if got, err := store.get(ctx, record.Owner, record.ID); err != nil || got.State != "released" {
			t.Fatal("archive expiry", got, err)
		}
	})
	t.Run("zero idle timeout keeps workspaces idle", func(t *testing.T) {
		db, _ := historyTestMySQL(t)
		ctx := t.Context()
		now := time.Now()
		store := &containerStore{db: db.db}
		service := &containerService{store: store, now: func() time.Time { return now }, policy: &containerPolicy{}}
		record := containerRecord{
			ID: "dc_" + uuid.NewString(), Owner: "lifecycle-" + uuid.NewString(), Name: "fixture",
			Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: "1c2g", Provider: "aliyuneci",
			State: "running", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
		}
		if err := store.create(ctx, record); err != nil {
			t.Fatal(err)
		}
		idle, err := service.onTurnState(ctx, record.Owner, record.ID, false)
		if err != nil || idle.State != "idle" || idle.IdleDeadlineMS != 0 {
			t.Fatalf("team idle transition %+v %v", idle, err)
		}
	})

	t.Run("cleanup and completed save survive a service restart", func(t *testing.T) {
		f := savedContainerAfterRestart(t)
		ctx := context.Background()
		store, provider, v := f.store, f.provider, f.before
		a := newTestApp()
		a.containerState.Store(&containerRuntimeState{service: f.service})
		var fixtures []containerRecord
		for range 2 {
			record := v
			record.ID, record.Owner, record.State = "dc_"+uuid.NewString(), "sweep-"+uuid.NewString(), "start_failed"
			rawRef, _ := json.Marshal(containerprovider.Reference{GroupID: "eci-" + record.ID})
			record.ProviderRef = string(rawRef)
			if err := store.create(ctx, record); err != nil {
				t.Fatal(err)
			}
			fixtures = append(fixtures, record)
		}
		provider.FailOnce = errors.New("EIP cleanup pending")
		if err := a.sweepContainers(ctx, "release"); err == nil {
			t.Fatal("owner failure was not reported")
		}
		for _, record := range fixtures {
			want := ""
			if provider.FailedRef().GroupID == "eci-"+record.ID {
				want = record.ProviderRef
			}
			got, err := store.get(ctx, record.Owner, record.ID)
			if err != nil || got.ProviderRef != want {
				t.Fatalf("release sweep for %s: ref=%q want=%q err=%v", record.Owner, got.ProviderRef, want, err)
			}
		}
	})
}

type containerRestartSnapshotFixture struct {
	db       *MySQLStore
	store    *containerStore
	provider *relaytest.ContainerProvider
	service  *containerService
	clock    *time.Time
	before   containerRecord
	saved    containerRecord
}

func savedContainerAfterRestart(t *testing.T) containerRestartSnapshotFixture {
	t.Helper()
	_ = mysqlDSN(t)
	db, _ := historyTestMySQL(t)
	ctx := context.Background()
	store := &containerStore{db: db.db}
	now := time.Unix(1700000000, 0)
	ref, _ := json.Marshal(containerprovider.Reference{GroupID: "eci-retry", EIPID: "eip-retry"})
	v := containerRecord{ID: "dc_" + uuid.NewString(), Owner: "cleanup-" + uuid.NewString(), Name: "fixture", Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: "1c2g", State: "start_failed", Provider: "aliyuneci", ProviderRef: string(ref), CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()}
	if err := store.create(ctx, v); err != nil {
		t.Fatal(err)
	}
	provider := &relaytest.ContainerProvider{Fail: errors.New("EIP cleanup pending")}
	service := &containerService{store: store, provider: provider, now: func() time.Time { return now }}
	if err := service.releaseSweep(ctx, v.Owner); err == nil {
		t.Fatal("cleanup failure discarded")
	}
	pending, err := store.get(ctx, v.Owner, v.ID)
	if err != nil || pending.ProviderRef != v.ProviderRef {
		t.Fatal("pending ownership lost", pending, err)
	}
	provider.Fail = nil
	service = &containerService{store: &containerStore{db: db.db}, provider: provider, now: func() time.Time { return now }}
	if err = service.releaseSweep(ctx, v.Owner); err != nil {
		t.Fatal(err)
	}
	pending, err = store.get(ctx, v.Owner, v.ID)
	if err != nil || pending.ProviderRef != "" {
		t.Fatal("cleanup did not finish", pending, err)
	}
	v.ID = "dc_" + uuid.NewString()
	v.Owner = "save-retry-" + uuid.NewString()
	v.State = "saving"
	if err = store.create(ctx, v); err != nil {
		t.Fatal(err)
	}
	saves := 0
	save := func(context.Context, containerRecord) (containerSnapshot, error) {
		saves++
		return containerSnapshot{Seq: 1, Bytes: 8, AtMS: now.UnixMilli()}, nil
	}
	provider.Fail = errors.New("EIP cleanup pending")
	service.save = save
	if _, err = service.saveAndRelease(ctx, v.Owner, v.ID, ""); err == nil {
		t.Fatal("save ignored failed resource cleanup")
	}
	provider.Fail = nil
	service = &containerService{store: &containerStore{db: db.db}, provider: provider, now: func() time.Time { return now }, save: save}
	done, err := service.saveAndRelease(ctx, v.Owner, v.ID, "")
	if err != nil || done.State != "stopped" || done.SavedSeq != 1 || saves != 1 {
		t.Fatalf("saved snapshot replayed after restart %+v %v saves=%d", done, err, saves)
	}
	return containerRestartSnapshotFixture{db, store, provider, service, &now, v, done}
}

func TestContainerOneActivePerOwner(t *testing.T) {
	_ = mysqlDSN(t)
	db, _ := historyTestMySQL(t)
	ctx := context.Background()
	store := &containerStore{db: db.db}
	provider := &relaytest.ContainerProvider{}
	service := &containerService{store: store, provider: provider, admit: func(context.Context, containerRecord) error { return nil }, byokReady: func(context.Context, string, string) bool { return true }, platformEnabled: func(context.Context) (bool, error) { return true, nil }, image: func(string) string { return "registry.invalid/agent@sha256:" + strings.Repeat("1", 64) }, bootstrap: func(context.Context, containerRecord) (map[string]string, error) { return nil, nil }}
	owner := "active-" + uuid.NewString()
	var ids []string
	for i := 0; i < 2; i++ {
		v, err := service.createContainer(ctx, owner, "deepseek-harness", "byok", "fixture", "interactive")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, id := range ids {
		wg.Add(1)
		go func(id string) { defer wg.Done(); _, err := service.startForSession(ctx, owner, id); results <- err }(id)
	}
	wg.Wait()
	close(results)
	passed, busy := 0, 0
	for err := range results {
		if err == nil {
			passed++
		} else if err.Error() == ext.ContainerBusy {
			busy++
		} else {
			t.Fatal(err)
		}
	}
	if passed != 1 || busy != 1 || provider.Creates() != 1 {
		t.Fatalf("one-active race pass=%d busy=%d creates=%d", passed, busy, provider.Creates())
	}
	v, err := service.createContainer(ctx, owner, "deepseek-harness", "platform", "run fixture", "run")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.startForSession(ctx, owner, v.ID); err != nil {
		t.Fatal("run occupied interactive slot", err)
	}
	if _, err = store.get(ctx, "other-owner", ids[0]); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("cross-owner read", err)
	}
	if _, err = store.mutate(ctx, owner, ids[0], func(v *containerRecord) error { v.Agent = "opencode"; return nil }); err == nil {
		t.Fatal("agent changed after creation")
	}
	t.Run("omitted names reserve the smallest unused suffix in the insert transaction", func(t *testing.T) {
		check := func(ok bool, facts ...any) {
			t.Helper()
			if !ok {
				t.Fatal(facts...)
			}
		}
		owner := "names-" + uuid.NewString()
		create := func(key string) (wire.ContainerState, error) {
			v, err := service.createContainer(ctx, owner, "deepseek-harness", "byok", "", "interactive", key)
			return containerWireState(v, 0), err
		}
		first, err := create("first")
		check(!(err != nil || first.Name != "我的容器"), first, err)
		second, err := create("second")
		check(!(err != nil || second.Name != "我的容器（1）"), second, err)
		_, err = service.transition(ctx, owner, first.ContainerID, "remove")
		check(!(err != nil), err)
		reused, err := create("reuse")
		check(!(err != nil || reused.Name != "我的容器"), reused, err)
		results := make(chan wire.ContainerState, 2)
		failures := make(chan error, 2)
		for _, key := range []string{"parallel-a", "parallel-b"} {
			wg.Add(1)
			go func(key string) { defer wg.Done(); value, err := create(key); results <- value; failures <- err }(key)
		}
		wg.Wait()
		one, two := <-results, <-results
		err1, err2 := <-failures, <-failures
		check(!(err1 != nil || err2 != nil || one.Name == two.Name || one.Name == "" || two.Name == ""), "name race", one, two, err1, err2)

		// Never-renamed legacy names read as the default names; the stored name stays.
		legacyOwner := "legacy-" + uuid.NewString()
		legacy := map[string]string{}
		for i, row := range []struct {
			name   string
			custom bool
		}{{"DSH 1", false}, {"DSH 2", false}, {"DSH 3", true}} {
			now := time.Now().UnixMilli() + int64(i)
			spec, _ := specFor("deepseek-harness")
			v := containerRecord{ID: "dc_" + uuid.NewString(), Owner: legacyOwner, Name: row.name, NameCustom: row.custom, Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: spec.Spec, State: "stopped", Provider: "aliyuneci", CreatedAtMS: now, UpdatedAtMS: now}
			check(!(store.create(ctx, v) != nil), "legacy fixture", row.name)
			legacy[row.name] = v.ID
		}
		_, err = service.transition(ctx, legacyOwner, legacy["DSH 1"], "remove")
		check(!(err != nil), err)
		rows, err := store.list(ctx, legacyOwner)
		check(!(err != nil), err)
		shown := map[string]string{}
		for _, v := range rows {
			shown[v.ID] = v.Name
		}
		check(shown[legacy["DSH 2"]] == "我的容器（1）" && shown[legacy["DSH 3"]] == "DSH 3", "legacy display names", shown)
		removed, err := store.get(ctx, legacyOwner, legacy["DSH 1"])
		check(!(err != nil || removed.Name != "我的容器"), "legacy display name", removed, err)
		for name, id := range legacy {
			var stored string
			check(!(db.db.QueryRowContext(ctx, `SELECT name FROM dsh_containers WHERE id=?`, id).Scan(&stored) != nil || stored != name), "stored name changed", name, stored)
		}
		// A legacy "DSH 1" occupies the default name it is shown as.
		occupied := "legacy-new-" + uuid.NewString()
		spec, _ := specFor("deepseek-harness")
		now := time.Now().UnixMilli()
		check(!(store.create(ctx, containerRecord{ID: "dc_" + uuid.NewString(), Owner: occupied, Name: "DSH 1", Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: spec.Spec, State: "stopped", Provider: "aliyuneci", CreatedAtMS: now, UpdatedAtMS: now}) != nil), "legacy fixture")
		fresh, err := service.createContainer(ctx, occupied, "deepseek-harness", "byok", "", "interactive")
		check(!(err != nil || fresh.Name != "我的容器（1）"), "new default name collided with a legacy name", fresh, err)
	})

	t.Log("MySQL generated unique index passed concurrent starts; hosted run uses a separate slot")
}

func TestContainerSessionEndLeavesComputerIdle(t *testing.T) {
	db, _ := historyTestMySQL(t)
	ctx := context.Background()
	a := newTestApp()
	control := &containerRuntime{machines: map[string]string{}, active: map[string]bool{}}
	containers := &containerService{
		store:           &containerStore{db: db.db},
		platformEnabled: func(context.Context) (bool, error) { return true, nil },
	}
	a.containerState.Store(&containerRuntimeState{service: containers, control: control})
	v, err := containers.createContainer(ctx, "idle-"+uuid.NewString(), "deepseek-harness", "platform", "fixture", "interactive")
	if err != nil {
		t.Fatal(err)
	}
	machine := "m-idle-" + uuid.NewString()
	seedOwnedMachine(a, v.Owner, machine, "s-container-idle")
	v, err = containers.store.mutate(ctx, v.Owner, v.ID, func(row *containerRecord) error {
		row.State = "idle"
		row.MachineID = sql.NullString{String: machine, Valid: true}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	control.record(v)
	published := make(chan containerRecord, 4)
	containers.publish = func(row containerRecord) { published <- row }
	if _, ok := a.prepareTurnStarted("s-container-idle"); !ok {
		t.Fatal("fixture did not start a turn")
	}
	await := func(want string) {
		t.Helper()
		select {
		case row := <-published:
			if row.State != want {
				t.Fatalf("state = %q, want %q", row.State, want)
			}
			if want == "idle" && row.IdleDeadlineMS <= time.Now().UnixMilli() {
				t.Fatal("idle deadline was not scheduled")
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("container did not enter %s", want)
		}
	}
	a.observeContainerSessions(machine)
	await("running")
	if _, _, err := a.sessions.DoneDurable("s-container-idle", "completed", false); err != nil {
		t.Fatal(err)
	}
	a.observeContainerSessions(machine)
	await("idle")
}

type teamWorkspaceFixture struct {
	Service   *containerService
	Tickets   *containerTicketService
	Deadlines *containerRuntime
}

func (app *App) TeamWorkspaceForTest() teamWorkspaceFixture {
	state := app.loadContainerState()
	return teamWorkspaceFixture{Service: state.service, Tickets: state.tickets, Deadlines: state.control}
}

func (app *App) InitContainerRuntimeForTest() {
	state := app.loadContainerState()
	state.control = newContainerRuntime()
	app.containerState.Store(&state)
}

func (app *App) ContainerBootstrapForTest(ctx context.Context, record ext.ContainerRecord) (map[string]string, error) {
	return app.containerBootstrap(ctx, record)
}
