package relay

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type teamTicketIssuerFixture func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error)

func (f teamTicketIssuerFixture) Issue(ctx context.Context, req ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
	return f(ctx, req)
}

func TestTeamContainerTicketRequiresWorkspace(t *testing.T) {
	// A computer advertising container mode still cannot receive a model ticket.
	ticketIssued := false
	issuer := teamTicketIssuerFixture(func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
		ticketIssued = true
		return ext.ContainerModelTicket{}, nil
	})
	tickets := &containerTicketService{teamIssuer: issuer, teamWorkspaceDevice: func(string) bool { return false },
		send: func(context.Context, string, string, uint64, wire.Frame) bool { return false }}
	if _, err := tickets.issueRecord(t.Context(), ext.ContainerRecord{Owner: "team-member", Channel: "team", Agent: ext.TeamDispatchAgent, State: "running",
		MachineID: sql.NullString{String: "personal-computer", Valid: true}}, 1); err != containerTicketFailure("not_team_workspace") || ticketIssued {
		t.Fatalf("personal computer reached ticket issuance: %t %v", ticketIssued, err)
	}
}

func TestContainerTicketDeliversTeamGitIdentity(t *testing.T) {
	const member, machine, container = "tm_test_grants", "m_test_grants", "dc_test_grants"
	const service, base = "selected", "https://git.example.invalid/tools"
	peer := fakeDaemonConn()
	peer.admissionGen, peer.containerMode, peer.daemonOwner = 1, true, member
	serviceFixture := &containerTicketService{
		teamWorkspaceDevice: func(id string) bool { return id == machine },
		peer:                func(id, owner string) (*wsConn, bool) { return peer, id == machine && owner == member },
		teamIssuer: teamTicketIssuerFixture(func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
			return ext.ContainerModelTicket{
				Ticket: "interactive", UnattendedTicket: "unattended", BaseURL: "https://gateway.example.invalid",
				ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Catalog: &wire.TeamModelCatalog{},
				GitServices: []wire.TeamGitService{{ID: service, BaseURL: base}},
				GitIdentity: &wire.TeamGitIdentity{Name: member, Email: member + "@team.invalid"},
			}, nil
		}),
		send: func(_ context.Context, owner, id string, generation uint64, frame wire.Frame) bool {
			return owner == member && id == machine && generation == 1 && peer.enqueue(frame)
		},
	}
	err := serviceFixture.deliver(t.Context(), ext.ContainerRecord{
		ID: container, Owner: member, Channel: "team", State: "running", Agent: "deepseek-harness",
		MachineID: sql.NullString{String: machine, Valid: true},
	}, false)
	if err != nil || len(peer.send) != 1 {
		t.Fatalf("model ticket was not delivered: %v", err)
	}
	var ticket wire.ContainerModelTicket
	if frame := (<-peer.send).json; frame.Type != wire.TypeContainerModelTicket || frame.Decode(&ticket) != nil ||
		len(ticket.GitServices) != 1 || ticket.GitServices[0] != (wire.TeamGitService{ID: service, BaseURL: base}) ||
		ticket.GitIdentity == nil || ticket.GitIdentity.Name != member || ticket.GitIdentity.Email != member+"@team.invalid" {
		t.Fatalf("ticket services: %+v", ticket.GitServices)
	}
}
