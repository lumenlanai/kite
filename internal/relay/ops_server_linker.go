package relay

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type defaultOpsServerLinker struct{ app *App }

func (a *App) linkOpsServers(ctx context.Context, actor, serviceID string, rows []wire.OpsResource) error {
	if len(rows) == 0 {
		return nil
	}
	linker := installedProvider[ext.OpsServerLinker](a.plugins, defaultOpsServerLinker{a})
	return linker.LinkServers(ctx, actor, serviceID, rows)
}

func (l defaultOpsServerLinker) LinkServers(ctx context.Context, actor, _ string, rows []wire.OpsResource) error {
	canJoin := l.app.sshServersOn && l.app.sshDB != nil && !isDevEscapeActor(actor)
	var addresses []string
	for i := range rows {
		row := &rows[i]
		row.Terminal = ext.OpsResourceTerminal(*row, canJoin)
		if canJoin && row.Terminal != nil && row.Terminal.State == "not_joined" {
			addresses = append(addresses, row.PublicAddresses...)
		}
	}
	if len(addresses) == 0 {
		return nil
	}
	servers, err := l.app.opsSSHServers(ctx, actor, addresses)
	if err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		if row.Terminal == nil || row.Terminal.State != "not_joined" {
			continue
		}
		var chosen ext.OpsServerMatch
		for _, server := range servers {
			if !ext.OpsServerMatchesAddress(server.Host, row.PublicAddresses) {
				continue
			}
			state, address := "needs_fix", row.Terminal.Address
			if server.State == "active" && server.Access.Terminal && server.Credential != nil && server.HostKey.State == "trusted" &&
				server.HostKey.Fingerprint != "" && server.HostKey.PendingFingerprint == "" {
				state, address = "ready", ext.OpsSSHAddress(server.Username, server.Host, server.Port)
			}
			match := ext.OpsServerMatch{
				CreatedAtMS: server.CreatedAt,
				Terminal: wire.OpsTerminal{State: state, ServerID: server.ServerID, Kind: "ssh",
					Address: address},
			}
			if match.PreferredTo(chosen) {
				chosen = match
			}
		}
		if chosen.Terminal.ServerID != "" {
			row.Terminal = &chosen.Terminal
		}
	}
	return nil
}

func (a *App) opsSSHServers(ctx context.Context, actor string, addresses []string) ([]sshServerRecord, error) {
	ids := []string{}
	if p, ok := installedOperation[ext.SSHServerPolicy](a.plugins); ok {
		var err error
		ids, err = p.VisibleServerIDs(ctx, actor)
		if err != nil {
			return nil, err
		}
	}
	visible, _ := json.Marshal(append([]string{}, ids...))
	public, _ := json.Marshal(addresses)
	rows, err := a.sshDB.QueryContext(ctx, "SELECT "+sshServerColumns+sshServerTable+`
		WHERE s.state<>'deleted' AND ((s.scope_kind='personal' AND s.scope_id=?) OR
			s.id IN (SELECT j.id FROM JSON_TABLE(?, '$[*]' COLUMNS(id VARCHAR(64) PATH '$')) j))
		AND EXISTS (SELECT 1 FROM JSON_TABLE(?, '$[*]' COLUMNS(addr VARCHAR(45) PATH '$')) p
			WHERE INET6_ATON(p.addr)=INET6_ATON(s.host) OR
				(INET6_ATON(CONCAT('::ffff:',p.addr))=INET6_ATON(s.host) AND INET_ATON(p.addr) IS NOT NULL))`,
		actor, string(visible), string(public))
	if err != nil {
		return nil, err
	}
	servers, err := mcpRows(rows, nil, func(row interface{ Scan(...any) error }) (sshServerRecord, error) {
		return scanSSHServer(row)
	})
	if err != nil {
		return nil, err
	}
	allowed := servers[:0]
	for _, server := range servers {
		access, err := a.sshAccessFor(ctx, actor, server)
		if err != nil {
			return nil, err
		}
		if access.Manage || access.Terminal || access.Delegate {
			server.Access = access
			allowed = append(allowed, server)
		}
	}
	return allowed, nil
}

func (a *App) visibleOpsServerName(ctx context.Context, actor, serverID string) (string, bool, error) {
	if isDevEscapeActor(actor) {
		return "", false, nil
	}
	if lookup, ok := installedOperation[ext.OpsServerLookup](a.plugins); ok {
		if name, found, err := lookup.OpsServerName(ctx, actor, serverID); found || err != nil {
			return name, found, err
		}
	}
	if !a.sshServersOn || a.sshDB == nil || !sshServerID(serverID) {
		return "", false, nil
	}
	server, err := findSSHServer(ctx, a.sshDB, serverID, false)
	if errors.Is(err, errSSHServerNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	access, err := a.sshAccessFor(ctx, actor, server)
	return server.Name, access.Manage || access.Terminal || access.Delegate, err
}
