package daemon

import (
	"slices"

	"github.com/lumenlanai/kite/wire"
)

func (p *ProcSupervisor) onSessionCommandRequest(req wire.SessionCommandRequest) {
	name, args, ok := wire.ParseSlashCommand(req.Text)
	if !ok {
		return
	}
	res := wire.SessionCommandResponse{ReqID: req.ReqID, SessionID: req.SessionID, Command: name, Args: args}
	s := p.acpSessionFor(req.SessionID)
	if s == nil {
		res.State, res.Reason = "unavailable", "not_running"
	} else {
		s.mu.Lock()
		running := s.state != dshClosed && !s.handshakeAt.IsZero()
		s.mu.Unlock()
		commands := s.commands()
		switch {
		case !running:
			res.State, res.Reason = "unavailable", "not_running"
		case !slices.ContainsFunc(commands, func(cmd wire.ConvCommand) bool { return cmd.Name == name }):
			res.State, res.Commands = "unknown_command", commands
		case name == "mcp":
			listing := p.mcpListing(req.SessionID, args)
			res.State, res.MCP = "ok", &listing
		}
	}
	if frame, err := wire.NewFrame(wire.TypeSessionCommandResponse, res); err == nil && p.emit != nil {
		p.emit(frame)
	}
}

func (p *ProcSupervisor) mcpListing(sessionID, filter string) wire.SessionMCPListing {
	listing := wire.SessionMCPListing{Filter: filter, Servers: []wire.SessionMCPListingServer{}}
	s := p.acpSessionFor(sessionID)
	if s == nil {
		return listing
	}
	identity := p.mcpIdentities.lookup(sessionID)
	for _, server := range s.mcpDeclared {
		switch server.Source {
		case "kite":
			switch {
			case identity == nil || identity.liveConns.Load() == 0:
				server.State, server.Reason = "not_connected", "bridge_closed"
			case identity.toolsListedAt.Load() == 0:
				server.State, server.Reason = "not_connected", "not_ready"
			default:
				server.State = "connected"
			}
		case "app":
			if s.appMCPUnavailable {
				server.State, server.Reason = "not_connected", "app_unavailable"
			} else {
				server.State = "connected_at_start"
			}
		}
		listing.Servers = append(listing.Servers, server)
	}
	if filter != "" {
		for _, server := range listing.Servers {
			if server.Name == filter {
				listing.Servers = []wire.SessionMCPListingServer{server}
				break
			}
		}
	}
	return listing
}
