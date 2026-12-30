package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

type notifyPatchReplayEntry struct {
	fingerprint string
	view        wire.NotifyChannelView
	at          time.Time
	pending     bool
	done        chan struct{}
}

func notifyPatchFingerprint(installID string, enabled bool, events []string) string {
	sorted := append([]string{}, events...)
	sortStrings(sorted)
	raw, _ := json.Marshal(struct {
		InstallID string   `json:"installId"`
		Enabled   bool     `json:"enabled"`
		Events    []string `json:"events"`
	}{installID, enabled, sorted})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// notifyPatchClaim atomically reserves an idempotency key before any write.
// A concurrent request with the same key waits for the holder; a different
// fingerprint is rejected.
func (a *App) notifyPatchClaim(key, fingerprint string) (wire.NotifyChannelView, bool, bool, <-chan struct{}, bool) {
	a.notifyPatchMu.Lock()
	defer a.notifyPatchMu.Unlock()
	if a.notifyPatchReplay == nil {
		a.notifyPatchReplay = map[string]notifyPatchReplayEntry{}
	}
	now := time.Now()
	for id, entry := range a.notifyPatchReplay {
		if !entry.pending && now.Sub(entry.at) > 10*time.Minute {
			delete(a.notifyPatchReplay, id)
		}
	}
	if entry, ok := a.notifyPatchReplay[key]; ok {
		if entry.fingerprint != fingerprint {
			return wire.NotifyChannelView{}, false, true, nil, false
		}
		if entry.pending {
			return wire.NotifyChannelView{}, false, false, entry.done, false
		}
		return entry.view, true, false, nil, false
	}
	if len(a.notifyPatchReplay) >= 1024 {
		var oldestKey string
		var oldest time.Time
		for id, candidate := range a.notifyPatchReplay {
			if candidate.pending {
				continue
			}
			if oldestKey == "" || candidate.at.Before(oldest) {
				oldestKey, oldest = id, candidate.at
			}
		}
		if oldestKey == "" {
			return wire.NotifyChannelView{}, false, true, nil, false
		}
		delete(a.notifyPatchReplay, oldestKey)
	}
	done := make(chan struct{})
	a.notifyPatchReplay[key] = notifyPatchReplayEntry{fingerprint: fingerprint, at: now, pending: true, done: done}
	return wire.NotifyChannelView{}, false, false, nil, true
}

func (a *App) notifyPatchFinish(key string, view wire.NotifyChannelView, err error) {
	a.notifyPatchMu.Lock()
	defer a.notifyPatchMu.Unlock()
	entry, ok := a.notifyPatchReplay[key]
	if !ok || !entry.pending {
		return
	}
	if err != nil {
		delete(a.notifyPatchReplay, key)
		close(entry.done)
		return
	}
	entry.pending = false
	entry.view = view
	entry.at = time.Now()
	a.notifyPatchReplay[key] = entry
	close(entry.done)
}

func (a *App) registerNotifyChannelRoutes(web *gin.RouterGroup) {
	web.GET("/notify/channels", a.httpListNotifyChannels)
	web.PATCH("/notify/channels/:installId", a.httpPatchNotifyChannel)
	web.POST("/notify/channels/:installId/test", a.httpTestNotifyChannel)
	web.POST("/notify/channels/confirm-duplicates", a.httpConfirmNotifyDuplicates)
	web.POST("/notify/channels/duplicates/confirm", a.httpConfirmNotifyDuplicates)
}

func writeNotifyChannelError(c *gin.Context, err error) {
	status, body := notifyChannelErrorStatus(err)
	c.JSON(status, body)
}

func notifyChannelErrorStatus(err error) (int, gin.H) {
	code := ""
	field := ""
	var problem addonProblem
	var failure mcpError
	switch {
	case errors.As(err, &problem):
		code, field = problem.Code, problem.Field
	case errors.As(err, &failure):
		code, field = failure.code, failure.field
	default:
		code = "notify_unavailable"
	}
	body := gin.H{"code": code}
	if field != "" {
		body["field"] = field
	}
	switch code {
	case "not_found", "mcp_service_not_found":
		return http.StatusNotFound, body
	case "mcp_input_invalid":
		return http.StatusBadRequest, body
	case "channel_not_connected", "mcp_binding_required", "mcp_binding_expired", "mcp_access_revoked", "mcp_credential_gone":
		if code != "channel_not_connected" {
			body["code"] = "channel_not_connected"
		}
		return http.StatusConflict, body
	case "notify_paused":
		return http.StatusServiceUnavailable, body
	case "rate_limited", "mcp_rate_limited":
		body["code"] = "rate_limited"
		return http.StatusTooManyRequests, body
	default:
		return http.StatusInternalServerError, body
	}
}

func validNotifyEventFor(manifest *addon.Manifest, raw string) (notify.OutboundEvent, bool) {
	ev := notify.OutboundEvent(strings.TrimSpace(raw))
	if !ev.Valid() || manifest == nil || manifest.Notify == nil {
		return "", false
	}
	for _, support := range manifest.Notify.Events {
		if support == string(ev) {
			return ev, true
		}
	}
	return "", false
}

func (a *App) addonCatalogHasNotify() bool {
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return false
	}
	for _, release := range index.Plugins {
		if len(release.NotifyEvents) > 0 {
			return true
		}
	}
	return false
}

func (a *App) notifyChannelInstall(ctx context.Context, owner, installID string) (addonInstall, *addon.Manifest, mcpService, error) {
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil {
		return install, nil, mcpService{}, addonProblem{Code: "not_found"}
	}
	if install.Scope != "user" || install.ScopeID != owner {
		return install, nil, mcpService{}, addonProblem{Code: "not_found"}
	}
	manifest, err := install.manifest()
	if err != nil || manifest.Notify == nil {
		return install, nil, mcpService{}, addonProblem{Code: "not_found"}
	}
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return install, nil, mcpService{}, err
	}
	return install, manifest, service, nil
}

func notifyEventStrings(events []notify.OutboundEvent) []string {
	out := make([]string, 0, len(events))
	for _, ev := range notify.NormalizeOutboundEvents(events) {
		out = append(out, string(ev))
	}
	return out
}

func notifySupportedEvents(manifest *addon.Manifest) []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	if manifest != nil && manifest.Notify != nil {
		for _, raw := range manifest.Notify.Events {
			ev, ok := validNotifyEventFor(manifest, raw)
			if ok && !seen[string(ev)] {
				seen[string(ev)] = true
				out = append(out, string(ev))
			}
		}
	}
	return out
}

func (a *App) externalCredentialVaultActive() bool {
	return a.mcpCredentialVault() != nil || (a.mcp != nil && a.mcp.store.externalItems)
}

func (a *App) notifyPendingMigrationReason(ctx context.Context, manifest *addon.Manifest) string {
	if !a.externalCredentialVaultActive() || manifest == nil {
		return ""
	}
	for _, method := range manifest.SecretMethods() {
		if !notifyWebhookMethod(manifest, method) {
			continue
		}
		if a.custodyRefuses(ctx, manifest, method) {
			return "connect_method_unavailable"
		}
		return "external_vault_reconnect_required"
	}
	return ""
}

func (a *App) notifyChannelViewFrom(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest, service mcpService, sub notify.ChannelSubscription, found bool, binding mcpBinding, bindingFound bool) wire.NotifyChannelView {
	if !found {
		sub = notify.ChannelSubscription{Owner: owner, InstallID: install.ID, Events: []notify.OutboundEvent{}}
	}
	supported := notifySupportedEvents(manifest)
	events := make([]string, 0, len(sub.Events))
	supportedSet := make(map[string]bool, len(supported))
	for _, ev := range supported {
		supportedSet[ev] = true
	}
	for _, ev := range notify.NormalizeOutboundEvents(sub.Events) {
		if supportedSet[string(ev)] {
			events = append(events, string(ev))
		}
	}
	view := wire.NotifyChannelView{
		InstallID: install.ID, PluginName: install.Name, Title: wire.LocalText(manifest.DisplayName),
		PluginState: install.State, SupportedEvents: supported, Enabled: sub.Enabled, Events: events,
	}
	if manifest.Icon != nil && manifest.Icon.SHA256 != "" {
		view.IconURL = "/v1/plugins/icons/" + manifest.Icon.SHA256
	}
	if service.ID != "" {
		status := connectionStatus(install, manifest, service, binding, mcpNow())
		view.Connected = status == "connected" || status == "expiring"
		if view.Connected && binding.Account != "" {
			view.ConnectionLabel = &wire.LocalText{ZH: binding.Account, EN: binding.Account}
		}
	}
	if sub.LastDeliveredAtMS > 0 {
		view.LastDeliveredAt = rfc3339Milli(sub.LastDeliveredAtMS)
	}
	if sub.SkippedCount > 0 {
		view.SkippedTotal, view.LastSkippedAt = sub.SkippedCount, rfc3339Milli(sub.LastSkippedAtMS)
	}
	if sub.LastErrorCode != "" {
		view.LastErrorCode = sub.LastErrorCode
		view.LastErrorAt = rfc3339Milli(sub.LastErrorMS)
	}
	return view
}

func (a *App) notifyChannelView(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest, service mcpService) (wire.NotifyChannelView, error) {
	sub, found, err := a.notifySubs.get(ctx, owner, install.ID)
	if err != nil {
		return wire.NotifyChannelView{}, err
	}
	binding, err := a.mcpReadBinding(ctx, service.ID, owner)
	bindingFound := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return wire.NotifyChannelView{}, err
	}
	return a.notifyChannelViewFrom(ctx, owner, install, manifest, service, sub, found, binding, bindingFound), nil
}

func (a *App) notifyChannelList(ctx context.Context, owner string) (wire.NotifyChannelList, error) {
	list := wire.NotifyChannelList{Channels: []wire.NotifyChannelView{}}
	list.CatalogHasNotify = a.addonCatalogHasNotify()
	if a.notifySubs == nil || a.addons.db == nil {
		return list, nil
	}
	installs, err := a.addons.listScope(ctx, "user", owner)
	if err != nil {
		return list, err
	}
	subs, err := a.notifySubs.listByOwner(ctx, owner)
	if err != nil {
		return list, err
	}
	subBy := make(map[string]notify.ChannelSubscription, len(subs))
	for _, sub := range subs {
		subBy[sub.InstallID] = sub
	}
	services, err := a.mcp.store.servicesByInstall(ctx, "user", owner)
	if err != nil {
		return list, err
	}
	bindings, err := a.mcp.store.memberBindings(ctx, owner)
	if err != nil {
		return list, err
	}
	bindingByService := make(map[string]mcpBinding, len(bindings))
	for _, binding := range bindings {
		bindingByService[binding.ServiceID] = binding
	}
	var pending map[string]bool
	if a.externalCredentialVaultActive() {
		if pending, err = a.notifySubs.pendingNotifyProviders(ctx, owner); err != nil {
			return list, err
		}
	}
	for _, install := range installs {
		manifest, err := install.manifest()
		if err != nil || manifest.Notify == nil {
			continue
		}
		service := services[install.ID]
		sub, found := subBy[install.ID]
		binding, bindingFound := bindingByService[service.ID]
		view := a.notifyChannelViewFrom(ctx, owner, install, manifest, service, sub, found, binding, bindingFound)
		if pending[install.Name] {
			view.PendingMigration = true
			view.PendingMigrationReason = a.notifyPendingMigrationReason(ctx, manifest)
		}
		list.Channels = append(list.Channels, view)
	}
	if list.SkippedDuplicates, err = a.notifySubs.skippedDuplicates(ctx, owner); err != nil {
		return list, err
	}
	return list, nil
}

func (a *App) httpListNotifyChannels(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	list, err := a.notifyChannelList(c.Request.Context(), actor)
	if err != nil {
		writeNotifyChannelError(c, err)
		return
	}
	c.JSON(http.StatusOK, list)
}

func (a *App) httpConfirmNotifyDuplicates(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	if a.notifySubs == nil {
		c.JSON(http.StatusOK, gin.H{"confirmed": 0})
		return
	}
	n, err := a.notifySubs.confirmDuplicates(c.Request.Context(), actor)
	if err != nil {
		writeNotifyChannelError(c, err)
		return
	}
	if a.audit != nil {
		detail, _ := json.Marshal(map[string]any{"op": "confirm_duplicates", "confirmed": n})
		a.audit.Log(AuditEntry{Kind: AuditNotifySubscriptionSet, Actor: actor, Target: "duplicates", Result: "ok", Detail: string(detail)})
	}
	c.JSON(http.StatusOK, gin.H{"confirmed": n})
}

func (a *App) httpPatchNotifyChannel(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var input struct {
		Enabled *bool    `json:"enabled"`
		Events  []string `json:"events"`
	}
	if decodeStrictJSONBody(c, 8192, &input) != nil || input.Enabled == nil || input.Events == nil {
		writeNotifyChannelError(c, mcpError{code: "mcp_input_invalid"})
		return
	}
	installID := c.Param("installId")
	idempotencyKey := c.GetHeader("Idempotency-Key")
	if len(idempotencyKey) > 128 {
		writeNotifyChannelError(c, mcpError{code: "mcp_input_invalid"})
		return
	}
	fingerprint := notifyPatchFingerprint(installID, *input.Enabled, input.Events)
	replayKey := actor + "\x00" + installID + "\x00" + idempotencyKey
	claimedKey := ""
	if idempotencyKey != "" {
		for {
			cached, hit, conflict, done, claimed := a.notifyPatchClaim(replayKey, fingerprint)
			if hit {
				c.JSON(http.StatusOK, cached)
				return
			}
			if conflict {
				c.JSON(http.StatusConflict, gin.H{"code": "idempotency_conflict"})
				return
			}
			if claimed {
				claimedKey = replayKey
				break
			}
			select {
			case <-c.Request.Context().Done():
				return
			case <-done:
			}
		}
	}
	view, err := a.setNotifySubscription(c.Request.Context(), actor, installID, *input.Enabled, input.Events, idempotencyKey)
	if claimedKey != "" {
		a.notifyPatchFinish(claimedKey, view, err)
	}
	if err != nil {
		writeNotifyChannelError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

func (a *App) setNotifySubscription(ctx context.Context, owner, installID string, enabled bool, rawEvents []string, idempotencyKey string) (wire.NotifyChannelView, error) {
	var view wire.NotifyChannelView
	if a.notifySubs == nil || a.addons.db == nil {
		return view, addonProblem{Code: "not_found"}
	}
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		install, err := scanAddonInstall(tx.QueryRowContext(ctx,
			"SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=? FOR UPDATE", installID))
		if errors.Is(err, sql.ErrNoRows) {
			return addonProblem{Code: "not_found"}
		}
		if err != nil {
			return err
		}
		if install.Scope != "user" || install.ScopeID != owner || install.State != "active" {
			return addonProblem{Code: "not_found"}
		}
		manifest, err := install.manifest()
		if err != nil || manifest.Notify == nil {
			return addonProblem{Code: "not_found"}
		}
		service, err := scanMCPService(tx.QueryRowContext(ctx,
			"SELECT "+mcpServiceColumns+" FROM mcp_services WHERE addon_install_id=? FOR UPDATE", install.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return addonProblem{Code: "not_found"}
		}
		if err != nil {
			return err
		}
		binding, err := a.mcp.store.bindingForUpdate(ctx, tx, service.ID, owner)
		bindingFound := !errors.Is(err, sql.ErrNoRows)
		if bindingFound && err != nil {
			return err
		}
		events := make([]notify.OutboundEvent, 0, len(rawEvents))
		seen := map[notify.OutboundEvent]bool{}
		for _, raw := range rawEvents {
			ev, ok := validNotifyEventFor(manifest, raw)
			if !ok {
				return mcpError{code: "mcp_input_invalid", field: "events"}
			}
			if !seen[ev] {
				seen[ev] = true
				events = append(events, ev)
			}
		}
		if enabled {
			status := connectionStatus(install, manifest, service, binding, mcpNow())
			if !bindingFound || status == "not_connected" || status == "expired" || status == "revoked" || binding.State != "authorized" {
				return mcpError{code: notifyChannelNotConnected}
			}
		}
		existing, err := scanNotifySubscription(tx.QueryRowContext(ctx,
			"SELECT "+notifySubscriptionColumns+" FROM addon_notify_subscriptions WHERE owner=? AND install_id=? FOR UPDATE", owner, install.ID))
		existed := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := mcpNow()
		sub := notify.ChannelSubscription{Owner: owner, InstallID: install.ID, Enabled: enabled, Events: events, UpdatedAtMS: now}
		if existed {
			sub.LastDeliveredAtMS, sub.LastErrorCode, sub.LastErrorMS = existing.LastDeliveredAtMS, existing.LastErrorCode, existing.LastErrorMS
			if existing.UpdatedAtMS >= sub.UpdatedAtMS {
				sub.UpdatedAtMS = existing.UpdatedAtMS + 1
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO addon_notify_subscriptions
			(owner, install_id, enabled, events_json, last_delivered_at_ms, last_error_code, last_error_at_ms, updated_at_ms)
			VALUES (?,?,?,?,0,'',0,?)
			ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), events_json=VALUES(events_json),
			  updated_at_ms=GREATEST(updated_at_ms+1, VALUES(updated_at_ms))`,
			owner, install.ID, enabled, notify.MarshalOutboundEvents(events), sub.UpdatedAtMS); err != nil {
			return err
		}
		view = a.notifyChannelViewFrom(ctx, owner, install, manifest, service, sub, true, binding, bindingFound)
		return nil
	})
	if err != nil {
		return wire.NotifyChannelView{}, err
	}
	if a.notifyChannels != nil {
		a.notifyChannels.ClearBackoff(owner, installID)
	}
	fields := map[string]any{"installId": installID, "enabled": enabled, "events": view.Events}
	if idempotencyKey != "" {
		sum := sha256.Sum256([]byte(idempotencyKey))
		fields["idempotencyKeyHash"] = hex.EncodeToString(sum[:])
	}
	if a.audit != nil {
		detail, _ := json.Marshal(fields)
		a.audit.Log(AuditEntry{Kind: AuditNotifySubscriptionSet, Actor: owner, Target: installID, Result: "ok", Detail: string(detail)})
	}
	return view, nil
}

type notifyChannelTestResult struct {
	OK        bool   `json:"ok"`
	ErrorCode string `json:"errorCode,omitempty"`
}

func (a *App) httpTestNotifyChannel(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	installID := c.Param("installId")
	result := notifyChannelTestResult{OK: true}
	err := a.notifyChannels.TestInstall(ctx, actor, installID)
	resultCode := ""
	if err != nil {
		result.OK = false
		resultCode = mcpFailureCode(err)
		if resultCode == "mcp_upstream_error" || resultCode == "" {
			resultCode = notifyDeliveryFailed
		}
		result.ErrorCode = resultCode
	}
	if err != nil {
		var problem addonProblem
		var failure mcpError
		switch {
		case errors.As(err, &failure) && failure.code == "rate_limited",
			errors.As(err, &problem) && (problem.Code == "rate_limited" || problem.Code == "mcp_rate_limited"):
			c.JSON(http.StatusTooManyRequests, gin.H{"code": "rate_limited", "ok": false, "errorCode": resultCode})
			return
		case errors.As(err, &problem) && problem.Code == "not_found":
			writeNotifyChannelError(c, err)
			return
		case errors.As(err, &failure) && (failure.code == "channel_not_connected" || failure.code == "mcp_binding_required"):
			writeNotifyChannelError(c, err)
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "errorCode": resultCode, "code": notifyDeliveryFailed})
		return
	}
	c.JSON(http.StatusOK, result)
}
