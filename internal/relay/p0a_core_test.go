package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type p0APlugin struct {
	relaytest.MCPPlugin
	caps    ext.Caps
	store   ext.ObjectStore
	openErr error
}

func (p *p0APlugin) Caps() ext.Caps { return p.caps }
func (p *p0APlugin) ObjectStore() ext.ObjectStoreOpener {
	return func(*ext.CoreEnv, *zap.Logger) (ext.ObjectStore, error) {
		if p.openErr != nil {
			return nil, p.openErr
		}
		return p.store, nil
	}
}

type p0AMemberPolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
	inactive bool
}

func (p *p0AMemberPolicy) TeamMemberActive(context.Context, string) bool { return !p.inactive }

func p0AAttachPolicy(app *App, policy *p0AMemberPolicy) {
	app.caps.TeamPolicy = true
	app.plugins = append(app.plugins, policy)
}

func TestCoreP0ABackend(t *testing.T) {
	t.Run("disable bots capability", func(t *testing.T) {
		t.Setenv("KITE_BOTS_ENABLED", "true")
		plugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-caps"}, caps: ext.Caps{DisableBots: true}}
		app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
		if !app.caps.DisableBots || !app.catalog.disableBots {
			t.Fatal("DisableBots did not flow into the app and tool catalog")
		}
		useTestWebAuthn(app, stubWebAuthn{})
		router := gin.New()
		app.RegisterRoutes(router)
		client := relaytestHTTP(router, "alice")
		var features struct{ Bots *bool }
		res := client.Request(http.MethodGet, "/v1/features", nil)
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &features) != nil || features.Bots == nil || *features.Bots {
			t.Fatalf("features with DisableBots: %d %s", res.Code, res.Body)
		}
		for _, route := range [][2]string{
			{http.MethodGet, "/v1/bots"}, {http.MethodPost, "/v1/bots"}, {http.MethodGet, "/v1/bots/options"},
			{http.MethodGet, "/v1/account/timezone"}, {http.MethodPost, "/v1/account/timezone"},
		} {
			if got := client.Request(route[0], route[1], nil).Code; got != http.StatusNotFound {
				t.Fatalf("%s %s with DisableBots = %d, want 404", route[0], route[1], got)
			}
		}
		for _, tools := range [][]sessiontools.Tool{app.catalog.agentTools(agentCredential{Scopes: agentScopes}), app.userSessionTools()} {
			for _, tool := range tools {
				if strings.HasPrefix(tool.Name, "kite_bot_") || tool.Name == sessiontools.SetTimezone {
					t.Fatalf("disabled automation tool listed: %s", tool.Name)
				}
			}
		}
		for _, spec := range newRelaySchedule(app, nil).Snapshot() {
			if spec.Name == "gr.bots.tick" {
				t.Fatal("gr.bots.tick registered while DisableBots is set")
			}
		}
		peer := relaytestHTTP(router, relaytestHTTP(router, "alice").SeedMachine(t, "m-p0a-caps")).Daemon(t)
		peer.Send(t, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: "m-p0a-caps", Version: "v0.49.26"}))
		var ack wire.HelloAck
		if err := peer.Expect(t, wire.TypeHelloAck).Decode(&ack); err != nil || wire.HasCap(ack.Caps, wire.CapBotsV1) {
			t.Fatalf("hello.ack with DisableBots: err=%v caps=%v", err, ack.Caps)
		}
	})

	t.Run("object store optional startup and recovery", func(t *testing.T) {
		store := &readyzObjectStore{backend: "s3", bucket: "plugin-bucket", err: errors.New("storage unreachable")}
		plugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-store"}, caps: ext.Caps{ObjectStoreOptional: true}, store: store}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		relayInstance, err := New(ctx, &Config{}, AssembleOptions{Log: zap.NewNop(), Stop: cancel, Plugins: []ext.RelayPlugin{plugin}})
		if err != nil {
			t.Fatalf("ObjectStoreOptional startup failed on reachability probe: %v", err)
		}
		defer relayInstance.Close()
		app := relayInstance.app
		if app.groupObjects.healthCode() == "" {
			t.Fatal("failed startup probe should keep storage unavailable")
		}
		if err := app.groupObjects.putMarkdown(ctx, "kite/test", []byte("x")); !errors.Is(err, errObjectStoreUnavailable) {
			t.Fatalf("write during outage = %v, want object_store_unavailable", err)
		}
		if view := app.groupObjects.status(); view.Bucket != "plugin-bucket" {
			t.Fatalf("object storage view bucket = %q", view.Bucket)
		}
		store.err = nil
		if err := app.groupObjects.probe(ctx); err != nil || !app.groupObjects.status().Healthy || app.groupObjects.healthCode() != "" {
			t.Fatalf("recovery probe did not restore storage: %v %+v", err, app.groupObjects.status())
		}
		payload := []byte("payload")
		sum := sha256.Sum256(payload)
		if err := app.groupObjects.putMarkdown(ctx, "kite/test", payload); err != nil {
			t.Fatalf("write after recovery: %v", err)
		}
		if body, err := app.groupObjects.readMarkdown(ctx, "kite/test", hex.EncodeToString(sum[:])); err != nil || body != "payload" {
			t.Fatalf("read after recovery = %q, %v", body, err)
		}
	})

	t.Run("object store config error still refuses startup", func(t *testing.T) {
		plugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-store-bad"}, caps: ext.Caps{ObjectStoreOptional: true}, openErr: errors.New("credential file unreadable")}
		if _, err := New(context.Background(), &Config{}, AssembleOptions{Log: zap.NewNop(), Stop: func() {}, Plugins: []ext.RelayPlugin{plugin}}); err == nil || !strings.Contains(err.Error(), "object storage startup") {
			t.Fatalf("open error did not refuse startup: %v", err)
		}
		cfg := &Config{groupObjects: objectStorageConfig{endpoint: "127.0.0.1:1", bucket: "b", region: "r", accessKey: "a", secretFile: filepath.Join(t.TempDir(), "missing-secret")}}
		if _, err := newObjectStore(cfg, nil, zap.NewNop()); err == nil {
			t.Fatal("unreadable S3 credential file should fail to open storage")
		}
	})

	t.Run("plugin bucket overrides configured bucket", func(t *testing.T) {
		view := newObjectStorage(&readyzObjectStore{backend: "s3", bucket: "plugin-bucket"}, "config-bucket").status()
		if view.Bucket != "plugin-bucket" {
			t.Fatalf("bucket = %q, want plugin-bucket", view.Bucket)
		}
	})

	t.Run("disabled member timer and wake hold until re-enabled", func(t *testing.T) {
		r := newWatchRig(t, "s-p0a-timer-wake")
		policy := &p0AMemberPolicy{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-member-policy"}}
		p0AAttachPolicy(r.app, policy)
		tid := newWatchID("tm_")
		nextAt := r.now.UnixMilli() - 1000
		if _, err := r.db.Exec(`INSERT INTO session_timers(id,owner,session_id,note,delay_s,every_s,max_wakes,fired,next_at_ms,state,end_reason,args_hash,created_at_ms) VALUES(?,?,?,'停用期间不响',60,300,3,0,?,'active','','h',?)`, tid, watchRigOwner, r.sid, nextAt, r.now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		deliveryID := "p0a-disabled-wake"
		wk := wakeRow{Owner: watchRigOwner, SessionID: r.sid, DeliveryID: deliveryID, Kind: watchWakeKindWatch, RefID: "w_ref", Text: "成员停用期间的叫醒", CreatedAt: r.now.Add(-time.Minute).UnixMilli()}
		if err := insertWake(r.ctx, r.db, wk); err != nil {
			t.Fatal(err)
		}
		policy.inactive = true
		for i := 0; i < 2; i++ {
			if _, err := r.w.sweep(r.ctx); err != nil {
				t.Fatal(err)
			}
		}
		r.w.deliverWake(r.ctx, wk)
		timer, _, err := getTimer(r.ctx, r.db, tid, false)
		if err != nil || timer.Fired != 0 || timer.NextAt != nextAt || timer.State != timerActive {
			t.Fatalf("disabled timer advanced: %+v err=%v", timer, err)
		}
		if state, _ := r.wake(t, "timer:"+tid+":1"); state != "" {
			t.Fatalf("disabled timer created a wake: %q", state)
		}
		if state, _ := r.wake(t, deliveryID); state != "pending" || r.delivered(t, deliveryID) {
			t.Fatalf("disabled wake state=%q delivered=%v", state, r.delivered(t, deliveryID))
		}
		policy.inactive = false
		if _, err := r.w.sweep(r.ctx); err != nil {
			t.Fatal(err)
		}
		r.w.deliverWake(r.ctx, wk)
		timer, _, _ = getTimer(r.ctx, r.db, tid, false)
		if timer.Fired != 1 || timer.NextAt <= nextAt || timer.State != timerActive {
			t.Fatalf("re-enabled timer did not fire once: %+v", timer)
		}
		if state, _ := r.wake(t, "timer:"+tid+":1"); state != wakeHandled {
			t.Fatalf("timer wake after re-enable = %q", state)
		}
		if state, _ := r.wake(t, deliveryID); state != wakeHandled || !r.delivered(t, deliveryID) {
			t.Fatalf("re-enabled wake state=%q delivered=%v", state, r.delivered(t, deliveryID))
		}
		if _, err := r.w.sweep(r.ctx); err != nil {
			t.Fatal(err)
		}
		if again, _, _ := getTimer(r.ctx, r.db, tid, false); again.Fired != 1 {
			t.Fatalf("same timer fired twice after re-enable: fired=%d", again.Fired)
		}
		r.w.deliverWake(r.ctx, wk)
		var count int
		if err := r.db.QueryRow(`SELECT COUNT(*) FROM session_deliveries WHERE owner=? AND session_id=? AND delivery_id=?`, watchRigOwner, r.sid, deliveryID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("repeated wake delivery rows = %d, err=%v", count, err)
		}
	})

	t.Run("disabled member group ask fails then resumes active", func(t *testing.T) {
		app := newTestApp()
		ctx := t.Context()
		dc := seedOwnedMachine(app, groupTestOwner, "m-p0a-group", "")
		seedTUISession(t, app, "m-p0a-group", "s-p0a-group", "claude-code")
		policy := &p0AMemberPolicy{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-member-policy"}}
		p0AAttachPolicy(app, policy)
		row := groupRow{ID: groupIDWithPrefix("gg_"), Owner: groupTestOwner, Name: "P0A", NextSeq: 1, MaxChars: 200, MaxRounds: 5}
		g, _, err := app.groups.store.create(ctx, row, func(tx *groupTransaction) error {
			m := groupMember{ID: "a", Kind: "agent", SessionID: "s-p0a-group", MachineID: "m-p0a-group", Name: "甲", Vendor: "claude-code"}
			tx.state.Members[m.ID] = m
			app.groupOpenTopic(tx, "停用期间不派问", 5, 5_000_000)
			return nil
		})
		if err != nil || g.Asks["a"].State != "created" {
			t.Fatalf("group fixture ask = %+v, %v", g.Asks, err)
		}
		policy.inactive = true
		app.groupDispatchAsk(ctx, groupTestOwner, g.ID, g.Asks["a"])
		after, err := app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || after.Asks["a"].State != "failed" || after.Asks["a"].Failure != "member_disabled" {
			t.Fatalf("disabled group ask = %+v, %v", after.Asks["a"], err)
		}
		for _, frame := range collectDaemonFrames(dc) {
			if frame.Type == wire.TypeTermDeliver {
				t.Fatal("disabled member received a group delivery")
			}
		}
		policy.inactive = false
		var next groupAsk
		if _, err := app.groupMutate(ctx, groupTestOwner, g.ID, func(tx *groupTransaction) error {
			next = app.groupNewAsk(tx.state, tx.state.Members["a"], "broadcast", tx.state.NextSeq-1)
			tx.state.touch()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		app.groupDispatchAsk(ctx, groupTestOwner, g.ID, next)
		final, err := app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || final.Asks["a"].ID != next.ID || final.Asks["a"].State != "sent" {
			t.Fatalf("re-enabled group ask = %+v, %v", final.Asks["a"], err)
		}
	})

	t.Run("disconnect daemon keeps credentials", func(t *testing.T) {
		app := newTestApp()
		token := app.authn.Issue("m-p0a-disc", MachineScope{}).Token
		dc := seedOwnedMachine(app, "p0a-owner", "m-p0a-disc", "")
		if !app.Machines().DisconnectDaemon("m-p0a-disc") {
			t.Fatal("DisconnectDaemon reported no connection closed")
		}
		select {
		case <-dc.closed:
		case <-time.After(time.Second):
			t.Fatal("daemon connection was not closed")
		}
		if _, err := app.authn.Verify(token); err != nil {
			t.Fatalf("disconnect revoked daemon credential: %v", err)
		}
	})
}
