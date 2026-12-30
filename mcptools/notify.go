package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	ListNotifyChannels    = "kite_list_notify_channels"
	SetNotifySubscription = "kite_set_notify_subscription"
)

// IsNotifyTool reports whether name is one of the core notification channel tools.
func IsNotifyTool(name string) bool {
	return name == ListNotifyChannels || name == SetNotifySubscription
}

// IsNotifyWrite reports whether the tool changes a subscription.
func IsNotifyWrite(name string) bool { return name == SetNotifySubscription }

// NotifyTools defines the core notification channel tools exposed to agents and
// the local daemon MCP surface. They stay vendor-neutral; channels come from
// installed plugins.
func NotifyTools() []Tool {
	str := map[string]any{"type": "string"}
	return []Tool{
		{
			Name:        ListNotifyChannels,
			Annotations: ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "tool.list_notify_channels.desc", nil),
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
		{
			Name:        SetNotifySubscription,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "tool.set_notify_subscription.desc", nil),
			InputSchema: map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"installId": str,
					"enabled":   map[string]any{"type": "boolean"},
					"events":    map[string]any{"type": "array", "items": str},
				},
				"required": []string{"installId", "enabled", "events"},
			},
		},
	}
}
