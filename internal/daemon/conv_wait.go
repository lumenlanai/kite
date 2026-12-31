package daemon

import (
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 等你回答（审批 / 选项 / 提问）──────────────────────────────────────────────
//
// 审批卡的内容来自记录里还没有结果的动作；是否真有一个菜单在等，来自原生 hook / OSC9 的证明加上屏幕上
// 已核实的菜单形态（detectTrustedConvMenu）。Codex 的授权卡只来自协议请求（codex_proto_requests.go），不读屏；
// Claude 的 shell 命令审批仍需 hook/OSC9 与完整命令匹配；工具审批需钩子带来的工具与参数和屏上一框对得上。
// 认不出或对不上的确认框出一张没有按钮的卡，请用户到终端处理；那一框消失时这张卡整张撤掉。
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
	s.syncRunAnywayLocked()
}

func (s *ptySession) syncApprovalLocked(signal *convSignal) {
	if s.permWait != nil {
		s.syncPermissionLocked() // 授权钩子正接着这一次：原来的识别路径不参与
		return
	}
	if carrierExact(s.convVendor) == carrierCodexProto {
		s.syncCodexApprovalLocked() // codex 的授权卡只认协议请求（codex_proto_requests.go）
		return
	}
	if signal == nil && s.convWaitID == "" {
		return // 没有证明、也没有开着的卡：不用读屏
	}
	screen, syncing := s.readConvScreen()
	if syncing {
		// 半帧：不撤信号、不记消失、不收卡。已在宽限里的话这次到点不能白过，再排一次。
		if s.convWaitID != "" && !s.convWaitGone.IsZero() {
			s.recheckConvWaitLocked()
		}
		return
	}
	var (
		m      detectedMenu
		kind   string
		ok     bool
		manual bool // 在等确认，但这一框认不出或和记录对不上：卡上不给按钮，请用户到终端处理
	)
	if signal != nil {
		if len(screen) > 0 {
			m, kind, ok = detectTrustedConvMenu(s.convVendor, screen, signal)
			// 确认框顶掉输入框；输入框还在就说明没有框停在屏上。
			if !ok && signal.Hook && signal.Kind == "approval" && carrierExact(s.convVendor) == carrierClaudeTx {
				_, input := tuiInputBox(s.convVendor, []byte(convCanonicalScreen(screen)))
				manual = !input && strings.TrimSpace(stripANSI(screen)) != ""
			}
		}
	}
	if ok || manual {
		id := convInteractionID(m, signal)
		if manual {
			m, kind, id = detectedMenu{}, wire.ConvWaitApproval, fmt.Sprintf("conv:%d%s", signal.generation, convproj.ManualWaitSuffix)
		}
		wasGone := !s.convWaitGone.IsZero()
		s.convWaitGone = time.Time{}
		if id == s.convWaitID {
			if wasGone {
				s.convProj.MenuBack(id) // 屏幕一时认不出菜单（误判消失）：重新算「等批准」
			}
			return
		}
		// 同一次授权钩子下的两个编号是同一框重画；认不全的那一框分不出是不是新框。
		redrawn := !manual && signal != nil && strings.HasPrefix(s.convWaitID, fmt.Sprintf("conv:%d:", signal.generation))
		spec := convproj.WaitingSpec{Kind: kind, MenuID: id, Detail: m.prompt} // 已核实的完整命令
		if a := m.approval; a != nil {
			spec.Risk, spec.RiskNote = a.risk, a.note
			if a.autoDeny > 0 {
				spec.AutoDenyAt = time.Now().Add(a.autoDeny).UnixMilli()
			}
		} else if manual {
			spec.Risk = wire.ApprovalRiskUnknown
		}
		if call := signal.tool; call != nil && (ok || call.titled(convCanonicalScreen(screen))) {
			spec.Tool = call.Name
		}
		for _, o := range m.options {
			spec.Options = append(spec.Options, wire.ConvOption{Index: o.index, Label: o.label, Hint: o.hint, Hotkey: o.key, Current: o.index == m.highlightIndex})
		}
		// 记录里的这一轮还没读到时卡放不出来：不记成已开，下一次重绘或记录到达时再来（flushConvLines 投影完会补开）。
		opened := s.convProj.OpenWaiting(spec)
		if s.convWaitID != "" {
			s.convProj.SupersedeWaiting(s.convWaitID, id, redrawn) // 新卡放出来之后再收旧卡，才比得出是不是同一个动作
		}
		if opened {
			s.convWaitID = id
			if !manual {
				s.relinkMenuFrame(id)
			}
		}
		return
	}
	if s.convWaitID == "" {
		return
	}
	s.revokeResolvedConvSignal(s.convWaitID, "")
	if strings.HasSuffix(s.convWaitID, convproj.ManualWaitSuffix) {
		s.convProj.ResolveWaiting(s.convWaitID, wire.ConvWaitWithdrawn, "") // 没有可记的结论：整张撤掉
		s.convWaitClosedLocked()
		return
	}
	now := time.Now()
	if s.convWaitGone.IsZero() {
		s.convWaitGone = now
		// 菜单没了：这张卡认领的动作不再算「等批准」，按真实状态显示（批准后在跑的命令此刻才显示为执行中）。
		s.convProj.MenuGone(s.convWaitID)
	}
	if now.Sub(s.convWaitGone) >= convWaitGrace {
		// 宽限到点：认领的动作还在执行（批准后正在跑）记「已处理」，否则才是撤回。
		s.convProj.ExpireWaitGrace(s.convWaitID)
		s.convWaitClosedLocked()
		return
	}
	s.recheckConvWaitLocked()
}

// convWaitClosedLocked 收掉当前的审批卡（持 convMu），并叫醒等着的送达：框收掉后画面可能从此静止，
// 没有别的事件会让它们再判断一次。
func (s *ptySession) convWaitClosedLocked() {
	s.convWaitID, s.convWaitGone = "", time.Time{}
	s.sup.wakeDeliveries(s.sessionID)
}

// recheckConvWaitLocked 排一次宽限到点的重算（持 convMu）：框收掉后画面可能从此静止，没有下一次输出、钩子或记录。
// 回调只按当时的状态重算一遍，卡换了、框回来了都不会被它误收；还没满宽限就再排。
func (s *ptySession) recheckConvWaitLocked() {
	if s.convWaitTimer || s.closed.Load() || s.doneReported.Load() {
		return
	}
	s.convWaitTimer = true
	// 下限 500 毫秒：满了宽限却正好读不到屏时，不空转。
	// poll-ok: 主信号是屏幕变化、钩子与记录，这里只补一次到期重算。
	time.AfterFunc(max(time.Until(s.convWaitGone.Add(convWaitGrace))+100*time.Millisecond, 500*time.Millisecond), func() {
		s.convMu.Lock()
		s.convWaitTimer = false
		s.convMu.Unlock()
		s.syncConvWaiting()
	})
}
