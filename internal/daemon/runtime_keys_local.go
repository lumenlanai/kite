package daemon

import "github.com/lumenlanai/kite/wire"

// Facts are boot-local, contain no key material, and never survive a key/runtime
// transition. An old process cannot verify the replacement configuration.
func (s *runtimeKeys) localObserver(runtime string) func(wire.AgentRuntimeKeyLocalState) {
	if s == nil || s.service == nil {
		return func(wire.AgentRuntimeKeyLocalState) {}
	}
	st := s.service
	st.mu.Lock()
	changed := st.localRuntime != runtime
	if changed {
		st.localRuntime = runtime
		st.local = wire.AgentRuntimeKeyLocalUnverified
		st.localEpoch++
	}
	epoch := st.localEpoch
	st.mu.Unlock()
	if changed {
		st.changed()
	}
	return func(state wire.AgentRuntimeKeyLocalState) {
		st.mu.Lock()
		current := epoch == st.localEpoch
		if current {
			st.local = state
		}
		st.mu.Unlock()
		if current {
			st.changed()
		}
	}
}

func (s *runtimeKeys) localFact() wire.AgentRuntimeKeyLocalState {
	if s == nil || s.service == nil {
		return wire.AgentRuntimeKeyLocalUnverified
	}
	st := s.service
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.local == "" {
		return wire.AgentRuntimeKeyLocalUnverified
	}
	return st.local
}

func (s *runtimeKeys) resetLocal() {
	if s == nil || s.service == nil {
		return
	}
	st := s.service
	st.mu.Lock()
	st.local = wire.AgentRuntimeKeyLocalUnverified
	st.localEpoch++
	st.mu.Unlock()
}
