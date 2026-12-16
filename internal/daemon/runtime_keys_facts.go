package daemon

import (
	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/wire"
)

// v2 reports injection admission and independent local facts, never authority or cached identities.
func (l *RelayLink) withRuntimeKeyFacts(agents []wire.AgentInfo) []wire.AgentInfo {
	if l.runtimeKeys == nil {
		return agents
	}
	reason := l.runtimeKeys.unavailableReason()
	facts := wire.AgentRuntimeKeyFacts{Inject: reason != "guard_unavailable", MachineReason: wire.AgentRuntimeKeyMachineReason(reason), Local: l.runtimeKeys.localFact()}
	next := append([]wire.AgentInfo(nil), agents...)
	for i := range next {
		next[i].RuntimeKey = nil
		if usesPlanKey(wire.VendorOf(next[i].Name)) {
			copy := facts
			next[i].RuntimeKey = &copy
		}
	}
	return next
}

func (l *RelayLink) runtimeHello(h wire.Hello) wire.Hello {
	l.upgradeMu.Lock()
	_ = l.loadUpgradeRunsLocked()
	h.UpgradeRunID = l.upgradeRunID
	if progress := l.upgradeProgressSnap.Load(); progress != nil {
		h.UpgradeInProgress = progress.InProgress
		h.UpgradeRunID = progress.RunID
	}
	l.upgradeMu.Unlock()
	if h.UpgradeRunID == "" {
		if dir, err := exeDir(); err == nil {
			if p, present, _ := selfupdate.ReadPending(dir); present {
				h.UpgradeRunID = p.RunID
			}
		}
	}
	if l.runtimeKeys != nil {
		h.BootID = l.runtimeKeys.service.deps.BootID
	}
	return h
}

func (l *RelayLink) emitRuntimeKeyFacts() {
	if frame, err := wire.NewFrame(wire.TypeAgentsUpdated, l.reportedCustomAgents(l.currentAgents())); err == nil {
		l.emit(frame)
	}
}

func markReadinessCapability(agents []wire.AgentInfo) []wire.AgentInfo {
	for i := range agents {
		if agentRows[wire.VendorOf(agents[i].Name)].plan.readiness {
			supported := true
			agents[i].Readiness = &supported
		}
	}
	return agents
}
