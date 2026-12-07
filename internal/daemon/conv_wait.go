package daemon

import (
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 等你回答（审批 / 选项 / 提问）──────────────────────────────────────────────
//
// 审批卡的内容来自记录里还没有结果的动作；是否真有一个菜单在等，来自原生 hook / OSC9 的证明加上屏幕上
// 已核实的菜单形态（detectTrustedConvMenu）。Codex 的授权卡只来自协议请求（codex_proto_requests.go），不读屏；
// Claude 的 shell 命令审批仍需 hook/OSC9 与完整命令匹配。认不出就不出卡。
// 卡的收起以记录为准：动作有了结果就是答过了（convproj 的 resolveWaitsFor）；菜单从屏幕上消失后，
// 记录在宽限内仍没给结果，才记为撤回。
// 提问卡不在这里：它的题目和选项只来自钩子与记录，终态只来自记录或轮次结束（conv_ask_card.go）。

// convWaitGrace 是菜单消失后等记录给出结果的宽限；提问卡只用它给「已离开」去抖，不据此判取消。
const convWaitGrace = 3 * time.Second

// detectConversationMenu 与 SelectMenu 落地前的「现场仍是这张卡」校验共用同一个识别入口。
func (s *ptySession) detectConversationMenu(screen []byte) (detectedMenu, bool) {
	m, _, ok := detectTrustedConvMenu(s.convVendor, screen, s.convSignal.Load())
	return m, ok
}

// syncConvWaiting 在屏幕重绘、hook 证明与记录到达时核对一次：提问卡走记录 + 钩子（conv_ask_card.go），
// 审批有已核实的菜单就开卡，菜单没了就收卡。
func (s *ptySession) syncConvWaiting() {
	if s.convProj == nil {
		return
	}
	signal := s.convSignal.Load()
	s.convMu.Lock()
	defer s.convMu.Unlock()
	s.syncQuestionLocked(signal)
	s.syncApprovalLocked(signal)
}

func (s *ptySession) syncApprovalLocked(signal *convSignal) {
	if carrierExact(s.convVendor) == carrierCodexProto {
		s.syncCodexApprovalLocked() // codex 的授权卡只认协议请求（codex_proto_requests.go）
		return
	}
	if signal == nil && s.convWaitID == "" {
		return // 没有证明、也没有开着的卡：不用读屏
	}
	var (
		m    detectedMenu
		kind string
		ok   bool
	)
	if signal != nil {
		if screen := s.conversationScreen(); len(screen) > 0 {
			m, kind, ok = detectTrustedConvMenu(s.convVendor, screen, signal)
		}
	}
	if ok {
		id := convInteractionID(m, signal)
		wasGone := !s.convWaitGone.IsZero()
		s.convWaitGone = time.Time{}
		if id == s.convWaitID {
			if wasGone {
				s.convProj.MenuBack(id) // 屏幕一时认不出菜单（误判消失）：重新算「等批准」
			}
			return
		}
		if s.convWaitID != "" {
			s.convProj.ResolveWaiting(s.convWaitID, wire.ConvWaitWithdrawn, "")
		}
		spec := convproj.WaitingSpec{Kind: kind, MenuID: id, Detail: m.prompt} // 已核实的完整命令
		for _, o := range m.options {
			spec.Options = append(spec.Options, wire.ConvOption{Index: o.index, Label: o.label, Hint: o.hint, Hotkey: o.key, Current: o.index == m.highlightIndex})
		}
		// 记录里的这一轮还没读到时卡放不出来：不记成已开，下一次重绘或记录到达时再来（flushConvLines 投影完会补开）。
		if s.convProj.OpenWaiting(spec) {
			s.convWaitID = id
		}
		return
	}
	if s.convWaitID == "" {
		return
	}
	s.revokeResolvedConvSignal(s.convWaitID, "")
	now := time.Now()
	if s.convWaitGone.IsZero() {
		s.convWaitGone = now
		// 菜单没了：这张卡认领的动作不再算「等批准」，按真实状态显示（批准后在跑的命令此刻才显示为执行中）。
		s.convProj.MenuGone(s.convWaitID)
		return
	}
	if now.Sub(s.convWaitGone) >= convWaitGrace {
		// 宽限到点：认领的动作还在执行（批准后正在跑）记「已处理」，否则才是撤回。
		s.convProj.ExpireWaitGrace(s.convWaitID)
		s.convWaitID, s.convWaitGone = "", time.Time{}
	}
}
