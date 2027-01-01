package relay

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

// 运维接入「先选已有凭据」：云鸢只拿到密钥保管应用里凭据的编号、名称和适用程度（没有值），
// 用来在添加服务弹框里显示数量、在智能体连接卡上带建议。授权仍只走密钥保管应用里本人点「允许」生成的绑定。

const (
	opsCredentialPageSize = 50
	opsCursorMaxLen       = 1024
)

var opsCredentialIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func (a *App) opsCredentialChooser() ext.OpsCredentialChooser {
	return installedProvider[ext.OpsCredentialChooser](a.plugins, nil)
}

// opsChooserFailure 把选择面的错误换成对外的码：没连上、不支持各一个码，其余（含对端繁忙、开关没开）一律「保管应用暂时不可用」。
func opsChooserFailure(err error) error {
	switch {
	case errors.Is(err, ext.ErrOpsVaultNotConnected):
		return mcpFailure("ops_vault_not_connected", "")
	case errors.Is(err, ext.ErrOpsCredentialsUnsupported):
		return mcpFailure("ops_credentials_unsupported", "")
	}
	return mcpFailure("mcp_vault_unreachable", "")
}

func opsCredentialRefOf(item *ext.OpsCredentialChoice) *wire.OpsCredentialRef {
	if item == nil {
		return nil
	}
	return &wire.OpsCredentialRef{ID: item.Ref, Name: item.Name, Fit: item.Fit}
}

// opsChooserQuery is what the custody application is asked for a plugin and one
// of its secret methods (empty takes the recommended one). ok is false when its
// form cannot take such a key.
func (a *App) opsChooserQuery(ctx context.Context, manifest *addon.Manifest, methodID string) (ext.OpsCredentialQuery, bool) {
	var query ext.OpsCredentialQuery
	site, ok := manifest.ConnectSite()
	if !ok {
		return query, false
	}
	method, ok := manifest.SecretMethod(methodID)
	if methods := manifest.SecretMethods(); !ok && methodID == "" && len(methods) != 0 {
		method, ok = methods[0], true
	}
	if !ok || a.custodyRefuses(ctx, manifest, method) {
		return query, false
	}
	query.Service, query.CredentialType = site.ID, method.CredentialType
	return query, true
}

// postOpsCredentials 是添加服务弹框的读取入口：计数，或带 credentialId 时再核对那一份（计数加单条）。参数放请求体，不进访问日志。
func (a *App) postOpsCredentials(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	var input struct {
		CatalogID    string `json:"catalogId"`
		CredentialID string `json:"credentialId"`
		MethodID     string `json:"methodId"`
		// ServiceID is the connection whose credential is being changed.
		ServiceID string `json:"serviceId"`
	}
	if decodeStrictJSONBody(c, 1024, &input) != nil {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", ""))
		return
	}
	if input.CredentialID != "" && !opsCredentialIDRe.MatchString(input.CredentialID) {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", "credentialId"))
		return
	}
	var manifest *addon.Manifest
	var err error
	if input.ServiceID != "" {
		_, manifest, _, err = a.opsReplaceTarget(c.Request.Context(), actor, input.ServiceID, input.CatalogID)
	} else {
		var candidate addonCandidate
		candidate, err = a.readAddonDetail(c.Request.Context(), addonInstallInput{Name: input.CatalogID})
		manifest = candidate.Manifest
	}
	if err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	query, ok := a.opsChooserQuery(c.Request.Context(), manifest, input.MethodID)
	chooser := a.opsCredentialChooser()
	if !ok || chooser == nil {
		writeOpsReply(c, nil, mcpFailure("ops_credentials_unsupported", ""))
		return
	}
	query.ID = input.CredentialID
	page, err := chooser.ListOpsCredentials(c.Request.Context(), actor, query)
	if err != nil {
		writeOpsReply(c, nil, opsChooserFailure(err))
		return
	}
	out := gin.H{"counts": page.Counts}
	if input.CredentialID != "" {
		out["item"] = page.Item // 查不到（别人的、个人空间的、不适用的、已删除的）统一为 null
	}
	writeOpsReply(c, out, nil)
}

// listOpsCredentialsTool 是智能体工具 kite_list_ops_credentials：按服务分页列出可选的凭据（编号、名称、适用程度）。
func (a *App) listOpsCredentialsTool(ctx context.Context, who mcpCaller, raw json.RawMessage) (any, error) {
	var input struct {
		Plugin   string `json:"plugin"`
		MethodID string `json:"methodId"`
		Cursor   string `json:"cursor"`
	}
	if decodeActionArguments(raw, &input) != nil || len(input.Cursor) > opsCursorMaxLen {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	// 没装密钥保管应用时，本人的凭据就在内置保险箱里。
	if a.opsCredentialChooser() == nil && a.mcpCredentialVault() == nil {
		return a.listVaultCredentials(ctx, who, input.Plugin, input.Cursor)
	}
	if input.Plugin == "" {
		return nil, mcpFailure("mcp_input_invalid", "plugin")
	}
	candidate, err := a.readAddonDetail(ctx, addonInstallInput{Name: input.Plugin})
	if err != nil {
		return nil, err
	}
	query, ok := a.opsChooserQuery(ctx, candidate.Manifest, input.MethodID)
	if !ok {
		return nil, mcpFailure("ops_credentials_unsupported", "plugin")
	}
	chooser := a.opsCredentialChooser()
	if chooser == nil {
		return nil, mcpFailure("ops_credentials_unsupported", "")
	}
	query.Cursor, query.Limit = input.Cursor, opsCredentialPageSize
	page, err := chooser.ListOpsCredentials(ctx, who.member, query)
	if err != nil {
		return nil, opsChooserFailure(err)
	}
	type row struct {
		CredentialID string `json:"credentialId"`
		Name         string `json:"name"`
		Fit          string `json:"fit"`
	}
	items := make([]row, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, row{CredentialID: item.Ref, Name: item.Name, Fit: item.Fit})
	}
	out := gin.H{"plugin": candidate.Manifest.Name, "counts": page.Counts, "items": items}
	if page.NextCursor != "" {
		out["nextCursor"] = page.NextCursor
	}
	return out, nil
}

// checkOpsCredentialSuggestion 核对智能体建议的凭据：scope 必须是 user；对端支持；查得到且适用。
// 查不到、别人的、个人空间的、不适用的统一回 ops_credential_not_found。
func (a *App) checkOpsCredentialSuggestion(ctx context.Context, member string, manifest *addon.Manifest, methodID string, scope wire.MCPSource, credentialID string) (*wire.OpsCredentialRef, error) {
	if scope != "" && scope != "user" {
		return nil, mcpFailure("ops_credential_scope", "")
	}
	query, ok := a.opsChooserQuery(ctx, manifest, methodID)
	chooser := a.opsCredentialChooser()
	if !ok || chooser == nil {
		return nil, mcpFailure("ops_credentials_unsupported", "")
	}
	query.ID = credentialID
	page, err := chooser.ListOpsCredentials(ctx, member, query)
	if err != nil {
		return nil, opsChooserFailure(err)
	}
	if page.Item == nil {
		return nil, mcpFailure("ops_credential_not_found", "")
	}
	return opsCredentialRefOf(page.Item), nil
}
