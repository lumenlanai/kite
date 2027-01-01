package relay

import "github.com/lumenlanai/kite/wire"

// restoreLaunchFacts 按电脑重连时的补报恢复不入库的启动结论；没报的项保持现值。
func (s *SessionStore) restoreLaunchFacts(machineID string, state wire.SessionLiveState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[state.SessionID]
	if sess == nil || sess.MachineID != machineID || sess.EndedAt != nil {
		return false
	}
	eligible, reason, mode := sess.SecretEligible, sess.SecretReason, sess.PermissionMode
	if state.SecretEligible != nil {
		eligible, reason = *state.SecretEligible, state.SecretReason
	}
	if state.PermissionMode != "" {
		mode = state.PermissionMode
	}
	if eligible == sess.SecretEligible && reason == sess.SecretReason && mode == sess.PermissionMode {
		return false
	}
	sess.SecretEligible, sess.SecretReason, sess.PermissionMode = eligible, reason, mode
	return true
}
