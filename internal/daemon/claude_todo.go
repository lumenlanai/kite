package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── claude 任务清单解析（真 TUI 旁路，对齐 codex 的 update_plan 面板） ─────────────────────────
//
// 真 TUI 只有裸字节可镜像，清单结构进不了 web 面板；但 claude 与 codex 一样实时增量落盘 transcript
// （~/.claude/projects/<encode(cwd)>/<session-id>.jsonl），清单在里面是结构化的。这里旁路读它，解析出
// 任务清单发 todo.update（web 与 codex 走同一渲染路径）。xterm 仍是交互唯一真源，本路只读。
//
// claude 2.1.x 有两套清单工具，实测同一份 transcript 里两者都可能出现，故都解析：
//   - TodoWrite：一次调用给**完整清单**（input.todos[]），整张替换。
//   - Task* 家族（TaskCreate / TaskUpdate）：逐条增量。创建结果里带任务号
//     （tool_result 文本 "Task #3 created successfully: 修复登录"），状态改动走 TaskUpdate。
//     另外 transcript 里周期性出现的任务清单提醒块（"#1. [pending] 标题" 一行一条）是**全量快照**，
//     出现即以它为准——它比逐条重放更能纠正遗漏。
//
// 两套并存时以 Task* 为准（新形态），仅当没有任何 Task 条目时回落 TodoWrite 清单。

const (
	// claudeTodoMaxItems —— 单会话清单条数上界：超出截断，防畸形 / 超长 transcript 撑爆面板与帧。
	claudeTodoMaxItems = 64
	// claudeTodoMaxText —— 单条文本长度上界（rune）。
	claudeTodoMaxText = 200
	// claudeTodoMaxScan —— 单块文本参与清单扫描的字节上界。
	claudeTodoMaxScan = 64 * 1024
)

var (
	// claudeTaskCreatedRe 认工具回执里的任务号与标题："Task #3 created successfully: 修复登录问题"。
	claudeTaskCreatedRe = regexp.MustCompile(`Task\s+#(\d+)\s+created successfully:\s*(.+)`)
	// claudeTaskSnapshotRe 认清单提醒块里的一行："#12. [in_progress] 修复登录问题"。
	claudeTaskSnapshotRe = regexp.MustCompile(`^#(\d+)\.\s*\[([a-z_]+)\]\s*(.+)$`)
)

// claudeTaskEntry 是 Task* 形态下的一条任务。
type claudeTaskEntry struct {
	id         int
	subject    string
	activeForm string
	status     wire.TodoStatus
}

// claudeTodoState 聚合一个会话的清单态。非并发安全：只由该会话的 tail goroutine 触碰。
type claudeTodoState struct {
	todos []wire.TodoItem // TodoWrite 形态的完整清单
	tasks map[int]*claudeTaskEntry
	// pendingActiveForm 暂存 TaskCreate 给的进行时文案：任务号要等工具回执才知道，先按标题挂着。
	pendingActiveForm map[string]string
	// lastAssistantText 是目前见过的最后一段助手正文，供「一轮已完成」通知当摘要用。
	lastAssistantText string
}

func newClaudeTodoState() *claudeTodoState {
	return &claudeTodoState{tasks: map[int]*claudeTaskEntry{}, pendingActiveForm: map[string]string{}}
}

// snapshot 返回当前应展示的清单：有 Task 条目就用它（按任务号排序），否则回落 TodoWrite 清单。
func (s *claudeTodoState) snapshot() []wire.TodoItem {
	if len(s.tasks) == 0 {
		return s.todos
	}
	ids := make([]int, 0, len(s.tasks))
	for id := range s.tasks {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	if len(ids) > claudeTodoMaxItems {
		ids = ids[:claudeTodoMaxItems]
	}
	out := make([]wire.TodoItem, 0, len(ids))
	for _, id := range ids {
		task := s.tasks[id]
		out = append(out, wire.TodoItem{
			Content:    task.subject,
			Status:     task.status,
			ActiveForm: task.activeForm,
		})
	}
	return out
}

// applyLine 喂一行 transcript JSON，返回清单是否变化。无法解析 / 无关行一律安静跳过。
func (s *claudeTodoState) applyLine(line []byte) bool {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return false
	}
	var row struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &row) != nil {
		return false
	}
	if row.Type != "assistant" && row.Type != "user" {
		return false
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Name    string          `json:"name"`
		Input   json.RawMessage `json:"input"`
		Content json.RawMessage `json:"content"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(row.Message.Content, &blocks) != nil {
		return false
	}
	changed := false
	for _, block := range blocks {
		switch block.Type {
		case "tool_use":
			changed = s.applyToolUse(block.Name, block.Input) || changed
		case "tool_result":
			changed = s.applyText(toolResultText(block.Content)) || changed
		case "text":
			// 助手正文既可能带清单提醒块，也是「本轮说了什么」的唯一来源：末条留给完成通知当摘要
			// （claude 的 Stop 钩子载荷不含任何摘要，不取这里就只能发一条空洞的「一轮已完成」）。
			if row.Type == "assistant" {
				if text := clampTodoText(block.Text); text != "" {
					s.lastAssistantText = text
				}
			}
			changed = s.applyText(block.Text) || changed
		}
	}
	return changed
}

func (s *claudeTodoState) applyToolUse(name string, input json.RawMessage) bool {
	switch name {
	case "TodoWrite":
		var args struct {
			Todos []struct {
				Content    string `json:"content"`
				Status     string `json:"status"`
				ActiveForm string `json:"activeForm"`
			} `json:"todos"`
		}
		if json.Unmarshal(input, &args) != nil {
			return false
		}
		next := make([]wire.TodoItem, 0, len(args.Todos))
		for _, todo := range args.Todos {
			content := clampTodoText(todo.Content)
			if content == "" || len(next) >= claudeTodoMaxItems {
				continue
			}
			next = append(next, wire.TodoItem{
				Content:    content,
				Status:     normalizeClaudeTodoStatus(todo.Status),
				ActiveForm: clampTodoText(todo.ActiveForm),
			})
		}
		if panelSig(next) == panelSig(s.todos) {
			return false
		}
		s.todos = next
		return true
	case "TaskCreate":
		var args struct {
			Subject    string `json:"subject"`
			ActiveForm string `json:"activeForm"`
		}
		if json.Unmarshal(input, &args) != nil {
			return false
		}
		// 任务号在工具回执里，这里只把进行时文案按标题挂起来等回执认领。
		s.registerTaskCreate(clampTodoText(args.Subject), clampTodoText(args.ActiveForm))
		return false
	case "TaskUpdate":
		var args struct {
			TaskID  string `json:"taskId"`
			Status  string `json:"status"`
			Subject string `json:"subject"`
		}
		if json.Unmarshal(input, &args) != nil {
			return false
		}
		id, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(args.TaskID, "#")))
		if err != nil || id <= 0 {
			return false
		}
		// 状态 deleted 的任务当场移除：它不再是计划的一部分，留着只会误导。
		if strings.EqualFold(strings.TrimSpace(args.Status), "deleted") {
			if _, ok := s.tasks[id]; !ok {
				return false
			}
			delete(s.tasks, id)
			return true
		}
		return s.upsertTask(id, clampTodoText(args.Subject), "", normalizeClaudeTodoStatus(args.Status))
	default:
		return false
	}
}

// applyText 从工具回执 / 提醒文本里认两类信号：任务创建回执、清单全量快照。
func (s *claudeTodoState) applyText(text string) bool {
	if text == "" || !strings.Contains(text, "#") {
		return false
	}
	// 巨型工具回执（几十 KB 的命令输出）只扫开头：清单回执与提醒块都在文本前部，全篇跑正则不划算。
	if len(text) > claudeTodoMaxScan {
		text = text[:claudeTodoMaxScan]
	}
	changed := false
	var snapshot map[int]*claudeTaskEntry
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		line = strings.TrimPrefix(line, "- ")
		if match := claudeTaskSnapshotRe.FindStringSubmatch(line); match != nil {
			id, err := strconv.Atoi(match[1])
			if err != nil || id <= 0 {
				continue
			}
			if snapshot == nil {
				snapshot = map[int]*claudeTaskEntry{}
			}
			if len(snapshot) < claudeTodoMaxItems {
				snapshot[id] = &claudeTaskEntry{
					id: id, subject: clampTodoText(match[3]), status: normalizeClaudeTodoStatus(match[2]),
				}
			}
			continue
		}
		if match := claudeTaskCreatedRe.FindStringSubmatch(line); match != nil {
			id, err := strconv.Atoi(match[1])
			if err != nil || id <= 0 {
				continue
			}
			changed = s.upsertTask(id, clampTodoText(match[2]), "", wire.TodoPending) || changed
		}
	}
	if snapshot != nil {
		// 全量快照优先：整张替换，顺带把已被移除的任务清掉（逐条重放做不到这点）。已知的进行时文案
		// （activeForm）在快照里没有，从旧态继承回来，免得面板文案忽然退化。
		for id, entry := range snapshot {
			if old, ok := s.tasks[id]; ok {
				entry.activeForm = old.activeForm
			}
		}
		if claudeTaskSig(snapshot) != claudeTaskSig(s.tasks) {
			s.tasks = snapshot
			changed = true
		}
	}
	return changed
}

func (s *claudeTodoState) upsertTask(id int, subject, activeForm string, status wire.TodoStatus) bool {
	existing, ok := s.tasks[id]
	if !ok {
		if len(s.tasks) >= claudeTodoMaxItems || subject == "" {
			return false
		}
		if activeForm == "" {
			activeForm = s.pendingActiveForm[subject]
		}
		s.tasks[id] = &claudeTaskEntry{id: id, subject: subject, activeForm: activeForm, status: status}
		return true
	}
	changed := false
	if subject != "" && subject != existing.subject {
		existing.subject = subject
		changed = true
	}
	if activeForm != "" && activeForm != existing.activeForm {
		existing.activeForm = activeForm
		changed = true
	}
	if status != "" && status != existing.status {
		existing.status = status
		changed = true
	}
	return changed
}

// registerTaskCreate 记下 TaskCreate 的进行时文案：任务号要等工具回执才知道，先按标题挂着，
// 回执把号补上时再落到条目上。
func (s *claudeTodoState) registerTaskCreate(subject, activeForm string) {
	if subject == "" || activeForm == "" {
		return
	}
	if s.pendingActiveForm == nil {
		s.pendingActiveForm = map[string]string{}
	}
	if len(s.pendingActiveForm) < claudeTodoMaxItems {
		s.pendingActiveForm[subject] = activeForm
	}
}

func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, block := range blocks {
		if block.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(block.Text)
	}
	return b.String()
}

// normalizeClaudeTodoStatus 把各来源的状态串收进 wire 三态；未知一律 pending（不冒充完成）。
func normalizeClaudeTodoStatus(value string) wire.TodoStatus {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "in_progress", "inprogress", "active", "running":
		return wire.TodoInProgress
	case "completed", "complete", "done":
		return wire.TodoCompleted
	default:
		return wire.TodoPending
	}
}

func clampTodoText(value string) string {
	value = strings.TrimSpace(strings.Join(strings.Fields(value), " "))
	// 先遮再截（E4）：值跨在切点上时，截下来的前半截出口守卫认不出来。
	value, _ = secretEgressGuard().String(value)
	runes := []rune(value)
	if len(runes) > claudeTodoMaxText {
		return string(runes[:claudeTodoMaxText]) + "…"
	}
	return value
}

// claudeTaskSig 给任务表做稳定可比较签名（map 序不稳，且条目字段未导出、不能靠 json 签名）。
func claudeTaskSig(tasks map[int]*claudeTaskEntry) string {
	ids := make([]int, 0, len(tasks))
	for id := range tasks {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	var b strings.Builder
	for _, id := range ids {
		task := tasks[id]
		fmt.Fprintf(&b, "%d\x00%s\x00%s\x00%s\n", id, task.status, task.subject, task.activeForm)
	}
	return b.String()
}
