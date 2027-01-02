package relay

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type addonMigrationHooks struct {
	ext.RelayPlugin
	prepared  []ext.OpsInternalCall
	settled   int
	settleErr error
}

func (h *addonMigrationHooks) PrepareOpsInternal(_ context.Context, _ string, in ext.OpsInternalCall) (json.RawMessage, error) {
	h.prepared = append(h.prepared, in)
	return json.RawMessage(`{"prepared":true}`), nil
}

func (h *addonMigrationHooks) SettleOpsInternal(_ context.Context, _ string, _ ext.OpsInternalCall, result json.RawMessage) (json.RawMessage, error) {
	h.settled++
	return result, h.settleErr
}

func TestOpsConnectionsBecomeAddons(t *testing.T) {
	t.Run("0359 continues after its first statement", func(t *testing.T) {
		pg, ctx := historyTestMySQL(t)
		for _, query := range []string{
			"ALTER TABLE mcp_services DROP INDEX ix_mcp_service_addon",
			"ALTER TABLE skills DROP INDEX ix_skill_addon, DROP COLUMN addon_install_id",
			"ALTER TABLE ops_calls DROP COLUMN addon_version",
			"DELETE FROM schema_migrations WHERE version='0359_addon_links.sql'",
		} {
			_, err := pg.db.ExecContext(ctx, query)
			mcpCheck.NoError(t, err)
		}
		mcpCheck.NoError(t, pg.migrateSequence(ctx))
		var count int
		mcpCheck.NoError(t, pg.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM schema_migrations WHERE version='0359_addon_links.sql'").Scan(&count))
		mcpCheck.Equal(t, 1, count)
		for _, query := range []string{
			"SELECT addon_install_id FROM mcp_services FORCE INDEX (ix_mcp_service_addon) LIMIT 0",
			"SELECT addon_install_id FROM skills FORCE INDEX (ix_skill_addon) LIMIT 0",
			"SELECT addon_version FROM ops_calls LIMIT 0",
		} {
			rows, err := pg.db.QueryContext(ctx, query)
			mcpCheck.NoError(t, err)
			mcpCheck.NoError(t, rows.Close())
		}
	})
	t.Run("0370 continues partway", func(t *testing.T) {
		pg, ctx := historyTestMySQL(t)
		for _, query := range []string{
			"ALTER TABLE mcp_bindings DROP INDEX ix_mcp_binding_vault",
			"ALTER TABLE mcp_oauth_flows DROP COLUMN outcome_code, DROP COLUMN finished_at_ms",
			"DELETE FROM schema_migrations WHERE version='0370_connect_accounts.sql'",
		} {
			_, err := pg.db.ExecContext(ctx, query)
			mcpCheck.NoError(t, err)
		}
		// The second run finds the ledger row and only checks the shape.
		mcpCheck.NoError(t, pg.migrateSequence(ctx))
		mcpCheck.NoError(t, pg.migrateSequence(ctx))
	})
	t.Run("signed preload, failure isolation and a rollback cycle", func(t *testing.T) {
		// 按生产的严格库策略跑：回填写到别家的表（如插件图标）必须已登记横切。
		t.Setenv("KITE_RELAY_DB_POLICY", "strict")
		app, router, daemon := setupMCP(t)
		ctx := t.Context()
		public, private, err := ed25519.GenerateKey(rand.Reader)
		mcpCheck.NoError(t, err)
		app.addonKeysForTest = addonsig.KeySet{{ID: "migration-fixture", Public: public}}
		app.cfg.addonDir = t.TempDir()
		preload := filepath.Join(app.cfg.addonDir, "preload")
		var downloads int32
		app.addons.download = &http.Client{Transport: opsTestTransport(func(*http.Request) (*http.Response, error) {
			downloads++
			return nil, errors.New("unexpected package download")
		})}
		digest := func(raw []byte) string {
			sum := sha256.Sum256(raw)
			return hex.EncodeToString(sum[:])
		}
		const member, session = "user-alice", "s-mcp-fixture"
		services := make(map[string]mcpService)
		bindings := make(map[string]mcpBinding)
		receipts := make(map[string]opsCall)
		created := time.Now().Add(-time.Hour).UnixMilli()
		var repairPath string
		var repairBody, repairSignature []byte
		var hole int
		iconSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`)
		for _, pin := range addonpins.Official {
			name := pin.Name
			manifest := []byte(fmt.Sprintf(`{"name":%q,"version":%q,"extensions":{"com.lumenlan.kite":{
				"protocol":"1.0","toolPrefix":%q,"displayName":{"en":"Migration fixture"},
				"category":"ops","tools":{"get_account":{"risk":"read","role":"health","label":{"en":"Account"}},
					"list_resources":{"risk":"read","role":"resources","label":{"en":"Resources"}}}}}}`, name, pin.Version, name))
			var archive bytes.Buffer
			zipper := zip.NewWriter(&archive)
			files := fstest.MapFS{
				"plugin.json": {Data: manifest},
				"mcp.json": {Data: []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json",
					"mcpServers":{"fixture":{"type":"streamable-http","url":"https://mosaic.example/mcp"}}}`)},
				"skills/fixture/SKILL.md": {Data: []byte("# Migration fixture\n")},
			}
			if name == "postmark" { // the one that also runs on a computer
				files["mcp.json"].Data = []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json",
					"mcpServers":{"fixture":{"type":"stdio","command":"./bin/server"}}}`)
			}
			if name == "aliyun" {
				files["assets/icon.svg"] = &fstest.MapFile{Data: iconSVG}
			}
			mcpCheck.NoError(t, zipper.AddFS(files))
			mcpCheck.NoError(t, zipper.Close())
			artifact := addon.Artifact{Platform: "any", SHA256: digest(archive.Bytes()),
				URL: addon.PackageOrigin + "/v1/packages/" + name + "/" + pin.Version + "/fixture.zip"}
			var native bytes.Buffer
			files["bin/server"] = &fstest.MapFile{Data: []byte("linux-amd64"), Mode: 0o755}
			zipper = zip.NewWriter(&native)
			mcpCheck.NoError(t, errors.Join(zipper.AddFS(files), zipper.Close()))
			release, err := json.Marshal(addon.Release{Name: name, Version: pin.Version, Protocol: "1.0", Source: "official",
				ManifestSHA256: digest(manifest), Artifacts: []addon.Artifact{artifact, {Platform: "linux-amd64", SHA256: digest(native.Bytes()),
					URL: addon.PackageOrigin + "/v1/packages/" + name + "/" + pin.Version + "/fixture-linux-amd64.zip"}}})
			mcpCheck.NoError(t, err)
			sign := func(data []byte) []byte {
				raw, err := json.Marshal(gin.H{"keyId": "migration-fixture", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, data))})
				mcpCheck.NoError(t, err)
				return raw
			}
			signature := sign(release)
			dir := filepath.Join(preload, "releases", name, pin.Version)
			mcpCheck.NoError(t, os.MkdirAll(dir, 0700))
			releasePath := filepath.Join(dir, "release.json")
			pin.ReleaseSHA256 = digest(release)
			if name == "cloudflare" {
				hole = len(app.addonPinsForTest)
				repairPath, repairBody, repairSignature = releasePath, bytes.Clone(release), signature
				release = append(release, '\n')
				signature = sign(release)
			}
			mcpCheck.NoError(t, os.WriteFile(releasePath, release, 0600))
			mcpCheck.NoError(t, os.WriteFile(filepath.Join(dir, "release.json.sig"), signature, 0600))
			mcpCheck.NoError(t, os.WriteFile(filepath.Join(preload, artifact.SHA256+".zip"), archive.Bytes(), 0600))
			mcpCheck.NoError(t, os.WriteFile(filepath.Join(preload, digest(native.Bytes())+".zip"), native.Bytes(), 0600))
			app.addonPinsForTest = append(app.addonPinsForTest, pin)
			service := mcpService{ID: "mcp_seed_" + name, Scope: "user", ScopeID: member, Name: name,
				DisplayName: "Migration fixture", Endpoint: "builtin:" + name, AuthKind: "token",
				CreatedBy: member, CreatedAt: created, UpdatedAt: created, State: "enabled", CatalogID: name,
				Policy: wire.OpsPolicy{Read: "direct", Write: "ask", Cost: "off", Delete: "ask", Unrated: "off"}}
			if name == "github" || name == "cloudflare" {
				service.EgressMachineID, service.EgressHosts = "m-mcp-fixture", []string{"mosaic.example"}
			}
			if name == "postmark" {
				service.State = "disabled"
			}
			tool := mcpCatalogTool{Name: "get_account", ExposedName: name + "__get_account", Title: "Fixture",
				Risk: "read", ReadOnly: true, Access: "open", InputSchema: json.RawMessage(`{"type":"object"}`)}
			if name == "aliyun" {
				tool.Access = "grant"
			}
			secret, err := app.sealMCP(bindingMCPAAD(service.ID, member), `{"v":2,"fields":{"token":"migration-test"}}`)
			mcpCheck.NoError(t, err)
			binding := mcpBinding{ServiceID: service.ID, Member: member, State: "authorized",
				SecretCT: secret, CreatedAt: created, UpdatedAt: created}
			call := newOpsCall(member, session, "", "session", nil)
			call.setTool(service, tool, nil)
			call.Status, call.FinishedAt = "succeeded", created
			mcpCheck.NoError(t, app.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
				if err := insertMCPService(ctx, tx, service, []mcpCatalogTool{tool}); err != nil {
					return err
				}
				if err := app.mcp.store.insertBinding(ctx, tx, binding); err != nil {
					return err
				}
				return insertOpsCall(ctx, tx, call)
			}))
			services[name], err = app.mcp.store.getService(ctx, service.ID)
			mcpCheck.NoError(t, err)
			bindings[name], err = app.mcp.store.getBinding(ctx, service.ID, member)
			mcpCheck.NoError(t, err)
			receipts[name], err = app.opsCalls().get(ctx, call.ID)
			mcpCheck.NoError(t, err)
		}
		primary, fallback := app.cfg.addonDir, t.TempDir()
		app.cfg.addonDir, app.cfg.addonPreloadDir = fallback, preload
		release, err := app.readBackfillRelease(app.addonPinsForTest[0])
		mcpCheck.NoError(t, err)
		data, found := app.readLocalAddonArtifact(release.Artifacts[0].SHA256)
		mcpCheck.True(t, found && len(data) > 0)
		app.cfg.addonDir, app.cfg.addonPreloadDir = primary, ""
		app.backfillOpsAddons(ctx)
		mcpCheck.Zero(t, downloads)
		// 回填解析预置包时顺手存下包里的图标，图标地址能取到原图。
		icon, err := app.addons.getIcon(ctx, digest(iconSVG))
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, iconSVG, icon.Body)
		installs := make(map[string]addonInstall)
		for name, before := range services {
			after, err := app.mcp.store.getService(ctx, before.ID)
			mcpCheck.NoError(t, err)
			id := after.AddonInstallID
			after.AddonInstallID = ""
			mcpCheck.Equal(t, before, after)
			binding, err := app.mcp.store.getBinding(ctx, before.ID, member)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, bindings[name], binding)
			call, err := app.opsCalls().get(ctx, receipts[name].ID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, receipts[name], call)
			if name == "cloudflare" {
				mcpCheck.Equal(t, "", id)
				view, ok := app.backfillView(after, true)
				mcpCheck.True(t, ok)
				mcpCheck.Equal(t, "failed", view.State)
				mcpCheck.Equal(t, backfillPackageMissing, view.Code)
				continue
			}
			if id == "" {
				code, _ := app.addonBackfill.failures.Load(before.ID)
				t.Fatalf("backfill did not link %s: %s", before.ID, code)
			}
			install, err := app.addons.getInstall(ctx, id)
			mcpCheck.NoError(t, err)
			installs[name] = install
			mcpCheck.Equal(t, name, install.Name)
			mcpCheck.Equal(t, name, install.ToolPrefix)
			mcpCheck.Equal(t, "1.0.0", install.Version)
			state := "active"
			if name == "postmark" {
				state = "disabled"
			}
			mcpCheck.Equal(t, state, install.State)
			if name == "github" {
				mcpCheck.Equal(t, "machine", install.RunKind)
				mcpCheck.Equal(t, before.EgressMachineID, install.RunMachineID.String)
			} else {
				mcpCheck.Equal(t, "cloud", install.RunKind)
			}
		}
		call := func(name string) wire.ActionToolResponse {
			return mcpTestCall(t, app, daemon, session, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: name})
		}
		upstreamCalls := 0
		app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			var rpc struct{ Method string }
			if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
				return nil, err
			}
			var result string
			switch rpc.Method {
			case "initialize":
				result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}`
			case "notifications/initialized":
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
			case "tools/call":
				upstreamCalls++
				result = `{"content":[],"structuredContent":{"account":"Signed fixture"}}`
			default:
				return nil, fmt.Errorf("unexpected MCP method %q", rpc.Method)
			}
			raw := []byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})
		legacy := call("aliyun__get_account")
		mcpCheck.Equal(t, sessiontools.ErrToolRenamed, legacy.ErrorCode)
		mcpCheck.Contains(t, string(legacy.Detail), `"use":"aliyun_get_account"`)
		mcpCheck.Equal(t, "plugin_unavailable", call("cloudflare_get_account").ErrorCode)
		outdated := call("github_get_account")
		mcpCheck.Equal(t, "mcp_machine_unavailable", outdated.ErrorCode)
		mcpCheck.Contains(t, string(outdated.Detail), `"machineState":"outdated"`)
		mcpCheck.Equal(t, 0, upstreamCalls)
		for _, name := range []string{"aliyun_list_resources", "volcengine_get_account"} {
			reply := call(name)
			mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
			mcpCheck.Contains(t, string(reply.Data), "Signed fixture")
		}
		mcpCheck.Equal(t, 2, upstreamCalls)
		effective, err := app.resolveMCP(ctx, member)
		mcpCheck.NoError(t, err)
		for _, name := range []string{"aliyun", "github"} {
			service := services[name]
			tools, err := effective.tools(ctx, service.ID)
			mcpCheck.NoError(t, err)
			mcpCheck.Len(t, tools, 2)
			mcpCheck.Equal(t, "get_account", tools[0].Name)
			mcpCheck.Equal(t, "list_resources", tools[1].Name)
			mcpCheck.Equal(t, "direct", opsPolicyFor(service, tools[0]))
			stored, err := app.mcp.store.listTools(ctx, service.ID)
			mcpCheck.NoError(t, err)
			mcpCheck.Len(t, stored, 1)
			mcpCheck.Equal(t, name+"__get_account", stored[0].ExposedName)
			mcpCheck.Equal(t, stored[0].Access, tools[0].Access)
		}
		postmark, err := app.setAddonState(ctx, member, installs["postmark"].ID, "active", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "active", postmark.State)
		service, err := app.mcp.store.getService(ctx, services["postmark"].ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "enabled", service.State)
		mcpCheck.NoError(t, os.WriteFile(repairPath, repairBody, 0600))
		mcpCheck.NoError(t, os.WriteFile(repairPath+".sig", repairSignature, 0600))
		originalPin := app.addonPinsForTest[hole]
		app.addonPinsForTest[hole].ReleaseSHA256 = ""
		app.addonBackfill.failures.Delete(services["cloudflare"].ID)
		app.backfillOpsAddons(ctx)
		failure, recorded := app.addonBackfill.failures.Load(services["cloudflare"].ID)
		mcpCheck.True(t, recorded)
		mcpCheck.Equal(t, backfillPackageMissing, failure)
		emptyPin, ok := app.backfillView(services["cloudflare"], true)
		mcpCheck.True(t, ok)
		mcpCheck.Equal(t, backfillPackageMissing, emptyPin.Code)
		current, err := app.mcp.store.getService(ctx, services["cloudflare"].ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "", current.AddonInstallID)
		app.addonPinsForTest[hole] = originalPin
		// 回填正在跑时，人工重试随请求结束而放弃等待，不挂住请求。
		mcpCheck.True(t, app.addonBackfill.acquire(ctx, true))
		held := time.AfterFunc(3*time.Second, app.addonBackfill.release)
		waiting, stopWaiting := context.WithTimeout(ctx, 500*time.Millisecond)
		waitStart := time.Now()
		_, err = app.retryBackfillService(waiting, member, services["cloudflare"])
		stopWaiting()
		mcpCheck.ErrorIs(t, err, context.DeadlineExceeded)
		mcpCheck.True(t, time.Since(waitStart) < 2*time.Second, time.Since(waitStart))
		if held.Stop() {
			app.addonBackfill.release()
		}
		// 运维关闭时，回填未完成的行不以插件包出现，智能体也启用不了它。
		unlinked := func() {
			t.Helper()
			current, err := app.mcp.store.getService(ctx, services["cloudflare"].ID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, "", current.AddonInstallID)
		}
		retry := gin.H{"installId": services["cloudflare"].ID, "state": "active", "reason": "Retry the migration"}
		app.cfg.opsOff = true
		hidden := mcpTestCall(t, app, daemon, session, sessiontools.GetPlugin, gin.H{"installId": services["cloudflare"].ID})
		mcpCheck.NotContains(t, string(hidden.Data), backfillPackageMissing)
		mcpTestCall(t, app, daemon, session, sessiontools.SetPluginState, retry)
		unlinked()
		app.cfg.opsOff = false
		// 外部入口的智能体启用它，与别的插件包一样先开确认卡。
		web := relaytestHTTP(router, "alice")
		external := relaytestHTTP(router, web.AgentBearer(t, "backfill retry", "sessions.write", "review.request"))
		var asked wire.PluginInstallResult
		mcpCheck.True(t, external.Tool(t, sessiontools.SetPluginState, retry, &asked))
		mcpCheck.Equal(t, "needs_confirmation", asked.Status)
		unlinked()
		// 电脑在线时人工重试：在电脑上运行的那一行照常走准备，电脑收到准备帧。
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
		retried, err := app.retryBackfillService(ctx, member, services["cloudflare"])
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "installing", retried.State)
		var prepare wire.AddonPrepare
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		mcpCheck.Equal(t, retried.InstallID, prepare.InstallID)
		// Old relay ignores plugin IDs. Simulate losing a link and deleting one
		// other service while that old relay is serving the same data.
		removed, relinked := services["volcengine"].ID, services["aliyun"].ID
		_, err = app.addons.db.ExecContext(ctx, "DELETE FROM mcp_services WHERE id=?", removed)
		mcpCheck.NoError(t, err)
		_, err = app.addons.db.ExecContext(ctx, "UPDATE mcp_services SET addon_install_id=NULL WHERE id=?", relinked)
		mcpCheck.NoError(t, err)
		app.backfillOpsAddons(ctx)
		_, err = app.addons.getInstall(ctx, installs["volcengine"].ID)
		mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
		var guides int
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM skills WHERE addon_install_id=?", installs["volcengine"].ID).Scan(&guides))
		mcpCheck.Equal(t, 0, guides)
		service, err = app.mcp.store.getService(ctx, relinked)
		mcpCheck.NoError(t, err)
		mcpCheck.NotEmpty(t, service.AddonInstallID)
		mcpCheck.NotEqual(t, installs["aliyun"].ID, service.AddonInstallID)
		service, err = app.mcp.store.getService(ctx, services["github"].ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, installs["github"].ID, service.AddonInstallID)
		// 在电脑上运行的回填行停用后再启用，同样走准备。
		_, err = app.setAddonState(ctx, member, installs["github"].ID, "disabled", nil)
		mcpCheck.NoError(t, err)
		enabled, err := app.setAddonState(ctx, member, installs["github"].ID, "active", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "installing", enabled.State)
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		mcpCheck.Equal(t, installs["github"].ID, prepare.InstallID)
		// 回滚到旧版期间只改了服务行；再前滚时把启停带到安装行与说明，运行位置仍按安装行，服务行本身不动。
		second := seedOwnedMachine(app, member, "m-mcp-second", "")
		second.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
		machineID, cloudID := installs["github"].ID, installs["postmark"].ID
		for _, query := range []string{
			"UPDATE addon_installs SET state='disabled',prepare_id=NULL WHERE id='" + machineID + "'",
			"UPDATE skills SET state='disabled' WHERE addon_install_id='" + machineID + "'",
			"UPDATE mcp_services SET state='enabled',egress_machine_id='m-mcp-second' WHERE id='" + services["github"].ID + "'",
			"UPDATE mcp_services SET state='disabled' WHERE id='" + services["postmark"].ID + "'",
		} {
			_, err = app.addons.db.ExecContext(ctx, query)
			mcpCheck.NoError(t, err)
		}
		written := func(table string) (total int64) {
			t.Helper()
			mcpCheck.NoError(t, app.addons.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(updated_at_ms),0) FROM "+table).Scan(&total))
			return total
		}
		guide := func(id string) (state string) {
			t.Helper()
			mcpCheck.NoError(t, app.addons.db.QueryRowContext(ctx, "SELECT state FROM skills WHERE addon_install_id=?", id).Scan(&state))
			return state
		}
		serviceRows := written("mcp_services")
		collectDaemonFrames(daemon)
		app.backfillOpsAddons(ctx)
		mcpCheck.Equal(t, serviceRows, written("mcp_services"))
		moved, err := app.addons.getInstall(ctx, machineID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "installing", moved.State)
		mcpCheck.Equal(t, "m-mcp-fixture", moved.RunMachineID.String)
		mcpCheck.Equal(t, "enabled", guide(machineID))
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		mcpCheck.Equal(t, machineID, prepare.InstallID)
		stopped, err := app.addons.getInstall(ctx, cloudID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "disabled", stopped.State)
		mcpCheck.Equal(t, "disabled", guide(cloudID))
		time.Sleep(300 * time.Millisecond)
		for _, frame := range append(collectDaemonFrames(daemon), collectDaemonFrames(second)...) {
			mcpCheck.NotContains(t, string(frame.Payload), cloudID)
		}
		// 再跑一次：两边已一致，不写库、不发帧。
		installRows, guideRows := written("addon_installs"), written("skills")
		app.backfillOpsAddons(ctx)
		time.Sleep(300 * time.Millisecond)
		mcpCheck.Equal(t, installRows, written("addon_installs"))
		mcpCheck.Equal(t, guideRows, written("skills"))
		mcpCheck.Len(t, append(collectDaemonFrames(daemon), collectDaemonFrames(second)...), 0)
		// 迁移来的插件在新版里换到电脑上、另一个停用，之后每次启动都不变。
		change := func(id string, body gin.H) {
			t.Helper()
			reply := web.Request(http.MethodPost, "/v1/plugins/"+id+":set-state", body)
			mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		}
		change(cloudID, gin.H{"state": "active", "runOn": gin.H{"kind": "machine", "machineId": "m-mcp-fixture"}})
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: cloudID, Version: prepare.Version, PrepareID: prepare.PrepareID,
			PackageSha256: prepare.Artifact.SHA256, Tools: map[string]json.RawMessage{"fixture": json.RawMessage(
				`{"tools":[{"name":"get_account","inputSchema":{"type":"object"}},{"name":"list_resources","inputSchema":{"type":"object"}}]}`)}})
		awaitAddonActive(t, app, cloudID)
		linked, err := app.mcp.store.getService(ctx, relinked)
		mcpCheck.NoError(t, err)
		change(linked.AddonInstallID, gin.H{"state": "disabled"})
		drain(daemon)
		installRows, serviceRows = written("addon_installs"), written("mcp_services")
		for range 2 {
			app.backfillOpsAddons(ctx)
			kept, err := app.addons.getInstall(ctx, cloudID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, "active machine m-mcp-fixture", kept.State+" "+kept.RunKind+" "+kept.RunMachineID.String)
			kept, err = app.addons.getInstall(ctx, linked.AddonInstallID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, "disabled cloud", kept.State+" "+kept.RunKind)
		}
		mcpCheck.Equal(t, installRows, written("addon_installs"))
		mcpCheck.Equal(t, serviceRows, written("mcp_services"))
		mcpCheck.Len(t, append(collectDaemonFrames(daemon), collectDaemonFrames(second)...), 0)
		// Changes made between the two reads of the startup pass.
		var during atomic.Pointer[func() error]
		dsn, err := mysql.ParseDSN(mysqlDSN(t))
		mcpCheck.NoError(t, err)
		connector, err := mysql.NewConnector(dsn)
		mcpCheck.NoError(t, err)
		hooked := sql.OpenDB(schedule.Instrument(connector, dbpolicy.Enforcer(dbpolicy.ModeStrict, nil),
			schedule.WithStatementHook(nil, func(_ context.Context, s schedule.Statement) error {
				if strings.HasSuffix(s.Query, " FROM mcp_services WHERE id=?") {
					if change := during.Swap(nil); change != nil {
						return (*change)()
					}
				}
				return nil
			})))
		t.Cleanup(func() { _ = hooked.Close() })
		plain := app.mcp.store.db
		app.mcp.store.db = hooked
		defer func() { app.mcp.store.db = plain }()
		on, err := app.addons.getInstall(ctx, cloudID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "active", on.State)
		ran, err := app.addonService(ctx, cloudID)
		mcpCheck.NoError(t, err)
		reconcile := func(change func() error) {
			t.Helper()
			during.Store(&change)
			mcpCheck.NoError(t, app.syncBackfilledInstall(ctx, ran.ID, cloudID))
			mcpCheck.True(t, during.Load() == nil, "nothing happened between the reads")
		}
		// An older relay left the guide off; a write that turns nothing on or off
		// does not stop it from being carried over.
		_, err = app.addons.db.ExecContext(ctx, "UPDATE skills SET state='disabled' WHERE addon_install_id=?", cloudID)
		mcpCheck.NoError(t, err)
		reconcile(func() error {
			next, err := app.addons.getInstall(ctx, cloudID)
			if err != nil {
				return err
			}
			next.AvailableVersion = mcpNullableString("9.9.9")
			return app.addons.updateInstall(ctx, next, next.UpdatedAtMS, nil)
		})
		mcpCheck.Equal(t, "enabled", guide(cloudID))
		// Turned off by the member: that guide stays off.
		reconcile(func() error {
			_, err := app.setAddonState(ctx, member, cloudID, "disabled", nil)
			return err
		})
		mcpCheck.Equal(t, "disabled", guide(cloudID))
		mcpCheck.Zero(t, downloads)
	})
	t.Run("plugins installed here stay as they are across restarts", testInstalledPluginsSurviveRestart)
	t.Run("frozen preview and reconciliation", func(t *testing.T) {
		hooks := &addonMigrationHooks{RelayPlugin: frameTestPlugin{name: "migration-hooks"}}
		app, router, daemon := setupMCP(t, hooks)
		ctx := t.Context()
		const member, session = "user-alice", "s-mcp-fixture"
		serveSignedAddonFixture(t, app, "official", "1.0.0", `,"reconcileTool":"finish",
			"credentials":{"type":"token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
			"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`, addonFixtureOptions{category: "ops", tools: `{
			"offer":{"risk":"read","role":"quote_server","label":{"en":"Quote"}},
			"provision":{"risk":"cost","internal":true,"role":"create_server","previewTool":"plan","reconcilable":true,"label":{"en":"Create"}},
			"discard":{"risk":"delete","internal":true,"role":"release_server","previewTool":"plan","label":{"en":"Release"}},
			"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}},
			"finish":{"risk":"read","internal":true,"label":{"en":"Reconcile"}},
			"change":{"risk":"write","reconcilable":true,"label":{"en":"Change"}},
			"report":{"risk":"read","label":{"en":"Report"}},
			"invalid":{"risk":"read","label":{"en":"Invalid"}}
		}`})
		web := relaytestHTTP(router, "alice")
		// 本地部署：凭据字段要给齐，不给、给空或给错名字都按入参不对拒收。
		for _, fields := range []map[string]string{nil, {}, {"other": "roles-fixture"}} {
			rejected := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "mosaic",
				Scope: "user", IdempotencyKey: "migration-incomplete", Fields: fields}))
			mcpCheck.Equal(t, http.StatusBadRequest, rejected.Code, rejected.Body.String())
			mcpCheck.JSONEq(t, `{"code":"mcp_input_invalid","field":"fields"}`, rejected.Body.String())
		}
		add := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "mosaic",
			Scope: "user", IdempotencyKey: "migration-roles", Fields: map[string]string{"token": "roles-fixture"}}))
		mcpCheck.Equal(t, http.StatusOK, add.Code, add.Body.String())
		var added struct{ ServiceID string }
		mcpCheck.NoError(t, json.Unmarshal(add.Body.Bytes(), &added))
		service, err := app.mcp.store.getService(ctx, added.ServiceID)
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, app, service.AddonInstallID)
		previewCalls, runs := 0, 0
		omitQuote, timeoutWrite, refuseCreate := false, false, false
		var firstPreview, executedPreview, executedArgs json.RawMessage
		var reconciled []struct {
			CallID, Status     string
			Arguments, Preview json.RawMessage
		}
		flowTestVendor(app, func(tool string, _ gin.H, raw []byte) any {
			var request struct {
				Params struct {
					Arguments json.RawMessage
					Meta      map[string]json.RawMessage `json:"_meta"`
				}
			}
			mcpCheck.NoError(t, json.Unmarshal(raw, &request))
			data := gin.H{}
			failed := false
			switch tool {
			case "plan":
				previewCalls++
				if previewCalls == 1 {
					firstPreview = request.Params.Meta["com.lumenlan.kite/preview"]
				}
				data["summary"] = wire.LocalText{EN: "Plan"}
				data["hashFields"], data["n"] = gin.H{"stable": true}, previewCalls
				if !omitQuote {
					data["quote"] = wire.OpsQuote{Per: "hour"}
				}
			case "provision":
				runs++
				executedArgs = request.Params.Arguments
				executedPreview = request.Params.Meta["com.lumenlan.kite/preview"]
				data["instanceId"] = "i-fixture"
				if refuseCreate {
					failed, data = true, gin.H{"code": 403, "notCreated": true}
				}
			case "finish":
				var in struct {
					CallID, Status     string
					Arguments, Preview json.RawMessage
				}
				if err := json.Unmarshal(request.Params.Meta["com.lumenlan.kite/reconcile"], &in); err != nil {
					mcpCheck.NoError(t, err)
				}
				reconciled = append(reconciled, in)
				data["status"] = "succeeded"
				if len(reconciled) == 1 {
					data["status"] = "unknown"
				}
			case "invalid":
				failed, data["code"], data["field"] = true, "mcp_input_invalid", "region"
			case "change":
				if timeoutWrite {
					return flowTestReply{broken: "deadline"}
				}
				fallthrough
			case "report":
				failed, data["code"] = true, "ops_outcome_unknown"
			}
			return flowTestReply{data: data, isError: failed}
		})
		host := app.MCP().Ops()
		quote := &ext.OpsServerQuote{
			Prices: ext.OpsServerPrices{
				Currency: "CNY", ComputePerHour: json.Number("0.7"),
				DiskPerHour: json.Number("0.15"), OnDemandPerHour: json.Number("0.85"),
			},
			PriceCeiling: json.Number("1.25"),
		}
		input := ext.OpsInternalCall{Owner: member, Member: member, ServiceID: service.ID, Via: "internal",
			Tool: "create_server", Args: json.RawMessage(`{"quoteId":"fixture"}`), ServerQuote: quote, IdempotencyKey: "quote"}
		open, err := host.Open(ctx, input)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "awaiting_confirmation", open.Status)
		expected, err := json.Marshal(gin.H{"serverQuote": quote})
		mcpCheck.NoError(t, err)
		mcpCheck.JSONEq(t, string(expected), string(firstPreview))
		get := func(id string) opsCall {
			t.Helper()
			row, err := app.opsCalls().get(ctx, id)
			mcpCheck.NoError(t, err)
			return row
		}
		confirmed, err := host.Confirm(ctx, member, open.CallID, member, get(open.CallID).PreviewHash)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "succeeded", confirmed.Status)
		mcpCheck.Len(t, hooks.prepared, 1)
		mcpCheck.Equal(t, quote, hooks.prepared[0].ServerQuote)
		mcpCheck.JSONEq(t, string(input.Args), string(hooks.prepared[0].Args))
		mcpCheck.JSONEq(t, `{"prepared":true}`, string(executedArgs))
		mcpCheck.Contains(t, string(executedPreview), `"n":2`)
		mcpCheck.Contains(t, string(get(open.CallID).Preview), `"n":2`)
		mcpCheck.Equal(t, 1, hooks.settled)
		mcpCheck.Equal(t, 1, runs)
		beforeReconciliation := get(open.CallID)
		_, eventHead, err := app.agentEvents.AgentEventBounds(ctx, member)
		mcpCheck.NoError(t, err)
		for range 3 {
			app.reconcileOpsCalls(ctx, time.Now())
			mcpCheck.Equal(t, "succeeded", get(open.CallID).Status)
		}
		mcpCheck.Len(t, reconciled, 2)
		mcpCheck.Equal(t, "succeeded", reconciled[0].Status)
		mcpCheck.Contains(t, string(reconciled[0].Preview), `"n":2`)
		afterReconciliation := get(open.CallID)
		mcpCheck.Len(t, afterReconciliation.ArgsCT, 0)
		mcpCheck.Equal(t, beforeReconciliation.Result, afterReconciliation.Result)
		mcpCheck.Equal(t, beforeReconciliation.FinishedAt, afterReconciliation.FinishedAt)
		events, err := app.agentEvents.ListAgentEvents(ctx, member, eventHead, 100)
		mcpCheck.NoError(t, err)
		for _, event := range events {
			for _, decision := range open.DecisionIDs {
				mcpCheck.NotEqual(t, decision, event.DecisionID)
			}
		}

		// The vendor carried it out but registering it failed: unknown, not failed.
		input.IdempotencyKey = "unsettled"
		input.Args = json.RawMessage(`{"quoteId":"unsettled"}`)
		unsettled, err := host.Open(ctx, input)
		mcpCheck.NoError(t, err)
		hooks.settleErr = errors.New("fixture registration failed")
		unsettled, err = host.Confirm(ctx, member, unsettled.CallID, member, get(unsettled.CallID).PreviewHash)
		hooks.settleErr = nil
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "unknown", unsettled.Status)
		mcpCheck.Equal(t, "ops_outcome_unknown", unsettled.Code)
		app.reconcileOpsCalls(ctx, time.Now())
		mcpCheck.Equal(t, "succeeded", get(unsettled.CallID).Status)
		mcpCheck.Contains(t, string(get(unsettled.CallID).Result), "i-fixture")

		// A refusal never reaches registration, whatever shape its detail has.
		input.IdempotencyKey = "refused"
		input.Args = json.RawMessage(`{"quoteId":"refused"}`)
		refused, err := host.Open(ctx, input)
		mcpCheck.NoError(t, err)
		refuseCreate, hooks.settleErr = true, errors.New("fixture registration failed")
		settledBefore := hooks.settled
		refused, err = host.Confirm(ctx, member, refused.CallID, member, get(refused.CallID).PreviewHash)
		refuseCreate, hooks.settleErr = false, nil
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "failed", refused.Status)
		mcpCheck.Equal(t, settledBefore, hooks.settled)

		input.IdempotencyKey = "missing-quote"
		omitQuote = true
		missing, err := host.Open(ctx, input)
		mcpCheck.Equal(t, "ops_upstream_rejected", opsFailureCode(err))
		mcpCheck.Len(t, missing.DecisionIDs, 0)
		omitQuote = false
		input.Tool, input.IdempotencyKey = "release_server", "missing-target"
		_, err = host.Open(ctx, input)
		mcpCheck.Equal(t, "ops_upstream_rejected", opsFailureCode(err))
		input.Tool, input.IdempotencyKey = "create_server", "changed-binding"
		input.Args = json.RawMessage(`{"quoteId":"changed-binding"}`)
		waiting, err := host.Open(ctx, input)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "awaiting_confirmation", waiting.Status)
		mcpCheck.NoError(t, app.bindToken(ctx, service, member, "roles-replaced", ""))
		stale, err := host.Confirm(ctx, member, waiting.CallID, member, get(waiting.CallID).PreviewHash)
		mcpCheck.Equal(t, "ops_preview_stale", opsFailureCode(err))
		mcpCheck.Equal(t, "stale", stale.Status)
		mcpCheck.Equal(t, 3, runs) // the first call, the unsettled one and the refused one

		setMode := func(mode string) {
			t.Helper()
			_, err := app.mcp.store.db.ExecContext(ctx, "UPDATE mcp_services SET write_mode=? WHERE id=?", mode, service.ID)
			mcpCheck.NoError(t, err)
		}
		invoke := func(tool, args string) wire.ActionToolResponse {
			return mcpTestCall(t, app, daemon, session, wire.MethodMCPServicesCall,
				wire.MCPServicesCall{Name: "mosaic_" + tool, Arguments: json.RawMessage(args)})
		}
		findCall := func(tool, args string) opsCall {
			t.Helper()
			var id string
			mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(ctx, `SELECT id FROM ops_calls WHERE service_id=?
				AND tool=? AND args_sha=? ORDER BY created_at_ms DESC,id DESC LIMIT 1`, service.ID, tool, opsDigest([]byte(args))).Scan(&id))
			return get(id)
		}
		setMode("direct")
		const args = `{"asset":"fixture"}`
		timeoutWrite = true
		mcpCheck.Equal(t, "ops_outcome_unknown", invoke("change", args).ErrorCode)
		write := findCall("change", args)
		mcpCheck.Equal(t, "unknown", write.Status)
		app.reconcileOpsCalls(ctx, time.Now())
		mcpCheck.Equal(t, args, string(reconciled[len(reconciled)-1].Arguments))
		mcpCheck.Equal(t, "succeeded", get(write.ID).Status)
		app.reconcileOpsCalls(ctx, time.Now())
		mcpCheck.Len(t, get(write.ID).ArgsCT, 0)
		const agedArgs = `{"asset":"aged"}`
		mcpCheck.Equal(t, "ops_outcome_unknown", invoke("change", agedArgs).ErrorCode)
		aged := findCall("change", agedArgs)
		_, err = app.opsCalls().db.ExecContext(ctx, "UPDATE ops_calls SET finished_at_ms=? WHERE id=?",
			time.Now().Add(-opsReconcileWindow-time.Minute).UnixMilli(), aged.ID)
		mcpCheck.NoError(t, err)
		app.sweepOpsCalls(ctx, time.Time{})
		mcpCheck.Len(t, get(aged.ID).ArgsCT, 0)

		timeoutWrite = false
		const unknownArgs = `{"asset":"unknown"}`
		mcpCheck.Equal(t, "ops_outcome_unknown", invoke("change", unknownArgs).ErrorCode)
		unknown := findCall("change", unknownArgs)
		mcpCheck.Equal(t, "unknown", unknown.Status)
		mcpCheck.True(t, len(unknown.ArgsCT) > 0)
		setMode("ask")
		repeat := invoke("change", unknownArgs)
		var confirmation struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		mcpCheck.NoError(t, json.Unmarshal(repeat.Data, &confirmation))
		mcpCheck.Equal(t, "needs_confirmation", confirmation.Structured.Status)
		mcpCheck.Contains(t, string(get(confirmation.Structured.CallID).Preview), `"priorUnknown":true`)
		app.reconcileOpsCalls(ctx, time.Now())
		mcpCheck.Equal(t, unknown.ID, reconciled[len(reconciled)-1].CallID)
		mcpCheck.Equal(t, "ops_upstream_rejected", invoke("report", "{}").ErrorCode)
		read := findCall("report", "{}")
		mcpCheck.Equal(t, "failed", read.Status)
		mcpCheck.Len(t, read.ArgsCT, 0)

		_, denied, _ := app.mcpServicesCall(ctx, mcpSessionIdentity{member: member, via: "external", attended: true}, "", session,
			json.RawMessage(`{"name":"mosaic_invalid"}`))
		if denied == nil {
			t.Fatal("expected invalid delegated arguments")
		}
		mcpCheck.Equal(t, "mcp_input_invalid", denied.Code)
		mcpCheck.Equal(t, "region", denied.Field)
	})
}

// testInstalledPluginsSurviveRestart: what a member installed keeps its place,
// state and pending update when the relay starts again, whether it is ready on
// a computer, still waits there for an account, or runs in the cloud.
func testInstalledPluginsSurviveRestart(t *testing.T) {
	app, router, daemon := setupMCP(t)
	daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	runner := newPluginRunner("fixture-runner-token", t.TempDir())
	t.Cleanup(func() { _ = runner.host.Close() })
	app.addonRunner.Store(&addonRunnerClient{url: "http://127.0.0.1:8790", token: "fixture-runner-token",
		http: &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
			reply := httptest.NewRecorder()
			runner.routes().ServeHTTP(reply, r)
			return reply.Result(), nil
		})}})
	web := &signInCase{t: t, router: router}
	const local = `"mosaic":{"type":"stdio","command":"./bin/server"}`
	serve := func(name, version, servers, extra, platform string) {
		serveSignedAddonFixture(t, app, "official", version, extra, addonFixtureOptions{name: name, prefix: name, category: "ops",
			platform: platform, native: cloudPackageServer, servers: "{" + servers + "}",
			tools: `{"read":{"risk":"read","server":"mosaic","label":{"en":"Read"}}}`})
		runner.app.addons.download = app.addons.download
	}
	want := map[string]string{
		"nearby":  "active machine m-mcp-fixture enabled 1.1.1",
		"waiting": "installing machine m-mcp-fixture disabled ",
		"faraway": "active cloud  enabled ",
	}
	ids := make(map[string]string)
	stored := func(name string) (addonInstall, mcpService) {
		t.Helper()
		install, err := app.addons.getInstall(t.Context(), ids[name])
		mcpCheck.NoError(t, err)
		service, err := app.addonService(t.Context(), ids[name])
		mcpCheck.NoError(t, err)
		return install, service
	}
	for i, name := range []string{"nearby", "waiting", "faraway"} {
		servers, extra, platform := local, "", "linux-amd64"
		runOn := wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}
		switch name {
		case "waiting":
			servers += `,"remote":{"type":"streamable-http","url":"https://mosaic.example/mcp"}`
			extra = `,"credentials":{"type":"token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
				"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`
		case "faraway":
			platform, runOn = addonRunnerPlatform, wire.PluginRunOn{Kind: "cloud"}
		}
		serve(name, fmt.Sprintf("1.0.%d", i+1), servers, extra, platform)
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal([]byte(web.do("alice", http.MethodPost, "/v1/plugins/inspect", gin.H{"name": name}, http.StatusOK)), &preview))
		var installed wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal([]byte(web.do("alice", http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, IdempotencyKey: name, RunOn: runOn}, http.StatusOK)), &installed))
		ids[name] = installed.Plugin.InstallID
		if runOn.Kind == "machine" {
			var prepare wire.AddonPrepare
			mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
			app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version,
				PrepareID: prepare.PrepareID, PackageSha256: prepare.Artifact.SHA256,
				Tools: map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"read","inputSchema":{"type":"object"}}]}`)}})
		}
		if name != "waiting" {
			awaitAddonActive(t, app, ids[name])
		}
	}
	serve("nearby", "1.1.1", local, "", "linux-amd64")
	web.do("alice", http.MethodPost, "/v1/plugins/"+ids["nearby"]+":check-update", nil, http.StatusOK)
	installs, services := make(map[string]addonInstall), make(map[string]mcpService)
	for name, state := range want {
		install, service := stored(name)
		installs[name], services[name] = install, service
		mcpCheck.Equal(t, state, strings.Join([]string{install.State, install.RunKind, install.RunMachineID.String, service.State, install.AvailableVersion.String}, " "))
	}
	mcpCheck.Equal(t, "mcp_binding_required", installs["waiting"].Code.String)
	for range 2 {
		restarted := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, app.log, AppDeps{DB: app.db, SecretBox: app.box, AddonContext: t.Context()})
		restarted.addonPinsForTest = []addonpins.Pin{{Name: "nearby"}, {Name: "waiting"}, {Name: "faraway"}}
		restarted.addonRunner.Store(app.addonRunner.Load())
		computer := seedOwnedMachine(restarted, "user-alice", "m-mcp-fixture", "")
		computer.addonHost = daemon.addonHost
		drain(computer)
		restarted.backfillOpsAddons(t.Context())
		for name := range want {
			install, service := stored(name)
			mcpCheck.Equal(t, installs[name], install)
			mcpCheck.Equal(t, services[name], service)
		}
		mcpCheck.Len(t, collectDaemonFrames(computer), 0)
	}
}
