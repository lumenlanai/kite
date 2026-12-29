package relay

import (
	"context"
	"crypto/sha256"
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

func (a *App) notifyPatchLookup(key, fingerprint string) (wire.NotifyChannelView, bool, bool) {
	a.notifyPatchMu.Lock()
	defer a.notifyPatchMu.Unlock()
	entry, ok := a.notifyPatchReplay[key]
	if !ok {
		return wire.NotifyChannelView{}, false, false
	}
	if time.Since(entry.at) > 10*time.Minute {
		delete(a.notifyPatchReplay, key)
		return wire.NotifyChannelView{}, false, false
	}
	if entry.fingerprint != fingerprint {
		return wire.NotifyChannelView{}, false, true
	}
	return entry.view, true, false
}

func (a *App) notifyPatchRemember(key, fingerprint string, view wire.NotifyChannelView) {
	a.notifyPatchMu.Lock()
	defer a.notifyPatchMu.Unlock()
	if a.notifyPatchReplay == nil {
		a.notifyPatchReplay = map[string]notifyPatchReplayEntry{}
	}
	now := time.Now()
	for id, entry := range a.notifyPatchReplay {
		if now.Sub(entry.at) > 10*time.Minute {
			delete(a.notifyPatchReplay, id)
		}
	}
	if _, exists := a.notifyPatchReplay[key]; !exists && len(a.notifyPatchReplay) >= 1024 {
		var oldestKey string
		var oldest time.Time
		for id, candidate := range a.notifyPatchReplay {
			if oldestKey == "" || candidate.at.Before(oldest) {
				oldestKey, oldest = id, candidate.at
			}
		}
		if oldestKey != "" {
			delete(a.notifyPatchReplay, oldestKey)
		}
	}
	a.notifyPatchReplay[key] = notifyPatchReplayEntry{fingerprint: fingerprint, view: view, at: now}
}

func (a *App) registerNotifyChannelRoutes(web *gin.RouterGroup) {
	web.GET("/notify/channels", a.httpListNotifyChannels)
	web.PATCH("/notify/channels/:installId", a.httpPatchNotifyChannel)
	web.POST("/notify/channels/:installId/test", a.httpTestNotifyChannel)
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
	case "channel_not_connected", "mcp_binding_required", "mcp_binding_expired", "mcp_access_revoked":
		if code != "channel_not_connected" {
			body["code"] = "channel_not_connected"
		}
		return http.StatusConflict, body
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

func (a *App) notifyChannelView(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest, service mcpService) (wire.NotifyChannelView, error) {
	sub, found, err := a.notifySubs.get(ctx, owner, install.ID)
	if err != nil {
		return wire.NotifyChannelView{}, err
	}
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
	if binding, err := a.mcpReadBinding(ctx, service.ID, owner); err == nil {
		status := connectionStatus(install, manifest, service, binding, mcpNow())
		view.Connected = status == "connected" || status == "expiring"
		if view.Connected && binding.Account != "" {
			view.ConnectionLabel = &wire.LocalText{ZH: binding.Account, EN: binding.Account}
		}
	}
	if sub.LastDeliveredAtMS > 0 {
		view.LastDeliveredAt = rfc3339Milli(sub.LastDeliveredAtMS)
	}
	if sub.LastErrorCode != "" {
		view.LastErrorCode = sub.LastErrorCode
		view.LastErrorAt = rfc3339Milli(sub.LastErrorMS)
	}
	return view, nil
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
	for _, install := range installs {
		manifest, err := install.manifest()
		if err != nil || manifest.Notify == nil {
			continue
		}
		service, err := a.addonService(ctx, install.ID)
		if err != nil {
			service = mcpService{}
		}
		view, err := a.notifyChannelView(ctx, owner, install, manifest, service)
		if err != nil {
			return list, err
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
	if idempotencyKey != "" {
		if cached, hit, conflict := a.notifyPatchLookup(replayKey, fingerprint); hit {
			c.JSON(http.StatusOK, cached)
			return
		} else if conflict {
			c.JSON(http.StatusConflict, gin.H{"code": "idempotency_conflict"})
			return
		}
	}
	view, err := a.setNotifySubscription(c.Request.Context(), actor, installID, *input.Enabled, input.Events, idempotencyKey)
	if err != nil {
		writeNotifyChannelError(c, err)
		return
	}
	if idempotencyKey != "" {
		a.notifyPatchRemember(replayKey, fingerprint, view)
	}
	c.JSON(http.StatusOK, view)
}

func (a *App) setNotifySubscription(ctx context.Context, owner, installID string, enabled bool, rawEvents []string, idempotencyKey string) (wire.NotifyChannelView, error) {
	if a.notifySubs == nil || a.addons.db == nil {
		return wire.NotifyChannelView{}, addonProblem{Code: "not_found"}
	}
	install, manifest, service, err := a.notifyChannelInstall(ctx, owner, installID)
	if err != nil {
		return wire.NotifyChannelView{}, err
	}
	events := make([]notify.OutboundEvent, 0, len(rawEvents))
	seen := map[notify.OutboundEvent]bool{}
	for _, raw := range rawEvents {
		ev, ok := validNotifyEventFor(manifest, raw)
		if !ok {
			return wire.NotifyChannelView{}, mcpError{code: "mcp_input_invalid", field: "events"}
		}
		if !seen[ev] {
			seen[ev] = true
			events = append(events, ev)
		}
	}
	if enabled {
		binding, err := a.mcpReadBinding(ctx, service.ID, owner)
		if err != nil {
			return wire.NotifyChannelView{}, err
		}
		status := connectionStatus(install, manifest, service, binding, mcpNow())
		if status == "not_connected" || status == "expired" || status == "revoked" || binding.State != "authorized" {
			return wire.NotifyChannelView{}, mcpError{code: "channel_not_connected"}
		}
	}
	sub := notify.ChannelSubscription{
		Owner: owner, InstallID: install.ID, Enabled: enabled, Events: events, UpdatedAtMS: mcpNow(),
	}
	if err := a.notifySubs.upsert(ctx, sub); err != nil {
		return wire.NotifyChannelView{}, err
	}
	if a.notifyChannels != nil {
		a.notifyChannels.ClearBackoff(owner, install.ID)
	}
	detail, _ := json.Marshal(map[string]any{
		"installId": install.ID, "enabled": enabled, "events": notifyEventStrings(events),
	})
	if idempotencyKey != "" {
		var fields map[string]any
		_ = json.Unmarshal(detail, &fields)
		fields["idempotencyKey"] = idempotencyKey
		detail, _ = json.Marshal(fields)
	}
	if a.audit != nil {
		a.audit.Log(AuditEntry{Kind: AuditNotifySubscriptionSet, Actor: owner, Target: install.ID, Result: "ok", Detail: string(detail)})
	}
	return a.notifyChannelView(ctx, owner, install, manifest, service)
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
