package daemon

import (
	"github.com/lumenlanai/kite/wire"
)

// replayConvState 在每次连上 relay 后，把每个对话此刻的两件事重报一遍（wire.CapConvTurnReplayV1）：
//
//   - 最近一次的一轮边界（conv.turn）。断线期间报的「这一轮结束了」会丢在死连接上；不重报的话，relay 只能把
//     「在跑」一律判作丢失，网页上的话就绕过「待发送」直接送进终端。relay 按 TurnKey 去重，重报不会让一轮结束两次。
//   - 提问卡此刻的状态。卡答完后的「已收起」同样会丢在死连接上，侧栏于是一直显示「等你回复」。卡还开着就整张重发，
//     已收起就发一次收起（relay 按批次编号去重，没有卡的会话收到收起也只是空操作）。
func (p *ProcSupervisor) replayConvState() {
	p.mu.Lock()
	var sessions []*ptySession
	for _, session := range p.sessions {
		if s, ok := session.(*ptySession); ok && s.convVendor != "" {
			sessions = append(sessions, s)
		}
	}
	p.mu.Unlock()
	for _, s := range sessions {
		if s.waitDone.Load() {
			continue
		}
		if t := s.lastConvTurn.Load(); t != nil {
			s.emitConvFrame(wire.TypeConvTurn, *t)
		}
		s.replayQuestionCard()
	}
}

// replayQuestionCard 重报从原生记录投影出来的提问卡：开着就整张重发，没有就发一次收起。
func (s *ptySession) replayQuestionCard() {
	if s.sup == nil {
		return
	}
	s.convMu.Lock()
	defer s.convMu.Unlock()
	if s.convProj != nil && s.askInfo.Load() != nil {
		if item, ok := s.convProj.OpenQuestionItem(); ok {
			// 清掉「已发过」的记号，publishQuestionCardLocked 才会把同一张卡再发一遍。
			s.askInfo.Store(nil)
			s.askQuestionsSent, s.askQuestionsSig = false, ""
			s.publishQuestionCardLocked(&item)
			return
		}
	}
	s.askInfo.Store(nil)
	s.askQuestionsSent, s.askQuestionsSig = false, ""
	s.emitQuestionsFrame(wire.TermQuestions{SessionID: s.sessionID, Questions: []wire.Question{}, OpenKeys: []string{}})
}
