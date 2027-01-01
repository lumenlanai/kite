package relay

// 智能体的连接账号工具与同一套只读面：发起只出卡，密钥、授权地址和授权流水号都不进任何返回。

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const (
	connectActionConnect    = "connect"
	connectActionCancel     = "cancel"
	connectActionDisconnect = "disconnect"
	// 官方来源的插件可以直接用上本人已存的密钥。
	connectSourceOfficial = "official"
)

type pluginConnectionInput struct {
	InstallID      string `json:"installId"`
	Action         string `json:"action"`
	MethodID       string `json:"methodId"`
	CredentialID   string `json:"credentialId"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotencyKey"`
}

// callerLocale 是给这位调用方看的文字用的语言。
func (a *App) callerLocale(who mcpCaller) agenttext.Locale {
	if who.session == "" && who.en {
		return agenttext.EN
	}
	return a.agentLocaleOf(who.session)
}

// agentPluginView 去掉授权流水号：它只给发起授权的那个页面用。
func agentPluginView(v wire.PluginView) wire.PluginView {
	if v.Connection != nil {
		connection := *v.Connection
		connection.FlowID = ""
		v.Connection = &connection
	}
	return v
}

// appPluginItem is an installed plugin in an app's list: all of it, and the count.
type appPluginItem struct {
	wire.PluginView
	ToolCount int `json:"toolCount"`
}

// pluginListItem is an installed plugin without its tool table.
func pluginListItem(v wire.PluginView) wire.PluginListItem {
	return wire.PluginListItem{
		InstallID: v.InstallID, Kind: v.Kind, Name: v.Name, DisplayName: v.DisplayName, Description: v.Description,
		Category: v.Category, Version: v.Version, Source: v.Source, Scope: v.Scope, State: v.State, Code: v.Code,
		RunOn: v.RunOn, ServiceID: v.ServiceID, SkillID: v.SkillID, CredentialState: v.CredentialState,
		Connection: v.Connection, AvailableVersion: v.AvailableVersion, AppState: v.AppState, App: v.App,
		ToolCount: len(v.Permissions.Tools), Editable: v.Editable,
	}
}

// connectionsNeedingAction 列出账号要本人处理的插件：没连、将到期、失效。
func connectionsNeedingAction(items []wire.PluginView) []string {
	out := []string{}
	for _, item := range items {
		if c := item.Connection; c != nil && (c.Status == "not_connected" || c.Status == "expiring" || c.Status == "expired") {
			out = append(out, item.InstallID)
		}
	}
	return out
}

func (a *App) setPluginConnectionTool(ctx context.Context, who mcpCaller, raw json.RawMessage) (any, error) {
	var in pluginConnectionInput
	if decodeActionArguments(raw, &in) != nil || in.InstallID == "" || strings.TrimSpace(in.Reason) == "" {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "reason"}
	}
	install, service, manifest, err := a.getAddon(ctx, who.member, in.InstallID, false)
	if err != nil {
		return nil, err
	}
	if _, ok := manifest.ConnectSite(); !ok {
		return nil, mcpFailure("connect_method_unavailable", "installId")
	}
	switch in.Action {
	case connectActionConnect:
		return a.requestConnection(ctx, who, install, service, manifest, in)
	case connectActionCancel:
		return a.cancelConnectionRequest(ctx, who, install, service, manifest)
	case connectActionDisconnect:
		return a.requestDisconnect(ctx, who, install, service, in)
	}
	return nil, addonProblem{Code: "mcp_input_invalid", Field: "action"}
}

// connectionReply 是这个工具的返回：账号此刻的状态与下一步。
func (a *App) connectionReply(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, manifest *addon.Manifest, status, next string) gin.H {
	connection := a.pluginConnection(ctx, who.member, install, service, manifest)
	connection.FlowID = ""
	return gin.H{"status": status, "connection": connection, "next": agenttext.T(a.callerLocale(who), next, nil)}
}

func (a *App) requestConnection(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, manifest *addon.Manifest, in pluginConnectionInput) (any, error) {
	binding, err := a.mcpReadBinding(ctx, service.ID, who.member)
	if err != nil {
		return nil, err
	}
	status := connectionStatus(install, manifest, service, binding, mcpNow())
	if status == "revoked" {
		return nil, mcpFailure("mcp_access_revoked", "")
	}
	if status == "connected" && (in.CredentialID == "" || in.CredentialID == binding.ItemID) {
		return a.connectionReply(ctx, who, install, service, manifest, "connected", "connect.next.connected"), nil
	}
	if err := connectMethodsUsable(a.addonView(ctx, who.member, install, service, manifest), in.MethodID); err != nil {
		return nil, err
	}
	var suggestion *wire.OpsCredentialRef
	if in.CredentialID != "" {
		method, ok := manifest.SecretMethod(in.MethodID)
		if !ok {
			return nil, mcpFailure("connect_method_unavailable", "methodId")
		}
		builtIn := a.mcpCredentialVault() == nil
		// 官方插件直接用上本人存的那一把；第三方插件、以及要换掉还能用的那一份时，由本人在预选好的卡上点一下。
		if builtIn && install.Source == connectSourceOfficial && status != "connected" && status != "expiring" {
			if err := a.connectSecret(ctx, who.member, service, connectInput{MethodID: method.ID, ItemID: in.CredentialID}); err != nil {
				return nil, err
			}
			return a.connectionReply(ctx, who, install, service, manifest, "connected", "connect.next.connected"), nil
		}
		if suggestion, err = a.connectSuggestion(ctx, who.member, install, manifest, method, in.CredentialID); err != nil {
			return nil, err
		}
	}
	card, err := a.openPluginConnectCard(ctx, who, install, service, suggestion, in.MethodID)
	if err != nil {
		return nil, err
	}
	next := "connect.next.wait"
	if who.session == "" || who.asker != "" {
		next = "connect.next.check"
	}
	reply := a.connectionReply(ctx, who, install, service, manifest, "needs_user", next)
	reply["connectCard"] = card
	return reply, nil
}

// connectMethodsUsable 把这会儿走不通的情形按结局码回掉，免得出一张本人也办不了的卡。
func connectMethodsUsable(view wire.PluginView, methodID string) error {
	code := ""
	for _, method := range view.Permissions.Connect {
		if methodID != "" && method.ID != methodID {
			continue
		}
		switch {
		case method.Unavailable != "":
			code = method.Unavailable
		case method.App != nil && !method.App.Ready && !method.App.CanManage:
			code = "connect_app_required"
		default:
			return nil
		}
	}
	if code == "" {
		code = "connect_method_unavailable"
	}
	return mcpFailure(code, "methodId")
}

// connectSuggestion 核对智能体点名的那一把：要是本人的、且这个插件用得上。
func (a *App) connectSuggestion(ctx context.Context, member string, install addonInstall, manifest *addon.Manifest, method addon.ConnectMethod, id string) (*wire.OpsCredentialRef, error) {
	if a.mcpCredentialVault() != nil {
		return a.checkOpsCredentialSuggestion(ctx, member, manifest, method.ID, "", id)
	}
	row, err := a.mcp.store.getVaultItem(ctx, "member", member, id)
	if err != nil || !secretFits(row, vaultType(manifest, method).Key, fieldKeys(method.Fields)) {
		return nil, mcpFailure("vault_item_not_found", "credentialId")
	}
	return &wire.OpsCredentialRef{ID: row.ID, Name: row.Name, Fit: "matched"}, nil
}

// savedKeySuggestion 在插件的填密钥方式里找用得上这一把的那种；一种都对不上就当查不到。
func (a *App) savedKeySuggestion(ctx context.Context, member string, manifest *addon.Manifest, methodID, id string) (*wire.OpsCredentialRef, error) {
	row, err := a.mcp.store.getVaultItem(ctx, "member", member, id)
	if err == nil && slices.ContainsFunc(manifest.SecretMethods(), func(m addon.ConnectMethod) bool {
		return (methodID == "" || m.ID == methodID) && secretFits(row, vaultType(manifest, m).Key, fieldKeys(m.Fields))
	}) {
		return &wire.OpsCredentialRef{ID: row.ID, Name: row.Name, Fit: "matched"}, nil
	}
	return nil, mcpFailure("vault_item_not_found", "credentialId")
}

// cancelConnectionRequest 只撤这位调用方自己发起的卡，以及本人照着卡开始的授权。
func (a *App) cancelConnectionRequest(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, manifest *addon.Manifest) (any, error) {
	cards, err := a.decisions.ListDecisions(ctx, who.member, true, 200)
	if err != nil {
		return nil, err
	}
	var mine []string
	others := false
	for _, card := range cards {
		var view connectCardContext
		if !isOpsDecision(card.ID) || !card.pending() || json.Unmarshal([]byte(card.Context), &view) != nil ||
			view.Kind != "connect" || view.ServiceID != service.ID {
			continue
		}
		if card.SessionID == who.session && card.AskerCredential == who.asker {
			mine = append(mine, card.ID)
		} else {
			others = true
		}
	}
	if len(mine) == 0 && others {
		return nil, mcpFailure("ops_not_requester", "")
	}
	for _, id := range mine {
		if _, _, err := a.finishDecision(ctx, who.member, id, decisionWithdrawn, "", decisionByAsker, "mcp"); err != nil {
			return nil, err
		}
	}
	if len(mine) > 0 {
		flow, err := a.mcp.store.memberFlow(ctx, service.ID, who.member)
		if err == nil && flow.open() && flow.ExpiresAt > mcpNow() {
			if err := a.cancelConnection(ctx, service, who.member, flow.ID); err != nil {
				return nil, err
			}
		}
	}
	return a.connectionReply(ctx, who, install, service, manifest, connectAnswerCanceled, "connect.next.canceled"), nil
}

// requestDisconnect 断开本人的账号，确认方式与卸载一样。
func (a *App) requestDisconnect(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, in pluginConnectionInput) (any, error) {
	change := addonChangeInput{InstallID: install.ID, Reason: in.Reason}
	frozen := addonFrozenChange{Change: &change, UpdatedAt: install.UpdatedAtMS}
	if who.attended && who.via == "" && install.Scope == "user" {
		return a.applyDisconnect(ctx, who.member, install.ID, a.callerLocale(who))
	}
	// 断开的是发起人自己的账号，卡归本人确认，不走团队审批的来源。
	if who.via == "" {
		who.via = "session"
	}
	call, ids, err := a.openAddonDecision(ctx, who, service, addonDisconnectOp, in.Reason, in.IdempotencyKey, frozen)
	if err != nil {
		return nil, err
	}
	var stored opsStoredPreview
	_ = json.Unmarshal(call.Preview, &stored)
	return wire.PluginInstallResult{Status: "needs_confirmation", CallID: call.ID, DecisionIDs: ids, Preview: &stored.OpsPreview}, nil
}

func (a *App) applyDisconnect(ctx context.Context, actor, installID string, loc agenttext.Locale) (any, error) {
	_, service, _, err := a.getAddon(ctx, actor, installID, false)
	if err != nil {
		return nil, err
	}
	revoked, err := a.disconnect(ctx, service.ID, actor)
	if err != nil {
		return nil, err
	}
	a.auditConnect("mcp.binding.delete", actor, service.ID, map[string]any{"remoteRevoked": revoked})
	return gin.H{"status": "not_connected", "remoteRevoked": revoked, "next": agenttext.T(loc, "connect.next.disconnected", nil)}, nil
}

// vaultCredentialRow 是智能体看得到的一把保险箱条目：没有任何值。
type vaultCredentialRow struct {
	CredentialID string   `json:"credentialId"`
	Name         string   `json:"name"`
	Site         string   `json:"site"`
	Type         string   `json:"type"`
	UsedBy       []string `json:"usedBy"`
	ExpiresAt    string   `json:"expiresAt,omitempty"`
	Status       string   `json:"status"`
	Selectable   bool     `json:"selectable"`
}

// listVaultCredentials 是没装密钥保管应用时的 kite_list_ops_credentials：列本人的保险箱。
func (a *App) listVaultCredentials(ctx context.Context, who mcpCaller, plugin, cursor string) (any, error) {
	var methods []addon.ConnectMethod
	var manifest *addon.Manifest
	if plugin != "" {
		var err error
		if manifest, err = a.pluginManifestNamed(ctx, who.member, plugin); err != nil {
			return nil, err
		}
		if methods = manifest.SecretMethods(); len(methods) == 0 {
			return nil, mcpFailure("ops_credentials_unsupported", "plugin")
		}
	}
	page, err := a.vaultPage(ctx, who.member, cursor, "", "")
	if err != nil {
		return nil, err
	}
	rows, err := a.mcp.store.memberVaultItems(ctx, who.member)
	if err != nil {
		return nil, err
	}
	stored := make(map[string]vaultRow, len(rows))
	for _, row := range rows {
		stored[row.ID] = row
	}
	loc := a.callerLocale(who)
	items := make([]vaultCredentialRow, 0, len(page.Items))
	for _, item := range page.Items {
		out := vaultCredentialRow{CredentialID: item.ID, Name: item.Name, Site: localText(loc, item.Site), Type: localText(loc, item.Type),
			UsedBy: []string{}, ExpiresAt: item.ExpiresAt, Status: item.Status}
		if item.ID == agentKeyItemID {
			out.Name = out.Type
		}
		for _, use := range item.UsedBy {
			out.UsedBy = append(out.UsedBy, use.Name)
		}
		if row, ok := stored[item.ID]; ok && item.Status != "expired" {
			out.Selectable = plugin == "" || slices.ContainsFunc(methods, func(m addon.ConnectMethod) bool {
				return secretFits(row, vaultType(manifest, m).Key, fieldKeys(m.Fields))
			})
		}
		items = append(items, out)
	}
	out := gin.H{"items": items, "total": page.Total}
	if plugin != "" {
		out["plugin"] = plugin
	}
	if page.Next != "" {
		out["nextCursor"] = page.Next
	}
	return out, nil
}

// pluginManifestNamed 认已安装插件的编号或名字，认不到再查插件目录。
func (a *App) pluginManifestNamed(ctx context.Context, member, ref string) (*addon.Manifest, error) {
	installed, err := a.listAddons(ctx, member, "", "", "package", false)
	if err != nil {
		return nil, err
	}
	for _, item := range installed {
		if item.InstallID == ref || item.Name == ref {
			_, _, manifest, err := a.getAddon(ctx, member, item.InstallID, false)
			return manifest, err
		}
	}
	candidate, err := a.readAddonDetail(ctx, addonInstallInput{Name: ref})
	if err != nil {
		return nil, err
	}
	return candidate.Manifest, nil
}

func localText(loc agenttext.Locale, text wire.LocalText) string {
	if loc == agenttext.ZH && text.ZH != "" || text.EN == "" {
		return text.ZH
	}
	return text.EN
}
