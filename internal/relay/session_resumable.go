package relay

// session_resumable.go —— 已结束对话的「可恢复」标注：由所属电脑重连时的权威清单对账。

// ReconcileResumable 按 daemon 重连 hello 的 ResumableSessions 集重置某机会话的可恢复标注：
// 集内且已结束 → Resumable=true；该机其余已结束会话 → false（daemon 权威——不在集里即不可恢复，防旧标注残留）。
// 旧 daemon 不报（ids=nil 且 report=false）→ 一律不动（零回归）。report=true 显式区分「报了空集」vs「没报」。
// 返回是否改动了任一标注（调用方据此并入 broadcastFleet 判断）。
//
// ⚠ 调用时序：必须在 reconcileDaemonSessions 的终态化步骤（⓪ EndedSessions Done /
// ① ghost 收口 / ② suspended 复活或收尸）**之后**调——「会话在 daemon 离线期间终结、session.done(Resumable)
// 丢帧」场景下，hello.ResumableSessions 带着该 sid 时 relay 侧可能仍 Suspended（EndedAt==nil），先调会因
// 「未结束」跳过标注；等 ①/② 落完终态再标，可恢复标注才不丢。
func (s *SessionStore) ReconcileResumable(machineID string, ids []string, report bool) bool {
	if !report {
		return false
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	var gone []string
	s.mu.Lock()
	changed := false
	for id, sess := range s.sessions {
		if sess.MachineID != machineID || sess.EndedAt == nil {
			continue
		}
		want := set[id]
		if sess.Resumable != want {
			if sess.Resumable && !want {
				gone = append(gone, id)
			}
			sess.Resumable = want
			changed = true
		}
		sess.resumableUnconfirmed = false
	}
	s.mu.Unlock()
	// 权威清单确认这些对话不可恢复了：释放锁之后再收口它们名下的等待项。
	if s.endHook != nil {
		for _, id := range gone {
			s.endHook(id, false)
		}
	}
	return changed
}

// ResumableUnconfirmed 报告某已结束会话的可恢复标注是否还没经所属电脑重连对账确认（relay 重启之后、电脑尚未重连）。
func (s *SessionStore) ResumableUnconfirmed(sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.sessions[sessionID]
	return ok && sess.EndedAt != nil && !sess.Resumable && sess.resumableUnconfirmed
}
