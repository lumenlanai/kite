package relay

import (
	"context"
	"net/url"
	"path"
	"slices"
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

func notifyWebhookType(typeKey string) bool {
	_, credentialType, ok := strings.Cut(typeKey, "/")
	if !ok {
		return false
	}
	switch credentialType {
	case "webhook_url", "webhook_signed":
		return true
	default:
		return false
	}
}

func notifyWebhookMethod(manifest *addon.Manifest, method addon.ConnectMethod) bool {
	if manifest == nil || manifest.Notify == nil {
		return false
	}
	if method.CredentialType == "webhook_url" || method.CredentialType == "webhook_signed" {
		return true
	}
	return slices.Contains(fieldKeys(method.Fields), notifyWebhookURLField)
}

func notifyCredentialFields(method addon.ConnectMethod, credential mcpCredential) map[string][]byte {
	fields := make(map[string][]byte)
	if credential.Ops != nil {
		for _, field := range method.Fields {
			if value := credential.Ops.Bytes(field.Key); len(value) > 0 {
				fields[field.Key] = append([]byte(nil), value...)
			}
		}
	} else if len(method.Fields) == 1 && credential.AccessToken != "" {
		fields[method.Fields[0].Key] = []byte(credential.AccessToken)
	}
	return fields
}

func (a *App) validateNotifyVaultFields(ctx context.Context, actor, typeKey string, keys []string, values map[string][]byte) error {
	if !notifyWebhookType(typeKey) || !slices.Contains(keys, notifyWebhookURLField) {
		return nil
	}
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return err
	}
	for _, service := range e.services {
		if service.AddonInstallID == "" {
			continue
		}
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil {
			continue
		}
		manifest, err := install.manifest()
		if err != nil || manifest.Notify == nil {
			continue
		}
		for _, method := range manifest.SecretMethods() {
			kind := vaultType(manifest, method)
			if kind.Key == typeKey && slices.Equal(fieldKeys(method.Fields), keys) {
				return validateNotifySecretFields(manifest, values)
			}
		}
	}
	return nil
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
	rawPath := parsed.EscapedPath()
	lowerPath := strings.ToLower(rawPath)
	if strings.ContainsAny(rawPath, "\\") || strings.Contains(lowerPath, "%2f") || strings.Contains(lowerPath, "%5c") ||
		strings.Contains(lowerPath, "%2e") || strings.Contains(lowerPath, "%00") {
		return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
	}
	decoded, err := url.PathUnescape(rawPath)
	if err != nil || strings.ContainsAny(decoded, "\\\x00") {
		return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
	}
	target := decoded
	if target == "" {
		target = "/"
	}
	trimmedSlash := strings.TrimSuffix(target, "/")
	if trimmedSlash == "" {
		trimmedSlash = "/"
	}
	if path.Clean(target) != target && path.Clean(trimmedSlash) != trimmedSlash {
		return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
	}
	for i, segment := range strings.Split(trimmedSlash, "/") {
		if i == 0 && segment == "" {
			continue
		}
		if segment == ".." || segment == "." || segment == "" {
			return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
		}
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if !addonAllowsHost(manifest.Hosts, host) {
		return addonProblem{Code: "webhook_invalid_host", Field: notifyWebhookURLField}
	}
	return nil
}
