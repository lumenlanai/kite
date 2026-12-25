package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

var claudeSubtaskIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type claudeSubtaskTail struct {
	nativeTail
	seen   map[string]bool
	steps  int
	recent []wire.ConvSubtaskStep
	// model / effort：这个子任务自己记录里最新一条带模型的助手行（成对），见 claudeChildRecord.modelPair。
	model, effort string
}

// claudeSubtaskModelProbeLimit：结束后补读子任务模型时，一份记录最多读这么多字节。
const claudeSubtaskModelProbeLimit = 1 << 20

// claudeSubtaskMetaMax：子任务元数据文件的大小上限，超过的不认。
const claudeSubtaskMetaMax = 64 << 10

// claudeChildRecord 是子任务自己记录（subagents/agent-<id>.jsonl）里本旁路关心的字段。
type claudeChildRecord struct {
	Type    string `json:"type"`
	Effort  string `json:"effort"`
	Message struct {
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

// modelPair：助手行带的模型与思考深度；占位行（<synthetic>）和没有模型的行不算。
func (r *claudeChildRecord) modelPair() (model, effort string) {
	if r.Type != "assistant" || r.Message.Model == "" || r.Message.Model == "<synthetic>" {
		return "", ""
	}
	return r.Message.Model, r.Effort
}

// Shares the parent's four-chunk tick budget. Child records only supply
// progress; main-record notifications remain authoritative for final states.
// 在跑的子任务先用预算读进度；剩下的预算给已结束子任务补读一次模型。
func (t *claudeTodoTailer) drainSubtasks(budget int) {
	if t.sess == nil || t.sess.convProj == nil || t.path == "" {
		return
	}
	projection := t.sess.convProj
	t.sess.registerClaudeSubtasks(t.path)
	ids := projection.ClaudeRunningSubtasks()
	sort.Strings(ids)
	active := map[string]bool{}
	for _, id := range ids {
		active[id] = true
	}
	for id := range t.childTails {
		if !active[id] {
			delete(t.childTails, id)
		}
	}
	budget = t.drainRunningSubtasks(ids, budget)
	t.probeSubtaskModels(active, budget)
}

// drainRunningSubtasks 读在跑子任务的新增记录，返回剩余预算。
func (t *claudeTodoTailer) drainRunningSubtasks(ids []string, budget int) int {
	if len(ids) == 0 || budget <= 0 {
		return budget
	}
	projection := t.sess.convProj
	if t.childTails == nil {
		t.childTails = map[string]*claudeSubtaskTail{}
	}
	start := t.childCursor % len(ids)
	for i := 0; i < len(ids) && budget > 0; i++ {
		index := (start + i) % len(ids)
		id := ids[index]
		t.childCursor = index + 1
		if !claudeSubtaskIDRE.MatchString(id) {
			continue
		}
		child := t.childTails[id]
		if child == nil {
			child = &claudeSubtaskTail{nativeTail: nativeTail{path: claudeSubtaskPath(t.path, id)}, seen: map[string]bool{}}
			t.childTails[id] = child
		}
		chunk, ok, rewound := child.nativeTail.readChunk(claudeTailLimits)
		if rewound {
			child.seen = map[string]bool{}
			child.steps = 0
			child.recent = nil
			child.model, child.effort = "", ""
		}
		if !ok || len(chunk) == 0 {
			continue
		}
		budget--
		child.splitLines(chunk, nativeSink{line: func(l nativeLine) {
			var record claudeChildRecord
			if json.Unmarshal(l.Data, &record) != nil || record.Type != "assistant" {
				return
			}
			if model, effort := record.modelPair(); model != "" {
				child.model, child.effort = model, effort
			}
			for _, block := range record.Message.Content {
				if block.Type != "tool_use" || block.ID == "" || child.seen[block.ID] {
					continue
				}
				child.seen[block.ID] = true
				child.steps++
				child.recent = append(child.recent, projection.ClaudeSubtaskStep(block.Name, block.Input))
				if len(child.recent) > 3 {
					child.recent = child.recent[len(child.recent)-3:]
				}
			}
		}, drop: func(d nativeDrop) { logNativeDrop(t.sess.nativeLog(), t.sessionID, child.path, d) }})
		projection.SubtaskProgress(id, child.steps, child.recent)
		if child.model != "" {
			projection.SubtaskModel(id, child.model, child.effort)
			t.markModelProbed(id)
		}
	}
	return budget
}

// probeSubtaskModels 给不在跑、还没读到模型的子任务补读一次：从文件头逐块读，遇到第一条带模型的助手行即写入并收工；
// 读到文件尾、文件读不到、或读满 claudeSubtaskModelProbeLimit 也收工（只活在本进程内，重启后最多再补读一次）。
func (t *claudeTodoTailer) probeSubtaskModels(active map[string]bool, budget int) {
	if budget <= 0 {
		return
	}
	projection := t.sess.convProj
	var todo []string
	for _, id := range projection.ClaudeSubtaskAgents() {
		if !active[id] && !t.modelProbed[id] && claudeSubtaskIDRE.MatchString(id) {
			todo = append(todo, id)
		}
	}
	if len(todo) == 0 {
		return
	}
	sort.Strings(todo)
	start := t.probeCursor % len(todo)
	for i := 0; i < len(todo) && budget > 0; i++ {
		index := (start + i) % len(todo)
		id := todo[index]
		t.probeCursor = index + 1
		if t.modelProbes == nil {
			t.modelProbes = map[string]*nativeTail{}
		}
		probe := t.modelProbes[id]
		if probe == nil {
			probe = &nativeTail{path: claudeSubtaskPath(t.path, id)}
			t.modelProbes[id] = probe
		}
		chunk, ok, rewound := probe.readChunk(claudeTailLimits)
		if rewound {
			continue
		}
		if !ok || len(chunk) == 0 {
			t.markModelProbed(id)
			continue
		}
		budget--
		found := false
		probe.splitLines(chunk, nativeSink{line: func(l nativeLine) {
			var record claudeChildRecord
			if found || json.Unmarshal(l.Data, &record) != nil {
				return
			}
			if model, effort := record.modelPair(); model != "" {
				found = true
				projection.SubtaskModel(id, model, effort)
			}
		}, drop: func(d nativeDrop) { logNativeDrop(t.sess.nativeLog(), t.sessionID, probe.path, d) }})
		if found || probe.offset >= claudeSubtaskModelProbeLimit {
			t.markModelProbed(id)
		}
	}
}

// markModelProbed 记下这个子任务的模型不用再补读，并丢掉它的补读句柄。
func (t *claudeTodoTailer) markModelProbed(id string) {
	if t.modelProbed == nil {
		t.modelProbed = map[string]bool{}
	}
	t.modelProbed[id] = true
	delete(t.modelProbes, id)
}

func claudeSubtaskPath(transcript, id string) string {
	return filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", "agent-"+id+".jsonl")
}

func (s *ptySession) claudeSubtaskPath(key string) (path string, startOrdinal int64, ok bool) {
	main, _ := s.convSrcPath.Load().(string)
	if main == "" || !claudeSubtaskIDRE.MatchString(key) {
		return "", 0, false
	}
	return filepath.Join(trimJSONL(main), "subagents", "agent-"+key+".jsonl"), 0, true
}

// registerClaudeSubtasks 用 subagents/agent-<id>.meta.json 里的 toolUseId，给在跑但还没有 agentId 的子任务登记编号。
// 没有这样的动作就不扫目录；解析成功的文件只读一次（结果缓存），读不出或写到一半的下次再试。
// 读文件时不持投影锁；任一路径卡住就结束本轮，免得拖住主记录的读取。
func (s *ptySession) registerClaudeSubtasks(transcript string) {
	if s.convProj == nil || transcript == "" {
		return
	}
	pending := s.convProj.ClaudeUnregisteredSubtasks()
	if len(pending) == 0 {
		return
	}
	s.subtask.metaMu.Lock()
	defer s.subtask.metaMu.Unlock()
	dir := filepath.Join(trimJSONL(transcript), "subagents")
	entries, err := guardedOp(dir, claudeTodoReadTimeout, func() ([]os.DirEntry, error) { return os.ReadDir(dir) })
	if err != nil {
		return
	}
	if s.subtask.metas == nil {
		s.subtask.metas = map[string]string{}
	}
	for _, entry := range entries {
		id, prefixed := strings.CutPrefix(entry.Name(), "agent-")
		id, suffixed := strings.CutSuffix(id, ".meta.json")
		// 只认普通文件：符号链接可能指到目录外。
		if !prefixed || !suffixed || !claudeSubtaskIDRE.MatchString(id) || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		tool, seen := s.subtask.metas[path]
		if !seen {
			tool, err = guardedOp(path, claudeTodoReadTimeout, func() (string, error) { return readClaudeSubtaskMeta(path) })
			if errors.Is(err, errFSOpTimeout) {
				return
			}
			if err != nil {
				continue
			}
			s.subtask.metas[path] = tool
		}
		if pending[tool] {
			s.convProj.RegisterClaudeSubtask(tool, id)
		}
	}
}

// readClaudeSubtaskMeta 读出元数据里的派出动作 id；超过大小上限的按没有处理。
func readClaudeSubtaskMeta(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // path 在本对话记录的 subagents 目录下，且已确认是普通文件
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, claudeSubtaskMetaMax+1))
	if err != nil || len(data) > claudeSubtaskMetaMax {
		return "", err
	}
	var meta struct {
		ToolUseID string `json:"toolUseId"`
	}
	err = json.Unmarshal(data, &meta)
	return meta.ToolUseID, err
}
