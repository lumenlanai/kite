package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 一次性委派的**过程可见性**。
//
// 🔴 领队是一次请求-响应，最长跑三分钟。这三分钟里发起方手上只有「它还没回来」，
// 用户那边看到的就是一行不动的「正在安排」——行动发出去之后屏幕上什么都没有，
// 连「它到底在不在动」都判断不出来。2026-08-19 用户的原话：「前端一直死等，没有任何进度」。
//
// 两家 CLI 自己就有事件流（真机核实）：
//   - claude ：`--output-format stream-json --verbose` 逐行吐 system / assistant / user / result；
//   - codex  ：`exec --json` 逐行吐 thread.started / turn.started / item.completed / turn.completed。
//
// 所以进度不用另起通道、更不用让领队「回调」什么东西：**读它本来就在打印的东西**即可。
// 其余各家没有已核实的事件流，就诚实地没有进度——不编造心跳假装它在动。
//
// 边界：进度只是给人看的一句话。最终结果仍然只从进程的最终输出出，进度帧丢了不影响正确性。

type headlessStreamShape uint8

const (
	headlessStreamClaude headlessStreamShape = iota + 1
	headlessStreamCodex
	headlessStreamOpenCode
	headlessStreamGrok
)

func headlessStreamFor(vendor string) headlessStreamShape {
	if spec := agentRows[vendor].headless; spec != nil {
		return spec.stream
	}
	return 0
}

// headlessStreamArgs 把一条一次性调用的 argv 改成**事件流**形态。
//
// 只改输出格式，不动权限档、不动 schema、不动 prompt——那些都是安全与形状边界，
// 与「怎么打印」正交。返回 false 表示这家没有已核实的事件流，照原样跑。
func headlessStreamArgs(vendor string, argv []string) ([]string, bool) {
	switch headlessStreamFor(vendor) {
	case headlessStreamClaude:
		// `-p <prompt> --output-format json` → `--output-format stream-json --verbose`。
		// stream-json 在 -p 模式下必须配 --verbose，否则 claude 拒绝这条命令（真机核实）。
		out := make([]string, 0, len(argv)+1)
		replaced := false
		for index := 0; index < len(argv); index++ {
			if argv[index] == "--output-format" && index+1 < len(argv) && argv[index+1] == "json" {
				out = append(out, "--output-format", "stream-json", "--verbose")
				index++
				replaced = true
				continue
			}
			out = append(out, argv[index])
		}
		if !replaced {
			return nil, false
		}
		return out, true
	case headlessStreamCodex:
		// `… exec …` → `… exec --json …`。`--json` 与 `--output-schema` 可以共存（真机核实）。
		out := make([]string, 0, len(argv)+1)
		inserted := false
		for _, arg := range argv {
			out = append(out, arg)
			if arg == "exec" && !inserted {
				out = append(out, "--json")
				inserted = true
			}
		}
		if !inserted {
			return nil, false
		}
		return out, true
	case headlessStreamOpenCode:
		// 🔴 `run --format json` 2026-09-03 本机真机核实（1.18.23）。
		//
		// 在此之前这一家没有事件流，daemon 拿到的是**整段 stdout**——中间说的话和最终报告
		// 混在一起交上去。生产实况：一份报告的开头是它自己的进度话
		// （「Source contract fully mapped. Now running the three CLI commands…」），
		// 正文在后面，而提示词明明写着「你的最后一条消息就是报告正文」。
		//
		// 核实到的形态：逐行 JSON，最终答复是最后一条 `{"type":"text","part":{"text":…}}`
		// （多段答复合在同一条 part 里，带换行；不是逐字增量）。
		// `--format` 属于 run 子命令，位置由 argAnchors 钉住（headlessArgStream: "run"）。
		out := make([]string, 0, len(argv)+2)
		inserted := false
		for _, arg := range argv {
			out = append(out, arg)
			if arg == "run" && !inserted {
				out = append(out, "--format", "json")
				inserted = true
			}
		}
		if !inserted {
			return nil, false
		}
		return out, true
	case headlessStreamGrok:
		// `--output-format json` → `streaming-messages-json`：末行是带成败与花费的 result。
		out := slices.Clone(argv)
		for index := 0; index+1 < len(out); index++ {
			if out[index] == "--output-format" && out[index+1] == "json" {
				out[index+1] = "streaming-messages-json"
				return out, true
			}
		}
		return nil, false
	}
	return nil, false
}

// extractAgentCost 取一次性调用最终结果里的花费；登记表没标 reportsCostUSD 的家一律 nil。
func extractAgentCost(vendor, stdout string) *float64 {
	if !headlessReportsCost(vendor) {
		return nil
	}
	if cost, result := claudeResultCost(vendor, stdout, false); result {
		return cost
	}
	var last *float64
	for _, line := range strings.Split(stdout, "\n") {
		if cost, result := claudeResultCost(vendor, line, true); result {
			last = cost
		}
	}
	return last
}

func claudeResultCost(vendor, raw string, stream bool) (*float64, bool) {
	if !headlessReportsCost(vendor) {
		return nil, false
	}
	var result struct {
		Type string   `json:"type"`
		Cost *float64 `json:"total_cost_usd"`
	}
	if json.Unmarshal([]byte(raw), &result) != nil || (stream && result.Type != "result") ||
		(!stream && result.Type != "" && result.Type != "result") {
		return nil, false
	}
	if result.Cost != nil && *result.Cost < 0 {
		return nil, true
	}
	// Grok 在花费未知时写 0，不能当成花了 $0。
	if result.Cost != nil && *result.Cost == 0 && headlessStreamFor(vendor) == headlessStreamGrok {
		return nil, true
	}
	return result.Cost, true
}

// headlessStreamResult 从事件流里取最终结果。
//
// 🔴 换成事件流之后，**结果就不在老地方了**：claude 的单个 JSON 对象变成最后一行的
// result 事件，codex 的纯文本 stdout 变成最后一条 agent_message。取错地方的后果不是报错，
// 是把一整篇事件流当成领队的答复交上去——形状校验失败，重试三趟全废。
func headlessStreamResult(vendor, stdout string) (string, bool) {
	var result string
	for _, line := range strings.Split(stdout, "\n") {
		if text, ok := headlessStreamResultLine(vendor, line); ok {
			result = text
		}
	}
	return normalizeHeadlessStreamResult(result)
}

// headlessStreamResultLine 判**单独一行**是不是承载最终结果的那一行，是则回它的正文。
//
// 🔴 抽成单行版是为了能在**字节写进来的那一刻**就抓住结果。
//
// 事后从收集到的 stdout 里捞有一个致命前提：那份 stdout 是完整的。而它不是——
// 内联回传有 64KB 封顶（maxRemoteOutputBytes，这个封顶本身是对的，几 MB 的输出不该塞进 WS 帧），
// 截断保留的是**头部**，而事件流的最终消息在**末尾**。领队调研时跑十几条命令，
// 事件流轻松越过 64KB，于是最终消息必然被截掉。
//
// 2026-08-24 实验场实拍：三次领队调用的 stdoutBytes 都恰好 65605——一模一样的数字，
// 因为它们都被截在同一个位置。表面症状是「agent 没有交回最终结果」，
// 而 agent 交了，是我们没接住。
//
// capWriter 的逐行回调不受那个封顶影响（buf 满了不再写 buf，partial 照常攒行），
// 所以在 onLine 里调这个函数就能拿到完整的最终结果，无论事件流有多长。
func headlessStreamResultLine(vendor, line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}
	switch headlessStreamFor(vendor) {
	case headlessStreamClaude:
		var event struct {
			Type             string          `json:"type"`
			Result           string          `json:"result"`
			StructuredOutput json.RawMessage `json:"structured_output"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "result" {
			return "", false
		}
		if text := strings.TrimSpace(event.Result); text != "" {
			return text, true
		}
		if raw := event.StructuredOutput; len(raw) > 0 && string(raw) != "null" {
			return string(raw), true
		}
		return "", false
	case headlessStreamCodex:
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return "", false
		}
		if event.Type == "item.completed" && event.Item.Type == "agent_message" {
			if text := strings.TrimSpace(event.Item.Text); text != "" {
				return text, true
			}
		}
		return "", false
	case headlessStreamOpenCode:
		// 形态见 headlessStreamArgs 的核实记录：最终答复是最后一条 type=text 的事件，
		// 正文在 part.text 里。中间说的话同样是 text 事件——**取最后一条**正是要的，
		// 那条纪律与 claude / codex 完全一致。
		var event struct {
			Type string `json:"type"`
			Part struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return "", false
		}
		if event.Type == "text" && event.Part.Type == "text" {
			if text := strings.TrimSpace(event.Part.Text); text != "" {
				return text, true
			}
		}
		return "", false
	}
	return "", false
}

// normalizeHeadlessStreamResult 收口：空则没有结果；有则剥掉最多一层 ```json 围栏。
func normalizeHeadlessStreamResult(result string) (string, bool) {
	if result == "" {
		return "", false
	}
	if candidate, ok := unwrapSingleJSONFence(result, true); ok {
		return candidate, true
	}
	return result, true
}

// 进度语义码。
//
// 🔴 目标机报**码**，不报话：控制台是双语的，daemon 直接产出一句中文就会混进英文界面；
// 而回传模型的自由文本又会把路径、命令原文甚至凭据带上界面。码在控制台那侧翻译，
// 认不出的码不显示——宁可这一刻没有进度，也不要把内部机制摆到用户面前。
const (
	headlessProgressStarted    = "started"
	headlessProgressThinking   = "thinking"
	headlessProgressReading    = "reading"
	headlessProgressSearching  = "searching"
	headlessProgressInspecting = "inspecting"
	headlessProgressBrowsing   = "browsing"
	headlessProgressExpanding  = "expanding"
	headlessProgressOutlining  = "outlining"
	headlessProgressConsulting = "consulting"
)

// headlessToolCode 把工具名翻成进度码。认不出的工具不编造说法。
func headlessToolCode(name string) string {
	switch name {
	case "Read", "NotebookRead":
		return headlessProgressReading
	case "Grep", "Glob":
		return headlessProgressSearching
	case "Bash", "BashOutput":
		return headlessProgressInspecting
	case "WebFetch", "WebSearch":
		return headlessProgressBrowsing
	case "Task":
		return headlessProgressExpanding
	case "TodoWrite":
		return headlessProgressOutlining
	}
	if strings.HasPrefix(name, "mcp__") {
		return headlessProgressConsulting
	}
	return ""
}

// progressReportInterval 是两条进度之间的最小间隔。
//
// 事件流一秒能吐十几行，全发上去只是把同一件事说很多遍，还白占上行带宽。
// 界面上那一行小字每秒变一次已经足够「看得出它在动」。
const progressReportInterval = time.Second

// progressHeartbeat 是内容没变时的重发间隔。
//
// 🔴 没有它，长任务的界面就是死的：codex 连读十分钟文件，每一条事件都翻成同一个
// inspecting，旧实现一句 `code == r.last` 就全丢了——2026-08-23 实测 noteAt 冻结在
// 派发后第 19 秒，六分钟一动不动。界面靠 At 说「已持续多久」，不刷新它就只能捧着
// 一个越来越旧的死时间戳，「还在干活」和「已经卡死」于是长得一模一样。
const progressHeartbeat = 15 * time.Second

// 进度里带的内容要截断：长度不可控是真的，但那是截断能解决的问题，不是不传的理由。
const (
	progressActionMaxRunes = 200
	progressTextMaxRunes   = 500
)

// headlessProgressNote 是从事件流一行里读出来的一条进度。
//
// Code 是**阶段性**的（现在处于哪一档），Action / Text 是**实时**的（这一刻在做什么、
// 说了什么）。只报码撑不起过程可见性——一个码可以覆盖十分钟，那十分钟里界面完全静止。
type headlessProgressNote struct {
	Code   string
	Action string
	Text   string
}

func (n headlessProgressNote) empty() bool {
	return n.Code == "" && n.Action == "" && n.Text == ""
}

// truncateRunes 按**字符**截断（不是字节）：中文进度按字节切会把一个字劈成两半。
func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	// 截断之前先遮（密钥交付 ⑤）：值跨在切点上时，截下来的前半截出口守卫认不出来。
	if masked, n := secretEgressGuard().String(s); n > 0 {
		runes = []rune(masked)
		if len(runes) <= max {
			return masked
		}
	}
	return string(runes[:max]) + "…"
}

// headlessProgressEvent 从事件流一行里读出码、动作与文本。
//
// 与 headlessProgressCode 的关系：那个只回码，是本函数的子集，保留给既有调用与单测。
// 各家形态差异收敛在这里，按家分派——新增一家就再挂一个 case，不改逻辑。
func headlessProgressEvent(vendor, line string) headlessProgressNote {
	line = strings.TrimSpace(line)
	if line == "" {
		return headlessProgressNote{}
	}
	switch headlessStreamFor(vendor) {
	case headlessStreamCodex:
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Command string `json:"command"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return headlessProgressNote{}
		}
		switch event.Type {
		case "thread.started", "turn.started":
			return headlessProgressNote{Code: headlessProgressStarted}
		// 🔴 item.started 必须收（真机核实 codex-cli 0.145.0，2026-08-23）：命令**刚开始跑**
		// 就发出来，是这条流里实时性最好的信号。旧实现只 switch 了 item.completed，
		// 于是每条命令都要等它跑完才在界面上留下痕迹。
		case "item.started", "item.completed":
			switch event.Item.Type {
			case "command_execution":
				return headlessProgressNote{
					Code:   headlessProgressInspecting,
					Action: truncateRunes(event.Item.Command, progressActionMaxRunes),
				}
			case "agent_message":
				return headlessProgressMessageNote(event.Item.Text)
			case "reasoning":
				return headlessProgressNote{Code: headlessProgressThinking}
			case "web_search":
				return headlessProgressNote{Code: headlessProgressBrowsing}
			case "file_search", "grep":
				return headlessProgressNote{Code: headlessProgressSearching}
			}
		}
		return headlessProgressNote{}
	case headlessStreamClaude:
		var event struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
					Name string `json:"name"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "assistant" {
			return headlessProgressNote{}
		}
		note := headlessProgressNote{}
		for _, part := range event.Message.Content {
			switch part.Type {
			case "tool_use":
				if code := headlessToolCode(part.Name); code != "" && note.Code == "" {
					note.Code = code
					note.Action = truncateRunes(part.Name, progressActionMaxRunes)
				}
			case "text":
				if note.Text == "" {
					if message := headlessProgressMessageNote(part.Text); message.Text != "" {
						note.Text = message.Text
					} else if message.Code != "" && note.Code == "" {
						note.Code = message.Code
					}
				}
			}
		}
		if note.empty() && len(event.Message.Content) > 0 {
			note.Code = headlessProgressThinking
		}
		return note
	}
	return headlessProgressNote{}
}

// remoteAgentProgressReporter 按节流把进度上报给发起方。
//
// 它跑在子进程的 IO 路径上，所以必须**快且不阻塞**：只做一次比较和一次非阻塞发帧。
type remoteAgentProgressReporter struct {
	link   *RelayLink
	req    wire.RemoteAgentRequest
	vendor string

	mu   sync.Mutex
	last headlessProgressNote
	at   time.Time
}

func newRemoteAgentProgressReporter(
	link *RelayLink,
	req wire.RemoteAgentRequest,
	vendor string,
) *remoteAgentProgressReporter {
	return &remoteAgentProgressReporter{link: link, req: req, vendor: vendor}
}

// onLine 收下事件流的一行。
//
// 两档节流，各管一件事：
//   - 内容**变了**：至多每 progressReportInterval 发一条（一秒十几行全发只是刷屏）；
//   - 内容**没变**：按 progressHeartbeat 重发，刷新 At —— 界面据此说「已持续多久」。
//
// 旧实现只有前半句，且用 `code == r.last` 一刀切，把「还在做同一件事」当成「没有新消息」
// 丢了个干净。代价见 progressHeartbeat 的注释。
// shouldReportProgress 回答「这一条现在该不该发出去」。
//
// 抽成纯函数是为了能被直接断言：节流是这条链上最容易悄悄错的一处——旧实现一句
// `code == r.last` 把「还在做同一件事」当成「没有新消息」丢了个干净，界面从此静止，
// 而每一层看起来都正常。零值 last / since 让首条必发。
func shouldReportProgress(note, last headlessProgressNote, since time.Duration) bool {
	if note == last {
		return since >= progressHeartbeat
	}
	return since >= progressReportInterval
}

func (r *remoteAgentProgressReporter) onLine(line string) {
	if r == nil || r.link == nil {
		return
	}
	note := headlessProgressEvent(r.vendor, line)
	if note.empty() {
		return
	}
	now := time.Now()
	r.mu.Lock()
	if !shouldReportProgress(note, r.last, now.Sub(r.at)) {
		r.mu.Unlock()
		return
	}
	r.last, r.at = note, now
	r.mu.Unlock()
	code, action, text := note.Code, note.Action, note.Text

	frame, err := wire.NewFrame(wire.TypeRemoteAgentProgress, wire.RemoteAgentProgress{
		ReqID:           r.req.ReqID,
		OriginMachineID: r.req.OriginMachineID,
		TargetMachineID: r.link.cfg.MachineID,
		Code:            code,
		Action:          action,
		Text:            text,
		At:              now.Unix(),
	})
	if err != nil {
		r.link.log.Warn("跨机 remote_agent 进度帧构造失败", zap.String("reqId", r.req.ReqID))
		return
	}
	r.link.emit(frame)
}

// headlessProgressMessageNote 把 agent 的一条消息变成能给用户看的进度。
//
// 🔴 领队的结构化产出（整份 JSON 提案）此前原样进了进度流：网页那头只对**完整的**
// JSON 对象设了防线，而这里按 500 字截断再加省略号，截过的 JSON 解析不了，就整段漏到界面上
// （2026-09-05 生产实拍）。以「{」开头的消息只取里面给人看的那几个字段（summary / objective /
// answer），取不到就只报阶段——「正在整理安排」，一个大括号都不出。
func headlessProgressMessageNote(raw string) headlessProgressNote {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return headlessProgressNote{}
	}
	if !strings.HasPrefix(trimmed, "{") {
		return headlessProgressNote{Text: truncateRunes(trimmed, progressTextMaxRunes)}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &fields) == nil {
		for _, key := range []string{"summary", "objective", "answer"} {
			var value string
			if raw, ok := fields[key]; ok && json.Unmarshal(raw, &value) == nil &&
				strings.TrimSpace(value) != "" {
				return headlessProgressNote{Text: truncateRunes(value, progressTextMaxRunes)}
			}
		}
	}
	return headlessProgressNote{Code: headlessProgressOutlining}
}
