package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const (
	vaultPageSize = 20
	// Ids of rows that are not items of the built-in vault.
	pluginSecretPrefix = "ps_"
	agentKeyItemID     = "agent_key"
)

// vaultHolder is one connection a member has to a plugin.
type vaultHolder struct {
	target  connectTarget
	binding mcpBinding
	locale  agenttext.Locale // the member's, for the plugin's name
}

func (h vaultHolder) use() wire.VaultUse {
	return wire.VaultUse{InstallID: h.target.install.ID, Name: addOnLabelFor(h.target.manifest.DisplayName, h.locale)}
}

// consentedHere reports whether a new value may be sent to this connection's
// recipient to be checked.
func (h vaultHolder) consentedHere() bool {
	return h.binding.Stored == "authorized" && h.target.method.ID != "" &&
		consented(h.binding.Recipient, recipientOf(h.target.install, h.target.manifest, h.target.method))
}

// replaceable reports whether an old-column key can take a new value here. A
// refused key is exactly the one that needs replacing, so only the recipient and
// the method decide.
func (h vaultHolder) replaceable() bool {
	return (h.binding.Stored == "authorized" || h.binding.Stored == "expired") && h.target.method.ID != "" &&
		consented(h.binding.Recipient, recipientOf(h.target.install, h.target.manifest, h.target.method))
}

// vaultHolders lists the member's connections to plugins. Self-hosted services
// keep their own credentials and are not part of the vault.
func (a *App) vaultHolders(ctx context.Context, member string) ([]vaultHolder, error) {
	bindings, err := a.mcp.store.memberBindings(ctx, member)
	if err != nil {
		return nil, err
	}
	var out []vaultHolder
	locale := a.accountAgentLocaleCtx(ctx, member)
	for _, binding := range bindings {
		service, err := a.mcp.store.getService(ctx, binding.ServiceID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && service.AddonInstallID == "" {
			continue
		}
		if err != nil {
			return nil, err
		}
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil {
			return nil, err
		}
		manifest, err := install.manifest()
		if err != nil {
			return nil, err
		}
		method, _ := bindingMethod(manifest, binding.MethodID)
		out = append(out, vaultHolder{binding: binding, locale: locale,
			target: connectTarget{actor: member, install: install, service: service, manifest: manifest, method: method}})
	}
	return out, nil
}

func holdersOf(holders []vaultHolder, item string) []vaultHolder {
	var out []vaultHolder
	for _, h := range holders {
		if h.binding.ItemID == item {
			out = append(out, h)
		}
	}
	return out
}

func vaultUses(holders []vaultHolder) []wire.VaultUse {
	out := make([]wire.VaultUse, 0, len(holders))
	for _, h := range holders {
		out = append(out, h.use())
	}
	return out
}

// replacementChecker picks the connection a new value is tried on, official
// plugins first. Only recipients already agreed to ever receive it.
func (a *App) replacementChecker(ctx context.Context, using []vaultHolder) *connectTarget {
	var chosen *connectTarget
	for _, h := range using {
		if !h.consentedHere() || !a.connectCheckable(ctx, h.target) {
			continue
		}
		if chosen == nil || chosen.install.Source != "official" && h.target.install.Source == "official" {
			chosen = &h.target
		}
	}
	return chosen
}

func (a *App) secretView(ctx context.Context, row vaultRow, holders []vaultHolder) wire.VaultItem {
	var labels vaultLabels
	_ = json.Unmarshal(row.Labels, &labels)
	using := holdersOf(holders, row.ID)
	item := wire.VaultItem{ID: row.ID, Name: row.Name, Kind: "secret", Site: labels.Site, Type: labels.Type,
		ExpiresAt: rfc3339Milli(row.ExpiresAt.Int64), UsedBy: vaultUses(using), Generation: row.Generation,
		Fields: labels.Fields, Actions: []string{"replace", "delete"}}
	rejected := slices.ContainsFunc(using, func(h vaultHolder) bool {
		return h.binding.Rejected.Valid && h.binding.Rejected.Int64 == row.Generation
	})
	item.Status = vaultStatus(row.ExpiresAt.Int64, row.CreatedAt, rejected)
	if row.Kind == "grant" {
		item.Kind, item.Actions, item.Fields = "login", []string{"reconnect", "disconnect"}, nil
		if slices.ContainsFunc(using, func(h vaultHolder) bool { return h.binding.Stored == "expired" }) {
			item.Status = "expired"
		}
		return item
	}
	item.Checked = a.replacementChecker(ctx, using) != nil
	return item
}

func vaultStatus(deadline, since int64, rejected bool) string {
	now := mcpNow()
	switch {
	case deadline != 0 && deadline <= now:
		return "expired"
	case rejected:
		return "rejected"
	case connectExpiring(deadline, since, now):
		return "expiring"
	}
	return "ok"
}

// pluginSecretView shows a key still held in the connection's old column
// (compat: T-27). Only that plugin uses it until it is replaced.
func (a *App) pluginSecretView(ctx context.Context, h vaultHolder) wire.VaultItem {
	site, _ := h.target.manifest.ConnectSite()
	item := wire.VaultItem{ID: pluginSecretPrefix + h.target.service.ID, Kind: "plugin_secret", Name: h.use().Name,
		Site: wire.LocalText(site.Name), Type: methodLabel(h.target.method), UsedBy: []wire.VaultUse{h.use()},
		Fields: wireFields(h.target.method.Fields), Actions: []string{"replace", "delete"},
		ExpiresAt: rfc3339Milli(connectionDeadline(h.target.service, h.binding)), Generation: h.binding.UpdatedAt,
		Status:  vaultStatus(connectionDeadline(h.target.service, h.binding), h.binding.ConnectedAt, h.binding.Stored == "expired"),
		Checked: h.replaceable() && a.connectCheckable(ctx, h.target)}
	return item
}

// agentKeyView lists the built-in agent key; replacing and stopping it use its
// existing interfaces.
func (a *App) agentKeyView(ctx context.Context, member string) (*wire.VaultItem, error) {
	vault := a.personalVault()
	if vault == nil {
		return nil, nil
	}
	state, err := vault.State(ctx, member)
	if err != nil || state.KeyVersion == nil {
		return nil, err
	}
	name := catalogText("connect.agent_key")
	return &wire.VaultItem{ID: agentKeyItemID, Kind: "agent_key", Name: name.ZH, Type: name, Status: "ok",
		UsedBy: []wire.VaultUse{}, Actions: []string{"replace", "stop"}, Generation: int64(state.KeyVersion.VaultVersion)}, nil
}

func (a *App) vaultItemList(ctx context.Context, member string) ([]wire.VaultItem, error) {
	holders, err := a.vaultHolders(ctx, member)
	if err != nil {
		return nil, err
	}
	rows, err := a.mcp.store.memberVaultItems(ctx, member)
	if err != nil {
		return nil, err
	}
	items := make([]wire.VaultItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, a.secretView(ctx, row, holders))
	}
	for _, h := range holders {
		if len(h.binding.SecretCT) != 0 && h.target.method.ID != "" {
			items = append(items, a.pluginSecretView(ctx, h))
		}
	}
	key, err := a.agentKeyView(ctx, member)
	if key != nil {
		items = append(items, *key)
	}
	// What needs attention comes first.
	slices.SortStableFunc(items, func(x, y wire.VaultItem) int {
		if fine, other := x.Status == "ok", y.Status == "ok"; fine != other {
			if fine {
				return 1
			}
			return -1
		}
		return strings.Compare(x.Name+"\x00"+x.ID, y.Name+"\x00"+y.ID)
	})
	return items, err
}

// vaultTypes lists what can be stored: the secret methods of the plugins the
// member can see.
func (a *App) vaultTypes(ctx context.Context, member string) ([]wire.VaultType, error) {
	effective, err := a.resolveMCP(ctx, member)
	if err != nil {
		return nil, err
	}
	out := make([]wire.VaultType, 0)
	seen := make(map[string]bool)
	for _, service := range effective.services {
		if service.AddonInstallID == "" {
			continue
		}
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil {
			return nil, err
		}
		manifest, err := install.manifest()
		if err != nil {
			return nil, err
		}
		for _, method := range manifest.SecretMethods() {
			kind := vaultType(manifest, method)
			if id := kind.Key + "|" + strings.Join(fieldKeys(method.Fields), ","); !seen[id] {
				seen[id] = true
				out = append(out, kind)
			}
		}
	}
	slices.SortStableFunc(out, func(x, y wire.VaultType) int { return strings.Compare(x.Key, y.Key) })
	return out, nil
}

// selectableItems narrows the list to the secrets that fit a plugin's method.
func (a *App) selectableItems(ctx context.Context, actor, installID, methodID string, items []wire.VaultItem) ([]wire.VaultItem, error) {
	_, _, manifest, err := a.getAddon(ctx, actor, installID, false)
	if err != nil {
		return nil, err
	}
	method, ok := manifest.SecretMethod(methodID)
	if !ok {
		return nil, mcpFailure("mcp_input_invalid", "method")
	}
	typeKey := vaultType(manifest, method).Key
	rows, err := a.mcp.store.memberVaultItems(ctx, actor)
	if err != nil {
		return nil, err
	}
	fits := make(map[string]bool)
	for _, row := range rows {
		fits[row.ID] = secretFits(row, typeKey, fieldKeys(method.Fields))
	}
	return slices.DeleteFunc(items, func(item wire.VaultItem) bool { return !fits[item.ID] }), nil
}

func (a *App) vaultPage(ctx context.Context, actor, cursor, plugin, method string) (wire.VaultPage, error) {
	var page wire.VaultPage
	offset := 0
	if cursor != "" {
		var err error
		if offset, err = strconv.Atoi(cursor); err != nil || offset < 0 {
			return page, mcpFailure("mcp_input_invalid", "cursor")
		}
	}
	items, err := a.vaultItemList(ctx, actor)
	if err != nil {
		return page, err
	}
	if plugin != "" || method != "" {
		if items, err = a.selectableItems(ctx, actor, plugin, method, items); err != nil {
			return page, err
		}
	}
	if page.Types, err = a.vaultTypes(ctx, actor); err != nil {
		return page, err
	}
	page.Total = len(items)
	for _, item := range items {
		if item.Status != "ok" {
			page.NeedCount++
		}
	}
	start := min(offset, len(items))
	end := min(start+vaultPageSize, len(items))
	page.Items = items[start:end]
	if end < len(items) {
		page.Next = strconv.Itoa(end)
	}
	return page, nil
}

// vaultActor admits a signed-in member to the built-in vault.
func (a *App) vaultActor(c *gin.Context, write bool) (string, bool) {
	actor, ok := a.mcpWebActor(c, write)
	if ok && a.mcpCredentialVault() != nil {
		writeMCPError(c, mcpFailure("vault_managed_elsewhere", ""))
		return "", false
	}
	return actor, ok
}

func writeVaultReply(c *gin.Context, status int, value any, err error) {
	if err != nil {
		writeMCPError(c, err)
		return
	}
	if value == nil {
		c.Status(status)
		return
	}
	c.JSON(status, value)
}

func (a *App) getVaultItems(c *gin.Context) {
	actor, ok := a.vaultActor(c, false)
	if !ok {
		return
	}
	page, err := a.vaultPage(c.Request.Context(), actor, c.Query("cursor"), c.Query("plugin"), c.Query("method"))
	// 内置的智能体密钥没有本人起的名字，按界面语言叫它。
	for i := range page.Items {
		if page.Items[i].ID == agentKeyItemID && acceptsEnglish(c) && page.Items[i].Type.EN != "" {
			page.Items[i].Name = page.Items[i].Type.EN
		}
	}
	writeVaultReply(c, 200, page, err)
}

type vaultItemInput struct {
	TypeKey    string            `json:"typeKey"`
	Name       string            `json:"name"`
	Fields     map[string]string `json:"fields"`
	ExpiresOn  string            `json:"expiresOn,omitempty"`
	Generation int64             `json:"generation,omitempty"`
}

func (a *App) postVaultItem(c *gin.Context) {
	actor, ok := a.vaultActor(c, true)
	if !ok {
		return
	}
	var in vaultItemInput
	if decodeStrictJSONBody(c, 80<<10, &in) != nil || in.Generation != 0 {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	item, err := a.createVaultItem(c.Request.Context(), actor, in)
	writeVaultReply(c, 200, item, err)
}

// createVaultItem stores a secret without trying it: nothing has been chosen to
// receive it yet.
func (a *App) createVaultItem(ctx context.Context, actor string, in vaultItemInput) (wire.VaultItem, error) {
	var item wire.VaultItem
	types, err := a.vaultTypes(ctx, actor)
	if err != nil {
		return item, err
	}
	i := slices.IndexFunc(types, func(kind wire.VaultType) bool {
		return kind.Key == in.TypeKey && slices.EqualFunc(kind.Fields, sortedByKeys(kind.Fields, in.Fields), func(x, y wire.OpsCredField) bool { return x.Key == y.Key })
	})
	if i < 0 {
		return item, mcpFailure("mcp_input_invalid", "typeKey")
	}
	keys := make([]string, 0, len(in.Fields))
	for key := range in.Fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	values := make(map[string][]byte, len(in.Fields))
	for key, value := range in.Fields {
		values[key] = []byte(value)
	}
	err = a.validateNotifyVaultFields(ctx, actor, types[i].Key, keys, values)
	clearFields(values)
	if err != nil {
		return item, err
	}
	staged, fields, err := a.stageSecret(ctx, actor, types[i], connectInput{Name: in.Name, Fields: in.Fields, ExpiresOn: in.ExpiresOn})
	if err != nil {
		return item, err
	}
	clearFields(fields)
	if err := a.mcp.store.transaction(ctx, staged.Commit); err != nil {
		return item, err
	}
	a.auditConnect(AuditMCPVaultItemSet, actor, staged.Ref, map[string]any{"op": "create", "connections": 0})
	row, err := a.mcp.store.getVaultItem(ctx, "member", actor, staged.Ref)
	if err != nil {
		return item, err
	}
	return a.secretView(ctx, row, nil), nil
}

// sortedByKeys keeps the declared fields that were filled in, so a type whose
// field set differs from the input does not match.
func sortedByKeys(declared []wire.OpsCredField, values map[string]string) []wire.OpsCredField {
	if len(declared) != len(values) {
		return nil
	}
	out := make([]wire.OpsCredField, 0, len(declared))
	for _, field := range declared {
		if _, ok := values[field.Key]; ok {
			out = append(out, field)
		}
	}
	return out
}

func (a *App) putVaultItemValue(c *gin.Context) {
	actor, ok := a.vaultActor(c, true)
	if !ok {
		return
	}
	var in vaultItemInput
	if decodeStrictJSONBody(c, 80<<10, &in) != nil || in.TypeKey != "" || in.Name != "" {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	ctx, id := c.Request.Context(), c.Param("id")
	var item wire.VaultItem
	var err error
	switch {
	case id == agentKeyItemID:
		err = mcpFailure("mcp_input_invalid", "id")
	case strings.HasPrefix(id, pluginSecretPrefix):
		item, err = a.replacePluginSecret(ctx, actor, id, in)
	default:
		item, err = a.replaceVaultItem(ctx, actor, id, in)
	}
	writeVaultReply(c, 200, item, err)
}

func (a *App) pluginSecretHolder(ctx context.Context, actor, id string) (vaultHolder, error) {
	holders, err := a.vaultHolders(ctx, actor)
	if err != nil {
		return vaultHolder{}, err
	}
	for _, h := range holders {
		if len(h.binding.SecretCT) != 0 && pluginSecretPrefix+h.target.service.ID == id {
			return h, nil
		}
	}
	return vaultHolder{}, mcpFailure("vault_item_not_found", "")
}

// replacePluginSecret turns an old-column key into a vault item, which other
// plugins can then select.
func (a *App) replacePluginSecret(ctx context.Context, actor, id string, in vaultItemInput) (wire.VaultItem, error) {
	var item wire.VaultItem
	h, err := a.pluginSecretHolder(ctx, actor, id)
	if err != nil {
		return item, err
	}
	if h.binding.UpdatedAt != in.Generation {
		return item, mcpFailure("conflict", "generation")
	}
	// A new value only goes where the member already agreed to send one. This
	// page shows no recipients, so agreeing again happens on the plugin's page.
	if !h.replaceable() {
		return item, mcpFailure("mcp_binding_expired", "")
	}
	err = a.connectSecret(ctx, actor, h.target.service, connectInput{MethodID: h.target.method.ID, Fields: in.Fields, ExpiresOn: in.ExpiresOn, autoName: true})
	if err != nil {
		return item, err
	}
	binding, err := a.mcpReadBinding(ctx, h.target.service.ID, actor)
	if err != nil {
		return item, err
	}
	row, err := a.mcp.store.getVaultItem(ctx, "member", actor, binding.ItemID)
	if err != nil {
		return item, err
	}
	holders, err := a.vaultHolders(ctx, actor)
	return a.secretView(ctx, row, holders), err
}

// replaceVaultItem changes a secret's value once; every plugin using it reads
// the new one on its next call. No connection row changes hands.
func (a *App) replaceVaultItem(ctx context.Context, actor, id string, in vaultItemInput) (wire.VaultItem, error) {
	var item wire.VaultItem
	row, err := a.mcp.store.getVaultItem(ctx, "member", actor, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && row.Kind != "secret" {
		return item, mcpFailure("vault_item_not_found", "")
	}
	if err != nil {
		return item, err
	}
	if row.Generation != in.Generation {
		return item, mcpFailure("conflict", "generation")
	}
	var labels vaultLabels
	if err := json.Unmarshal(row.Labels, &labels); err != nil {
		return item, err
	}
	fields, expires, err := secretValues(labels, in.Fields, in.ExpiresOn)
	if err != nil {
		return item, err
	}
	defer clearFields(fields)
	if containsValue(row.Name, fields) {
		return item, mcpFailure("mcp_input_invalid", "fields")
	}
	holders, err := a.vaultHolders(ctx, actor)
	if err != nil {
		return item, err
	}
	using := holdersOf(holders, id)
	for _, h := range using {
		if h.target.manifest != nil && h.target.manifest.Notify != nil {
			if err := validateNotifySecretFields(h.target.manifest, fields); err != nil {
				return item, err
			}
		}
	}
	if len(using) == 0 {
		if err := a.validateNotifyVaultFields(ctx, actor, row.TypeKey, labels.keys(), fields); err != nil {
			return item, err
		}
	}
	account := ""
	if target := a.replacementChecker(ctx, using); target != nil {
		credential, err := fieldCredential(fields, target.method.ID)
		if err != nil {
			return item, err
		}
		defer credential.Ops.Close()
		if account, err = a.checkConnectSecret(ctx, *target, credential); err != nil {
			return item, err
		}
	}
	staged, err := a.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: actor}, vaultMaterial{Fields: fields, ExpiresAt: expires,
		Item: &vaultItemMeta{ID: id, Name: row.Name, TypeKey: row.TypeKey, Labels: labels}}, row.Generation)
	if err != nil {
		return item, err
	}
	if err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		// Bindings before the item, the order every writer takes them in.
		if err := setItemAccount(ctx, tx, actor, id, account); err != nil {
			return err
		}
		return staged.Commit(tx)
	}); err != nil {
		return item, err
	}
	a.dropHolderSessions(ctx, actor, using)
	a.auditConnect(AuditMCPVaultItemSet, actor, id, map[string]any{"op": "replace", "connections": len(using)})
	if row, err = a.mcp.store.getVaultItem(ctx, "member", actor, id); err != nil {
		return item, err
	}
	holders, err = a.vaultHolders(ctx, actor)
	return a.secretView(ctx, row, holders), err
}

func (a *App) dropHolderSessions(ctx context.Context, actor string, holders []vaultHolder) {
	for _, h := range holders {
		a.mcp.upstream.dropSession(h.target.service.ID, actor)
		a.settleConnectCards(ctx, actor, "", h.target.service.ID)
	}
	a.notifyMCPChanged(ctx, []string{actor})
}

func (a *App) deleteVaultItemRoute(c *gin.Context) {
	actor, ok := a.vaultActor(c, true)
	if !ok {
		return
	}
	uses, err := strconv.Atoi(c.Query("uses"))
	if err != nil || uses < 0 {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "uses"))
		return
	}
	writeVaultReply(c, 204, nil, a.removeVaultItem(c.Request.Context(), actor, c.Param("id"), uses))
}

// removeVaultItem deletes a secret after the member saw how many plugins use
// it. Their connections then refer to nothing, which is not connected.
func (a *App) removeVaultItem(ctx context.Context, actor, id string, uses int) error {
	if id == agentKeyItemID {
		return mcpFailure("mcp_input_invalid", "id")
	}
	if strings.HasPrefix(id, pluginSecretPrefix) {
		h, err := a.pluginSecretHolder(ctx, actor, id)
		if err != nil {
			return err
		}
		if uses != 1 {
			return mcpError{code: "vault_item_in_use", usedBy: []wire.VaultUse{h.use()}}
		}
		return a.disconnectMCP(ctx, h.target.service.ID, actor)
	}
	row, err := a.mcp.store.getVaultItem(ctx, "member", actor, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && row.Kind != "secret" {
		return mcpFailure("vault_item_not_found", "")
	}
	if err != nil {
		return err
	}
	holders, err := a.vaultHolders(ctx, actor)
	if err != nil {
		return err
	}
	using := holdersOf(holders, id)
	if err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		bound, err := a.mcp.store.lockItemBindings(ctx, tx, actor, id)
		if err != nil {
			return err
		}
		if bound != uses {
			return mcpError{code: "vault_item_in_use", usedBy: vaultUses(using)}
		}
		return deleteMemberItem(ctx, tx, actor, id)
	}); err != nil {
		return err
	}
	a.dropHolderSessions(ctx, actor, using)
	a.auditConnect(AuditMCPVaultItemDelete, actor, id, map[string]any{"connections": len(using)})
	return nil
}
