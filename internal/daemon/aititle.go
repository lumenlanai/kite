package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── 会话智能命名：daemon 读 claude transcript 的 AI 生成标题上报 ────────────
//
// 真 TUI 主路是裸字节 PTY 镜像、daemon 不解析对话，无法像 headless 从首条 prompt 派生标题。但 claude
// 把 AI 生成会话名写进其 transcript jsonl 的 `{"type":"ai-title","aiTitle":"..."}` 行（本机真 transcript
// 实测证实，与 relay archive_md.go 解析约定一致）。本文件在**产出停顿**（term.output 静默 2.5s）时读
// transcript 尾提取 AI 名、变化即上报 relay（SetAITitle 升级默认标题、不覆盖手改）。
//
// 抗挂死 / 有界（沿 gitstatus/dirlist 同源约束）：只读**文件尾** 128KB（AI 名随对话演进重写、最新在尾），
// fsCall 超时兜底（transcript 可能在 TCC 保护目录 / 死挂载上）；只读、绝不写 transcript / PTY。
// Codex 的标题生成见 codex_title.go。

const (
	// aiTitleDebounce —— 产出停顿窗口：term.output 静默满此窗才读一次 ai-title（与 web git 卡 idle 刷新同量级）。
	// 连续输出中 timer 不断重置、不触发；静默才读——不常驻轮询、零热路径文件 IO。
	aiTitleDebounce = 2500 * time.Millisecond
	// aiTitleTailBytes —— 只读 transcript 文件尾字节数上界（AI 名随对话重写、最新在尾）：有界、廉价。
	aiTitleTailBytes = 128 * 1024
	// aiTitleReadTimeout —— 单次读文件预算（fsCall 兜底：保护目录 / 死挂载不拖住）。
	aiTitleReadTimeout = 1 * time.Second
	// aiTitleMaxLen —— AI 名展示上界（rune）：截断异常/超长标题，防灌 relay/web。
	aiTitleMaxLen = 80
)

// enableAITitle 为 claude 真 TUI 会话装配 ai-title 探测（spawnPTYSession 起会话后按 vendor 调）。
// archiveID = claude 钉死的 session-id（= ~/.claude/projects/<cwd>/<id>.jsonl 文件名）。空 id 不装配。
func (s *ptySession) enableAITitle(archiveID string) {
	if archiveID == "" {
		return
	}
	s.aiTitleMu.Lock()
	s.aiTitleID = archiveID
	s.aiTitleMu.Unlock()
	s.aiTitleArmed.Store(true) // 热路径 gate：emitOutput 只做一次原子 Load
}

// bumpAITitle 重置产出停顿去抖（emitOutput armed 时调，非热点：仅 claude 会话）：静默满 aiTitleDebounce
// 才触发 readAITitle。连续输出不断重置、不读文件。
func (s *ptySession) bumpAITitle() {
	s.aiTitleMu.Lock()
	defer s.aiTitleMu.Unlock()
	if s.aiTitleID == "" {
		return
	}
	if s.aiTitleTimer != nil {
		s.aiTitleTimer.Reset(aiTitleDebounce)
		return
	}
	s.aiTitleTimer = time.AfterFunc(aiTitleDebounce, s.readAITitle)
}

// stopAITitle 停去抖 timer + 撤 arm（Close 调）：防会话结束后回调空转读已删 transcript。
func (s *ptySession) stopAITitle() {
	s.aiTitleArmed.Store(false)
	s.aiTitleMu.Lock()
	if s.aiTitleTimer != nil {
		s.aiTitleTimer.Stop()
		s.aiTitleTimer = nil
	}
	s.aiTitleID = ""
	s.aiTitleMu.Unlock()
}

// readAITitle 定位 claude transcript、读尾提取最新 AI 名，变化即上报 SessionAITitle（去重 lastAITitle）。
// transcript 未生成/未定位/无 ai-title → 诚实不报（下次静默再试）。relay 侧 SetAITitle set-once + 不覆盖手改。
func (s *ptySession) readAITitle() {
	s.aiTitleMu.Lock()
	id := s.aiTitleID
	s.aiTitleMu.Unlock()
	if id == "" {
		return
	}
	path, err := locateClaudeTranscript(s.workspace, id)
	if err != nil {
		return // transcript 尚未生成 / 未定位：诚实不报，下个静默窗再试
	}
	title := extractLatestAITitle(path)
	if title == "" {
		return
	}
	if r := []rune(title); len(r) > aiTitleMaxLen {
		title = string(r[:aiTitleMaxLen])
	}
	s.aiTitleMu.Lock()
	if title == s.lastAITitle { // 同名去重（含并发/重复触发）
		s.aiTitleMu.Unlock()
		return
	}
	s.lastAITitle = title
	s.aiTitleMu.Unlock()
	if f, e := wire.NewFrame(wire.TypeSessionAITitle, wire.SessionAITitle{SessionID: s.sessionID, Title: title}); e == nil {
		s.sup.emit(f)
	}
}

// extractLatestAITitle 读 transcript 文件尾、扫出最后一条 ai-title 的 aiTitle 值（无 → 空）。
// fsCall 兜底超时（保护目录/死挂载不拖住）；只读文件尾、有界。
func extractLatestAITitle(path string) string {
	data, err := fsCall(aiTitleReadTimeout, func() ([]byte, error) {
		return readFileTail(path, aiTitleTailBytes)
	})
	if err != nil {
		return ""
	}
	return latestAITitleFromJSONL(data)
}

// readFileTail 读文件最后 maxBytes 字节（超则从 size-maxBytes 起读到 EOF；小文件整读）。
func readFileTail(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path = locateClaudeTranscript 定位的 ~/.claude 内 transcript，非用户输入
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if size := st.Size(); size > maxBytes {
		if _, err := f.Seek(size-maxBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}

// latestAITitleFromJSONL 逐行扫 jsonl，取**最后**一条 `{"type":"ai-title","aiTitle":"..."}` 的 aiTitle
// （AI 名随对话演进多次重写，最后一条=当前名）。尾读起始的半截首行 / 坏行 json 解析失败 → 跳过（容错）。
func latestAITitleFromJSONL(data []byte) string {
	needle := []byte(`"ai-title"`)
	title := ""
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, needle) { // 快筛：绝大多数行非 ai-title，免全解析
			continue
		}
		var rec struct {
			Type    string `json:"type"`
			AITitle string `json:"aiTitle"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Type == "ai-title" && rec.AITitle != "" {
			title = rec.AITitle // 最后一条胜出
		}
	}
	return title
}
