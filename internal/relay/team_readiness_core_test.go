package relay

import "testing"

func TestTeamReadinessInvalidationAdvancesEpoch(t *testing.T) {
	core := newTestApp()
	const machine = "m-team-readiness"
	key := agentRunOptionsKey(machine, "deepseek")
	cache := core.agentReadiness
	cache.mu.Lock()
	before := cache.epochs[key]
	cache.mu.Unlock()
	core.Agents().InvalidateReadiness(machine)
	cache.mu.Lock()
	after := cache.epochs[key]
	cache.mu.Unlock()
	if after != before+1 {
		t.Fatalf("readiness epoch: %d → %d", before, after)
	}
}
