package relay

import (
	"context"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
)

type addonTicketFixture struct {
	member, audience string
}

func (*addonTicketFixture) Get(context.Context, string, string, string, []string) (ext.FirstPartyTicket, error) {
	panic("unexpected foreground ticket")
}

func (*addonTicketFixture) GetOnce(context.Context, string, string, string, []string) (ext.FirstPartyTicket, error) {
	panic("unexpected one-shot ticket")
}

func (f *addonTicketFixture) GetBackground(_ context.Context, member, audience string, _ []string) (ext.FirstPartyTicket, error) {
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
}
