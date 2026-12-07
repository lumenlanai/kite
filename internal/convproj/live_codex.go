package convproj

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── Codex 进行中层──────────────────────────────────
//
// Codex 的动作只在 item_completed 那一刻才进正式层，而调用行（response_item）在执行前就已落盘。
// 调用与完成项没有共用编号，所以不去「把某个调用变成某个完成项」，而按三种能结构化对上的单位补位：
//
//	调用        <sessionId>:call:<call_id>   读到调用行 → 读到同 call_id 的输出行
//	后台命令    <sessionId>:proc:<N>         调用输出里仍在跑的 exec 返回（session_id=N）→ process_id=N 的完成项
//	脚本单元    <sessionId>:cell:<N>         输出抬头「Script running with cell ID N」→ wait(cell_id=N) 报结束
//
// 只认结构：exec 返回只取解析树里同时带 chunk_id / wall_time_seconds / output 的对象，脚本单元只看运行时抬头那一行；
// 模型脚本打出的任何文字都不参与判断。覆盖不到的如实退化（I12）。

var codexQuestionCalls = map[string]bool{"request_user_input": true, "request_user_input_async": true}

type codexResponse struct {
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	CallID    string          `json:"call_id"`
	Input     string          `json:"input"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

func (c *codexImpl) responseItem(p *Projection, r *codexRecord, at int64) {
	var resp codexResponse
	if json.Unmarshal(r.Payload, &resp) != nil || resp.CallID == "" {
		return
	}
	switch resp.Type {
	case "custom_tool_call", "function_call":
		p.codexCallOpened(resp, at)
	case "custom_tool_call_output", "function_call_output":
		p.codexCallClosed(resp, at)
	}
}

func (p *Projection) codexCallOpened(resp codexResponse, at int64) {
	l := &p.live
	if !p.turnOpen || codexQuestionCalls[resp.Name] {
		return
	}
	if _, dup := l.calls[resp.CallID]; dup {
		return
	}
	script := resp.Input
	if resp.Type == "function_call" {
		script = resp.Arguments
	}
	call := &codexCall{unit: p.id("call:" + resp.CallID), openedAt: at}
	call.isExec = resp.Type == "custom_tool_call" && (strings.Contains(script, "tools.exec_command(") || strings.Contains(script, "tools.write_stdin("))
	if call.isExec {
		call.cmd = codexExecCmd(script)
	}
	if resp.Name == "wait" {
		var a struct {
			CellID *int64 `json:"cell_id"`
		}
		src := script
		if json.Unmarshal([]byte(src), &a) == nil && a.CellID != nil {
			call.waitCell = *a.CellID
		}
	}
	l.calls[resp.CallID] = call
	kind, tool := codexCallKind(resp)
	sum := &wire.ConvActionSummary{}
	if call.cmd != "" {
		sum.Command = p.cut(call.cmd, maxCommand)
	}
	l.entries[call.unit] = &liveEntry{
		item: wire.ConvItem{ID: call.unit, Kind: wire.ConvKindAction, Turn: p.turnID, At: at, StartedAt: at, ActionKind: kind, Tool: tool,
			Summary: sum, State: wire.ConvActionRunning, Provisional: true},
		hideCmd: sum.Command, openedAt: at,
	}
}

// The child progress row and the main live action use the same native call
// classification. A generic script is not guessed to be a shell command.
func codexCallKind(resp codexResponse) (kind, tool string) {
	script := resp.Input
	if resp.Type == "function_call" {
		script = resp.Arguments
	}
	if resp.Type == "custom_tool_call" && (strings.Contains(script, "tools.exec_command(") || strings.Contains(script, "tools.write_stdin(")) {
		return wire.ConvActionCommand, "shell"
	}
	return wire.ConvActionOther, resp.Name
}

func (p *Projection) codexCallClosed(resp codexResponse, at int64) {
	l := &p.live
	call := l.calls[resp.CallID]
	if call == nil {
		return
	}
	delete(l.calls, resp.CallID)
	delete(l.entries, call.unit)
	if !p.turnOpen {
		return
	}
	header, texts := codexOutputParts(resp.Output)
	// 脚本单元：脚本自己让出，运行时抬头写明 cell ID。
	if n, ok := codexCellRunning(header); ok {
		if _, have := l.cells[n]; !have {
			unit := p.id("cell:" + strconv.FormatInt(n, 10))
			l.cells[n] = unit
			l.entries[unit] = &liveEntry{item: wire.ConvItem{ID: unit, Kind: wire.ConvKindAction, Turn: p.turnID, At: call.openedAt, StartedAt: call.openedAt,
				ActionKind: wire.ConvActionOther, Tool: "exec", Summary: &wire.ConvActionSummary{}, State: wire.ConvActionRunning, Provisional: true}}
		}
	} else if codexCellEnded(header) && call.waitCell > 0 {
		if unit, ok := l.cells[call.waitCell]; ok {
			delete(l.entries, unit)
			delete(l.cells, call.waitCell)
		}
	}
	// 后台命令：exec 返回里仍在跑的 session_id。
	for _, ret := range codexExecReturns(texts) {
		if ret.sessionID == 0 {
			continue
		}
		if ret.exited {
			if unit, ok := l.procs[ret.sessionID]; ok {
				delete(l.entries, unit)
				delete(l.procs, ret.sessionID)
			}
			continue
		}
		if _, have := l.procs[ret.sessionID]; have {
			continue
		}
		unit := p.id("proc:" + strconv.FormatInt(ret.sessionID, 10))
		l.procs[ret.sessionID] = unit
		sum := &wire.ConvActionSummary{}
		if call.cmd != "" {
			sum.Command = p.cut(call.cmd, maxCommand)
		}
		l.entries[unit] = &liveEntry{
			item: wire.ConvItem{ID: unit, Kind: wire.ConvKindAction, Turn: p.turnID, At: call.openedAt, StartedAt: call.openedAt,
				ActionKind: wire.ConvActionCommand, Tool: "shell", Summary: sum, State: wire.ConvActionRunning, Provisional: true},
			hideCmd: sum.Command, openedAt: call.openedAt,
		}
	}
}

// codexProcDone：process_id=N 的完成项来了，对应的后台命令行与正式行同帧交接。
func (p *Projection) codexProcDone(raw json.RawMessage, formalID string) {
	n, ok := codexProcessID(raw)
	if !ok {
		return
	}
	l := &p.live
	if unit, have := l.procs[n]; have {
		delete(l.entries, unit)
		delete(l.procs, n)
		l.counterpart[unit] = formalID
	}
}

func codexProcessID(raw json.RawMessage) (int64, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// ── 输出解析 ──────────────────────────────────────────────────────────────────

// codexOutputParts 取调用输出里的运行时抬头（第一项第一行）与各段文字。
// 输出是 input_text 内容项数组，少数是一整段字符串（抬头 + 「Output:」+ 脚本打出的内容）。
func codexOutputParts(raw json.RawMessage) (header string, texts []string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", nil
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", nil
		}
		head, rest, found := strings.Cut(s, "\nOutput:\n")
		header = firstLine(head)
		if found {
			texts = []string{rest}
		}
	case '[':
		var items []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &items) != nil {
			return "", nil
		}
		for i, it := range items {
			if it.Type != "input_text" {
				continue
			}
			if i == 0 {
				header = firstLine(it.Text)
			}
			texts = append(texts, it.Text)
		}
	}
	return header, texts
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

var codexCellRe = regexp.MustCompile(`^Script running with cell ID (\d+)$`)

func codexCellRunning(header string) (int64, bool) {
	m := codexCellRe.FindStringSubmatch(header)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

func codexCellEnded(header string) bool {
	return header == "Script completed" || header == "Script failed" || header == "Script terminated"
}

type codexExecReturn struct {
	sessionID int64 // 0 = 没有
	exited    bool  // 带 exit_code
}

// codexExecReturns：每一段整段 json.Unmarshal，在解析树里找同时带 chunk_id / wall_time_seconds / output 的对象
// （exec_command / write_stdin 的返回签名）。命令自己的输出在 output 字符串里，不下钻、不参与。
func codexExecReturns(texts []string) []codexExecReturn {
	var out []codexExecReturn
	for _, t := range texts {
		t = strings.TrimSpace(t)
		if t == "" || (t[0] != '{' && t[0] != '[') {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) != nil {
			continue
		}
		walkExecReturns(v, &out)
	}
	return out
}

func walkExecReturns(v any, out *[]codexExecReturn) {
	switch x := v.(type) {
	case map[string]any:
		_, a := x["chunk_id"]
		_, b := x["wall_time_seconds"]
		_, c := x["output"]
		if a && b && c {
			ret := codexExecReturn{}
			if n, ok := x["session_id"].(json.Number); ok {
				if id, err := n.Int64(); err == nil {
					ret.sessionID = id
				}
			}
			_, ret.exited = x["exit_code"]
			*out = append(*out, ret)
			return // 返回对象内部不再下钻
		}
		for _, e := range x {
			walkExecReturns(e, out)
		}
	case []any:
		for _, e := range x {
			walkExecReturns(e, out)
		}
	}
}

// codexExecCmd 从 exec 脚本里取 tools.exec_command({cmd: "..."}) 的命令原文；取不到返回空（不猜）。
var codexCmdRe = regexp.MustCompile("\\bcmd\\s*:\\s*(\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|`(?:[^`\\\\]|\\\\.)*`)")

func codexExecCmd(script string) string {
	i := strings.Index(script, "tools.exec_command(")
	if i < 0 {
		return ""
	}
	m := codexCmdRe.FindStringSubmatch(script[i:])
	if m == nil {
		return ""
	}
	lit := m[1]
	if lit[0] == '"' {
		var s string
		if json.Unmarshal([]byte(lit), &s) == nil {
			return s
		}
		return ""
	}
	return strings.NewReplacer(`\'`, `'`, "\\`", "`", `\\`, `\`, `\n`, "\n", `\t`, "\t").Replace(lit[1 : len(lit)-1])
}

// ── 暂缓 ─────────────────────────────────────────────────────────────────────

// deferAt（Codex）：有调用开着时，读到工具类完成项而它所在调用的输出行不在同一块 → 从该行起暂缓（≤ 300 ms），
// 免得页面短暂同时出现「已完成的正式行 + 还开着的调用行」。
func (c *codexImpl) deferAt(p *Projection, lines []Line, now int64) int {
	if len(p.live.calls) == 0 {
		return len(lines)
	}
	closed := map[string]int{}
	for i, l := range lines {
		if !bytes.Contains(l.Data, []byte(`_call_output"`)) {
			continue
		}
		var r codexRecord
		var resp codexResponse
		if json.Unmarshal(l.Data, &r) == nil && r.Type == "response_item" && json.Unmarshal(r.Payload, &resp) == nil {
			if _, open := p.live.calls[resp.CallID]; open {
				closed[resp.CallID] = i
			}
		}
	}
	for i, l := range lines {
		if !bytes.Contains(l.Data, []byte(`"item_completed"`)) {
			continue
		}
		var r codexRecord
		var ev codexEvent
		if json.Unmarshal(l.Data, &r) != nil || json.Unmarshal(r.Payload, &ev) != nil || ev.Item == nil || !codexToolItem(ev.Item.Type) {
			continue
		}
		after := false
		for _, ci := range closed {
			if ci > i {
				after = true
				break
			}
		}
		if !after {
			return i
		}
	}
	return len(lines)
}

func codexToolItem(t string) bool {
	switch t {
	case "CommandExecution", "McpToolCall", "FileChange", "ImageView", "Extension":
		return true
	}
	return false
}
