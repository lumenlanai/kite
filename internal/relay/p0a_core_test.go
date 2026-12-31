package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/minio/minio-go/v7"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/stagedq"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type p0APlugin struct {
	relaytest.MCPPlugin
	caps                    ext.Caps
	store                   ext.ObjectStore
	openErr                 error
	bindTools, prepareTools []string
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
func (p *p0APlugin) BindHost(h ext.Host) {
	p.bindTools = p0AToolNames(h.Tools().AgentTools(ext.AgentCredential{Scopes: agentScopes}))
}
func (p *p0APlugin) PrepareServices(h ext.Host) {
	p.prepareTools = p0AToolNames(h.Tools().AgentTools(ext.AgentCredential{Scopes: agentScopes}))
}

func p0AToolNames(tools []sessiontools.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}
func p0AHasBotTool(names []string) bool {
	for _, name := range names {
		if strings.HasPrefix(name, "kite_bot_") || name == sessiontools.SetTimezone {
			return true
		}
	}
	return false
}

type p0AMemberPolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
	inactive atomic.Bool
	mu       sync.RWMutex
	owners   map[string]bool
	entered  chan struct{}
	release  chan struct{}
	blockOne sync.Once
}

func (p *p0AMemberPolicy) TeamMemberActive(_ context.Context, actor string) bool {
	if p.inactive.Load() {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return !p.owners[actor]
}
func (p *p0AMemberPolicy) setOwnerInactive(owner string, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owners == nil {
		p.owners = map[string]bool{}
	}
	p.owners[owner] = on
}
func (p *p0AMemberPolicy) TeamMemberComputerMachine(context.Context, string) (bool, error) {
	return true, nil
}
func (p *p0AMemberPolicy) TeamComputerEnrollEnabled(context.Context, string) (bool, error) {
	if p.entered != nil {
		blocked := false
		p.blockOne.Do(func() {
			blocked = true
			close(p.entered)
			<-p.release
		})
		if blocked {
			return true, nil
		}
	}
	return !p.inactive.Load(), nil
}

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
		if p0AHasBotTool(plugin.bindTools) || p0AHasBotTool(plugin.prepareTools) {
			t.Fatalf("early plugin callbacks saw automation tools: bind=%v prepare=%v", plugin.bindTools, plugin.prepareTools)
		}
		if p0AHasBotTool(p0AToolNames(app.Tools().AgentTools(ext.AgentCredential{Scopes: agentScopes}))) {
			t.Fatal("Tools().AgentTools listed automation tools while DisableBots is set")
		}
		if _, err := app.botDispatch(t.Context(), botCaller{owner: "alice"}, sessiontools.BotList, botArguments{}); err == nil || err.Error() != "mcp_feature_off" {
			t.Fatalf("botDispatch with DisableBots = %v", err)
		}
		if _, err := app.callAutomationTool(t.Context(), botCaller{owner: "alice"}, sessiontools.BotList, json.RawMessage(`{}`)); err == nil || err.Error() != "mcp_feature_off" {
			t.Fatalf("callAutomationTool with DisableBots = %v", err)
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
		// 正例：未声明 DisableBots 时 BindHost / PrepareServices 已能看到自动化工具。
		enabledPlugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-caps-on"}}
		enabledApp := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{enabledPlugin}})
		if !p0AHasBotTool(enabledPlugin.bindTools) || !p0AHasBotTool(enabledPlugin.prepareTools) {
			t.Fatalf("enabled early callbacks missing automation tools: bind=%v prepare=%v", enabledPlugin.bindTools, enabledPlugin.prepareTools)
		}
		if !p0AHasBotTool(p0AToolNames(enabledApp.Tools().AgentTools(ext.AgentCredential{Scopes: agentScopes}))) {
			t.Fatal("enabled Tools().AgentTools did not list automation tools")
		}
	})

	t.Run("object store optional startup and recovery", func(t *testing.T) {
		store := &readyzObjectStore{backend: "s3", bucket: "plugin-bucket", err: syscall.ECONNREFUSED}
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
		if os.Getenv("KITE_TEST_RUN_RELAY") != "" {
			os.Args = []string{"kite-relay"}
			Run(Options{})
			return
		}
		plugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-store-bad"}, caps: ext.Caps{ObjectStoreOptional: true}, openErr: errors.New("credential file unreadable")}
		if _, err := New(context.Background(), &Config{}, AssembleOptions{Log: zap.NewNop(), Stop: func() {}, Plugins: []ext.RelayPlugin{plugin}}); err == nil || !strings.Contains(err.Error(), "object storage startup") {
			t.Fatalf("open error did not refuse startup: %v", err)
		}
		cfg := &Config{groupObjects: objectStorageConfig{endpoint: "127.0.0.1:1", bucket: "b", region: "r", accessKey: "a", secretFile: filepath.Join(t.TempDir(), "missing-secret")}}
		if _, err := newObjectStore(cfg, nil, zap.NewNop()); err == nil {
			t.Fatal("unreadable S3 credential file should fail to open storage")
		}
		relayProcess := func(t *testing.T, env ...string) (*exec.Cmd, *bytes.Buffer) {
			runCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			t.Cleanup(cancel)
			cmd := exec.CommandContext(runCtx, os.Args[0], "-test.run=^TestCoreP0ABackend$/^object_store_config_error_still_refuses_startup$")
			cmd.Env = append([]string{"KITE_TEST_RUN_RELAY=1"}, env...)
			output := &bytes.Buffer{}
			cmd.Stdout, cmd.Stderr = output, output
			return cmd, output
		}
		// 进程入口：默认对象目录建不出来（HOME 是个文件）时，说明原因并以失败码退出。
		home := filepath.Join(t.TempDir(), "home")
		if err := os.WriteFile(home, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		assertStartupFailure := func(t *testing.T, env ...string) {
			t.Helper()
			cmd, output := relayProcess(t, append([]string{"HOME=" + home}, env...)...)
			err := cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() <= 0 || !strings.Contains(output.String(), "object storage startup") {
				t.Fatalf("relay process with unusable object directory: %v\n%s", err, output)
			}
			t.Logf("relay process output:\n%s", output)
		}
		assertStartupFailure(t)

		// 启动途中收到停止信号：对象存储探测连上来时发 SIGTERM，按正常停止退出。
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		cmd, output := relayProcess(t, "HOME="+t.TempDir(),
			"KITE_RELAY_OBJECT_S3_ENDPOINT="+listener.Addr().String(), "KITE_RELAY_OBJECT_S3_PATH_STYLE=true",
			"KITE_RELAY_OBJECT_S3_BUCKET=bucket", "KITE_RELAY_OBJECT_S3_REGION=region",
			"KITE_RELAY_OBJECT_S3_ACCESS_KEY_ID=access", "KITE_RELAY_OBJECT_S3_SECRET_ACCESS_KEY=placeholder")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_, _ = io.Copy(io.Discard, conn)
		}()
		if err := cmd.Wait(); err != nil || !strings.Contains(output.String(), "启动途中收到停止信号") {
			t.Fatalf("relay process stopped during startup: %v\n%s", err, output)
		}

		t.Run("releases the writer lease", func(t *testing.T) {
			dsn := mysqlDSN(t)
			pg, done := openTestMySQL(t, dsn)
			defer done()
			leases := func() (n int) {
				t.Helper()
				if err := pg.db.QueryRowContext(dbpolicytest.FixtureContext(t.Context()), `SELECT COUNT(*) FROM light_action_writer_leases`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := leases()
			assertStartupFailure(t, "KITE_RELAY_DB_DSN="+dsn)
			if after := leases(); after != before {
				t.Fatalf("writer lease rows after failed startup = %d, want %d", after, before)
			}
		})
	})

	t.Run("object store fatal probe errors refuse startup", func(t *testing.T) {
		for _, tc := range []struct {
			name, code string
			setup      func(*readyzObjectStore)
		}{
			{"certificate", "tls", func(s *readyzObjectStore) {
				s.err = &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
			}},
			{"denied", "denied", func(s *readyzObjectStore) { s.err = os.ErrPermission }},
			{"mismatch", "mismatch", func(s *readyzObjectStore) { s.readData = []byte("wrong") }},
			{"mismatch plus delete timeout", "mismatch", func(s *readyzObjectStore) {
				s.readData, s.deleteErr = []byte("wrong"), context.DeadlineExceeded
			}},
			{"read 403 plus delete timeout", "denied", func(s *readyzObjectStore) {
				s.readErr, s.deleteErr = minio.ErrorResponse{StatusCode: 403, Code: "AccessDenied"}, context.DeadlineExceeded
			}},
			{"read 503 plus delete 403", "denied", func(s *readyzObjectStore) {
				s.readErr, s.deleteErr = minio.ErrorResponse{StatusCode: 503}, minio.ErrorResponse{StatusCode: 403, Code: "AccessDenied"}
			}},
			{"url error wrapping tls record header", "tls", func(s *readyzObjectStore) {
				s.err = &url.Error{Op: "Put", URL: "https://storage.invalid", Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := &readyzObjectStore{backend: "s3", bucket: "b"}
				tc.setup(store)
				plugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-store-fatal"}, caps: ext.Caps{ObjectStoreOptional: true}, store: store}
				_, err := New(context.Background(), &Config{}, AssembleOptions{Log: zap.NewNop(), Stop: func() {}, Plugins: []ext.RelayPlugin{plugin}})
				if err == nil || !strings.Contains(err.Error(), "object storage probe: "+tc.code) {
					t.Fatalf("fatal probe error with ObjectStoreOptional = %v, want code %s", err, tc.code)
				}
			})
		}
	})

	t.Run("plugin bucket overrides configured bucket", func(t *testing.T) {
		for _, tc := range []struct {
			name, backend, pluginBucket, configBucket, want string
		}{
			{"non-empty overrides", "s3", "  plugin-bucket ", "config-bucket", "plugin-bucket"},
			{"blank falls back", "s3", "  ", "config-bucket", "config-bucket"},
			{"non-s3 empty stays empty", "memory", "", "config-bucket", ""},
		} {
			if got := newObjectStorage(&readyzObjectStore{backend: tc.backend, bucket: tc.pluginBucket}, tc.configBucket).status().Bucket; got != tc.want {
				t.Fatalf("%s: bucket = %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	t.Run("optional object store probe keeps five minute retry interval", func(t *testing.T) {
		plugin := &p0APlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-probe-spec"}, caps: ext.Caps{ObjectStoreOptional: true}}
		app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
		getSpec := func(a *App) schedule.SpecView {
			t.Helper()
			for _, spec := range newRelaySchedule(a, nil).Snapshot() {
				if spec.Name == "gr.objects.probe" {
					return spec
				}
			}
			t.Fatal("gr.objects.probe not registered")
			return schedule.SpecView{}
		}
		if got := getSpec(app); got.Every != 5*time.Minute || got.IdleMax != 5*time.Minute {
			t.Fatalf("optional probe spec = %+v, want every=idleMax=5m", got)
		}
		if got := getSpec(newTestApp()); got.Every != 5*time.Minute || got.IdleMax != 40*time.Minute {
			t.Fatalf("default probe spec = %+v, want default idleMax=40m", got)
		}
		store := &readyzObjectStore{backend: "s3", err: syscall.ECONNREFUSED}
		app.groupObjects = newObjectStorage(store, "")
		probeSpec := objectProbeSpec(app, 50*time.Millisecond)
		probeSpec.Name, probeSpec.FastReason = "gr.objects.probe.test", "test"
		sched := schedule.New(nil)
		var runs atomic.Int64
		if _, err := sched.Register(probeSpec, func(ctx context.Context) (schedule.Outcome, error) {
			runs.Add(1)
			return schedule.RunError(app.groupObjects.probe)(ctx)
		}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		sched.Start(ctx)
		deadline := time.Now().Add(800 * time.Millisecond)
		for runs.Load() < 6 && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		}
		cancel()
		sched.Wait()
		if runs.Load() < 6 {
			t.Fatalf("continuous probe failures backed off: only %d runs", runs.Load())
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
		policy.inactive.Store(true)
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
		policy.inactive.Store(false)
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
		policy.inactive.Store(true)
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
		policy.inactive.Store(false)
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

	t.Run("disabled member timers do not starve later active timers", func(t *testing.T) {
		r := newWatchRig(t, "s-p0a-timer-cursor")
		policy := &p0AMemberPolicy{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-cursor-policy"}}
		p0AAttachPolicy(r.app, policy)
		policy.setOwnerInactive("p0a-disabled-a", true)
		policy.setOwnerInactive("p0a-disabled-b", true)
		base := r.now.UnixMilli() - 1000
		insertTimer := func(id, owner string) {
			t.Helper()
			if _, err := r.db.Exec(`INSERT INTO session_timers(id,owner,session_id,note,delay_s,every_s,max_wakes,fired,next_at_ms,state,end_reason,args_hash,created_at_ms) VALUES(?,?,?,'cursor',60,300,3,0,?,'active','','h',?)`, id, owner, r.sid, base, r.now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 50; i++ {
			owner := "p0a-disabled-a"
			if i == 49 {
				owner = "p0a-disabled-b"
			}
			insertTimer(fmt.Sprintf("tm_p0a_d%02d", i), owner)
		}
		const activeID = "tm_p0a_z_active"
		insertTimer(activeID, watchRigOwner)
		fired := func(id string) int {
			t.Helper()
			timer, _, err := getTimer(r.ctx, r.db, id, false)
			if err != nil {
				t.Fatal(err)
			}
			return timer.Fired
		}
		if _, err := r.w.sweep(r.ctx); err != nil {
			t.Fatal(err)
		}
		if got := fired(activeID); got != 0 {
			t.Fatalf("active timer fired in disabled first page: %d", got)
		}
		if _, err := r.w.sweep(r.ctx); err != nil {
			t.Fatal(err)
		}
		if got := fired(activeID); got != 1 {
			t.Fatalf("active timer after page wrap = %d, want 1", got)
		}
		if state, _ := r.wake(t, "timer:"+activeID+":1"); state != wakeHandled {
			t.Fatalf("active timer wake = %q", state)
		}
		if _, err := r.w.sweep(r.ctx); err != nil {
			t.Fatal(err)
		}
		if got := fired(activeID); got != 1 {
			t.Fatalf("active timer double fired: %d", got)
		}
		policy.setOwnerInactive("p0a-disabled-b", false)
		for i := 0; i < 2; i++ {
			if _, err := r.w.sweep(r.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := fired("tm_p0a_d49"); got != 1 {
			t.Fatalf("re-enabled disabled timer fired = %d, want 1", got)
		}
		if got := fired("tm_p0a_d00"); got != 0 {
			t.Fatalf("still-disabled timer fired = %d", got)
		}
		if _, err := r.w.sweep(r.ctx); err != nil {
			t.Fatal(err)
		}
		if got := fired("tm_p0a_d49"); got != 1 {
			t.Fatalf("re-enabled disabled timer double fired: %d", got)
		}
	})

	t.Run("disabled member clears half-committed staged group ask", func(t *testing.T) {
		app := newTestApp()
		ctx := t.Context()
		dc := seedOwnedMachine(app, groupTestOwner, "m-p0a-staged", "")
		seedTUISession(t, app, "m-p0a-staged", "s-p0a-staged", "claude-code")
		policy := &p0AMemberPolicy{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-staged-policy"}}
		p0AAttachPolicy(app, policy)
		boundary, ok := app.prepareTurnStarted("s-p0a-staged")
		if !ok {
			t.Fatal("could not start first turn")
		}
		row := groupRow{ID: groupIDWithPrefix("gg_"), Owner: groupTestOwner, Name: "P0A", NextSeq: 1, MaxChars: 200, MaxRounds: 5}
		g, _, err := app.groups.store.create(ctx, row, func(tx *groupTransaction) error {
			m := groupMember{ID: "a", Kind: "agent", SessionID: "s-p0a-staged", MachineID: "m-p0a-staged", Name: "甲", Vendor: "claude-code"}
			tx.state.Members[m.ID] = m
			app.groupOpenTopic(tx, "新派问", 5, 5_000_000)
			return nil
		})
		if err != nil || g.Asks["a"].State != "created" {
			t.Fatalf("group fixture ask = %+v, %v", g.Asks, err)
		}
		oldAsk := g.Asks["a"]
		if out, err := app.stagedDo(ctx, "s-p0a-staged", stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
			ID: oldAsk.deliveryID(), Text: "旧暂存问", Owner: groupTestOwner, Source: "group", At: app.staged.nowMs(),
		}}, nil); err != nil || !out.OK {
			t.Fatalf("stage old ask: %+v, %v", out, err)
		}
		list, err := app.staged.snapshot(ctx, "s-p0a-staged")
		if err != nil || !stagedHas(list.Items, oldAsk.deliveryID()) {
			t.Fatalf("old ask not waiting before disable: %+v, %v", list.Items, err)
		}
		policy.inactive.Store(true)
		app.groupDispatchAsk(ctx, groupTestOwner, g.ID, oldAsk)
		after, err := app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || after.Asks["a"].State != "failed" || after.Asks["a"].Failure != "member_disabled" {
			t.Fatalf("disabled group ask = %+v, %v", after.Asks["a"], err)
		}
		list, err = app.staged.snapshot(ctx, "s-p0a-staged")
		if err != nil || stagedHas(list.Items, oldAsk.deliveryID()) {
			t.Fatalf("old waiting staged ask not cleaned: %+v, %v", list.Items, err)
		}
		if err := app.phaseTurnDone(wire.TurnDone{SessionID: "s-p0a-staged", Generation: boundary.Generation, Code: "success"}); err != nil {
			t.Fatal(err)
		}
		if _, err := app.deliveries.lookup(ctx, groupTestOwner, "s-p0a-staged", oldAsk.deliveryID()); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("old half-committed ask was delivered: %v", err)
		}
		if frames := termDelivers(dc); len(frames) != 0 {
			t.Fatalf("old half-committed ask sent on turn end: %+v", frames)
		}
		policy.inactive.Store(false)
		boundary, ok = app.prepareTurnStarted("s-p0a-staged")
		if !ok {
			t.Fatal("could not start second turn")
		}
		var next groupAsk
		if _, err := app.groupMutate(ctx, groupTestOwner, g.ID, func(tx *groupTransaction) error {
			next = app.groupNewAsk(tx.state, tx.state.Members["a"], "broadcast", tx.state.NextSeq-1)
			tx.state.touch()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		app.groupDispatchAsk(ctx, groupTestOwner, g.ID, next)
		after, err = app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || after.Asks["a"].ID != next.ID || after.Asks["a"].State != "staged" {
			t.Fatalf("new ask should stage while busy: %+v, %v", after.Asks["a"], err)
		}
		if err := app.phaseTurnDone(wire.TurnDone{SessionID: "s-p0a-staged", Generation: boundary.Generation, Code: "success"}); err != nil {
			t.Fatal(err)
		}
		frames := termDelivers(dc)
		if len(frames) != 1 || !strings.Contains(frames[0].Text, "新派问") || strings.Contains(frames[0].Text, "旧暂存问") {
			t.Fatalf("new ask turn-end deliveries = %+v", frames)
		}
		if _, err := app.deliveries.lookup(ctx, groupTestOwner, "s-p0a-staged", next.deliveryID()); err != nil {
			t.Fatalf("new ask not recorded: %v", err)
		}
	})

	t.Run("disabled group ask cleanup failure stays retryable", func(t *testing.T) {
		app := newTestApp()
		ctx := t.Context()
		seedOwnedMachine(app, groupTestOwner, "m-p0a-retry", "")
		seedTUISession(t, app, "m-p0a-retry", "s-p0a-retry", "claude-code")
		policy := &p0AMemberPolicy{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-retry-policy"}}
		p0AAttachPolicy(app, policy)
		row := groupRow{ID: groupIDWithPrefix("gg_"), Owner: groupTestOwner, Name: "P0A", NextSeq: 1, MaxChars: 200, MaxRounds: 5}
		g, _, err := app.groups.store.create(ctx, row, func(tx *groupTransaction) error {
			m := groupMember{ID: "a", Kind: "agent", SessionID: "s-p0a-retry", MachineID: "m-p0a-retry", Name: "甲", Vendor: "claude-code"}
			tx.state.Members[m.ID] = m
			app.groupOpenTopic(tx, "重试派问", 5, 5_000_000)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ask := g.Asks["a"]
		if out, err := app.stagedDo(ctx, "s-p0a-retry", stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
			ID: ask.deliveryID(), Text: "重试旧问", Owner: groupTestOwner, Source: "group", At: app.staged.nowMs(),
		}}, nil); err != nil || !out.OK {
			t.Fatalf("stage retry ask: %+v, %v", out, err)
		}
		badDB, err := sql.Open("mysql", "root@tcp(127.0.0.1:1)/missing")
		if err != nil {
			t.Fatal(err)
		}
		_ = badDB.Close()
		app.staged.db = badDB
		policy.inactive.Store(true)
		app.groupDispatchAsk(ctx, groupTestOwner, g.ID, ask)
		after, err := app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || after.Asks["a"].State != "created" {
			t.Fatalf("cleanup failure finalized ask early: %+v, %v", after.Asks["a"], err)
		}
		app.staged.db = nil
		app.groupDispatchAsk(ctx, groupTestOwner, g.ID, ask)
		after, err = app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || after.Asks["a"].State != "failed" || after.Asks["a"].Failure != "member_disabled" {
			t.Fatalf("retry did not settle failed: %+v, %v", after.Asks["a"], err)
		}
		list, err := app.staged.snapshot(ctx, "s-p0a-retry")
		if err != nil || stagedHas(list.Items, ask.deliveryID()) {
			t.Fatalf("retry left staged ask behind: %+v, %v", list.Items, err)
		}
	})

	t.Run("disabled member timeout close clears stale staged ask", func(t *testing.T) {
		app := newTestApp()
		ctx := t.Context()
		dc := seedOwnedMachine(app, groupTestOwner, "m-p0a-timeout", "")
		seedTUISession(t, app, "m-p0a-timeout", "s-p0a-timeout", "claude-code")
		policy := &p0AMemberPolicy{MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-timeout-policy"}}
		p0AAttachPolicy(app, policy)
		boundary, ok := app.prepareTurnStarted("s-p0a-timeout")
		if !ok {
			t.Fatal("could not start turn")
		}
		row := groupRow{ID: groupIDWithPrefix("gg_"), Owner: groupTestOwner, Name: "P0A", NextSeq: 1, MaxChars: 200, MaxRounds: 5}
		g, _, err := app.groups.store.create(ctx, row, func(tx *groupTransaction) error {
			m := groupMember{ID: "a", Kind: "agent", SessionID: "s-p0a-timeout", MachineID: "m-p0a-timeout", Name: "甲", Vendor: "claude-code"}
			tx.state.Members[m.ID] = m
			app.groupOpenTopic(tx, "超时旧问", 5, 5_000_000)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ask := g.Asks["a"]
		if _, err := app.groupMutate(ctx, groupTestOwner, g.ID, func(tx *groupTransaction) error {
			current := tx.state.Asks["a"]
			current.CreatedAt = time.Now().Add(-groupAskTimeout - time.Minute)
			tx.state.Asks["a"] = current
			tx.state.touch()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if out, err := app.stagedDo(ctx, "s-p0a-timeout", stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
			ID: ask.deliveryID(), Text: "超时旧暂存问", Owner: groupTestOwner, Source: "group", At: app.staged.nowMs(),
		}}, nil); err != nil || !out.OK {
			t.Fatalf("stage timeout ask: %+v, %v", out, err)
		}
		policy.inactive.Store(true)
		app.groupAdvanceOne(ctx, groupRow{ID: g.ID, Owner: g.Owner}, groupWork{SessionID: "s-p0a-timeout"}, true)
		after, err := app.groups.store.get(ctx, groupTestOwner, g.ID)
		if err != nil || after.Asks["a"].State != "failed" || after.Asks["a"].Failure != "timeout" {
			t.Fatalf("timeout group ask = %+v, %v", after.Asks["a"], err)
		}
		list, err := app.staged.snapshot(ctx, "s-p0a-timeout")
		if err != nil || stagedHas(list.Items, ask.deliveryID()) {
			t.Fatalf("timeout close left staged ask behind: %+v, %v", list.Items, err)
		}
		policy.inactive.Store(false)
		if err := app.phaseTurnDone(wire.TurnDone{SessionID: "s-p0a-timeout", Generation: boundary.Generation, Code: "success"}); err != nil {
			t.Fatal(err)
		}
		if frames := termDelivers(dc); len(frames) != 0 {
			t.Fatalf("timeout stale ask sent after re-enable: %+v", frames)
		}
		if _, err := app.deliveries.lookup(ctx, groupTestOwner, "s-p0a-timeout", ask.deliveryID()); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("timeout stale ask recorded a delivery: %v", err)
		}
	})

	t.Run("disconnect serializes with daemon admission", func(t *testing.T) {
		app := newTestApp()
		policy := &p0AMemberPolicy{
			MCPPlugin: relaytest.MCPPlugin{PluginName: "p0a-admission-policy"},
			entered:   make(chan struct{}),
			release:   make(chan struct{}),
		}
		p0AAttachPolicy(app, policy)
		useTestWebAuthn(app, stubWebAuthn{})
		router := gin.New()
		app.RegisterRoutes(router)
		const owner, machine = "p0a-owner", "m-p0a-admit"
		token := app.authn.Issue(machine, MachineScope{}).Token
		old := seedOwnedMachine(app, owner, machine, "")
		app.authn.BindOwner(machine, owner)
		other := seedOwnedMachine(app, owner, "m-p0a-other", "")
		peer := relaytestHTTP(router, token).Daemon(t)
		peer.Send(t, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Version: "v0.49.26", Workspace: "~/work"}))
		select {
		case <-policy.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("admission did not reach team check")
		}
		policy.inactive.Store(true)
		started, disconnected := make(chan struct{}), make(chan bool, 1)
		go func() {
			close(started)
			disconnected <- app.Machines().DisconnectDaemon(machine)
		}()
		<-started
		select {
		case <-disconnected:
			t.Fatal("DisconnectDaemon returned while admission held identityMu")
		case <-time.After(150 * time.Millisecond):
		}
		close(policy.release)
		select {
		case ok := <-disconnected:
			if !ok {
				t.Fatal("DisconnectDaemon found no connection after admission published")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DisconnectDaemon did not return")
		}
		waitPeerClosed := func(peer *relaytest.Peer, forbidAck bool) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for {
				frame, err := peer.ReadUntil(deadline)
				if err != nil {
					if errors.Is(err, os.ErrDeadlineExceeded) {
						t.Fatal("connection still open after DisconnectDaemon")
					}
					return
				}
				if forbidAck && frame.Type == wire.TypeHelloAck {
					t.Fatal("disabled machine was admitted on reconnect")
				}
			}
		}
		waitPeerClosed(peer, false)
		select {
		case <-old.closed:
		case <-time.After(time.Second):
			t.Fatal("old connection not closed after re-admission replacement")
		}
		select {
		case <-other.closed:
			t.Fatal("other machine connection was closed")
		default:
		}
		if !app.hub.DaemonOnline("m-p0a-other") {
			t.Fatal("other machine went offline")
		}
		if _, err := app.authn.Verify(token); err != nil {
			t.Fatalf("disconnect revoked credential: %v", err)
		}
		reconnect := relaytestHTTP(router, token).Daemon(t)
		reconnect.Send(t, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Version: "v0.49.26", Workspace: "~/work"}))
		waitPeerClosed(reconnect, true)
		deadline := time.Now().Add(2 * time.Second)
		for app.hub.DaemonOnline(machine) && time.Now().Before(deadline) {
			<-time.After(10 * time.Millisecond)
		}
		if app.hub.DaemonOnline(machine) {
			t.Fatal("disabled machine still online after reconnect")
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
