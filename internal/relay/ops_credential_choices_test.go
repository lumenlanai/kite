package relay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// 判据：运维接入时先选保管应用里已有的凭据——
//   - 智能体工具 kite_list_ops_credentials 按服务分页列出凭据（只有编号、名称、适用程度），单页 50 条，游标原样透传；
//   - kite_install_plugin 带 credentialId 时先核对：scope 必须是 user、对端支持、查得到且适用，卡上带这一份的编号 / 名称 / 适用程度；
//     不同的凭据各一张卡、同一份只一张；核对不过不开卡；
//   - 弹框读取入口 POST /v1/ops/credentials：只计数，或带 credentialId 时计数加单条，查不到统一为 null；
//   - 凭据编号（c_…）不能当绑定编号去启用连接。
// 对端用桩实现：它按真实对端的三种请求（只计数、计数加单条、分页列出）回答，记下收到的每一次查询。

type opsChooserFixture struct {
	ext.RelayPlugin
	mu      sync.Mutex
	queries []ext.OpsCredentialQuery
	reply   func(q ext.OpsCredentialQuery) (ext.OpsCredentialPage, error)
}

func newOpsChooserFixture(reply func(q ext.OpsCredentialQuery) (ext.OpsCredentialPage, error)) *opsChooserFixture {
	return &opsChooserFixture{RelayPlugin: frameTestPlugin{name: "ops-chooser"}, reply: reply}
}

func (f *opsChooserFixture) ListOpsCredentials(_ context.Context, _ string, q ext.OpsCredentialQuery) (ext.OpsCredentialPage, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	return f.reply(q)
}

func (f *opsChooserFixture) seen() []ext.OpsCredentialQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ext.OpsCredentialQuery(nil), f.queries...)
}

// 保管应用里这位用户适用于 cloudflare 的两份凭据：一份已标为 Cloudflare，一份没写平台。
var opsChooserVault = map[string]ext.OpsCredentialChoice{
	"c_prod": {Ref: "c_prod", Name: "生产令牌", Fit: "matched"},
	"c_old":  {Ref: "c_old", Name: "旧令牌", Fit: "untagged"},
}

func opsChooserVaultReply(q ext.OpsCredentialQuery) (ext.OpsCredentialPage, error) {
	page := ext.OpsCredentialPage{Counts: ext.OpsCredentialCounts{Matched: 1, Untagged: 1}}
	if q.ID != "" {
		page.HasItem = true
		if item, ok := opsChooserVault[q.ID]; ok {
			page.Item = &item
		}
		return page, nil
	}
	if q.Limit > 0 {
		if q.Cursor == "" {
			page.Items = []ext.OpsCredentialChoice{opsChooserVault["c_prod"]}
			page.NextCursor = "page-2"
		} else {
			page.Items = []ext.OpsCredentialChoice{opsChooserVault["c_old"]}
		}
	}
	return page, nil
}

// jsonValue 把回复体解成通用值，用来逐键比对（键集合要恰好一致，多一个键就失败）。
func jsonValue(t *testing.T, raw string) any {
	t.Helper()
	var out any
	mcpCheck.NoError(t, json.Unmarshal([]byte(raw), &out))
	return out
}

func TestOpsCredentialListToolPagesWithoutValues(t *testing.T) {
	fixture := newOpsChooserFixture(opsChooserVaultReply)
	app, _, daemon := setupMCP(t, fixture)
	serveOfficialCredentialFixture(t, app)

	reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
	mcpCheck.Equal(t, jsonValue(t, `{"plugin":"mosaic","counts":{"matched":1,"untagged":1},"items":[{"credentialId":"c_prod","name":"生产令牌","fit":"matched"}],"nextCursor":"page-2"}`), jsonValue(t, string(reply.Data)))

	reply = mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic", "cursor": "page-2"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
	mcpCheck.Equal(t, jsonValue(t, `{"plugin":"mosaic","counts":{"matched":1,"untagged":1},"items":[{"credentialId":"c_old","name":"旧令牌","fit":"untagged"}]}`), jsonValue(t, string(reply.Data))) // 最后一页不带游标
	mcpCheck.Equal(t, []ext.OpsCredentialQuery{
		{Service: "mosaic", CredentialType: "token", Limit: 50},
		{Service: "mosaic", CredentialType: "token", Cursor: "page-2", Limit: 50},
	}, fixture.seen())

	// 参数不对：缺目录号、游标过长、目录里没有这项服务，都不去问对端。
	mcpCheck.Equal(t, "mcp_input_invalid", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{}).ErrorCode)
	mcpCheck.Equal(t, "mcp_input_invalid", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic", "cursor": strings.Repeat("x", 1025)}).ErrorCode)
	mcpCheck.Equal(t, "not_found", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "no-such-service"}).ErrorCode)
	mcpCheck.Len(t, fixture.seen(), 2)
}

func TestOpsCredentialToolsReportWhyTheyAreUnavailable(t *testing.T) {
	// 没装对端：列本人保险箱，安装时点名存着的一把，确认后官方插件直接连上。
	app, router, daemon := setupMCP(t)
	serveOfficialCredentialFixture(t, app)
	t.Cleanup(func() {
		_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'")
		mcpCheck.NoError(t, err)
	})
	client := relaytestHTTP(router, "alice")
	install := gin.H{"name": "mosaic", "reason": "Deploy the site"}
	confirm := func() wire.PluginInstallResult {
		var pending wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_install_plugin", install).Data, &pending))
		if pending.Preview == nil {
			t.Fatal("install opened no approval card")
		}
		var receipt struct{ Result wire.PluginInstallResult }
		approved := client.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
		mcpCheck.NoError(t, json.Unmarshal(approved.Body.Bytes(), &receipt))
		if receipt.Result.Plugin == nil || receipt.Result.Plugin.Connection == nil {
			t.Fatal("confirmation did not install the plugin", approved.Body.String())
		}
		return receipt.Result
	}
	// 保险箱里能存哪几种，取决于装了哪些插件。
	first := confirm()
	mcpCheck.NotEmpty(t, first.ConnectCard)
	var saved wire.VaultItem
	stored := client.Request(http.MethodPost, "/v1/vault/items", gin.H{"typeKey": "mosaic/token", "name": "Deploy key", "fields": gin.H{"token": "vault-fixture-value"}})
	mcpCheck.NoError(t, json.Unmarshal(stored.Body.Bytes(), &saved))
	listed := mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic"})
	mcpCheck.Contains(t, string(listed.Data), `"credentialId":"`+saved.ID+`"`)
	mcpCheck.Contains(t, string(listed.Data), `"selectable":true`)
	mcpCheck.NotContains(t, string(listed.Data), "vault-fixture-value")
	removed := mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_uninstall_plugin", gin.H{"installId": first.Plugin.InstallID, "reason": "Start over"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, removed.Status, removed.Message)
	install["credentialId"] = "c_prod"
	mcpCheck.Equal(t, "vault_item_not_found", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_install_plugin", install).ErrorCode)
	install["credentialId"], install["connectMethod"] = saved.ID, "default"
	connected := confirm()
	mcpCheck.Equal(t, "", connected.ConnectCard)
	mcpCheck.Equal(t, "connected", connected.Plugin.Connection.Status)
	awaitAddonActive(t, app, connected.Plugin.InstallID)

	// 对端的错误换成对外的码：没连上、不支持各一个，其余一律「保管应用暂时不可用」。
	for _, tc := range []struct {
		err  error
		code string
	}{
		{ext.ErrOpsVaultNotConnected, "ops_vault_not_connected"},
		{ext.ErrOpsCredentialsUnsupported, "ops_credentials_unsupported"},
		{context.DeadlineExceeded, "mcp_vault_unreachable"},
	} {
		failing := newOpsChooserFixture(func(ext.OpsCredentialQuery) (ext.OpsCredentialPage, error) { return ext.OpsCredentialPage{}, tc.err })
		failApp, _, failDaemon := setupMCP(t, failing)
		serveOfficialCredentialFixture(t, failApp)
		mcpCheck.Equal(t, tc.code, mcpTestCall(t, failApp, failDaemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic"}).ErrorCode)
	}
}

func TestOpsConnectCardCarriesSuggestedCredential(t *testing.T) {
	fixture := newOpsChooserFixture(opsChooserVaultReply)
	app, router, daemon := setupMCP(t, fixture)
	serveOfficialCredentialFixture(t, app)
	connect := func(credential, key string) wire.PluginInstallResult {
		t.Helper()
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_install_plugin",
			addonInstallInput{Name: "mosaic", Reason: "Deploy the site", IdempotencyKey: key, CredentialID: credential})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
		mcpCheck.Equal(t, "needs_confirmation", result.Status)
		mcpCheck.Len(t, result.DecisionIDs, 1)
		return result
	}
	prod := connect("c_prod", "with-production")
	mcpCheck.Equal(t, prod.CallID, connect("c_prod", "with-production").CallID)
	plain := connect("", "without-suggestion")
	old := connect("c_old", "with-old")
	mcpCheck.NotEqual(t, prod.CallID, plain.CallID)
	mcpCheck.NotEqual(t, prod.CallID, old.CallID)
	mcpCheck.NotEqual(t, plain.CallID, old.CallID)
	if prod.Preview == nil {
		t.Fatal("install preview missing")
	}
	confirm := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+prod.CallID+"/confirm",
		gin.H{"previewHash": prod.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, confirm.Code, confirm.Body.String())
	cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	found := false
	for _, card := range cards {
		if strings.Contains(card.Context, `"kind":"connect"`) &&
			strings.Contains(card.Context, `"credential":{"id":"c_prod","name":"生产令牌","fit":"matched"}`) {
			found = true
		}
	}
	mcpCheck.True(t, found)
}

func TestOpsConnectSuggestionIsCheckedBeforeACardOpens(t *testing.T) {
	fixture := newOpsChooserFixture(opsChooserVaultReply)
	app, _, daemon := setupMCP(t, fixture)
	serveOfficialCredentialFixture(t, app)
	suffix := uuid.NewString()
	reason := "Deploy the site " + suffix
	call := func(args gin.H) wire.ActionToolResponse {
		args["name"] = "mosaic"
		args["reason"] = reason
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_install_plugin", args)
	}

	// 查不到（别人的、个人空间的、不适用的、已删除的统一一个结果）：不开卡。
	mcpCheck.Equal(t, "ops_credential_not_found", call(gin.H{"credentialId": "c_someone_else"}).ErrorCode)
	asked := len(fixture.seen())
	// 编号格式不对、scope 不是本人：都不去问对端。
	mcpCheck.Equal(t, "mcp_input_invalid", call(gin.H{"credentialId": "c prod/../x"}).ErrorCode)
	mcpCheck.Equal(t, "mcp_input_invalid", call(gin.H{"credentialId": strings.Repeat("a", 65)}).ErrorCode)
	mcpCheck.Equal(t, "mcp_scope_forbidden", call(gin.H{"credentialId": "c_prod", "scope": "org", "scopeId": "org"}).ErrorCode)
	mcpCheck.Equal(t, asked, len(fixture.seen()))

	cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	for _, card := range cards {
		mcpCheck.NotContains(t, card.Context, suffix)
	}
}

func TestOpsCredentialRouteCountsAndChecksOneCredential(t *testing.T) {
	fixture := newOpsChooserFixture(opsChooserVaultReply)
	app, router, _ := setupMCP(t, fixture)
	serveOfficialCredentialFixture(t, app)
	web := relaytestHTTP(router, "alice")

	counts := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic"})
	mcpCheck.Equal(t, http.StatusOK, counts.Code, counts.Body.String())
	mcpCheck.Equal(t, jsonValue(t, `{"counts":{"matched":1,"untagged":1}}`), jsonValue(t, counts.Body.String())) // 只有数量，没有 item 键

	one := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic", "credentialId": "c_prod"})
	mcpCheck.Equal(t, http.StatusOK, one.Code, one.Body.String())
	mcpCheck.Equal(t, jsonValue(t, `{"counts":{"matched":1,"untagged":1},"item":{"id":"c_prod","name":"生产令牌","fit":"matched"}}`), jsonValue(t, one.Body.String()))

	gone := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic", "credentialId": "c_gone"})
	mcpCheck.Equal(t, http.StatusOK, gone.Code, gone.Body.String())
	mcpCheck.Equal(t, jsonValue(t, `{"counts":{"matched":1,"untagged":1},"item":null}`), jsonValue(t, gone.Body.String())) // 查不到统一为 null

	// 请求不对：目录里没有、编号格式不对、多余字段，都不去问对端。
	mcpCheck.Equal(t, http.StatusNotFound, web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "no-such-service"}).Code)
	mcpCheck.Equal(t, http.StatusBadRequest, web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic", "credentialId": "c prod"}).Code)
	mcpCheck.Equal(t, http.StatusBadRequest, web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic", "limit": 5}).Code)
	mcpCheck.Equal(t, []ext.OpsCredentialQuery{{Service: "mosaic", CredentialType: "token"}, {Service: "mosaic", CredentialType: "token", ID: "c_prod"}, {Service: "mosaic", CredentialType: "token", ID: "c_gone"}}, fixture.seen())

	// Changing the credential of a connection reads the installed plugin only: the
	// directory has moved on and cannot be reached.
	added := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "mosaic",
		Scope: "user", IdempotencyKey: "kept", Fields: map[string]string{"token": "choice-fixture"}}))
	mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
	var connection struct{ ServiceID string }
	mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &connection))
	awaitNamedAddon(t, app, "user-alice", "mosaic") // its preparation reads the clients swapped below
	serveSignedAddonFixture(t, app, "official", "2.0.0", `,"credentials":{"type":"token",
		"fields":[{"key":"apiKey","label":{"en":"Key"},"secret":true,"vaultField":"apiKey"}],
		"header":{"name":"X-Api-Key","prefix":"","field":"apiKey"}}`, addonFixtureOptions{category: "ops"})
	app.addons.download = &http.Client{Transport: opsTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("fixture directory unavailable")
	})}
	reads := countAddonReads(app)
	reply := web.Request(http.MethodGet, "/v1/ops/catalog/mosaic?serviceId="+connection.ServiceID, nil)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var entry wire.OpsCatalogEntry
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &entry))
	mcpCheck.True(t, len(entry.Fields) == 1 && entry.Fields[0].Key == "token", entry.Fields)
	counted := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic", "serviceId": connection.ServiceID})
	mcpCheck.Equal(t, http.StatusOK, counted.Code, counted.Body.String())
	change := opsConnectionInput{CatalogID: "mosaic", Scope: "user", IdempotencyKey: "change",
		ReplaceService: connection.ServiceID, Fields: map[string]string{"token": "choice-replaced"}}
	changed := web.Request(http.MethodPost, "/v1/ops/connections", change)
	mcpCheck.Equal(t, http.StatusOK, changed.Code, changed.Body.String())
	mcpCheck.Equal(t, [4]int32{}, reads.counts(), "directory, details, icons, packages")
	other := relaytestHTTP(router, "bob").Request(http.MethodPost, "/v1/ops/connections", change)
	mcpCheck.Contains(t, other.Body.String(), "mcp_service_not_found")
}

func TestOpsCredentialRouteReportsWhyItIsUnavailable(t *testing.T) {
	app, router, _ := setupMCP(t)
	serveOfficialCredentialFixture(t, app)
	unsupported := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic"})
	mcpCheck.Equal(t, http.StatusNotFound, unsupported.Code, unsupported.Body.String())
	mcpCheck.Contains(t, unsupported.Body.String(), `"ops_credentials_unsupported"`)

	offline := newOpsChooserFixture(func(ext.OpsCredentialQuery) (ext.OpsCredentialPage, error) {
		return ext.OpsCredentialPage{}, ext.ErrOpsVaultNotConnected
	})
	offlineApp, offlineRouter, _ := setupMCP(t, offline)
	serveOfficialCredentialFixture(t, offlineApp)
	notConnected := relaytestHTTP(offlineRouter, "alice").Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "mosaic"})
	mcpCheck.Equal(t, http.StatusConflict, notConnected.Code, notConnected.Body.String())
	mcpCheck.Contains(t, notConnected.Body.String(), `"ops_vault_not_connected"`)
}

func TestOpsActivateRejectsACredentialIDAsABindingID(t *testing.T) {
	// 建议里的 c_… 是凭据编号，只用来预选；启用连接只认密钥保管应用里本人点「允许」生成的 mb_… 绑定编号。
	_, router, _ := setupMCP(t, newOpsChooserFixture(opsChooserVaultReply))
	web := relaytestHTTP(router, "alice")
	for _, id := range []string{"c_prod", "", "mb", "keytail:mb_x"} {
		reply := web.Request(http.MethodPost, "/v1/ops/connections/svc_pending:activate", gin.H{"keytailBindingId": id})
		mcpCheck.Equal(t, http.StatusBadRequest, reply.Code, reply.Body.String())
		mcpCheck.Contains(t, reply.Body.String(), `"mcp_input_invalid"`)
	}
}

type opsBindingFixture struct {
	mcpTestCredentialVault
	unbound []string
	targets []string
}

func (f *opsBindingFixture) VerifyOpsBinding(_ context.Context, _, _, _ string, _ ext.OpsCredentialSpec, key *ext.OpsServerKey) (int64, error) {
	if key != nil {
		f.targets = append(f.targets, "verify:"+key.TargetID+":"+key.PublicKey)
	}
	return 0, nil
}

func (*opsBindingFixture) UseMCPCredential(_ context.Context, member, ref, _ string) ([]byte, error) {
	if member != "user-alice" || ref != "keytail:mb_first" && ref != "keytail:mb_second" {
		return nil, ext.ErrMCPCredentialGone
	}
	return []byte(`{"v":2,"fields":{"token":"ops-binding-fixture"}}`), nil
}

func (f *opsBindingFixture) UnbindOps(_ context.Context, member, serviceID string, key *ext.OpsServerKey) error {
	f.unbound = append(f.unbound, member+"/"+serviceID)
	if key != nil {
		f.targets = append(f.targets, "unbind:"+key.TargetID)
	}
	return nil
}

func TestOpsBeginResumesAndCleansUnboundConnections(t *testing.T) {
	vault := &opsBindingFixture{mcpTestCredentialVault: mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "ops-binding"}}}
	app, router, _ := setupMCP(t, vault)
	// 会建服务器的官方插件：云版开始接入时就分到服务器目标。
	serveSignedAddonFixture(t, app, "official", "1.0.0", `,"credentials":{"type":"token",
		"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
		"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`, addonFixtureOptions{category: "ops", tools: `{
		"read":{"risk":"read","label":{"en":"Read"}},
		"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}},
		"provision":{"risk":"cost","internal":true,"role":"create_server","previewTool":"plan","label":{"en":"Create"}}}`})
	web := relaytestHTTP(router, "alice")
	var target string
	begin := func(key string) string {
		t.Helper()
		res := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "mosaic", Scope: "user", IdempotencyKey: key}))
		mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var body struct{ ServiceID, ServerTargetID string }
		mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		mcpCheck.NotEmpty(t, body.ServiceID)
		mcpCheck.True(t, strings.HasPrefix(body.ServerTargetID, "srv_"), res.Body.String())
		mcpCheck.True(t, target == "" || target == body.ServerTargetID)
		target = body.ServerTargetID
		return body.ServiceID
	}
	started := begin("initial")
	mcpCheck.Equal(t, started, begin("resume-pending"))
	public, _, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	sshKey, err := ssh.NewPublicKey(public)
	mcpCheck.NoError(t, err)
	serverKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshKey)))
	ctx := t.Context()
	old := time.Now().Add(-2 * time.Hour).UnixMilli()
	legacy := mcpService{ID: "mcp_" + uuid.NewString(), Scope: "user", ScopeID: "user-alice", Name: "legacy-pending",
		DisplayName: "Legacy", CatalogID: "legacy-pending", Endpoint: "https://legacy.example", AuthKind: "token",
		CreatedBy: "user-alice", CreatedAt: old, UpdatedAt: old, State: "enabled", Policy: defaultOpsPolicy()}
	mcpCheck.NoError(t, app.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		return insertMCPService(ctx, tx, legacy, nil)
	}))
	db := app.mcp.store.db
	_, err = db.ExecContext(ctx, "UPDATE mcp_services SET created_at_ms=? WHERE id=?", old, started)
	mcpCheck.NoError(t, err)
	app.sweepOpsCalls(ctx, time.Time{})
	_, err = app.mcp.store.getService(ctx, legacy.ID)
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	kept, err := app.mcp.store.getService(ctx, started)
	mcpCheck.NoError(t, err)
	mcpCheck.NotEmpty(t, kept.AddonInstallID)
	mcpCheck.Equal(t, []string{"user-alice/" + legacy.ID}, vault.unbound)

	activate := web.Request(http.MethodPost, "/v1/ops/connections/"+started+":activate", gin.H{"keytailBindingId": "mb_first", "serverPublicKey": serverKey})
	mcpCheck.Equal(t, http.StatusOK, activate.Code, activate.Body.String())
	awaitAddonActive(t, app, kept.AddonInstallID)
	binding, err := app.mcp.store.getBinding(ctx, started, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "authorized", binding.State)
	mcpCheck.Equal(t, "keytail:mb_first", binding.CredentialRef)
	replace := web.Request(http.MethodPost, "/v1/ops/connections/"+started+":activate",
		gin.H{"keytailBindingId": "mb_second", "replaceCredential": true, "serverPublicKey": serverKey})
	mcpCheck.Equal(t, http.StatusOK, replace.Code, replace.Body.String())
	binding, err = app.mcp.store.getBinding(ctx, started, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "authorized", binding.State)
	mcpCheck.Equal(t, "keytail:mb_second", binding.CredentialRef)
	removed := web.Request(http.MethodDelete, "/v1/plugins/"+kept.AddonInstallID, nil)
	mcpCheck.Equal(t, http.StatusOK, removed.Code, removed.Body.String())
	verified := "verify:" + target + ":" + serverKey
	mcpCheck.Equal(t, []string{verified, verified, "unbind:" + target}, vault.targets)
}
