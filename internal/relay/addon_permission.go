package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// addonQuietKey marks a call nobody reads the answer of, which must not use up
// the one full explanation of a missing permission.
type addonQuietKey struct{}

// explainMissingPermission adds what to do about a missing permission: the full
// list once per key and guide, a short reminder afterwards. The connection
// stays connected.
func (a *App) explainMissingPermission(ctx context.Context, service mcpService, binding mcpBinding, en bool,
	result json.RawMessage, err error) (json.RawMessage, error) {
	var problem addonProblem
	if ctx.Value(addonQuietKey{}) != nil || ctx.Value(addonReconcileKey{}) != nil || binding.State != "authorized" ||
		!errors.As(err, &problem) || problem.Code != "ops_permission_denied" {
		return result, err
	}
	install, loadErr := a.addons.getInstall(ctx, service.AddonInstallID)
	if loadErr != nil {
		return result, err
	}
	manifest, loadErr := install.manifest()
	if loadErr != nil {
		return result, err
	}
	site, connects := manifest.ConnectSite()
	method, ok := bindingMethod(manifest, binding.MethodID)
	if !connects || !ok {
		return result, err
	}
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	name := localeText(wire.LocalText(site.Name), en)
	guide := guideText(method, install.Source, en)
	// A renewal replaces a grant's value; only another authorization makes it
	// another credential.
	revision := binding.ItemGen
	switch {
	case method.Type == "oauth":
		revision = binding.AuthEpoch
	case binding.ItemID == "":
		revision = binding.UpdatedAt
	}
	scopes, _ := json.Marshal(oauthScopes(method))
	digest := opsDigest([]byte(binding.ItemID), []byte(strconv.FormatInt(revision, 10)), []byte(guide), scopes)
	first, storeErr := a.mcp.store.tellPermission(ctx, binding, digest)
	if storeErr != nil {
		a.log.Warn("unable to record a missing permission notice", zap.String("serviceId", service.ID))
		return result, err
	}
	key := "connect.permission.again"
	switch {
	case !first:
	case method.Type != "oauth":
		key = "connect.permission.first"
	case slices.ContainsFunc(oauthScopes(method), func(s string) bool { return !slices.Contains(strings.Fields(binding.Scopes), s) }):
		key = "connect.permission.signin"
	default:
		key = "connect.permission.account"
	}
	problem.Next = agenttext.T(locale, key, agenttext.P{"site": name})
	if first && method.Type != "oauth" && guide != "" {
		problem.Next += "\n\n" + guide
	}
	return permissionNotice(problem), problem
}

// permissionNotice is the explanation as the record of the call keeps it.
func permissionNotice(problem addonProblem) json.RawMessage {
	notice, _ := json.Marshal(map[string]any{"isError": true,
		"content": []map[string]string{{"type": "text", "text": problem.Next}}})
	return notice
}

func oauthScopes(method addon.ConnectMethod) []string {
	if method.OAuth == nil {
		return nil
	}
	out := make([]string, len(method.OAuth.Scopes))
	for i, scope := range method.OAuth.Scopes {
		out[i] = scope.Name
	}
	return out
}

func localeText(text wire.LocalText, en bool) string {
	if en && text.EN != "" || text.ZH == "" {
		return text.EN
	}
	return text.ZH
}

// guideText is the manifest's guide, or its one-line help, as plain text.
func guideText(method addon.ConnectMethod, source wire.PluginSource, en bool) string {
	guide := connectGuide(method)
	if guide == nil {
		return localeText(wire.LocalText(method.Help), en)
	}
	var out strings.Builder
	if source != "official" && source != "builtin" {
		locale := agenttext.ZH
		if en {
			locale = agenttext.EN
		}
		out.WriteString(agenttext.T(locale, "connect.permission.guide_author", nil) + "\n")
	}
	for _, way := range guide.Ways {
		out.WriteString(localeText(way.Title, en) + "\n")
		for i, step := range way.Steps {
			out.WriteString(strconv.Itoa(i+1) + ". " + localeText(step.Text, en) + "\n")
			if step.Link != nil {
				out.WriteString(localeText(step.Link.Label, en) + " " + step.Link.URL + "\n")
			}
			if step.Code != nil {
				out.WriteString(localeText(*step.Code, en) + "\n")
			}
		}
	}
	return strings.TrimSpace(out.String())
}
