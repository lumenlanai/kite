package devhost

import (
	"context"
	"net/http"
	"os"
	"path/filepath"

	"github.com/lumenlanai/kite/pluginsdk/internal/hostfetch"
	"github.com/lumenlanai/kite/pluginsdk/manifest"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

// TokenEnv names the developer's own token, which the development host adds to
// the requests of a plugin that declares proxy delivery. The plugin code runs in
// the same process here, so use a test account.
const TokenEnv = "KITE_DEVHOST_TOKEN"

// devHostFetch lets server.Transport work under Serve. Without a manifest that
// declares proxy delivery, ctx is returned unchanged.
func devHostFetch(ctx context.Context) context.Context {
	root, err := os.Getwd()
	if err != nil {
		return ctx
	}
	pluginJSON, err := os.ReadFile(filepath.Join(root, "plugin.json"))
	if err != nil {
		return ctx
	}
	mcpJSON, err := os.ReadFile(filepath.Join(root, "mcp.json"))
	if err != nil {
		return ctx
	}
	m, err := manifest.Parse(pluginJSON, mcpJSON)
	if err != nil {
		return ctx
	}
	grant, ok := hostfetch.ForManifest(m)
	if !ok {
		return ctx
	}
	return server.WithFetcher(ctx, func(ctx context.Context, request server.FetchRequest) (server.FetchResponse, error) {
		return hostfetch.Do(ctx, grant, os.Getenv(TokenEnv), request, http.DefaultTransport)
	})
}
