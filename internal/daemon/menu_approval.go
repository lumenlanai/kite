package daemon

import (
	"regexp"
	"slices"
	"strconv"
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
	approvalWidensRE = regexp.MustCompile(`(?i)^(yes\b\W+\S|approve\b.*\b(session|always)\b)|don[’']t ask again|\balways\b`)
)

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

// claudeWarningArea 读警示区：lines 是收尾横线与问句之间的那几行。命令框里除了两句已知的普通说明，
// 有任何别的内容都算高风险，不认具体措辞；其他工具的框只认危险提示与倒计时两种写法。
func claudeWarningArea(lines []string, commandBox bool) *menuApproval {
	var rows []string
	for _, line := range lines {
		row := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "│"))
		if row != "" {
			rows = append(rows, row)
		}
	}
	a := &menuApproval{risk: wire.ApprovalRiskNormal}
	joined := strings.Join(rows, " ")
	if match := approvalCountdownRE.FindStringSubmatch(joined); match != nil {
		minutes, _ := strconv.Atoi(match[1])
		seconds, _ := strconv.Atoi(match[2])
		a.autoDeny = time.Duration(minutes)*time.Minute + time.Duration(seconds)*time.Second
	}
	high := !commandBox && (strings.Contains(joined, "will automatically block this request in") ||
		slices.ContainsFunc(rows, func(row string) bool { return strings.HasPrefix(row, "Dangerous ") }))
	for i := 0; commandBox && i < len(rows); i++ {
		if rows[i] == "/permissions to update rules" {
			continue
		}
		if strings.HasPrefix(rows[i], "Rule ") { // 长规则名会折行
			j := i
			for j < len(rows) && !strings.HasSuffix(rows[j], "says to ask.") {
				j++
			}
			if j < len(rows) {
				i = j
				continue
			}
		}
		high = true
	}
	if high {
		a.risk = wire.ApprovalRiskHigh
		a.note = truncateACPRunes(convMaskBeforeClip(strings.Join(rows, "\n")), riskNoteMax)
	}
	return a
}

// claudeCollapsedBox 认终端装不下、被收起一截的命令框（`↑ N more lines`）。标题这时看不到，改为同时要求：
// 收尾横线看得见且警示区完整、看得见的命令行是钩子命令的后缀、问句唯一、编号从 1 连续、光标恰好一个。
// 只给 Yes / No，由钩子作答，不按键。
func claudeCollapsedBox(screen []byte, command string) (detectedMenu, bool) {
	text := convCanonicalScreen(screen)
	lines := strings.Split(strings.TrimRight(text, " \n"), "\n")
	footer := len(lines) - 1
	if footer < 0 || !claudeApprovalFooter(strings.TrimSpace(lines[footer])) || !slices.ContainsFunc(lines[:footer], approvalCollapsedRE.MatchString) {
		return detectedMenu{}, false
	}
	if _, input := tuiInputBox("claude-code", []byte(text)); input {
		return detectedMenu{}, false
	}
	question := convUniqueTitle(lines, "Do you want to proceed?")
	closing := lastCommandBorder(lines[:max(question, 0)])
	if closing < 0 || slices.ContainsFunc(lines[closing:question], approvalCollapsedRE.MatchString) {
		return detectedMenu{}, false
	}
	start := lastCommandBorder(lines[:closing]) + 1
	shown := slices.DeleteFunc(slices.Clone(lines[start:closing]), approvalCollapsedRE.MatchString)
	rows, ok := convClaudeCommandRows(shown)
	squash := func(v string) string { return strings.Join(strings.Fields(v), "") }
	if visible := squash(strings.Join(rows, "\n")); !ok || visible == "" || !strings.HasSuffix(squash(command), visible) {
		return detectedMenu{}, false
	}
	count, cursors, allow, deny := 0, 0, 0, 0
	for _, line := range lines[question+1 : footer] {
		if strings.TrimSpace(line) == "" || approvalCollapsedRE.MatchString(line) {
			continue
		}
		match := claudeApprovalOptionRE.FindStringSubmatch(line)
		if match == nil || match[2] != strconv.Itoa(count+1) {
			return detectedMenu{}, false
		}
		count++
		if match[1] != "" {
			cursors++
		}
		switch label := strings.TrimSpace(match[3]); {
		case label == "Yes":
			allow++
		case approvalDenyLabel(label):
			deny++
		}
	}
	if cursors != 1 || allow != 1 || deny != 1 {
		return detectedMenu{}, false
	}
	return detectedMenu{
		style: wire.TermMenuStyleNumbered, highlightIndex: -1,
		options:  []menuOpt{{index: 0, key: "1", label: "Yes"}, {index: 1, key: "2", label: "No"}},
		approval: claudeWarningArea(lines[closing+1:question], true),
	}, true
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
		// 工具确认框：和对话卡同一份核对结果，让读菜单的智能体也看得到是哪个工具、什么参数。
		if signal := s.convSignal.Load(); signal != nil && signal.tool != nil {
			if verified, _, matched := detectTrustedConvMenu(s.convVendor, s.conversationScreen(), signal); matched {
				ev.Prompt = truncateACPRunes(signal.tool.Name+"\n"+verified.prompt, 499) // 参数已遮盖
			}
		}
		ev.Options, ev.HighlightIndex = offeredMenuOptions(m)
	}
	if f, err := wire.NewFrame(wire.TypeTermMenu, ev); err == nil {
		s.sup.emit(f)
	}
}

// setApproval 把风险、警示原文与自动拒绝时刻放到对话卡上。
func (w *permissionWait) setApproval(a *menuApproval) {
	w.risk, w.riskNote = a.risk, a.note
	if w.autoDenyAt == 0 && a.autoDeny > 0 {
		w.autoDenyAt = time.Now().Add(a.autoDeny).UnixMilli()
	}
}
