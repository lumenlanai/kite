package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

type addonCardCacheKey struct {
	member, install, version, card string
	bindingVersion                 int64
}

type addonCardCacheEntry struct {
	result  wire.PluginCardData
	expires time.Time
}

func (a *App) httpAddonCards(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	position := c.Query("position")
	if position != "plugin_detail" && position != "ops_connection" {
		addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid", Field: "position"})
		return
	}
	results, err := a.addonCardData(c.Request.Context(), actor, c.Param("id"), position)
	addonHTTPResult(c, results, err)
}

func (a *App) addonCardData(ctx context.Context, actor, id, position string) ([]wire.PluginCardData, error) {
	if addonCustomKind(id) != "" {
		return nil, addonProblem{Code: "plugin_kind_unsupported", Use: "kite_get_plugin"}
	}
	install, service, manifest, err := a.getAddon(ctx, actor, id, false)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	results := make([]wire.PluginCardData, 0, len(manifest.Cards))
	for _, card := range manifest.Cards {
		if card.Position != position {
			continue
		}
		result := wire.PluginCardData{ID: card.ID, Status: "unreachable", At: now}
		if a.addonInvocationState(ctx, install) == nil {
			result = a.readAddonCard(ctx, actor, install, service, manifest, card, result)
		}
		results = append(results, result)
	}
	return results, nil
}

func (a *App) readAddonCard(ctx context.Context, actor string, install addonInstall, service mcpService,
	manifest *addon.Manifest, card addon.Card, result wire.PluginCardData) wire.PluginCardData {
	definition, declared := manifest.Tools[card.Tool]
	if !declared || definition.Risk != "read" {
		result.Status = "unsupported"
		return result
	}
	tool := mcpCatalogTool{Name: card.Tool, Risk: "read", ReadOnly: true}
	if opsPolicyFor(service, tool) == "off" {
		result.Status = "permission_denied"
		return result
	}
	binding, err := a.mcpReadBinding(ctx, service.ID, actor)
	if err != nil {
		return result
	}
	if service.AuthKind != "none" && mcpBindingAccess(service, binding, mcpNow()) != "authorized" {
		result.Status = "permission_denied"
		return result
	}
	key := addonCardCacheKey{member: actor, install: install.ID, version: install.Version,
		card: card.ID, bindingVersion: binding.version()}
	a.addons.mu.RLock()
	cached, found := a.addons.cards[key]
	a.addons.mu.RUnlock()
	if found && result.At.Before(cached.expires) {
		return cached.result
	}
	call := newOpsCall(actor, "", "", "web", nil)
	call.setTool(service, tool, nil)
	raw, err := a.executeOpsTool(context.WithValue(ctx, addonQuietKey{}, true), call, service, tool, nil, false)
	if err != nil {
		var problem addonProblem
		if errors.As(err, &problem) && (problem.Code == "ops_permission_denied" || problem.Code == "mcp_binding_required") {
			result.Status = "permission_denied"
		}
		return result
	}
	var envelope struct {
		Data    json.RawMessage `json:"structuredContent"`
		IsError bool            `json:"isError"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.IsError {
		return result
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		result.Status = "empty"
		return result
	}
	result.Data = addonCardFields(card.Kind, manifest, envelope.Data)
	if result.Data == nil {
		result.Status = "unsupported"
		return result
	}
	result.Status = "ok"
	a.addons.mu.Lock()
	if a.addons.cards == nil {
		a.addons.cards = make(map[addonCardCacheKey]addonCardCacheEntry)
	}
	for oldKey, entry := range a.addons.cards {
		if !result.At.Before(entry.expires) {
			delete(a.addons.cards, oldKey)
		}
	}
	a.addons.cards[key] = addonCardCacheEntry{result: result, expires: result.At.Add(time.Minute)}
	a.addons.mu.Unlock()
	return result
}

func addonCardFields(kind string, manifest *addon.Manifest, data json.RawMessage) json.RawMessage {
	var value any
	switch kind {
	case "status":
		var fields struct {
			Tone  string          `json:"tone"`
			Label wire.LocalText  `json:"label"`
			Line  *wire.LocalText `json:"line,omitempty"`
		}
		if json.Unmarshal(data, &fields) != nil {
			return nil
		}
		switch fields.Tone {
		case "ok", "warn", "bad", "off":
			value = fields
		}
	case "metric":
		var fields struct {
			Value *float64        `json:"value"`
			Unit  *wire.LocalText `json:"unit,omitempty"`
			Delta *wire.LocalText `json:"delta,omitempty"`
		}
		if json.Unmarshal(data, &fields) == nil && fields.Value != nil {
			value = fields
		}
	case "list":
		var fields struct {
			Items []struct {
				Label wire.LocalText  `json:"label"`
				Value *wire.LocalText `json:"value,omitempty"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if json.Unmarshal(data, &fields) == nil && fields.Items != nil && fields.Total >= len(fields.Items) {
			fields.Items = fields.Items[:min(len(fields.Items), 5)]
			value = fields
		}
	case "actions":
		var fields struct {
			Buttons []struct {
				ID    string         `json:"id"`
				Label wire.LocalText `json:"label"`
				Tool  string         `json:"tool"`
				Args  map[string]any `json:"args"`
			} `json:"buttons"`
		}
		if json.Unmarshal(data, &fields) != nil || fields.Buttons == nil {
			return nil
		}
		buttons := fields.Buttons[:0]
		for _, button := range fields.Buttons {
			tool, found := manifest.Tools[button.Tool]
			if !found || tool.Internal || button.ID == "" || button.Args == nil {
				return nil
			}
			if len(buttons) < 3 {
				buttons = append(buttons, button)
			}
		}
		fields.Buttons = buttons
		value = fields
	}
	if value == nil {
		return nil
	}
	raw, _ := json.Marshal(value)
	return raw
}
