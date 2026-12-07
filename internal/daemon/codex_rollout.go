package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── codex 结构化旁路面板：tail rollout jsonl → 常驻 TODO + 子智能体面板 ─────────
//
// 真 TUI 裸字节镜像的天花板是「TUI 当前画的那一屏」：codex 的 update_plan 任务清单与子智能体活动
// 内联选项画在正文里，滚动后即消失。本文件在屏幕镜像之外读取 Codex
// 会话的 rollout jsonl（~/.codex/sessions/YYYY/MM/DD/rollout-<ISO>-<uuid>.jsonl，实时落盘），解析出
// 结构化 TODO / 子智能体状态，经 todo.update 帧推给 web 只读面板。
//
// 契约出处（官方 openai/codex 源码 tag rust-v0.144.1 + 本机 codex 0.144.1 真实 rollout 逐条核实）：
//   - 行信封 `{"timestamp","type","payload"}`：RolloutLine + RolloutItem
//     `#[serde(tag="type", content="payload", rename_all="snake_case")]`（protocol/src/protocol.rs:3325/3130）。
//   - 落盘路径 `<codex_home>/sessions/YYYY/MM/DD/rollout-<YYYY-MM-DDThh-mm-ss>-<thread_id>.jsonl`
//     （rollout/src/recorder.rs precompute_log_file_info）。
//   - `EventMsg::PlanUpdate` **不落盘**（rollout/src/policy.rs should_persist_event_msg → false 支）——
//     计划态只能从落盘的 ResponseItem 拿，两种形态（均在本机真实 rollout 实测到）：
//       a) `response_item`/`function_call`，name=="update_plan"，arguments=UpdatePlanArgs 的 JSON 字符串
//          （protocol/src/plan_tool.rs：plan[]{step,status}，status ∈ pending/in_progress/completed）；
//       b) `response_item`/`custom_tool_call`，name=="exec"（unified-exec JS harness），input 是调
//          `tools.update_plan({...})` 的 **JS 源码**（对象键可能不带引号）→ 容错正则抽取（见下）。
//   - 子智能体：`event_msg`/`sub_agent_activity`（SubAgentActivityEvent{event_id,occurred_at_ms,
//     agent_thread_id,agent_path,kind}，kind ∈ started/interacted/interrupted，protocol.rs:4236）。
//     ⚠ 仅 legacy 历史模式落盘（policy.rs:115），而 ThreadHistoryMode 默认即 Legacy（protocol.rs:696）。
//     完成事件 = 子智能体回投父线程的 `response_item`/`agent_message`（author=agent_path，
//     首条 text 以 "Message Type: FINAL_ANSWER" 开头，本机实测）→ 条目标 completed，
//     静置过 grace 后从面板剔除（web 即自动清除），被再唤醒则如实回到 active。
//   - 主/子线程各写各的 rollout：子文件 session_meta.thread_source=="subagent"（本机实测）→ 主文件
//     定位时按此过滤，只 tail 主线程文件（其内含 depth-1 子智能体活动；更深层不可见，如实不显）。
//
// 只读旁路：不注入 API key、不覆盖 HOME、不改 codex 进程、不碰 PTY 输入。
// 不吞入站 HTTP；不回退 headless 重画聊天——结构化事件只喂辅助面板，xterm 仍是交互唯一真源。
//
// 为什么用 ticker 轮询而非 aititle 的「输出静默去抖」：计划/子智能体更新恰发生在 turn 进行中，而 codex
// TUI 工作时状态行持续重绘（输出不静默），去抖会饿死到 turn 结束才刷面板。stat 一次/2s 的代价可忽略
// （文件未增长时零读 IO），且随会话结束即停、有界。

const (
	// codexPanelTick —— tail 轮询间隔：每 tick stat 一次 rollout，长了才读增量。对话要及时，与 Claude 同一节拍。
	codexPanelTick = nativeTick
	// codexPanelLocateEvery —— 未定位到 rollout 时，每隔多少个 tick 尝试一次定位（定位要 WalkDir 扫
	// sessions 树，比 stat 贵，降频到 ~10s 一次；codex 起 TUI + 首 turn 才写盘，晚到属常态）。
	codexPanelLocateEvery = 40
	// 新会话头 codexPanelLocateEarly 内改成每 codexPanelLocateEarlyEvery 个 tick（~1s）试一次：首轮一开始干活，
	// 记录才落盘，对话页的「正在工作」不能再等上十秒。读过且确定不是本进程的记录头不会重读（见 rejected）。
	codexPanelLocateEarly      = 2 * time.Minute
	codexPanelLocateEarlyEvery = 4
	// codexPanelChunk —— 单次读增量的字节上界；一 tick 最多追 codexPanelMaxChunks 段（防大 turn 落盘
	// 突发拖长 tick；没追完下个 tick 继续，最终一致）。
	codexPanelChunk     = 512 * 1024
	codexPanelMaxChunks = 4
	// codexPanelBootstrapTail —— 首次挂上已存在的大 rollout（resume 场景，上游会话可涨到数百 MB）时，
	// 只从文件尾这么多字节读起（丢弃首个半截行）：有界拿到最近计划/子智能体态，不整读历史。
	codexPanelBootstrapTail = 2 * 1024 * 1024
	// codexPanelMaxLine —— 单行解析上界：rollout 里超大行（巨型工具输出）直接跳过（进入丢弃模式直到
	// 换行），防 partial 缓冲无界膨胀。计划/子智能体行远小于此。
	codexPanelMaxLine = 1024 * 1024
	// codexPanelReadTimeout —— 单次文件 op 预算（fsCall 兜底：死挂载/保护目录不拖住 tail goroutine）。
	codexPanelReadTimeout = 2 * time.Second
	// 父进程退出后的同步追读至多跑这么多轮；若 backlog 更大，final scan 会先跳到 bootstrap 尾窗。
	// 正常 2s ticker 始终贴近文件尾，常态只需一轮，硬顶只防异常巨型工具输出拖延 session.done。
	codexPanelFinalMaxPasses = 8
	// 面板清单有界（防异常/敌意 rollout 灌爆 relay/web）：TODO 至多 64 项、单项文本 400 rune；
	// 子智能体至多 32 个（超出按最近活动时刻保新逐旧）。
	codexPanelMaxTodos     = 64
	codexPanelMaxTodoRunes = 400
)

// ── rollout 行解析（纯函数 + 小状态机，单测覆盖）────────────────────────────────────────────────

// codexRolloutLine 是 rollout jsonl 的行信封（RolloutLine/RolloutItem，serde adjacently-tagged）。
type codexRolloutLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// codexPlanArgs 对应官方 UpdatePlanArgs（protocol/src/plan_tool.rs）：容错解析，多余字段忽略、
// status 未知值原样透传（web 未知状态回落 ◻ 渲染，schema 漂移不崩）。
type codexPlanArgs struct {
	Plan []struct {
		Step   string `json:"step"`
		Status string `json:"status"`
	} `json:"plan"`
}

// codexPanelState retains only the native TODO projection. Child lifecycle is
// projected into conversation actions by internal/convproj.
type codexPanelState struct{ todos []wire.TodoItem }

func newCodexPanelState() *codexPanelState { return &codexPanelState{} }
func (st *codexPanelState) applyLine(line []byte) (bool, bool) {
	if !bytes.Contains(line, []byte("update_plan")) {
		return false, false
	}
	var record codexRolloutLine
	if json.Unmarshal(line, &record) != nil || record.Type != "response_item" {
		return false, false
	}
	return st.applyResponseItem(record.Payload), false
}

// applyResponseItem 从 response_item payload 提取 update_plan 快照（两种形态），命中则整张替换。
func (st *codexPanelState) applyResponseItem(payload json.RawMessage) bool {
	var p struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Input     string `json:"input"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return false
	}
	var todos []wire.TodoItem
	var ok bool
	switch {
	case p.Type == "function_call" && p.Name == "update_plan":
		todos, ok = parsePlanArguments(p.Arguments)
	case p.Type == "custom_tool_call" && strings.Contains(p.Input, "update_plan"):
		todos, ok = extractPlanFromJS(p.Input)
	}
	if !ok {
		return false
	}
	st.todos = todos
	return true
}

// parsePlanArguments 解 function_call 直呼形态的 arguments（UpdatePlanArgs 的 JSON 字符串）。
func parsePlanArguments(arguments string) ([]wire.TodoItem, bool) {
	var args codexPlanArgs
	if json.Unmarshal([]byte(arguments), &args) != nil || len(args.Plan) == 0 {
		return nil, false
	}
	todos := make([]wire.TodoItem, 0, len(args.Plan))
	for _, it := range args.Plan {
		if strings.TrimSpace(it.Step) == "" {
			continue
		}
		todos = append(todos, wire.TodoItem{Content: clampRunes(it.Step, codexPanelMaxTodoRunes), Status: wire.TodoStatus(it.Status)})
		if len(todos) >= codexPanelMaxTodos {
			break
		}
	}
	return todos, len(todos) > 0
}

// ── exec/JS 形态容错抽取 ─────────────────────────────────────────────────────────────────────
//
// unified-exec 形态下 update_plan 藏在 JS 源码里：`tools.update_plan({explanation:"…",plan:[
// {step:"…",status:"pending"},…]})`，对象键可能带/不带引号、键序任意、单双引号混用、任意换行缩进
//（本机 34 个真实样本 + 键序无契约保证，见 codex_rollout_test.go）。两级策略：
//   - 主路：定位 `plan:[` 数组 → 字符串感知括号配平截取 → JS 对象字面量规整成 JSON → 严格解析。
//     结构化解析对键序/引号形态天然免疫，且不会把 explanation 文本里的 step/status 字样误抽成伪项。
//   - 回退（规整失败，如数组里出现模板字符串等意外形态）：`\b` 锚定的 step/status 邻近配对
//    （status 值域收口官方 enum，锚点强；键序反转时可能配错，属回退路径的已知边界）。
// 两路都抽不出 → 返回 false 静默放弃，绝不崩、绝不发半截清单。

var (
	jsUpdatePlanCallRe = regexp.MustCompile(`update_plan\s*\(`)
	// plan 键 + 数组开括号（主路入口锚点）。
	jsPlanArrayRe = regexp.MustCompile(`["']?\bplan\b["']?\s*:\s*\[`)
	// step 键 + 字符串值（回退路；\b 防 timestep 之类误锚）。
	jsPlanStepRe = regexp.MustCompile(`["']?\bstep\b["']?\s*:\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')`)
	// status 键 + 官方 enum 值（回退路）。
	jsPlanStatusRe = regexp.MustCompile(`["']?\bstatus\b["']?\s*:\s*["'](pending|in_progress|completed)["']`)
)

// extractPlanFromJS 从 exec JS 源码容错抽取计划清单。
func extractPlanFromJS(input string) ([]wire.TodoItem, bool) {
	call := jsUpdatePlanCallRe.FindStringIndex(input)
	if call == nil {
		return nil, false
	}
	src := input[call[1]:] // 只在调用之后找，避免误抽调用之前无关代码里的 step/status
	if todos, ok := parsePlanArrayJS(src); ok {
		return todos, true
	}
	return extractPlanPairwise(src)
}

// parsePlanArrayJS 主路：截取 plan 数组的 JS 字面量、规整成 JSON、严格解析。
func parsePlanArrayJS(src string) ([]wire.TodoItem, bool) {
	loc := jsPlanArrayRe.FindStringIndex(src)
	if loc == nil {
		return nil, false
	}
	arr, ok := scanBalancedJS(src[loc[1]-1:], '[', ']')
	if !ok {
		return nil, false
	}
	jsonized, ok := jsLiteralToJSON(arr)
	if !ok {
		return nil, false
	}
	var items []struct {
		Step   string `json:"step"`
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(jsonized), &items) != nil {
		return nil, false
	}
	var todos []wire.TodoItem
	for _, it := range items {
		if strings.TrimSpace(it.Step) == "" {
			continue
		}
		todos = append(todos, wire.TodoItem{Content: clampRunes(it.Step, codexPanelMaxTodoRunes), Status: wire.TodoStatus(it.Status)})
		if len(todos) >= codexPanelMaxTodos {
			break
		}
	}
	return todos, len(todos) > 0
}

// scanBalancedJS 从 s[0]==open 起做字符串感知的括号配平扫描，返回含两端括号的片段。
// 引号（单/双）内的括号与转义不计；扫描长度有界（codexPanelMaxLine）防病态输入。
func scanBalancedJS(s string, open, close byte) (string, bool) {
	if len(s) == 0 || s[0] != open {
		return "", false
	}
	limit := len(s)
	if limit > codexPanelMaxLine {
		limit = codexPanelMaxLine
	}
	depth := 0
	var quote byte // 0=不在字符串中；否则为引号字符
	for i := 0; i < limit; i++ {
		c := s[i]
		if quote != 0 {
			switch c {
			case '\\':
				i++ // 跳过转义字符
			case quote:
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[:i+1], true
			}
		}
	}
	return "", false
}

// jsLiteralToJSON 把「plan 数组」这类受限 JS 对象字面量规整成 JSON：未引号键加双引号、
// 单引号字符串转双引号（内部转义相应改写）、去尾逗号。遇规整不了的形态（模板字符串、注释、
// 表达式值等）返回 false 交回退路。
func jsLiteralToJSON(src string) (string, bool) {
	var b strings.Builder
	b.Grow(len(src) + 16)
	i := 0
	expectKey := false // 刚过 '{' 或对象内 ','，下一个标识符按键处理
	for i < len(src) {
		c := src[i]
		switch {
		case c == '"': // 双引号字符串：原样透传（含转义）
			j := i + 1
			for j < len(src) {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == '"' {
					break
				}
				j++
			}
			if j >= len(src) {
				return "", false
			}
			b.WriteString(src[i : j+1])
			i = j + 1
			expectKey = false
		case c == '\'': // 单引号字符串：转双引号（\'→'、"→\"）
			j := i + 1
			var sb strings.Builder
			sb.WriteByte('"')
			for j < len(src) && src[j] != '\'' {
				if src[j] == '\\' && j+1 < len(src) {
					if src[j+1] == '\'' {
						sb.WriteByte('\'')
					} else {
						sb.WriteByte('\\')
						sb.WriteByte(src[j+1])
					}
					j += 2
					continue
				}
				if src[j] == '"' {
					sb.WriteString(`\"`)
				} else {
					sb.WriteByte(src[j])
				}
				j++
			}
			if j >= len(src) {
				return "", false
			}
			sb.WriteByte('"')
			b.WriteString(sb.String())
			i = j + 1
			expectKey = false
		case c == '{' || c == ',':
			b.WriteByte(c)
			i++
			expectKey = true
		case c == '[' || c == ']' || c == '}' || c == ':':
			// 去尾逗号：JSON 不允许 `,]` / `,}`——回看刚写出的非空白尾字符。
			if c == ']' || c == '}' {
				trimTrailingComma(&b)
			}
			b.WriteByte(c)
			i++
			expectKey = false
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			b.WriteByte(c)
			i++
		case expectKey && (isJSIdentStart(c)):
			j := i
			for j < len(src) && isJSIdentChar(src[j]) {
				j++
			}
			// 标识符后必须跟 `:`（跳过空白）才算键；否则是规整不了的表达式。
			k := j
			for k < len(src) && (src[k] == ' ' || src[k] == '\t' || src[k] == '\n' || src[k] == '\r') {
				k++
			}
			if k >= len(src) || src[k] != ':' {
				return "", false
			}
			b.WriteByte('"')
			b.WriteString(src[i:j])
			b.WriteByte('"')
			i = j
			expectKey = false
		case c >= '0' && c <= '9', c == '-', c == '+', c == '.':
			b.WriteByte(c)
			i++
			expectKey = false
		case isJSIdentStart(c): // 非键位置的裸标识符：true/false/null 放行，其余（变量/模板等）弃
			j := i
			for j < len(src) && isJSIdentChar(src[j]) {
				j++
			}
			word := src[i:j]
			if word != "true" && word != "false" && word != "null" {
				return "", false
			}
			b.WriteString(word)
			i = j
		default:
			return "", false // 反引号模板串、注释、运算符等：不硬猜，交回退路
		}
	}
	return b.String(), true
}

func isJSIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isJSIdentChar(c byte) bool {
	return isJSIdentStart(c) || (c >= '0' && c <= '9')
}

// trimTrailingComma 把 Builder 尾部「逗号+空白」删掉（规整 JS 尾逗号）。Builder 不能回退，
// 用重建法（数组片段有界、成本可忽略）。
func trimTrailingComma(b *strings.Builder) {
	s := b.String()
	i := len(s) - 1
	for i >= 0 && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i--
	}
	if i >= 0 && s[i] == ',' {
		trimmed := s[:i] + s[i+1:]
		b.Reset()
		b.WriteString(trimmed)
	}
}

// extractPlanPairwise 回退路：`\b` 锚定的「step + 其后（下个 step 前）最近 status」配对。
// 键序反转（status 写在 step 前）时可能配错——主路已覆盖常态，此路只兜规整不了的漂移形态。
func extractPlanPairwise(src string) ([]wire.TodoItem, bool) {
	steps := jsPlanStepRe.FindAllStringSubmatchIndex(src, -1)
	if len(steps) == 0 {
		return nil, false
	}
	var todos []wire.TodoItem
	for i, m := range steps {
		stepLit := src[m[2]:m[3]]
		winEnd := len(src)
		if i+1 < len(steps) {
			winEnd = steps[i+1][0]
		}
		window := src[m[1]:winEnd]
		sm := jsPlanStatusRe.FindStringSubmatch(window)
		if sm == nil {
			continue // 该项抽不出状态：跳过该项（不猜），其余项照常
		}
		step := unquoteJSString(stepLit)
		if strings.TrimSpace(step) == "" {
			continue
		}
		todos = append(todos, wire.TodoItem{Content: clampRunes(step, codexPanelMaxTodoRunes), Status: wire.TodoStatus(sm[1])})
		if len(todos) >= codexPanelMaxTodos {
			break
		}
	}
	return todos, len(todos) > 0
}

// unquoteJSString 把 JS 字符串字面量（含引号）还原为值。双引号走 strconv.Unquote（JSON 兼容转义）；
// 失败或单引号形态走保守手工反转义（\' \" \\ \n \t，其余转义原样保留）。
func unquoteJSString(lit string) string {
	if len(lit) < 2 {
		return lit
	}
	if lit[0] == '"' {
		if s, err := strconv.Unquote(lit); err == nil {
			return s
		}
	}
	body := lit[1 : len(lit)-1]
	r := strings.NewReplacer(`\'`, `'`, `\"`, `"`, `\\`, `\`, `\n`, "\n", `\t`, "\t")
	return r.Replace(body)
}

// clampRunes 截断超长文本（rune 级，防灌 relay/web）。
func clampRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		// 截断之前先遮（密钥交付 ⑤）：值跨在切点上时，截下来的前半截出口守卫认不出来。
		if masked, n := secretEgressGuard().String(s); n > 0 {
			if r = []rune(masked); len(r) <= max {
				return masked
			}
		}
		return string(r[:max])
	}
	return s
}

// ── 主线程 rollout 绑定 ──────────────────────────────────────────────────────────────────────

// codexOriginEnv is an upstream Codex process-level override. Codex persists the resulting value
// in session_meta.originator and also uses it for the originator HTTP header. Kite gives every
// Codex child a new opaque value and keeps that value in the owning Kite sessionMeta. This is the
// only discovery key for a newly-created rollout; cwd and timestamps only bound where we scan.
const codexOriginEnv = "CODEX_INTERNAL_ORIGINATOR_OVERRIDE"

func newCodexProcessOrigin(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return "kite_daemon/" + hex.EncodeToString(sum[:8]) + "/" + newUUID()
}

type codexRolloutMeta struct {
	Conv           convproj.CodexMeta
	Version        string
	ID             string
	Cwd            string
	Originator     string
	ThreadSource   string
	SourceSubagent bool
	// ParentThreadID 非空说明这是别的线程派生的子线程（审批复核等），不是用户在界面上的主线程。
	ParentThreadID string
	// BaseThreadID / BaseEndOrdinal：回滚后新文件沿用的历史（history_base）；不是回滚产生的文件为空。
	BaseThreadID   string
	BaseEndOrdinal int64
}

// readCodexRolloutMeta reads only the bounded head and requires an explicit session_meta. Unknown,
// partial, or malformed metadata is never guessed from cwd/mtime.
func readCodexRolloutMeta(p string) (codexRolloutMeta, bool) {
	data, err := fsCall(codexPanelReadTimeout, func() ([]byte, error) {
		f, err := os.Open(p) //nolint:gosec // path 来自 codexSessionsDir 下 WalkDir/Glob，非用户输入
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		buf := make([]byte, 64*1024)
		n, _ := f.Read(buf)
		return buf[:n], nil
	})
	if err != nil {
		return codexRolloutMeta{}, false
	}
	for _, line := range bytes.SplitN(data, []byte("\n"), 6) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				ID           string          `json:"id"`
				Version      string          `json:"cli_version"`
				Cwd          string          `json:"cwd"`
				Originator   string          `json:"originator"`
				ThreadSource string          `json:"thread_source"`
				Source       json.RawMessage `json:"source"`
				ParentThread string          `json:"parent_thread_id"`
				HistoryBase  *struct {
					ThreadID       string `json:"thread_id"`
					EndOrdinalExcl int64  `json:"end_ordinal_exclusive"`
				} `json:"history_base"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.Type == "session_meta" {
			conv, _ := convproj.ParseCodexMeta(line)
			meta := codexRolloutMeta{
				Conv:    conv,
				Version: ev.Payload.Version,
				ID:      strings.TrimSpace(ev.Payload.ID), Cwd: ev.Payload.Cwd,
				Originator:     strings.TrimSpace(ev.Payload.Originator),
				ThreadSource:   strings.TrimSpace(ev.Payload.ThreadSource),
				ParentThreadID: strings.TrimSpace(ev.Payload.ParentThread),
			}
			var source map[string]json.RawMessage
			if json.Unmarshal(ev.Payload.Source, &source) == nil {
				_, meta.SourceSubagent = source["subagent"]
			}
			if hb := ev.Payload.HistoryBase; hb != nil {
				meta.BaseThreadID, meta.BaseEndOrdinal = hb.ThreadID, hb.EndOrdinalExcl
			}
			return meta, true
		}
	}
	return codexRolloutMeta{}, false
}

// codexRolloutPathForOrigin discovers a new process's rollout by its exact, process-unique
// session_meta.originator. The spawn time chooses only the three possible date directories around
// process creation; it is not an ownership signal. Duplicate matches, filename/meta ID mismatch,
// wrong cwd, subagent metadata, missing origin, and unreadable metadata all fail closed.
func codexRolloutPathForOrigin(after time.Time, workspace, origin string) string {
	return codexRolloutPathForOriginSkipping(after, workspace, origin, nil)
}

// codexRolloutPathForOriginSkipping 同上；rejected 记着已经读过、确定不是这个进程的 rollout（记录头不会再变），
// 下次不再重读——定位在新会话头几分钟里要密集尝试，不能每次把当天几百份记录的头都读一遍。nil = 不记。
func codexRolloutPathForOriginSkipping(after time.Time, workspace, origin string, rejected map[string]struct{}) string {
	dir := codexSessionsDir()
	if dir == "" || after.IsZero() || strings.TrimSpace(workspace) == "" || strings.TrimSpace(origin) == "" {
		return ""
	}
	candidates, err := fsCall(codexPanelReadTimeout, func() ([]string, error) {
		var out []string
		for delta := -1; delta <= 1; delta++ {
			day := after.AddDate(0, 0, delta)
			dayDir := filepath.Join(dir, day.Format("2006"), day.Format("01"), day.Format("02"))
			matches, _ := filepath.Glob(filepath.Join(dayDir, "rollout-*.jsonl"))
			out = append(out, matches...)
		}
		return out, nil
	})
	if err != nil {
		return ""
	}
	match := ""
	for _, candidate := range candidates {
		if _, no := rejected[candidate]; no {
			continue
		}
		fileID := codexRolloutIDFromFilename(candidate)
		meta, ok := readCodexRolloutMeta(candidate)
		if !ok || fileID == "" || meta.ID != fileID || meta.ThreadSource == "subagent" || meta.ParentThreadID != "" ||
			meta.Originator != origin || !sameWorkspacePath(meta.Cwd, workspace) {
			if ok && rejected != nil {
				rejected[candidate] = struct{}{}
			}
			continue
		}
		if match != "" && match != candidate {
			return ""
		}
		match = candidate
	}
	return match
}

func codexRolloutIDFromFilename(p string) string {
	m := codexRolloutRe.FindStringSubmatch(filepath.Base(p))
	if m == nil {
		return ""
	}
	return m[1]
}

func codexSessionIDForOrigin(after time.Time, workspace, origin string) string {
	p := codexRolloutPathForOrigin(after, workspace, origin)
	if p == "" {
		return ""
	}
	meta, ok := readCodexRolloutMeta(p)
	if !ok {
		return ""
	}
	return meta.ID
}

// codexRolloutPathForNativeID is the reconnect path. The exact persisted native ID is
// authoritative, but its filename, session_meta ID, main-thread marker, and cwd must agree.
func codexRolloutPathForNativeID(nativeID, workspace string) string {
	if strings.TrimSpace(nativeID) == "" || strings.TrimSpace(workspace) == "" {
		return ""
	}
	p, err := locateCodexRollout(nativeID)
	if err != nil || codexRolloutIDFromFilename(p) != nativeID {
		return ""
	}
	meta, ok := readCodexRolloutMeta(p)
	if !ok || meta.ID != nativeID || meta.ThreadSource == "subagent" || meta.ParentThreadID != "" || !sameWorkspacePath(meta.Cwd, workspace) {
		return ""
	}
	return p
}

func locateCodexTranscript(workspace, archiveID string) (string, error) {
	if p := codexRolloutPathForNativeID(archiveID, workspace); p != "" {
		return p, nil
	}
	return "", os.ErrNotExist
}
