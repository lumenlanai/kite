package daemon

import (
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 对话中途切换模型时使用的各智能体能力表。
//
// 切换事务（term_switch_model.go）的骨架不分家：持送达锁与输入锁、暂存草稿、逐键等屏幕、30 秒上限、配置守卫。
// 每一家只有这里的数据与「怎么读那一家的屏幕」不同。新增一家就在 agentRows 的 tty.switchSpec 登记，不改事务；
// **没有真机核实过的家不进表**——按键序列与屏幕措辞是逐家核实出来的，编一份没核实过的，
// 换来的是在用户输入框里乱按（copilot / codebuddy / qoder 等都没有核实，relay 据此不给它们开放入口）。
//
// 核实记录（原始记录在行动档案，隔离配置目录，用户自己的配置全程没动）：
//   - claude 2.1.310：`/model ⏎` → 选择器（光标起始在当前模型那一行，当前项带 ✔）→ ↑/↓ 移动 → ←/→ 调深度 → `s` 仅本会话；
//     回显 ``Set model to `Opus 5.5` for this session only with `high` effort``，settings.json 字节不变。
//     在选择器里按回车是「存成默认」（回显含 `saved as your default for new sessions`）。
//   - claude 2.1.310 / 2.1.331：当前模型有缓存时，按 `s` 后弹出 Switch model? 确认，光标默认在 Yes，回车确认；
//     答完后的回显可能不带深度。
//   - codex 不在这张表里：它走官方接口换模型（thread/settings/update，codex_proto_requests.go），不打 /model。

type switchSpec struct {
	effortCommand  string
	effortPersists bool
	stashDraft     bool
	echoValue      func(string) (string, bool)
	echoAlias      func(string, string) bool

	// command 是进选择器的斜杠命令文本（不含回车）。
	command string
	// slashMenuTop 判断键入命令后，补全菜单首项就是这条命令（回车才是「执行」而不是「选中别的补全项」）。nil = 这一家没有这一步。
	slashMenuTop func(lines []string) bool
	// drive 在选择器流程里按键并读屏，只负责「选好、按下 s、读到回显」之前的部分；见 term_switch_model.go。
	drive func(tx *switchTx) switchDrive
	// sessionOnlyEcho 判断一条回显是不是「只对本会话生效」；不是就说明被存成了这台电脑的默认设置，要还原配置。
	sessionOnlyEcho func(echo switchEcho) bool
	// echoes 取出屏幕上所有切换回显（用来和事务开始时的数量比，认出「这一次新出的那一条」）。
	echoes func(lines []string) []switchEcho
	// snapshotModel 把回显里的模型换成可上报的具体取值；换不出来（别名、认不出的展示名）返回 false，由记录里的回复补。
	snapshotModel func(echo switchEcho) (string, bool)
}

func switchSpecFor(vendor string) (switchSpec, bool) {
	if spec := agentRows[wire.VendorOf(vendor)].tty.switchSpec; spec != nil {
		return *spec, true
	}
	return switchSpec{}, false
}

// switchEcho 是屏幕上一条切换回显。
type switchEcho struct {
	display   string // claude：展示名（Opus 5.5）
	effort    string // 回显里写出的深度取值（可空）
	persisted bool   // 被存成了默认设置（claude：saved as your default）
}

type switchConfirm struct {
	display   string
	cursorYes bool
}

// switchPickerRow 是选择器里的一行。
type switchPickerRow struct {
	number  int
	display string // 屏上展示名
	value   string // 可传取值；认不出为空
	cursor  bool   // 光标行
	current bool   // 当前正在用的那一项
}

// ── claude ───────────────────────────────────────────────────────────────────

const (
	claudePickerMarker   = "select model"
	claudeBarAutoOn      = "auto mode on"
	claudeBarAutoUnavail = "auto mode unavailable for this model"
	claudeBarManualOn    = "manual mode on"
)

var (
	// `  ❯ 2.  Opus 5.5 ✔             For complex work…`；行首的 ❯ 是光标，↑/↓ 是「上下还有更多」的提示。
	claudePickerRow      = regexp.MustCompile(`^\s*(?:(❯)|[↑↓])?\s*(\d+)\.\s+(.+?)\s*$`)
	claudeConfirmYes     = regexp.MustCompile(`^\s*(❯)?\s*1\.\s+Yes, switch to (.+?)\s*$`)
	claudeConfirmNo      = regexp.MustCompile(`^\s*(❯)?\s*2\.\s+No, go back\s*$`)
	claudeNumberedOption = regexp.MustCompile(`^\s*(?:[❯↑↓]\s*)?\d+[.)]`)
	// `◐ Medium effort (default) ←/→ to adjust`、`● High effort ←/→ to adjust`
	claudeEffortRow = regexp.MustCompile(`^\s*\S+\s+(.+?)\s+effort(?:\s+\(default\))?\s+←/→ to adjust\s*$`)
	// 回显在屏幕上是渲染过的文字（行内代码的反引号被样式取代、屏上看不到：`Set model to Sonnet 5.5 for this session only`），
	// 在记录文件里才带反引号。两种写法都认（2.1.310 真机：只认带反引号的写法，屏上永远读不到回显）。
	claudeEchoRe       = regexp.MustCompile("Set model to (?:`([^`]+)`|(.+?))\\s+(for this session only|and saved as your default for new sessions)(?:\\s+with (?:`([^`]+)`|(\\S+)) effort)?")
	claudeEffortEchoRe = regexp.MustCompile("^Set effort level to (?:`([^`]+)`|([a-z]+))(?: \\((?:saved as your default for new sessions|this session only)\\))?:")
	gapRe              = regexp.MustCompile(`\s{2,}`)
)

// claudeEffortNames：选择器深度行上的档名 → 取值。表外的档名认不出，不猜。
var claudeEffortNames = map[string]string{
	"low": "low", "medium": "medium", "high": "high", "extra high": "xhigh", "xhigh": "xhigh", "max": "max",
}

// switchEffortOrder 是各家深度档位由低到高的次序（←/→、↑/↓ 的方向据此定）。
var switchEffortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func effortRank(v string) int {
	for i, e := range switchEffortOrder {
		if e == v {
			return i
		}
	}
	return -1
}

// claudeSlashMenuTop：键入 /model 后，输入框下方补全菜单的首项是 `❯ /model   说明…`（箭头后面还有说明文字，
// 与输入框那一行 `❯ /model` 区分开）。
func claudeSlashMenuTop(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if rest, ok := strings.CutPrefix(t, "❯ /model"); ok && strings.TrimSpace(rest) != "" && (rest[0] == ' ' || rest[0] == '\t') {
			return true
		}
	}
	return false
}

// parseClaudePicker 解析 `/model` 选择器的行。ok=false 表示屏上没有选择器。
func parseClaudePicker(lines []string) (rows []switchPickerRow, ok bool) {
	header := -1
	for i, l := range lines {
		if strings.Contains(strings.ToLower(l), claudePickerMarker) {
			header = i
		}
	}
	if header < 0 {
		return nil, false
	}
	for _, l := range lines[header+1:] {
		m := claudePickerRow.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		name := gapRe.Split(strings.TrimSpace(m[3]), 2)[0]
		row := switchPickerRow{cursor: m[1] != "", current: strings.Contains(name, "✔")}
		row.number = atoiSafe(m[2])
		row.display = strings.TrimSpace(strings.ReplaceAll(name, "✔", ""))
		row.value, _ = claudeModelValue(row.display)
		rows = append(rows, row)
	}
	return rows, true
}

func parseClaudeSwitchConfirm(lines []string) (switchConfirm, bool) {
	header := -1
	for i, line := range lines {
		if strings.Contains(strings.ToLower(line), claudePickerMarker) {
			return switchConfirm{}, false
		}
		if strings.TrimSpace(line) == "Switch model?" {
			if header >= 0 {
				return switchConfirm{}, false
			}
			header = i
		}
	}
	if header < 0 {
		return switchConfirm{}, false
	}
	// 裁定 MSI-1：原生说明和空行可落在标题与选项之间，两个选项须连续且都在六行内。
	for i := header + 1; i+1 < min(len(lines), header+7); i++ {
		if yes := claudeConfirmYes.FindStringSubmatch(lines[i]); yes != nil {
			if no := claudeConfirmNo.FindStringSubmatch(lines[i+1]); no != nil && strings.TrimSpace(yes[2]) != "" {
				return switchConfirm{display: strings.TrimSpace(yes[2]), cursorYes: yes[1] != "" && no[1] == ""}, true
			}
			return switchConfirm{}, false
		}
		if claudeNumberedOption.MatchString(lines[i]) {
			return switchConfirm{}, false
		}
	}
	return switchConfirm{}, false
}

// claudeEffortState 读选择器里深度那一行。
//
//	present     屏上有深度行或「不支持」行
//	unsupported 光标所在模型没有深度（`Effort not supported for …`）
//	level       当前档位取值（认不出档名为空）
func claudeEffortState(lines []string) (level string, present, unsupported bool) {
	for _, l := range lines {
		if strings.Contains(strings.ToLower(l), "effort not supported") {
			return "", true, true
		}
		if m := claudeEffortRow.FindStringSubmatch(l); m != nil {
			return claudeEffortNames[strings.ToLower(strings.TrimSpace(m[1]))], true, false
		}
	}
	return "", false, false
}

func claudeSwitchEchoes(lines []string) []switchEcho {
	var out []switchEcho
	for _, l := range lines {
		if m := claudeEchoRe.FindStringSubmatch(l); m != nil {
			display, effort := m[1], m[4]
			if display == "" {
				display = strings.TrimSpace(m[2])
			}
			if effort == "" {
				effort = m[5]
			}
			out = append(out, switchEcho{display: display, effort: effort, persisted: m[3] != "for this session only"})
			continue
		}
		// 原生回显必须是输出行，不把助手引用的一句话或用户输入当成配置变更。
		body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "⎿"))
		if m := claudeEffortEchoRe.FindStringSubmatch(body); m != nil {
			effort := m[1]
			if effort == "" {
				effort = m[2]
			}
			if wire.ConcreteEffortValue(effort) {
				out = append(out, switchEcho{effort: effort, persisted: strings.Contains(body, "saved as your default")})
			}
		}
	}
	return out
}

// claudeSwitchEchoModel：回显里的展示名只有「系列 + 版本号」才算映射成功，换成 `claude-<系列>-<版本>`。
//
// 🔴 别名（`Opus`、`Opus (1M context)`、`Fable`…）一律不算：别名是 claude 自己滚动解析的，同一个 `opus` 今天和下个月
// 可能不是同一个具体模型，不能在这里替它编一个版本。映射不出时由记录里之后第一条 assistant.message.model 补。
func claudeSwitchEchoModel(display string) (string, bool) {
	m := claudeVersionedModel.FindStringSubmatch(strings.TrimSpace(display))
	if m == nil {
		return "", false
	}
	return "claude-" + strings.ToLower(m[1]) + "-" + strings.ReplaceAll(m[2], ".", "-"), true
}

// claudeAliasMatchesEcho：请求的取值是选择器上的别名（`sonnet`、`opus[1m]`）时，回显里同一系列的展示名（`Sonnet 5.5`）算命中。
// 具体取值（`claude-sonnet-5-5`）不走这里：它只认映射出来的取值完全相等。
func claudeAliasMatchesEcho(target, display string) bool {
	family := strings.ToLower(strings.TrimSpace(target))
	if family == "" || strings.HasPrefix(family, "claude-") {
		return false
	}
	family, _, _ = strings.Cut(family, "[")
	return family != "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(display)), family)
}

// claudeBarMode 读底栏上的权限档提示：auto / unavailable / manual / ""（认不出）。
func claudeBarMode(lines []string) string {
	mode := ""
	for _, l := range lines {
		low := strings.ToLower(l)
		switch {
		case strings.Contains(low, claudeBarAutoUnavail):
			mode = "unavailable"
		case strings.Contains(low, claudeBarManualOn):
			mode = "manual"
		case strings.Contains(low, claudeBarAutoOn):
			mode = "auto"
		}
	}
	return mode
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return n
		}
		n = n*10 + int(r-'0')
	}
	return n
}
