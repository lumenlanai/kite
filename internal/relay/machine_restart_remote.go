package relay

import (
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func validRestartRemoteCommand(command wire.ActiveRemoteCommand) bool {
	if command.ID == "" || len(command.ID) > 200 {
		return false
	}
	if command.Summary != wire.RemoteWorkShellSummary && command.Summary != wire.RemoteWorkAgentSummary {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, command.StartedAt)
	return err == nil
}
func (c *wsConn) setRestartRemoteSnapshot(commands []wire.ActiveRemoteCommand, sequence uint64) bool {
	if len(commands) > maxRemoteReqEntries {
		return false
	}
	pending := map[string]wire.ActiveRemoteCommand{}
	for _, command := range commands {
		if !validRestartRemoteCommand(command) {
			return false
		}
		if _, exists := pending[command.ID]; exists {
			return false
		}
		pending[command.ID] = command
	}
	c.restartMu.Lock()
	defer c.restartMu.Unlock()
	c.restartRemoteCommands = pending
	c.restartRemoteSequence = sequence
	return true
}
func (a *App) handleRemoteWorkFrom(machine string, c *wsConn, f wire.Frame) {
	if c == nil || a.hub.restartConnection(machine) != c {
		return
	}
	if f.Type == wire.TypeDaemonRemoteWorkSnapshot {
		var snapshot wire.DaemonRemoteWorkSnapshot
		if f.Decode(&snapshot) != nil {
			return
		}
		c.restartMu.Lock()
		matches := snapshot.StartedAt != "" && snapshot.StartedAt == c.restartStartedAt && snapshot.Sequence >= c.restartRemoteSequence
		c.restartMu.Unlock()
		if matches && !c.setRestartRemoteSnapshot(snapshot.ActiveRemoteCommands, snapshot.Sequence) {
			c.close()
		}
		return
	}
	var event wire.DaemonRemoteWork
	if f.Decode(&event) != nil || !validRestartRemoteCommand(event.Command) {
		return
	}
	c.restartMu.Lock()
	if event.StartedAt == "" || event.StartedAt != c.restartStartedAt || event.Sequence <= c.restartRemoteSequence {
		c.restartMu.Unlock()
		return
	}
	if event.Sequence != c.restartRemoteSequence+1 || (!event.Ended && len(c.restartRemoteCommands) >= maxRemoteReqEntries) {
		c.restartMu.Unlock()
		c.close()
		return
	}
	if c.restartRemoteCommands == nil {
		c.restartRemoteCommands = map[string]wire.ActiveRemoteCommand{}
	}
	if event.Ended {
		delete(c.restartRemoteCommands, event.Command.ID)
	} else {
		c.restartRemoteCommands[event.Command.ID] = event.Command
	}
	c.restartRemoteSequence = event.Sequence
	c.restartMu.Unlock()
}
func (a *App) restartRemoteCommands(machine string) []wire.ActiveRemoteCommand {
	out := []wire.ActiveRemoteCommand{}
	if c := a.hub.restartConnection(machine); c != nil {
		c.restartMu.Lock()
		for _, command := range c.restartRemoteCommands {
			out = append(out, command)
		}
		c.restartMu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
