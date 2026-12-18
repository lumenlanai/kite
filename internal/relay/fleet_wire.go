package relay

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type fleetDeltaPayload struct {
	Machines []fleetMachineVolatile `json:"machines"`
}

type fleetMachineVolatile struct {
	ID       string          `json:"id"`
	LastSeen *time.Time      `json:"lastSeen"`
	Metrics  *MachineMetrics `json:"metrics"`
}

type fleetAgentsPayload struct {
	Machines []fleetMachineAgents `json:"machines"`
}

type fleetMachineAgents struct {
	ID              string                      `json:"id"`
	SupportedAgents []SupportedAgentView        `json:"supportedAgents"`
	AgentCaps       map[string]fleetAgentStatic `json:"agentCaps"`
}

type fleetAgentStatic struct {
	Caps         *wire.AgentCaps    `json:"caps,omitempty"`
	Conversation *wire.ConvSupport  `json:"conversation,omitempty"`
	Sandbox      *wire.AgentSandbox `json:"sandbox,omitempty"`
}

type volEntry struct {
	fp    [32]byte
	entry fleetMachineVolatile
}

type staticEntry struct {
	fp    [32]byte
	entry fleetMachineAgents
}

type fleetWireBuild struct {
	slim   fleetSnapshot
	core   [32]byte
	vol    map[string]volEntry
	static map[string]staticEntry
	ids    []string
}

type fleetSentState struct {
	round  uint64
	valid  bool
	core   [32]byte
	vol    map[string][32]byte
	agents map[string][32]byte
}

func splitFleetForWire(s fleetSnapshot) fleetWireBuild {
	s.AgentsSplit = true
	s.Machines = slices.Clone(s.Machines)
	build := fleetWireBuild{
		slim:   s,
		vol:    make(map[string]volEntry, len(s.Machines)),
		static: make(map[string]staticEntry, len(s.Machines)),
		ids:    make([]string, 0, len(s.Machines)),
	}
	core := s
	core.Machines = slices.Clone(s.Machines)
	for i := range s.Machines {
		m := &s.Machines[i]
		build.ids = append(build.ids, m.ID)
		vol := fleetMachineVolatile{ID: m.ID, Metrics: m.Metrics}
		if !m.LastSeen.IsZero() {
			lastSeen := m.LastSeen
			vol.LastSeen = &lastSeen
		}
		volRaw, err := json.Marshal(vol)
		if err != nil {
			return fleetWireBuild{}
		}
		build.vol[m.ID] = volEntry{fp: sha256.Sum256(volRaw), entry: vol}

		static := fleetMachineAgents{ID: m.ID, AgentCaps: make(map[string]fleetAgentStatic, len(m.Agents))}
		if len(m.SupportedAgents) > 0 {
			static.SupportedAgents = m.SupportedAgents
		}
		m.SupportedAgents = nil
		// Only the slices we edit need copying. Capability and metrics pointers
		// refer to immutable values published by the snapshot builders.
		m.Agents = slices.Clone(m.Agents)
		for j := range m.Agents {
			agent := &m.Agents[j]
			if _, seen := static.AgentCaps[agent.Name]; seen {
				continue
			}
			static.AgentCaps[agent.Name] = fleetAgentStatic{Caps: agent.Caps, Conversation: agent.Conversation, Sandbox: agent.Sandbox}
			agent.Caps, agent.Conversation, agent.Sandbox = nil, nil, nil
		}
		staticRaw, err := json.Marshal(static)
		if err != nil {
			return fleetWireBuild{}
		}
		build.static[m.ID] = staticEntry{fp: sha256.Sum256(staticRaw), entry: static}

		core.Machines[i] = *m
		core.Machines[i].LastSeen = time.Time{}
		core.Machines[i].Metrics = nil
	}
	coreRaw, err := json.Marshal(core)
	if err != nil {
		return fleetWireBuild{}
	}
	build.core = sha256.Sum256(coreRaw)
	return build
}

func (a *App) sendFleetBuilt(c *wsConn, round uint64, legacy wire.Frame, build *fleetWireBuild) {
	c.fleetSendMu.Lock()
	defer c.fleetSendMu.Unlock()
	if round < c.fleetSent.round {
		return
	}
	a.sendFleetTo(c, legacy, build)
	c.fleetSent.round = round
}

// sendFleetTo must run with c.fleetSendMu held. Fingerprints track only frames
// successfully queued for this connection.
func (a *App) sendFleetTo(c *wsConn, legacy wire.Frame, b *fleetWireBuild) {
	enqueue := func(kind string, frame wire.Frame) bool {
		if !c.enqueue(frame) {
			return false
		}
		if a.metrics != nil {
			a.metrics.fleetFrames.WithLabelValues(kind).Inc()
			// Fleet frames have only a type and payload. WriteJSON adds a newline.
			size := len("{\"type\":\"\",\"payload\":}\n") + len(frame.Type) + len(frame.Payload)
			a.metrics.fleetFrameBytes.WithLabelValues(kind).Add(float64(size))
		}
		return true
	}
	if !c.fleetDelta {
		enqueue("legacy", legacy)
		return
	}
	send := func(kind string, typ wire.Type, payload any) bool {
		frame, err := wire.NewFrame(typ, payload)
		return err == nil && enqueue(kind, frame)
	}

	if b.vol == nil {
		return // This view could not be serialized.
	}
	sent := &c.fleetSent
	var agents fleetAgentsPayload
	for _, id := range b.ids {
		entry := b.static[id]
		if prior, ok := sent.agents[id]; !ok || prior != entry.fp {
			agents.Machines = append(agents.Machines, entry.entry)
		}
	}
	if len(agents.Machines) > 0 {
		if !send("agents", wire.TypeFleetAgents, agents) {
			return
		}
		sent.agents = make(map[string][32]byte, len(b.ids))
		for _, id := range b.ids {
			sent.agents[id] = b.static[id].fp
		}
	}

	if !sent.valid || sent.core != b.core {
		if send("snapshot", wire.TypeFleetSnapshot, b.slim) {
			sent.valid, sent.core = true, b.core
			sent.vol = make(map[string][32]byte, len(b.ids))
			for _, id := range b.ids {
				sent.vol[id] = b.vol[id].fp
			}
			for id := range sent.agents {
				if _, visible := b.static[id]; !visible {
					delete(sent.agents, id)
				}
			}
		}
		return
	}

	var delta fleetDeltaPayload
	for _, id := range b.ids {
		entry := b.vol[id]
		if sent.vol[id] != entry.fp {
			delta.Machines = append(delta.Machines, entry.entry)
		}
	}
	if len(delta.Machines) > 0 {
		if send("delta", wire.TypeFleetDelta, delta) {
			for _, entry := range delta.Machines {
				sent.vol[entry.ID] = b.vol[entry.ID].fp
			}
		}
	} else if len(agents.Machines) == 0 {
		send("same", wire.TypeFleetSame, struct{}{})
	}
}
