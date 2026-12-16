package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// 判据：运维接入时先选保管应用里已有的凭据——
//   - 智能体工具 kite_list_ops_credentials 按服务分页列出凭据（只有编号、名称、适用程度），单页 50 条，游标原样透传；
//   - kite_connect_ops_service 带 credentialId 时先核对：scope 必须是 user、对端支持、查得到且适用，卡上带这一份的编号 / 名称 / 适用程度；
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
		{Service: "mosaic", Limit: 50},
		{Service: "mosaic", Cursor: "page-2", Limit: 50},
	}, fixture.seen())

	// 参数不对：缺目录号、游标过长、目录里没有这项服务，都不去问对端。
	mcpCheck.Equal(t, "mcp_input_invalid", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{}).ErrorCode)
	mcpCheck.Equal(t, "mcp_input_invalid", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic", "cursor": strings.Repeat("x", 1025)}).ErrorCode)
	mcpCheck.Equal(t, "not_found", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "no-such-service"}).ErrorCode)
	mcpCheck.Len(t, fixture.seen(), 2)
}

func TestOpsCredentialToolsReportWhyTheyAreUnavailable(t *testing.T) {
	// 没装对端：个人版等一律「不支持」，连接工具带 credentialId 也一样。
	app, _, daemon := setupMCP(t)
	serveOfficialCredentialFixture(t, app)
	mcpCheck.Equal(t, "ops_credentials_unsupported", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_list_ops_credentials", gin.H{"plugin": "mosaic"}).ErrorCode)
	mcpCheck.Equal(t, "ops_credentials_unsupported", mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_connect_ops_service", gin.H{"catalogId": "cloudflare", "reason": "Deploy the site", "credentialId": "c_prod"}).ErrorCode)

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
	app, _, daemon := setupMCP(t, fixture)
	connect := func(args gin.H) wire.ActionToolResponse {
		args["catalogId"] = "cloudflare"
		args["reason"] = "Deploy the site"
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_connect_ops_service", args)
	}
	decision := func(reply wire.ActionToolResponse) (string, map[string]any) {
		t.Helper()
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var out struct {
			DecisionID string         `json:"decisionId"`
			Credential map[string]any `json:"credential"`
		}
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &out))
		mcpCheck.True(t, strings.HasPrefix(out.DecisionID, "mx_"))
		return out.DecisionID, out.Credential
	}

	prodID, prod := decision(connect(gin.H{"credentialId": "c_prod"}))
	mcpCheck.Equal(t, map[string]any{"id": "c_prod", "name": "生产令牌", "fit": "matched"}, prod)
	again, _ := decision(connect(gin.H{"credentialId": "c_prod"}))
	mcpCheck.Equal(t, prodID, again) // 同一份建议只一张卡

	plainID, plain := decision(connect(gin.H{}))
	mcpCheck.True(t, plain == nil)
	mcpCheck.NotEqual(t, prodID, plainID) // 不带建议是另一张卡
	oldID, old := decision(connect(gin.H{"credentialId": "c_old"}))
	mcpCheck.Equal(t, "untagged", old["fit"])
	mcpCheck.NotEqual(t, prodID, oldID)
	mcpCheck.NotEqual(t, plainID, oldID)

	// 卡的内容里带这一份（网页从卡上取，地址里不放）。
	cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	found := false
	for _, card := range cards {
		if card.ID != prodID {
			continue
		}
		found = true
		mcpCheck.Contains(t, card.Context, `"credential":{"id":"c_prod","name":"生产令牌","fit":"matched"}`)
	}
	mcpCheck.True(t, found)
}

func TestOpsConnectSuggestionIsCheckedBeforeACardOpens(t *testing.T) {
	fixture := newOpsChooserFixture(opsChooserVaultReply)
	app, _, daemon := setupMCP(t, fixture)
	suffix := uuid.NewString()
	reason := "Deploy the site " + suffix
	call := func(args gin.H) wire.ActionToolResponse {
		args["catalogId"] = "cloudflare"
		args["reason"] = reason
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_connect_ops_service", args)
	}

	// 查不到（别人的、个人空间的、不适用的、已删除的统一一个结果）：不开卡。
	mcpCheck.Equal(t, "ops_credential_not_found", call(gin.H{"credentialId": "c_someone_else"}).ErrorCode)
	asked := len(fixture.seen())
	// 编号格式不对、scope 不是本人：都不去问对端。
	mcpCheck.Equal(t, "mcp_input_invalid", call(gin.H{"credentialId": "c prod/../x"}).ErrorCode)
	mcpCheck.Equal(t, "mcp_input_invalid", call(gin.H{"credentialId": strings.Repeat("a", 65)}).ErrorCode)
	mcpCheck.Equal(t, "ops_credential_scope", call(gin.H{"credentialId": "c_prod", "scope": "org"}).ErrorCode)
	mcpCheck.Equal(t, asked, len(fixture.seen()))

	cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	for _, card := range cards {
		mcpCheck.NotContains(t, card.Context, suffix)
	}
}

func TestOpsCredentialRouteCountsAndChecksOneCredential(t *testing.T) {
	fixture := newOpsChooserFixture(opsChooserVaultReply)
	_, router, _ := setupMCP(t, fixture)
	web := relaytestHTTP(router, "alice")

	counts := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare"})
	mcpCheck.Equal(t, http.StatusOK, counts.Code, counts.Body.String())
	mcpCheck.Equal(t, jsonValue(t, `{"counts":{"matched":1,"untagged":1}}`), jsonValue(t, counts.Body.String())) // 只有数量，没有 item 键

	one := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare", "credentialId": "c_prod"})
	mcpCheck.Equal(t, http.StatusOK, one.Code, one.Body.String())
	mcpCheck.Equal(t, jsonValue(t, `{"counts":{"matched":1,"untagged":1},"item":{"id":"c_prod","name":"生产令牌","fit":"matched"}}`), jsonValue(t, one.Body.String()))

	gone := web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare", "credentialId": "c_gone"})
	mcpCheck.Equal(t, http.StatusOK, gone.Code, gone.Body.String())
	mcpCheck.Equal(t, jsonValue(t, `{"counts":{"matched":1,"untagged":1},"item":null}`), jsonValue(t, gone.Body.String())) // 查不到统一为 null

	// 请求不对：目录里没有、编号格式不对、多余字段，都不去问对端。
	mcpCheck.Equal(t, http.StatusNotFound, web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "no-such-service"}).Code)
	mcpCheck.Equal(t, http.StatusBadRequest, web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare", "credentialId": "c prod"}).Code)
	mcpCheck.Equal(t, http.StatusBadRequest, web.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare", "limit": 5}).Code)
	mcpCheck.Equal(t, []ext.OpsCredentialQuery{{Service: "cloudflare"}, {Service: "cloudflare", ID: "c_prod"}, {Service: "cloudflare", ID: "c_gone"}}, fixture.seen())
}

func TestOpsCredentialRouteReportsWhyItIsUnavailable(t *testing.T) {
	_, router, _ := setupMCP(t)
	unsupported := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare"})
	mcpCheck.Equal(t, http.StatusNotFound, unsupported.Code, unsupported.Body.String())
	mcpCheck.Contains(t, unsupported.Body.String(), `"ops_credentials_unsupported"`)

	offline := newOpsChooserFixture(func(ext.OpsCredentialQuery) (ext.OpsCredentialPage, error) {
		return ext.OpsCredentialPage{}, ext.ErrOpsVaultNotConnected
	})
	_, offlineRouter, _ := setupMCP(t, offline)
	notConnected := relaytestHTTP(offlineRouter, "alice").Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "cloudflare"})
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
}

func (*opsBindingFixture) VerifyOpsBinding(_ context.Context, _, _, _ string, _ ext.OpsCredentialSpec, _ *ext.OpsServerKey) (int64, error) {
	return 0, nil
}

func (f *opsBindingFixture) UnbindOps(_ context.Context, member, serviceID string, _ *ext.OpsServerKey) error {
	f.unbound = append(f.unbound, member+"/"+serviceID)
	return nil
}

func TestOpsBeginResumesAndCleansUnboundConnections(t *testing.T) {
	// 开始接入、读取概况触发待绑定过期、重开及清理都走真实入口。只有时间由夹具改写。
	vault := &opsBindingFixture{mcpTestCredentialVault: mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "ops-binding"}}}
	app, router, _ := setupMCP(t, vault)
	web := relaytestHTTP(router, "alice")
	const base = "/v1/ops/connections"
	begin := func(key string) string {
		t.Helper()
		res := web.Request(http.MethodPost, base, gin.H{"catalogId": "cloudflare", "scope": "user", "idempotencyKey": key})
		mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var body struct{ ServiceID string }
		mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		mcpCheck.NotEmpty(t, body.ServiceID)
		return body.ServiceID
	}
	activate := func(id, binding string, replace bool) {
		t.Helper()
		input := gin.H{"keytailBindingId": binding}
		if replace {
			input["replaceCredential"] = true
		}
		res := web.Request(http.MethodPost, base+"/"+id+":activate", input)
		mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
	}
	db := app.mcp.store.db
	ageOutBinding := func(id string) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), "UPDATE mcp_bindings SET updated_at_ms=? WHERE service_id=?", time.Now().Add(-mcpOAuthFlowTTL-time.Minute).UnixMilli(), id)
		mcpCheck.NoError(t, err)
		res := web.Request(http.MethodGet, "/v1/ops/overview", nil)
		mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var overview wire.OpsOverview
		mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &overview))
		mcpCheck.Len(t, overview.Connections, 1)
		mcpCheck.Equal(t, "needs_binding", overview.Connections[0].Health)
		mcpCheck.Equal(t, id, overview.Connections[0].ServiceID)
		_, err = app.mcp.store.getBinding(t.Context(), id, "user-alice")
		mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	}
	ageOutService := func(id string) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), "UPDATE mcp_services SET created_at_ms=? WHERE id=?", time.Now().Add(-time.Hour-time.Minute).UnixMilli(), id)
		mcpCheck.NoError(t, err)
	}

	started := begin("initial")
	mcpCheck.Equal(t, started, begin("resume-pending"))
	ageOutBinding(started)
	mcpCheck.Equal(t, started, begin("resume-without-row"))
	ageOutBinding(started)
	ageOutService(started)
	app.sweepOpsCalls(t.Context(), time.Time{})
	_, err := app.mcp.store.getService(t.Context(), started)
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	mcpCheck.Equal(t, []string{"user-alice/" + started}, vault.unbound)

	connected := begin("after-sweep")
	mcpCheck.NotEqual(t, started, connected)
	ageOutBinding(connected)
	activate(connected, "mb_first", false)
	ageOutService(connected)
	app.sweepOpsCalls(t.Context(), time.Time{})
	res := web.Request(http.MethodPost, base, gin.H{"catalogId": "cloudflare", "scope": "user", "idempotencyKey": "try-connected"})
	mcpCheck.Equal(t, http.StatusConflict, res.Code, res.Body.String())
	mcpCheck.Contains(t, res.Body.String(), `"ops_already_connected"`)
	activate(connected, "mb_second", true)
	binding, err := app.mcp.store.getBinding(t.Context(), connected, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "keytail:mb_second", binding.CredentialRef)
	mcpCheck.Equal(t, []string{"user-alice/" + started}, vault.unbound)
}
