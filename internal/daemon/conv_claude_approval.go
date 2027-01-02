package daemon

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// approvalAutoModeRuleRE 认「用户设置里的先问规则盖过自动档」这一句普通说明，整段匹配。规则名是外部输入：
// 只认「工具名」或「工具名(条件)」的写法，条件里不许再带括号、长度有限。
var approvalAutoModeRuleRE = regexp.MustCompile(`^Rule [A-Za-z][A-Za-z0-9_-]*(?:\([^()]{0,200}\))? from (?:[a-z]+ ){1,3}settings overrides auto mode\. /permissions to let auto mode decide$`)

// approvalRuleHeadRE 认那一句开头的规则名。条件必须在同一行里闭合：跨行的括号分不清是条件还是另起的提示。
var approvalRuleHeadRE = regexp.MustCompile(`^Rule [A-Za-z][A-Za-z0-9_-]*(?:\([^()]{0,200}\))?(?: |$)`)

// claudeWarningArea 读警示区：lines 是收尾横线与问句之间的那几行。命令框里除了几句已知的普通说明，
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
	// 危险提示与倒计时一律高风险，折行的规则说明吞不掉它们。
	high := strings.Contains(joined, "will automatically block this request in") ||
		slices.ContainsFunc(rows, func(row string) bool { return strings.HasPrefix(row, "Dangerous ") }) ||
		// 命令框里带 ⚠ 的行先逐行认出来，跳过规则说明时带不过去。
		commandBox && slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, "⚠") })
	for i := 0; commandBox && i < len(rows); i++ {
		if rows[i] == "/permissions to update rules" {
			continue
		}
		if strings.HasPrefix(rows[i], "Rule ") { // 长规则名会折行
			if j := claudeAutoModeRuleEnd(rows, i); j >= 0 {
				i = j
				continue
			}
			j := i
			for j < len(rows) && !strings.HasSuffix(rows[j], "says to ask.") {
				j++
			}
			// 夹着自动档那句却没整段认出来的，不能被后面另一条规则带过去。
			if j < len(rows) && !strings.Contains(strings.Join(rows[i:j+1], " "), "overrides auto mode") {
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

// claudeAutoModeRuleEnd 返回从 rows[start] 起折行拼成那一句普通说明的末行下标，不是那一句时返回 -1。
func claudeAutoModeRuleEnd(rows []string, start int) int {
	if !approvalRuleHeadRE.MatchString(rows[start]) {
		return -1
	}
	for end := start; end < len(rows); end++ {
		if approvalAutoModeRuleRE.MatchString(strings.Join(rows[start:end+1], " ")) {
			return end
		}
	}
	return -1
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

// claudeCountdown 只从按边界解析出的警示区读倒计时；命令正文、旧输出里的同样文字不算。没有返回 0。
func claudeCountdown(screen []byte) time.Duration {
	lines := strings.Split(convCanonicalScreen(screen), "\n")
	question := convUniqueTitle(lines, "Do you want to proceed?")
	closing := lastCommandBorder(lines[:max(question, 0)])
	if closing < 0 {
		return 0
	}
	return claudeWarningArea(lines[closing+1:question], true).autoDeny
}
