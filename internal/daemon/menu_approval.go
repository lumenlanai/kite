package daemon

import (
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── 命令审批框：认出来、打标记 ───────────────────────────────────────────────
//
// 标记只在电脑端这一处产生（wire.TermApproval），服务端原样转发。有标记 = 命令审批；没有 = 普通提问或其他菜单。
// 风险看命令框收尾横线与问句之间的警示区，不解析命令本身。

// relayAcks 是当前连接上服务端声明过的能力，断线清零。
type relayAcks struct {
	shellsEnabled   atomic.Bool
	menuApprovalAck atomic.Bool // 认得审批标记
}

// menuApproval 是识别结果里的审批信息；发帧时才按选项算出「拒绝」的编号。
type menuApproval struct {
	risk, note string
	autoDeny   time.Duration // 屏上倒计时还剩多久；没有倒计时为 0
}

const riskNoteMax = 300

var (
	approvalCollapsedRE = regexp.MustCompile(`^\s*[↑↓] \d+ more lines?$`)
	approvalCountdownRE = regexp.MustCompile(`will automatically block this request in (\d+):(\d{2})`)
	// 扩大后续权限的项。裸的「Yes」只同意这一次。
	approvalWidensRE = regexp.MustCompile(`(?i)^yes\b\W+\S|don[’']t ask again|\balways\b`)
)

// approvalWidens：以 Approve 开头的项，只有单独的「Approve」和「Approve once」是只同意这一次。
func approvalWidens(label string) bool {
	lower := strings.ToLower(strings.TrimSpace(label))
	return approvalWidensRE.MatchString(label) || strings.HasPrefix(lower, "approve") && lower != "approve" && lower != "approve once"
}

func approvalDenyLabel(label string) bool {
	return label == "No" || strings.HasPrefix(label, "No, ") || label == "Reject"
}

// termApproval 把识别结果换成帧上的标记；collapsed 是这一框被终端收起过。
func termApproval(a *menuApproval, m detectedMenu, collapsed bool) *wire.TermApproval {
	if a == nil {
		return nil
	}
	mark := &wire.TermApproval{Risk: a.risk, OwnerOnly: collapsed || a.risk != wire.ApprovalRiskNormal}
	denies := 0
	for _, o := range m.options {
		if approvalDenyLabel(o.label) {
			index := o.index
			mark.DenyIndex, denies = &index, denies+1
		}
	}
	if denies != 1 {
		mark.DenyIndex = nil
	}
	return mark
}

// lastCommandBorder 是最后一条命令框虚线的行号，没有返回 -1。
func lastCommandBorder(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if convCommandBorder(lines[i]) {
			return i
		}
	}
	return -1
}

// emitMenu 把探测结果构造成 wire.TermMenu 上行（只直播不落库，对标 term.output）。
// ok=false → Options=nil、MenuID=""（菜单消失，web 清 chips）。
func (s *ptySession) emitMenu(m detectedMenu, ok bool) {
	ev := wire.TermMenu{SessionID: s.sessionID, HighlightIndex: -1, Options: []wire.TermMenuOption{}}
	if ok {
		ev.MenuID = menuSig(m)
		ev.Style = m.style
		ev.Prompt = m.prompt
		ev.Multi = m.multi
		ev.Approval = termApproval(m.approval, m, false)
		// 和对话卡同一份核对结果：带上那张卡的编号；标记也取同一帧画面的，编号与风险不会错配。
		if signal := s.convSignal.Load(); signal != nil {
			if verified, _, matched := detectTrustedConvMenu(s.convVendor, s.conversationScreen(), signal); matched {
				ev.ConvMenuID = convInteractionID(verified, signal)
				if verified.approval != nil {
					ev.Approval = termApproval(verified.approval, verified, false)
				}
				if signal.tool != nil { // 工具确认框：让读菜单的智能体也看得到是哪个工具、什么参数
					ev.Prompt = truncateACPRunes(signal.tool.Name+"\n"+verified.prompt, 499) // 参数已遮盖
				}
			}
		}
		ev.Options, ev.HighlightIndex = offeredMenuOptions(m)
	}
	s.menuMu.Lock()
	s.lastMenuConvID = ev.ConvMenuID
	s.menuMu.Unlock()
	if f, err := wire.NewFrame(wire.TypeTermMenu, ev); err == nil {
		s.sup.emit(f)
	}
}

// relinkMenuFrame：菜单帧可能先于证明发出、没带这张卡的编号，而去抖按菜单签名不会重发；开卡后补发一次。
func (s *ptySession) relinkMenuFrame(cardID string) {
	s.menuMu.Lock()
	stale := s.lastMenuSig != "" && s.lastMenuConvID != cardID
	if stale {
		s.lastMenuSig = ""
	}
	s.menuMu.Unlock()
	if stale {
		go s.detectMenuScreen(nil) // 调用方持 convMu
	}
}

// setApproval 把风险、警示原文与自动拒绝时刻放到对话卡上。
func (w *permissionWait) setApproval(a *menuApproval) {
	w.risk, w.riskNote = a.risk, a.note
	if w.autoDenyAt == 0 && a.autoDeny > 0 {
		w.autoDenyAt = time.Now().Add(a.autoDeny).UnixMilli()
	}
}

// permissionMenuFrame 是钩子卡的菜单帧。收起的框带不带可点项，看发帧这一刻服务端认不认得审批标记：
// 不认得就仍按认不出发，不让它多出智能体点得动的项。
func (s *ptySession) permissionMenuFrame(w *permissionWait) (wire.Frame, error) {
	offered := w.offered
	if w.collapsed && !s.sup.menuApprovalAck.Load() {
		offered = []wire.TermMenuOption{}
	}
	return wire.NewFrame(wire.TypeTermMenu, wire.TermMenu{SessionID: s.sessionID, MenuID: w.id, Style: wire.TermMenuStyleNumbered,
		Prompt: truncateACPRunes(w.record.Tool+"\n"+w.detail, 499), Options: offered, HighlightIndex: -1, Approval: w.approval})
}

// resendMenus 在认过服务端能力之后，给停在菜单上的会话补发当前帧：服务端重启后手上没有帧。
// 已经答过、已经收起的不补。
func (p *ProcSupervisor) resendMenus() {
	p.mu.Lock()
	var sessions []*ptySession
	for _, candidate := range p.sessions {
		if s, ok := candidate.(*ptySession); ok {
			sessions = append(sessions, s)
		}
	}
	p.mu.Unlock()
	for _, s := range sessions {
		s.convMu.Lock()
		w := s.permWait
		if w != nil && w.options != nil && !w.taken && w.goneAt.IsZero() {
			if f, err := s.permissionMenuFrame(w); err == nil {
				p.emit(f) // 和开卡同一条发送路径，只入队
			}
		}
		s.convMu.Unlock()
		if w == nil {
			s.menuMu.Lock()
			s.lastMenuSig = ""
			s.menuMu.Unlock()
			s.detectMenuScreen(nil)
		}
	}
}
