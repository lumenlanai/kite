package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// newUUID 生成一个合法 UUID（claude --session-id 续接用）。
func newUUID() string { return uuid.NewString() }

// timeNow 抽出取当前时间（便于将来注入测试；codex resumeKey 回扫的「起会话后」基准）。
func timeNow() time.Time { return time.Now() }

// ── TUI 会话扛 daemon 重启续接─────────────────────────
//
// daemon 持有 ptmx，daemon 进程一退 → ptmx 关 → TUI 子进程收 SIGHUP 退出，会话随之死。短暂
// 网络断连（daemon 进程**没**退）靠会话本就活着 + term.snapshot 补屏即可续；本块补的是 **daemon
// 进程重启 / 客户机重启**后的续接：把本机现存 TUI 会话的「重挂所需信息」**本地持久化**，重启后读回、
// 用各 vendor 的原生 resume 能力把会话重挂进新 PTY（恢复上下文，实时屏靠 snapshot/redraw 补）。
//
// ⚠ 三家 vendor resume 能力**实测分化**：
//   - **claude TUI 2.1.183：不可续**。claude TUI 把会话 transcript 缓在进程内存，**不在 SIGTERM /
//     SIGHUP（daemon kill / ptmx 关）时 flush 到 ~/.claude/projects/<slug>/<uuid>.jsonl**。实测即便
//     `--session-id <uuid>` 显式指定、turn 完成、idle 后 SIGTERM，`--resume <uuid>` 仍报「No conversation
//     found with session ID」。故 claude TUI 跨 daemon kill **无法真续接上下文**——诚实标注、不伪装。
//     （headless `claude --print --session-id` 立即落盘、可 --resume，但那是过时回退路；真 TUI 主路不通。）
//   - **codex 0.136.0：会话实时落盘**（~/.codex/sessions/YYYY/MM/DD/rollout-*-<uuid>.jsonl），SIGTERM
//     后文件存活，`codex resume <uuid>` 是真能力 → 重挂续接**原语具备**。
//   - **opencode 1.17.8：会话落盘** ~/.local/share/opencode，`opencode --session <id>` / `--continue`
//     是真能力 → 重挂续接**原语具备**。
//
// 工程取舍（红线 G1：不假装）：本块把持久化 + 重挂 plumbing 全做齐（记录/读回/按 vendor resume argv 重起 PTY）。
// **KITE_DAEMON_TUI_RESUME 默认 on**（[修 #13]，见 config.go：daemon 重启后重挂会话、配合 relay 挂起态把离线
// 会话拉回 running）。**per-vendor carve-out**（见 tty_spec.resumeRestoresContext +
// RestoreTUISessions）：仅 codex（实时落盘、`codex resume <uuid>` 真续上下文）会被重挂；claude（TUI 不落盘、
// resume 起空白）/ opencode（无 resumeKey 回扫）**不重生空白会话顶原 id 冒充续上**——诚实标结束（曾经「仍重挂
// 保槽位」会误导用户，砍掉）。relay 侧 reconcile（块 A）无条件生效，与本块解耦：不论会话有没有续上，僵尸 running
// 都被对账落 Done。

// persistedSession 是一条本机 TUI 会话重挂所需的最小信息。
type persistedSession struct {
	SessionID string `json:"sessionId"` // daemon 侧会话 id（重挂时复用、web 无感续接）
	Agent     string `json:"agent"`     // 实例名（如 claude / codex / opencode / kimi）
	Vendor    string `json:"vendor"`    // 规范厂商串（如 claude-code / codex / opencode / kimi）
	Workspace string `json:"workspace"` // 工作区（cmd.Dir，resume 必须同目录）
	// ResumeKey 是该 vendor 原生的会话续接 key：
	//   - claude：启动时 daemon 用 `--session-id <uuid>` 指定的 uuid（理论 resume key，实测不可用，见上注）；
	//   - codex：实时落盘的 rollout 文件名里的 session uuid；
	//   - opencode：opencode 自己的 session id。
	//   - kimi：Kimi Code sessions 目录中的 session id。
	// 空 = 尚未拿到原生 key（如 codex 落盘文件还没出现）→ 重挂时只能起新 TUI、上下文不续（如实）。
	ResumeKey string `json:"resumeKey,omitempty"`
	Cols      uint16 `json:"cols,omitempty"`
	Rows      uint16 `json:"rows,omitempty"`
	// PermissionMode —— 起会话时应用的机器级默认权限档（vendor 专属档位串，spawn 前已经白名单校验）。
	// 恢复（daemon 重启重挂 / 用户主动 resume）按原档重起、不丢档；空 = 原生默认。
	PermissionMode wire.PermissionMode `json:"permissionMode,omitempty"`
	// Effort —— 起会话时真实拼进启动参数的思考深度；恢复按原档重起。空 = 智能体默认。
	Effort string `json:"effort,omitempty"`
	// Model —— 起会话时真实拼进启动参数的模型；恢复按原模型重起。空 = 智能体默认。
	Model string `json:"model,omitempty"`
	// Action identity is relay-authored and must survive daemon restart. Otherwise
	// an auto-restored worker would come back as an ordinary session and could
	// detach from its durable WorkOrder/claim.
	ActionProjectID   string          `json:"actionProjectId,omitempty"`
	ActionWorkOrderID string          `json:"actionWorkOrderId,omitempty"`
	ActionRole        wire.ActionRole `json:"actionRole,omitempty"`
	ActionAttempt     uint32          `json:"actionAttempt,omitempty"`
	// ── 会话生命周期解耦（已终结未删除会话可经用户主动 resume 重开）──
	//
	// 持久化记录的生命周期与会话运行态
	// 解耦：会话终结**不再删记录**，改标 Ended（保留 ResumeKey/Workspace/尺寸），供后续用户点「恢复会话」按
	// 原 sessionID 重挂。清除时机改挂：relay 下发的会话删除通知 + 有界兜底（条目数/记录龄 LRU 清陈旧）。
	Ended bool `json:"ended,omitempty"` // 会话已终结（EndedAt 置位），仍在可恢复窗口内
	// EndedAtUnix —— 终结时刻（Unix 秒），有界兜底按记录龄 LRU 清陈旧项用。
	EndedAtUnix int64 `json:"endedAtUnix,omitempty"`
	// CleanExit —— 会话是否**真·正常退出**：非 kite 主动 kill/SIGTERM **且进程退出码==0**（
	// 收窄：崩溃同样非 kite kill、但落盘完整性无保证，不算 clean）。claude 仅正常退出可保 jsonl 完整 →
	// resume 能恢复上下文；kill/崩溃 → 恢复不了。resumable 判定据此分流（红线 G1）。
	CleanExit bool `json:"cleanExit,omitempty"`
}

// sessionStateStore 把本机现存 TUI 会话集持久化到一个 JSON 文件。
//
// 落在配置同目录的 `tui-sessions.json`（与 removed 标记同策略，保前台/服务态解析一致）。整文件原子
// 重写（写临时文件 + rename），并发安全（mu）。文件缺失 / 解析失败一律当「无持久会话」（不致命）。
type sessionStateStore struct {
	mu   sync.Mutex
	path string
}

// tuiSessionsPath 返回 TUI 会话持久化文件路径（配置目录下的 tui-sessions.json）。取不到配置目录回空。
func tuiSessionsPath() string {
	confPath := os.Getenv("KITE_DAEMON_CONF_FILE")
	if confPath == "" {
		confPath = defaultConfFile()
	}
	if confPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(confPath), "tui-sessions.json")
}

// newSessionStateStore 构建持久化存储；path 空（定位不到配置目录）时所有操作降级为 no-op（不致命）。
func newSessionStateStore() *sessionStateStore {
	return &sessionStateStore{path: tuiSessionsPath()}
}

// loadAll 读回全部持久化会话（文件缺失 / 损坏 → 空集，不报错）。
func (s *sessionStateStore) loadAll() []persistedSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	data, err := os.ReadFile(s.path) //nolint:gosec // 路径由配置目录派生，非用户输入
	if err != nil {
		return nil
	}
	var out []persistedSession
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}

// writeAll 原子重写整个持久化文件（写 .tmp + rename）。path 空时 no-op。
func (s *sessionStateStore) writeAll(sessions []persistedSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sessions, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *sessionStateStore) upsertChecked(rec persistedSession) error {
	all := s.loadAll()
	found := false
	for i := range all {
		if all[i].SessionID == rec.SessionID {
			all[i] = rec
			found = true
			break
		}
	}
	if !found {
		all = append(all, rec)
	}
	return s.writeAll(all)
}

// setResumeKey 只回写某会话的 ResumeKey：codex 结束前兜底回扫命中时调。
//
// 为何不复用 upsert：upsert 整条覆盖，调用方须凑齐 Cols/Rows 等全字段——会把 updateSize 回写的**当前**
// 真实尺寸倒回 meta 里的起始尺寸（残影根因家族）。此处只动一个字段，其余原样。
//
// 仅更新**已存在**记录（记录缺失 = 未登记，不凭空造）；已有非空 key 不覆盖（首启钉死的 claude id 权威，
// 回扫结果不得篡改）；key 为空即 no-op。
func (s *sessionStateStore) setResumeKey(sessionID, key string) {
	if key == "" {
		return
	}
	all := s.loadAll()
	for i := range all {
		if all[i].SessionID != sessionID {
			continue
		}
		if all[i].ResumeKey != "" {
			return // 已有权威 key，不覆盖
		}
		all[i].ResumeKey = key
		_ = s.writeAll(all)
		return
	}
}

// setModelEffort 只回写某会话切换后的模型与深度（对话中途换模型 applied / partial 时调）：
// 恢复时 proc_term 按 rec.Model / rec.Effort 起 TUI，所以换过的模型要落到恢复记录里，下次恢复仍是换过的模型。
// model 为空保持原值；clearEffort 把深度置空（新模型没有深度可调），否则 effort 为空保持原值。
// 仅更新已存在的记录，其余字段（含 PermissionMode：以后换回支持自动的模型时，按原来的档位起）原样。
func (s *sessionStateStore) setModelEffort(sessionID, model, effort string, clearEffort bool) {
	all := s.loadAll()
	for i := range all {
		if all[i].SessionID != sessionID {
			continue
		}
		next := all[i]
		if model != "" {
			next.Model = model
		}
		if clearEffort {
			next.Effort = ""
		} else if effort != "" {
			next.Effort = effort
		}
		if next.Model == all[i].Model && next.Effort == all[i].Effort {
			return
		}
		all[i] = next
		_ = s.writeAll(all)
		return
	}
}

// updateSize 只回写某会话的终端尺寸（web 真实 resize 到达时调，[修桌面 CJK 输入行重复·根因]）：
// spawnPTYSession 初始尺寸用 80×24 兜底并持久化，web 挂载后 term.resize 校正**活** PTY 真实尺寸——但
// ResizeTerm 若不回写持久记录，daemon 自更新 RestoreTUISessions 会按持久的 80×24 重挂 PTY，与 xterm 渲染
// 列宽持续背离 → claude readline 按错列 wrap/清行/重绘，输入行同句重复残影。仅更新**已存在**记录（记录缺失
// = 未开 TUIResume / 会话未登记，不为一次 resize 凭空造重挂记录）；尺寸未变则免一次落盘。
func (s *sessionStateStore) updateSize(sessionID string, cols, rows uint16) {
	all := s.loadAll()
	for i := range all {
		if all[i].SessionID == sessionID {
			if all[i].Cols == cols && all[i].Rows == rows {
				return
			}
			all[i].Cols = cols
			all[i].Rows = rows
			_ = s.writeAll(all)
			return
		}
	}
}

// remove 删一条会话记录（kill 且不保留可恢复窗口时用，如 relay 下发会话删除）。
func (s *sessionStateStore) remove(sessionID string) {
	all := s.loadAll()
	out := make([]persistedSession, 0, len(all))
	for _, r := range all {
		if r.SessionID != sessionID {
			out = append(out, r)
		}
	}
	if len(out) != len(all) {
		_ = s.writeAll(out)
	}
}

// ── 会话记录生命周期─────────────────────────────────────────

// maxEndedRecords / endedRecordTTL —— 已终结记录有界兜底：防 tui-sessions.json 无限膨胀。超窗老会话
// 诚实不可恢复（如实取舍）。按条目数 LRU（保最近 N 条）+ 记录龄（超 TTL 清）双闸。
// 上限由 64 条 / 30 天放宽到 1024 条 / 180 天：64 条撑不起两千份历史里
// 「最近几周的都还能接」，而一条记录只有几百字节（1024 条约 0.5 MB）。
const (
	maxEndedRecords = 1024
	endedRecordTTL  = 180 * 24 * time.Hour
)

// markEnded 把一条会话记录标「已终结」（保留 ResumeKey/Workspace/尺寸供后续用户 resume 重开），而非删除
// 无记录时直接返回，例如未开启 TUIResume 或会话尚未登记。另清理过期的已结束记录。
func (s *sessionStateStore) markEnded(sessionID string, cleanExit bool) {
	all := s.loadAll()
	changed := false
	for i := range all {
		if all[i].SessionID == sessionID {
			all[i].Ended = true
			all[i].EndedAtUnix = timeNow().Unix()
			all[i].CleanExit = cleanExit
			changed = true
			break
		}
	}
	if !changed {
		return
	}
	all = pruneEndedRecords(all, timeNow())
	_ = s.writeAll(all)
}

// clearRunning 删除 Ended 为 false 的遗留记录，保留已结束会话：
// daemon 正常退出（CloseAll）不烧掉可恢复窗口——「关 daemon 再开」仍能恢复已终结会话。
func (s *sessionStateStore) clearRunning() {
	all := s.loadAll()
	out := make([]persistedSession, 0, len(all))
	for _, r := range all {
		if r.Ended {
			out = append(out, r)
		}
	}
	if len(out) != len(all) {
		_ = s.writeAll(pruneEndedRecords(out, timeNow()))
	}
}

// get 取一条记录（用户 resume 时按 sessionID 查）。返回是否命中。
func (s *sessionStateStore) get(sessionID string) (persistedSession, bool) {
	for _, r := range s.loadAll() {
		if r.SessionID == sessionID {
			return r, true
		}
	}
	return persistedSession{}, false
}

// resumableIDs 返回全部「已终结且可恢复」记录的 sessionID（Hello.ResumableSessions 上报用）。
func (s *sessionStateStore) resumableIDs() []string {
	var out []string
	for _, r := range s.loadAll() {
		if r.Ended && recordResumable(r) {
			out = append(out, r.SessionID)
		}
	}
	return out
}

// pruneEndedRecords 有界兜底：清超 TTL 的 Ended 记录，再按 EndedAtUnix 保最近 maxEndedRecords 条 Ended 记录。
// 运行态记录（Ended=false）不受限（数量天然有界于在跑会话数）。纯函数便于单测。
func pruneEndedRecords(all []persistedSession, now time.Time) []persistedSession {
	cutoff := now.Add(-endedRecordTTL).Unix()
	kept := make([]persistedSession, 0, len(all))
	ended := make([]persistedSession, 0, len(all))
	for _, r := range all {
		if !r.Ended {
			kept = append(kept, r)
			continue
		}
		if r.EndedAtUnix > 0 && r.EndedAtUnix < cutoff {
			continue // 超龄，诚实弃
		}
		ended = append(ended, r)
	}
	// 按终结时间降序，保最近 N 条。
	sort.Slice(ended, func(i, j int) bool { return ended[i].EndedAtUnix > ended[j].EndedAtUnix })
	if len(ended) > maxEndedRecords {
		ended = ended[:maxEndedRecords]
	}
	return append(kept, ended...)
}

// recordResumable 判一条会话记录是否**可经 vendor 原生 resume 真恢复上下文**（红线 G1）：
// vendor 有 resume 原语（canResume）+ 已拿到 resumeKey + 上下文在结束时已落盘（contextPersistedForRecord）。
func recordResumable(r persistedSession) bool {
	return r.ResumeKey != "" && ttySpecFor(r.Vendor).canResume() && contextPersistedForRecord(r)
}

// contextPersistedForRecord 报告某 vendor 会话结束后，其上下文是否已落盘、可被 resume
// 恢复（per-vendor 分流，红线 G1 不冒充）：
//   - codex：会话实时落盘 ~/.codex/sessions/**/rollout-*.jsonl → 恒 true（不依赖 cleanExit）。
//   - opencode：会话落盘 ~/.local/share/opencode → 恒 true（原语具备；resumeKey 回扫是另一环，见 recordResumable）。
//   - claude：以该会话钉死的 resumeKey 定位实时 transcript；文件存在且非空就是恢复能力的权威证据。
//     不能再把进程退出码当唯一闸：Windows/不同 Claude 版本的 `/exit` 可能返回非零，但上下文已完整落盘，
//     因此兼容旧的 CleanExit=true 记录；缺少文件且无正常退出记录时，拒绝续接。
//   - 旧 DSH TUI 记录只读保留；ACP 续接以 dsh-state 的 native session id 为准。
//   - 其它（copilot/qoder/trae）：无核实的原生 resume 落盘契约 → false（诚实降级）。
func contextPersistedForRecord(r persistedSession) bool {
	spec := ttySpecFor(r.Vendor)
	if carrierFor(r.Vendor) == carrierClaudeTx {
		if path, err := locateClaudeTranscript(r.Workspace, r.ResumeKey); err == nil {
			if st, statErr := os.Stat(path); statErr == nil && !st.IsDir() && st.Size() > 0 {
				return true
			}
		}
		return r.CleanExit // 兼容已持久化的正常退出记录。
	}
	return spec.resumeKeyScan != scanNone
}

// ── 会话删除通知────────────────────────────────────────

// ForgetSession 处理 relay 下发的会话删除通知（session.forget）：用户已删除该会话卡，本机续接记录随之清除
// ——被删会话不再可恢复、不再随 hello.ResumableSessions 上报、workspace/resumeKey 不滞留 tui-sessions.json
// （也不占 Ended LRU 配额）。只清持久记录、不碰运行态（删除在 relay 侧已被 running→409 挡住；防御性不动
// p.sessions）。记录不存在幂等 no-op。
func (p *ProcSupervisor) ForgetSession(sessionID string) {
	if sessionID == "" {
		return
	}
	p.state.remove(sessionID)
	if dir := p.deliveryDir(sessionID); dir != "" {
		_ = os.RemoveAll(dir)
	}
	p.forgetRuntimeObservation(sessionID)
	p.endSessionCommons(sessionID, false)
	p.log.Info("已清除被删除会话的续接记录（relay session.forget，[v0.6.3 plan14 Y4]）",
		zap.String("session", sessionID))
}

// ── Codex 原生 session id 精确绑定─────────────────────
//
// Codex 实时将会话写入 sessions/YYYY/MM/DD/ 下的 rollout JSONL 文件。
// Codex 初次启动不接受指定会话 ID。因此 daemon 启动 Codex TUI 后，
// 为该进程注入唯一 origin，并只认 session_meta.originator 精确匹配且文件名 ID、metadata ID、cwd、
// 主线程身份一致的 rollout；再从文件名取 uuid 作 resumeKey，重启后 `codex resume <uuid>` 重挂。
// 不使用 cwd+mtime 猜测；身份缺失、重复或不一致时宁漏不误归。

var codexRolloutRe = regexp.MustCompile(`rollout-.*-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl$`)

// codexSessionsDir 返回 codex 会话落盘根目录（<codexHome>/sessions）。取不到配置目录回空。
func codexSessionsDir() string {
	dir := codexHomeDir(homeDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sessions")
}

// sameWorkspacePath 判两路径是否同一目录：Clean 相等，或 best-effort 解析符号链接后相等
// （codex 记录的 cwd 可能是 realpath 形态，如 macOS /tmp→/private/tmp）。任一为空不算同。
func sameWorkspacePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ra == rb
}

// Only an exact live-process writable descriptor may replace a Codex key.
// Historical discovery continues to use setResumeKey's first-key rule.
func (s *sessionStateStore) replaceResumeKey(sessionID, key string) error {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var all []persistedSession
	if err = json.Unmarshal(data, &all); err != nil {
		return err
	}
	for i := range all {
		if all[i].SessionID != sessionID || all[i].Ended {
			continue
		}
		all[i].ResumeKey = key
		raw, err := json.MarshalIndent(all, "", "  ")
		if err != nil {
			return err
		}
		if err = os.WriteFile(s.path+".tmp", raw, 0o600); err != nil {
			return err
		}
		return os.Rename(s.path+".tmp", s.path)
	}
	return nil
}
