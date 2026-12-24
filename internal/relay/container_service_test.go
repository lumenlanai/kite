package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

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

// Only the platform, object storage and the container's computer are replaced here.
func TestContainerSaveContinuesAfterFailure(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	platformKey := regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`) // the platform's own rule
	const signed = "https://objects.invalid/snapshot?Signature=signed-secret"
	conflict, failing := []byte(`{"error":{"code":"storage_idempotency_conflict"}}`), []byte(`{"error":{"code":"storage_usage_unavailable"}}`)
	for _, row := range []struct {
		name                            string
		upload                          wire.ContainerSnapshotResult // answer to the first upload
		refuse                          []byte                       // the platform's answer while refusing
		refusals, recordFails, reserves int
		lostAnswer, offline             bool
		packing                         time.Duration
		seq                             int64
		ops, deleted, step, reason      string
		waits                           string
	}{
		{name: "failed upload", upload: wire.ContainerSnapshotResult{Code: "snapshot_upload_failed", Detail: "HTTP 403 AccessDenied " + signed}, ops: "pack4 upload4 upload4", reserves: 1, seq: 4, deleted: "3", step: "upload", reason: "HTTP 403 AccessDenied", waits: "30s"},
		{name: "lost reservation answer", lostAnswer: true, ops: "pack4 upload4", reserves: 2, seq: 4, deleted: "3", step: "reserve", reason: "connection reset", waits: "30s"},
		{name: "failed registration", recordFails: 1, ops: "pack4 upload4", reserves: 1, seq: 4, deleted: "3", step: "record", reason: "ledger busy", waits: "30s"},
		{name: "number refused by the edition", refusals: 1, ops: "pack4 pack5 upload5", reserves: 2, seq: 5, deleted: "3 4", step: "reserve", reason: "storage_usage_unavailable"},
		{name: "number refused by the platform", refuse: conflict, refusals: 1, ops: "pack4 pack5 upload5", reserves: 2, seq: 5, deleted: "3 4", step: "reserve", reason: "storage_idempotency_conflict"},
		{name: "object already stored", upload: wire.ContainerSnapshotResult{Code: "snapshot_upload_exists"}, ops: "pack4 upload4 pack5 upload5", reserves: 2, seq: 5, deleted: "3 4", step: "upload", reason: "snapshot_upload_exists"},
		{name: "platform failing", refuse: failing, refusals: 9, ops: "pack4", reserves: 3, seq: 3, step: "reserve", reason: "storage_usage_unavailable", waits: "30s 1m30s"},
		{name: "computer reconnects before the last attempt", offline: true, ops: "pack4 upload4", reserves: 1, seq: 4, deleted: "3", step: "pack", reason: "container_lost", waits: "30s 1m30s"},
		{name: "still refused after forty minutes", refusals: 9, packing: 15 * time.Minute, ops: "pack4 pack5 pack6", reserves: 3, seq: 3, step: "reserve", reason: "storage_usage_unavailable"},
	} {
		t.Run(row.name, func(t *testing.T) {
			a := newTestApp()
			core, logs := observer.New(zap.WarnLevel)
			a.log = zap.New(core)
			var reserves, deleted, ops, waits []string
			var late atomic.Int64
			var connect func()
			access := &ext.ContainerWorkspaceAccess{
				SetReady: func(bool) {}, Available: func() bool { return true }, Bucket: func() string { return "fixture" },
				Prefixes: func(context.Context) (int, []byte, error) { return 503, nil, nil },
				Reserve: func(_ context.Context, body []byte) (string, []byte, error) {
					var request struct{ IdempotencyKey string }
					if json.Unmarshal(body, &request) != nil || !platformKey.MatchString(request.IdempotencyKey) {
						t.Errorf("the platform rejects key %q", request.IdempotencyKey)
					}
					reserves = append(reserves, string(body))
					switch {
					case row.lostAnswer && len(reserves) == 1:
						return "", nil, errors.New("connection reset")
					case len(reserves) <= row.refusals:
						return "storage_usage_unavailable", row.refuse, nil
					}
					return "", []byte(`{"code":0,"data":{"id":"res_fixture"}}`), nil
				},
				Record: func(_ context.Context, event ext.StorageEvent) error {
					if event.Present && row.recordFails > 0 {
						row.recordFails--
						return errors.New("ledger busy")
					}
					return nil
				},
				Delete: func(_ context.Context, key string) error {
					deleted = append(deleted, key[strings.LastIndex(key, "/")+1:])
					return nil
				},
			}
			a.InstallContainerStartup(&relaytest.ContainerProvider{}, ext.ContainerStartup{DB: db.db, Workspace: access, Signer: containerRuntimeSignerFixture{}, SignerEndpoint: "https://objects.invalid", Ready: true, SavePause: func(_ context.Context, d time.Duration) error {
				if waits = append(waits, d.String()); row.offline && len(waits) == 2 {
					connect()
				}
				return nil
			}})
			a.containerStorage.now = func() time.Time { return time.Now().Add(time.Duration(late.Load())) }
			machine, stamp := "m-save-"+uuid.NewString(), time.Now().UnixMilli()
			v := containerRecord{ID: "dc_" + uuid.NewString(), Owner: "save-" + uuid.NewString(), Name: "fixture", Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: "1c2g", State: "saving", Provider: "aliyuneci", MachineID: sql.NullString{String: machine, Valid: true}, SavedSeq: 3, SavedAtMS: stamp - 1000, CreatedAtMS: stamp - 2000, UpdatedAtMS: stamp}
			if err := a.Operations().store.create(ctx, v); err != nil {
				t.Fatal(err)
			}
			connect = func() {
				peer := seedOwnedMachine(a, v.Owner, machine, "")
				peer.containerMode = true
				go func() {
					for {
						var message outMsg
						select {
						case <-peer.closed:
							return
						case message = <-peer.send:
						}
						var request wire.ContainerSnapshotRequest
						if message.json.Type != wire.TypeContainerSnapshotRequest || message.json.Decode(&request) != nil {
							continue
						}
						if ops = append(ops, request.Op+strconv.FormatInt(request.Seq, 10)); request.Op == "pack" {
							late.Add(int64(row.packing))
						}
						result := wire.ContainerSnapshotResult{Status: "ok", Bytes: 8, SHA256: strings.Repeat("a", 64)}
						if request.Op == "upload" && row.upload.Code != "" {
							result, row.upload = row.upload, wire.ContainerSnapshotResult{}
						}
						result.ReqID, result.ContainerID, result.Op, result.Seq = request.ReqID, v.ID, request.Op, request.Seq
						a.handleDaemonFrame(machine, relaytest.Frame(t, wire.TypeContainerSnapshotResult, result))
					}
				}()
			}
			if !row.offline {
				connect()
			}
			done := make(chan containerRecord, 1)
			a.Operations().publish = func(v containerRecord) { done <- v }
			if err := a.runContainerDeadline(ctx, a.loadContainerState(), containerDeadline{id: v.ID, kind: "saving"}); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.State != "stopped" || got.SavedSeq != row.seq || (got.LastCode == ext.ContainerSaveFailed) != (row.seq == 3) {
				t.Fatalf("state=%s code=%s seq=%d ops=%v", got.State, got.LastCode, got.SavedSeq, ops)
			}
			if strings.Join(waits, " ") != row.waits {
				t.Fatalf("waited %v between attempts, want %q", waits, row.waits)
			}
			if strings.Join(ops, " ") != row.ops || strings.Join(deleted, " ") != row.deleted || len(reserves) != row.reserves {
				t.Fatalf("ops=%v deleted=%v reservations=%d", ops, deleted, len(reserves))
			}
			if row.lostAnswer && reserves[0] != reserves[1] {
				t.Fatal("a lost answer was asked again with a different request", reserves)
			}
			failures := append(logs.FilterMessage("container save failed").All(), observer.LoggedEntry{})
			if f := failures[0].ContextMap(); f["container"] != v.ID || f["seq"] != int64(4) || f["attempt"] != int64(1) || f["step"] != row.step || !strings.Contains(f["reason"].(string), row.reason) || strings.Contains(f["reason"].(string), "signed-secret") {
				t.Fatalf("save failure log: %v", f)
			}
		})
	}
}

func TestContainerReleaseRetrySchedule(t *testing.T) {
	db, ctx := historyTestMySQL(t)
	for _, from := range []string{"running", "starting"} {
		t.Run(from, func(t *testing.T) {
			a := newTestApp()
			provider := &relaytest.ContainerProvider{Fail: errors.New("deletion pending")}
			a.InstallContainerStartup(provider, ext.ContainerStartup{DB: db.db, Ready: true, Workspace: &ext.ContainerWorkspaceAccess{SetReady: func(bool) {}}})
			service := a.Operations()
			var clock atomic.Int64
			clock.Store(time.Now().UnixMilli())
			service.now = func() time.Time { return time.UnixMilli(clock.Load()) }
			service.afterSave = nil
			service.save = func(_ context.Context, v containerRecord) (containerSnapshot, error) {
				return containerSnapshot{Seq: v.SavedSeq + 1, Bytes: 1, AtMS: clock.Add((20 * time.Minute).Milliseconds())}, nil
			}
			v := containerRecord{ID: "dc_" + uuid.NewString(), Owner: "release-" + uuid.NewString(), Name: "fixture", Agent: "deepseek-harness", Channel: "byok", Purpose: "interactive", Spec: "1c2g", State: from, Provider: "aliyuneci", ProviderRef: `{"groupId":"eci-release"}`, MachineID: sql.NullString{String: "m-release-" + uuid.NewString(), Valid: true}, CreatedAtMS: 1, UpdatedAtMS: clock.Load() - 1000}
			if err := service.store.create(ctx, v); err != nil {
				t.Fatal(err)
			}
			seedOwnedMachine(a, v.Owner, v.MachineID.String, "")
			// next waits for the retry that the last failure scheduled.
			next := func() containerDeadline {
				t.Helper()
				for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
					control := a.Timers()
					control.mu.Lock()
					deadlines := slices.Clone(control.deadlines)
					control.mu.Unlock()
					if i := slices.IndexFunc(deadlines, func(d containerDeadline) bool { return d.id == v.ID && d.kind == "release" }); i >= 0 {
						return deadlines[i]
					}
				}
				t.Fatal("no release retry scheduled")
				return containerDeadline{}
			}
			if from == "running" {
				a.saveContainerBackground(a.loadContainerState(), v.Owner, v.ID, "stop")
			} else {
				a.failContainerStartup(ctx, a.loadContainerState(), v)
			}
			round := func(at int64) {
				t.Helper()
				clock.Store(at)
				if _, err := a.containerDeadlineRound(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// The sweep arrives while the first retry is still deleting.
			swept, once := make(chan error, 1), sync.Once{}
			provider.OnDelete = func() {
				once.Do(func() {
					go func() { swept <- service.releaseSweep(ctx, v.Owner) }()
					time.Sleep(200 * time.Millisecond)
				})
			}
			for i, seconds := range []int64{15, 30, 60, 120, 300, 600, 600} {
				due := next()
				if got := due.at - clock.Load(); got != seconds*1000 || provider.Deletes() != i+1 {
					t.Fatalf("retry %d after %dms with %d attempts, want %ds", i+1, got, provider.Deletes(), seconds)
				}
				round(due.at - 1)
				if err := service.releaseSweep(ctx, v.Owner); err != nil || provider.Deletes() != i+1 {
					t.Fatal("released ahead of the schedule", provider.Deletes(), err)
				}
				round(due.at)
				if i == 0 {
					if err := <-swept; err != nil {
						t.Fatal("released twice at once", err)
					}
				}
			}
			next()
			// A restarted relay knows only the stored times. It tries at once, then keeps the long interval.
			clock.Add((3 * time.Minute).Milliseconds())
			state := a.loadContainerState()
			state.control = newContainerRuntime()
			service.retries = state.control
			a.containerState.Store(&state)
			if err := a.restoreContainerRuntime(ctx, state); err != nil {
				t.Fatal(err)
			}
			due := next()
			if due.at != clock.Load() {
				t.Fatalf("restarted relay waits %dms before it releases", due.at-clock.Load())
			}
			// Only this container's retry may run; the shared database holds other rows.
			state.control.mu.Lock()
			state.control.deadlines = containerDeadlineHeap{due}
			state.control.mu.Unlock()
			round(due.at)
			if due = next(); due.at-clock.Load() != (10 * time.Minute).Milliseconds() {
				t.Fatalf("restarted relay fell back to %dms", due.at-clock.Load())
			}
			provider.Fail = nil
			round(due.at)
			for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				got, err := service.store.get(ctx, v.Owner, v.ID)
				if err == nil && got.ProviderRef == "" && containerInactive(got) {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("not released: state=%s ref=%s err=%v", got.State, got.ProviderRef, err)
				}
			}
		})
	}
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
