package relay

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

type addonTicketFixture struct {
	member, audience string
	revoked          atomic.Bool
}

func (*addonTicketFixture) Get(context.Context, string, string, string, []string) (ext.FirstPartyTicket, error) {
	panic("unexpected foreground ticket")
}

func (*addonTicketFixture) GetOnce(context.Context, string, string, string, []string) (ext.FirstPartyTicket, error) {
	panic("unexpected one-shot ticket")
}

func (f *addonTicketFixture) GetBackground(_ context.Context, member, audience string, _ []string) (ext.FirstPartyTicket, error) {
	if f.revoked.Load() {
		return ext.FirstPartyTicket{}, mcpFailure("mcp_access_revoked", "")
	}
	f.member, f.audience = member, audience
	return ext.FirstPartyTicket{AccessToken: "fixture-background-ticket"}, nil
}

type addonEditionFixture struct{ ext.RelayPlugin }

func (addonEditionFixture) DefaultAddons() []string   { return []string{"mosaic"} }
func (addonEditionFixture) FirstPartyHosts() []string { return []string{"mosaic.example"} }

// C15 checks the edition host boundary and the background-ticket credential.
func TestRemoteAddonUsesFirstPartyTicket(t *testing.T) {
	tickets := &addonTicketFixture{}
	app := &App{firstParty: tickets, plugins: []ext.RelayPlugin{addonEditionFixture{
		RelayPlugin: frameTestPlugin{name: "addon-edition-fixture"},
	}}}
	app.installAddonCapabilities()
	manifest := &addon.Manifest{Extension: addon.Extension{Hosts: []string{"mosaic.example", "other.example"},
		Credentials: &addon.Credentials{FirstParty: &addon.FirstParty{Audience: "mosaic", Scopes: []string{"mosaic.read"}}}}}
	install := addonInstall{Source: "builtin"}
	_, _, err := app.addonRemoteService(t.Context(), install, mcpService{}, manifest,
		addon.Server{URL: "https://other.example/mcp"}, "user-alice", mcpCredential{AccessToken: "fixture-agent-token"})
	mcpCheck.Equal(t, "ops_permission_denied", mcpFailureCode(err))
	mcpCheck.Equal(t, "", tickets.member)
	service, credential, err := app.addonRemoteService(t.Context(), install, mcpService{}, manifest,
		addon.Server{URL: "https://mosaic.example/mcp"}, "user-alice", mcpCredential{AccessToken: "fixture-agent-token"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "user-alice", tickets.member)
	mcpCheck.Equal(t, "mosaic", tickets.audience)
	mcpCheck.Equal(t, "fixture-background-ticket", credential.AccessToken)
	mcpCheck.Equal(t, "Authorization", service.Auth.TokenHeader)

	app, _, daemon := setupMCP(t, addonEditionFixture{RelayPlugin: frameTestPlugin{name: "mosaic-ticket-fixture"}})
	app.firstParty = tickets
	serveSignedAddonFixture(t, app, "builtin", "1.0.0", `,"credentials":{"firstParty":{"audience":"mosaic","scopes":["mosaic.read"]}}`)
	client := app.mcp.upstream.outbound.client
	fixture := client.Transport
	client.Transport = opsTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer fixture-background-ticket" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		return fixture.RoundTrip(request)
	})
	input := addonInstallInput{Name: "mosaic", RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "ticket"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.PreviewHash = preview.PreviewHash
	result, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	if err != nil || result.Plugin == nil {
		t.Fatalf("first-party plugin installation failed: %v", err)
	}
	awaitAddonActive(t, app, result.Plugin.InstallID)
	call := wire.MCPServicesCall{Name: "mosaic_read"}
	mcpCheck.Contains(t, string(mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, call).Data), "fixture result")
	tickets.revoked.Store(true)
	mcpCheck.Equal(t, "mcp_access_revoked", mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, call).ErrorCode)
}
