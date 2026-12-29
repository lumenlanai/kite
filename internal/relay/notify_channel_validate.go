package relay

import (
	"net/url"
	"strings"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

const notifyWebhookURLField = "webhook_url"

// validateNotifyConnectFields checks a notification plugin's webhook URL before
// anything is stored. Only https URLs on a manifest host are accepted.
func validateNotifyConnectFields(manifest *addon.Manifest, fields map[string]string) error {
	if manifest == nil || manifest.Notify == nil || len(fields) == 0 {
		return nil
	}
	raw, ok := fields[notifyWebhookURLField]
	if !ok {
		return nil
	}
	return validateNotifyWebhookURL(manifest, raw)
}

func validateNotifySecretFields(manifest *addon.Manifest, fields map[string][]byte) error {
	if manifest == nil || manifest.Notify == nil || len(fields) == 0 {
		return nil
	}
	raw, ok := fields[notifyWebhookURLField]
	if !ok {
		return nil
	}
	return validateNotifyWebhookURL(manifest, string(raw))
}

func validateNotifyWebhookURL(manifest *addon.Manifest, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return mcpError{code: "mcp_input_invalid", field: notifyWebhookURLField}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.Port() != "" && parsed.Port() != "443" || parsed.Fragment != "" || parsed.RawFragment != "" ||
		strings.Contains(trimmed, "#") {
		return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
	}
	for _, segment := range strings.Split(parsed.EscapedPath(), "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == ".." || strings.Contains(decoded, "\\") {
			return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
		}
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if !addonAllowsHost(manifest.Hosts, host) {
		return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
	}
	return nil
}
