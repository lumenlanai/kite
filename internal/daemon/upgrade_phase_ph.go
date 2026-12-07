package daemon

// phaseUpgradeDSHBusy reads the process's serialized ACP state. Output bytes
// do not indicate whether a turn is still running; a turn waiting for a user
// answer remains active even if it has produced no output for a long time.
func phaseUpgradeDSHBusy(s *acpSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == dshStarting || s.turnRunningLocked()
}
