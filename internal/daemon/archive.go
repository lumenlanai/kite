package daemon

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// ArchiveUploader 把一段脱敏 + gzip 后的会话 jsonl 经出站 HTTPS 上行 relay 归档。
// 由 RelayLink 注入（uploadArchive）。rawSize = 脱敏前原始字节数（供 relay 落索引 archive_size）；
// vendor = 会话 agent 厂商（relay 建档时活跃会话可能已不在内存 map，
// 取不到 sess.Vendor → 列空。daemon 这里 meta.vendor 是权威源，随 header 上行让 relay 兜底）。
type ArchiveUploader func(sessionID string, rawSize int, vendor string, gzData []byte) error

// maxArchiveRawBytes 是单会话 transcript 体积闸：脱敏前原始 jsonl 超此上界
// 则跳过归档（log 告警、不静默截断——截断会破坏 jsonl 行结构且让回放不完整）。25MB 足够覆盖绝大多数
// 会话（实测单会话数 MB~10MB），gzip 后上行 ~1/8。极少数超大会话 M2 再做分片 / 流式上传。
const maxArchiveRawBytes = 25 * 1024 * 1024

// archiveSessionAsync 在会话结束后异步捕获该会话的 claude 原生 jsonl transcript 上行归档。
//
// 异步（独立 goroutine）：emitDone 不被文件读取 / 脱敏 / gzip / HTTP 上行阻塞（这些可能耗数十 ms~秒），
// 会话已亡、jsonl 已实时落盘不再变，慢一点无碍。先在锁内取 meta 快照（避免与 Run 收尾 delete sessMeta
// 竞态），再 spawn。
//
// 守门（任一不满足静默跳过，不报错——归档是增值能力，缺它不该影响会话主路）：
//   - cfg.Archive 关 → 不归档（AC-8）；
//   - 无 archiveUpload 注入（单测 / 无 relay link）→ 无处可传；
//   - 非 claude → M1 仅 claude 干净链路（codex/opencode = M2）；
//   - archiveID / workspace 空 → 无从定位 jsonl。
func (p *ProcSupervisor) archiveSessionAsync(sessionID string, recordGz []byte) {
	if p == nil || !p.cfg.Archive || p.archiveUpload == nil {
		return
	}
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	p.mu.Unlock()
	if !ok {
		return
	}
	// 放开全 vendor：有本地结构化源的 vendor（claude jsonl / codex rollout）走文件归档；
	// 无结构化源的（opencode/qoder/copilot/trae/…）走 termstream 兜底——但 termstream 需 emu 内容、
	// 由 emitDone 在会话对象仍活时同步捕获后调 archiveTermstreamAsync，不走这里的文件路。
	if !isArchivableFileVendor(meta.vendor) || meta.workspace == "" {
		return
	}
	if meta.archiveID == "" {
		// codex 短会话兜底：archiveID 靠 backfillCodexResumeKey 异步回扫，会话在首轮命中前
		// 结束 → archiveID 恒空、此前静默漏档。这里按本进程唯一 origin 精确定位 rollout 补齐。
		//
		// 扫描改走共用的 finalizeCodexResumeKey：同一次扫描，但**同时回写 p.state 的
		// ResumeKey**。此前本处只把 id 喂 doArchiveSession、不回写，导致归档吃到了兜底而 resume 没吃到
		// ——「codex 归档正常、却恒不可 resume」的不对称就出在这。
		//
		// vendor/spawnedAt 守门**保留在此处早退**（虽然 finalize 内亦有同款守门）：非 codex 会话必须在
		// 起 goroutine 前就返回，不进日志分支——归档是增值能力，主路不该为它多起 goroutine。
		// spawnedAt 零值不扫：它提供 origin 精确匹配所需的日期目录锚；无锚时宁漏不猜。
		if !rolloutScans(wire.VendorOf(meta.vendor)) || meta.spawnedAt.IsZero() {
			return
		}
		go func() {
			id := p.finalizeResumeKey(sessionID, meta)
			if id == "" {
				p.log.Debug("codex 会话归档跳过：兜底回扫未命中 rollout（会话未产出 turn / 落盘晚于会话结束）",
					zap.String("session", sessionID))
				p.uploadSessionRecord(sessionID, recordGz)
				return
			}
			p.doArchiveSession(sessionID, meta.workspace, id, meta.vendor, recordGz)
		}()
		return
	}
	go p.doArchiveSession(sessionID, meta.workspace, meta.archiveID, meta.vendor, recordGz)
}

// isArchivableFileVendor 报告某 vendor 有「本地结构化 transcript 文件源」可归档：
// claude（~/.claude/projects jsonl）+ codex（~/.codex/sessions rollout）。其余 vendor 无已知本地源、走 termstream 兜底。
func isArchivableFileVendor(vendor string) bool {
	return agentRows[wire.VendorOf(vendor)].archive != nil
}

func isConvIngestVendor(vendor, version string) bool {
	row := agentRows[wire.VendorOf(vendor)]
	return row.archive != nil || row.conv != nil && row.conv.ingestVersion != nil && row.conv.ingestVersion(version)
}

type archiveResult int

const (
	archiveStored archiveResult = iota
	archiveTooLarge
	archiveNoSource
	archiveFailed
)

type archiveCounts struct{ stored, tooLarge, noSource, failed int }

// doArchiveSession 执行实际归档：按 vendor 定位 transcript → 读取 → 体积闸 → 脱敏 → gzip → 上行。
func (p *ProcSupervisor) doArchiveSession(sessionID, workspace, archiveID, vendor string, recordGz []byte) archiveResult {
	path, err := locateTranscript(vendor, workspace, archiveID)
	if err != nil {
		// 文件未落盘（会话没产出 / claude 未及写）——如实记 debug，不告警刷屏。
		p.log.Debug("会话归档跳过：未定位到 transcript jsonl",
			zap.String("session", sessionID), zap.String("archiveID", archiveID), zap.Error(err))
		p.uploadSessionRecord(sessionID, recordGz)
		return archiveNoSource
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		p.log.Warn("会话归档读取 jsonl 失败", zap.String("session", sessionID), zap.String("path", path), zap.Error(err))
		return archiveFailed
	}
	if len(raw) == 0 {
		p.uploadSessionRecord(sessionID, recordGz)
		return archiveNoSource
	}
	if len(raw) > maxArchiveRawBytes {
		p.log.Warn("会话归档跳过：transcript 超体积闸（M2 做分片）",
			zap.String("session", sessionID), zap.Int("bytes", len(raw)), zap.Int("limit", maxArchiveRawBytes))
		if err := p.archiveUpload(sessionID, len(raw), vendor, nil); err != nil {
			p.log.Warn("超限归档索引上报失败", zap.Error(err))
		} else {
			p.uploadSessionRecord(sessionID, recordGz)
		}
		return archiveTooLarge
	}
	rawSize := len(raw)
	// 密钥交付 ⑦：已交付给会话的值及其已知变形，在通用脱敏之前先换成遮罩。值作废、daemon 重启之后
	// 续接再归档时，靠落盘的带密钥指纹照样遮得住。
	raw = secretEgressText(sessionID, raw, secretExitArchive)
	// daemon 侧第一层脱敏（密钥/token/密码绝不入档；relay 侧二次校验兜底）。
	red := redact.JSONLines(raw)
	gz, err := gzipBytes(red)
	if err != nil {
		p.log.Warn("会话归档 gzip 失败", zap.String("session", sessionID), zap.Error(err))
		return archiveFailed
	}
	if err := p.archiveUpload(sessionID, rawSize, vendor, gz); err != nil {
		p.log.Warn("会话归档上行 relay 失败", zap.String("session", sessionID), zap.Error(err))
		return archiveFailed
	}
	p.uploadSessionRecord(sessionID, recordGz)
	p.log.Info("会话归档已上行 relay",
		zap.String("session", sessionID), zap.Int("rawBytes", rawSize), zap.Int("gzBytes", len(gz)))
	return archiveStored
}

// archiveTermstreamAsync 归档无结构化本地源的 vendor（opencode/qoder/copilot/trae/…）的**终端明文快照**
// text 由调用方（emitDone）在会话对象仍活时同步渲染 emu 得到（异步归档拿不到 emu）。
// 走同一脱敏 → gzip → 上行链；relay 侧按 vendor 把明文包成 claude schema 落库、可回放。
func (p *ProcSupervisor) archiveTermstreamAsync(sessionID, vendor, text string, recordGz []byte) {
	if p == nil || !p.cfg.Archive || p.archiveUpload == nil {
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	go p.doArchiveTermstream(sessionID, vendor, []byte(text), recordGz)
}

// doArchiveTermstream 执行 termstream 归档：体积闸 → 脱敏 → gzip → 上行（in-memory 明文，无文件读取）。
func (p *ProcSupervisor) doArchiveTermstream(sessionID, vendor string, raw []byte, recordGz []byte) {
	if len(raw) == 0 {
		return
	}
	if len(raw) > maxArchiveRawBytes {
		// 终端明文快照有界（emu ~2000 行 scrollback），几乎不会超；超则记 warn 不静默截断。
		p.log.Warn("会话归档跳过：termstream 超体积闸",
			zap.String("session", sessionID), zap.Int("bytes", len(raw)), zap.Int("limit", maxArchiveRawBytes))
		if err := p.archiveUpload(sessionID, len(raw), vendor, nil); err != nil {
			p.log.Warn("超限归档索引上报失败", zap.Error(err))
		} else {
			p.uploadSessionRecord(sessionID, recordGz)
		}
		return
	}
	rawSize := len(raw)
	raw = secretEgressText(sessionID, raw, secretExitArchive) // 密钥交付 ⑦：同上
	// Termstream is plain text, not JSONL: preserve cross-line private-key redaction.
	red := redact.JSONLines(redact.Bytes(raw))
	gz, err := gzipBytes(red)
	if err != nil {
		p.log.Warn("会话归档 termstream gzip 失败", zap.String("session", sessionID), zap.Error(err))
		return
	}
	if err := p.archiveUpload(sessionID, rawSize, vendor, gz); err != nil {
		p.log.Warn("会话归档 termstream 上行 relay 失败", zap.String("session", sessionID), zap.Error(err))
		return
	}
	p.uploadSessionRecord(sessionID, recordGz)
	p.log.Info("会话归档已上行 relay（termstream 兜底）",
		zap.String("session", sessionID), zap.String("vendor", vendor), zap.Int("rawBytes", rawSize))
}

// uploadSessionRecord 在归档行落库之后上行会话记录：正文超限、只落索引的归档行同样要交。
// 没有记录 / 没装上行器时静默跳过，relay 的补算任务会兜底；失败只记日志，不让归档算失败。
func (p *ProcSupervisor) uploadSessionRecord(sessionID string, recordGz []byte) {
	if p == nil || p.recordUpload == nil || len(recordGz) == 0 {
		return
	}
	if err := p.recordUpload(sessionID, recordGz); err != nil {
		p.log.Warn("会话记录上行 relay 失败", zap.String("session", sessionID), zap.Error(err))
	}
}

// DrainArchiveForUpgrade 在 daemon 自更新即将退出（强制重启换二进制）前，把本机所有运行中会话
// **同步**归档（[hotfix: daemon 自更新先归档再强升]）。
//
// 为何同步（非 archiveSessionAsync 的 goroutine）：升级末尾 daemon 即 os.Exit → 进程一退，
// archiveSessionAsync spawn 的 goroutine 连同上行 HTTP 一起被杀，归档丢失。这里在退出前同步走完
// 定位 jsonl → 脱敏 → gzip → 上行，确保 transcript 落档后才让升级杀掉会话——根治「升级杀会话致
// 归档丢失 + 用户会话莫名关闭」。
//
// best-effort：守门同 archiveSessionAsync（仅 claude、archiveID/workspace 非空才档）；单会话归档失败
// 只记 warn、不阻断升级（升级是用户明令，不能因某条归档卡死）。整体超时上界由调用方（drainBeforeUpgrade）
// 控制。返回实际归档的会话数。锁内只快照元信息（避免与 Run 收尾 delete sessMeta 竞态），锁外同步上行
// （上行可能耗秒级，不占锁）。
func (p *ProcSupervisor) DrainArchiveForUpgrade() int { return p.drainArchives().stored }

func (p *ProcSupervisor) drainArchives() archiveCounts {
	if p == nil || !p.cfg.Archive || p.archiveUpload == nil {
		return archiveCounts{}
	}
	type job struct {
		sid, workspace, archiveID, vendor string
		spawnedAt                         time.Time
		codexOrigin                       string
		session                           *ptySession
	}
	p.mu.Lock()
	jobs := make([]job, 0, len(p.sessions))
	for sid := range p.sessions {
		meta, ok := p.sessMeta[sid]
		// 升级 drain 放开有文件源的 vendor（claude+codex）。termstream vendor 的
		// drain 归档需在会话对象仍活时渲染 emu，见下方 drainTermstreamArchives（在锁外逐个从会话取）。
		if !ok || !isArchivableFileVendor(meta.vendor) || meta.workspace == "" {
			continue
		}
		// codex 短会话兜底同 archiveSessionAsync：archiveID 空仅 codex 且有 spawn 基准
		// 才进 jobs（锁外现扫，WalkDir 不占锁）；其余 vendor archiveID 空仍跳过。
		if meta.archiveID == "" && (!rolloutScans(wire.VendorOf(meta.vendor)) || meta.spawnedAt.IsZero()) {
			continue
		}
		pty, _ := p.sessions[sid].(*ptySession)
		jobs = append(jobs, job{sid, meta.workspace, meta.archiveID, meta.vendor, meta.spawnedAt, meta.codexOrigin, pty})
	}
	p.mu.Unlock()
	var counts archiveCounts
	for _, j := range jobs {
		if j.archiveID == "" {
			if j.archiveID = codexSessionIDForOrigin(j.spawnedAt, j.workspace, j.codexOrigin); j.archiveID == "" {
				counts.noSource++
				continue
			}
		}
		var recordGz []byte
		if j.session != nil {
			recordGz = j.session.recordPayload(sessionMeta{vendor: j.vendor, workspace: j.workspace})
		}
		switch p.doArchiveSession(j.sid, j.workspace, j.archiveID, j.vendor, recordGz) {
		case archiveStored:
			counts.stored++
		case archiveTooLarge:
			counts.tooLarge++
		case archiveNoSource:
			counts.noSource++
		case archiveFailed:
			counts.failed++
		}
	}
	return counts
}

// locateTranscript 按 vendor 定位其原生 transcript 文件（per-vendor 定位器）。
// claude → ~/.claude/projects/<encode(cwd)>/<sid>.jsonl；codex → ~/.codex/sessions/**/rollout-*-<uuid>.jsonl
// （archiveID = 回扫到的 codex uuid）。其余 vendor 无文件源（走 termstream，不进本函数）。
func locateTranscript(vendor, workspace, archiveID string) (string, error) {
	archive := agentRows[wire.VendorOf(vendor)].archive
	if archive == nil {
		return "", os.ErrNotExist
	}
	return archive.locate(workspace, archiveID)
}

// locateCodexRollout 据 codex 会话 uuid 定位其 rollout jsonl。
// codex 落 ~/.codex/sessions/YYYY/MM/DD/rollout-<ISO>-<uuid>.jsonl；uuid 全局唯一 → glob 命中即返回。
func locateCodexRollout(uuid string) (string, error) {
	if strings.TrimSpace(uuid) == "" {
		return "", os.ErrNotExist
	}
	dir := codexSessionsDir()
	if dir == "" {
		return "", os.ErrNotExist
	}
	// codex 按 YYYY/MM/DD 分层，glob 三层；uuid 唯一，不靠精确日期路径。
	matches, _ := filepath.Glob(filepath.Join(dir, "*", "*", "*", "rollout-*-"+uuid+".jsonl"))
	if len(matches) == 1 {
		return matches[0], nil
	}
	return "", os.ErrNotExist
}

// locateClaudeTranscript 定位某 claude 会话的 jsonl transcript。
//
// 主路：claude 实时把会话写到 ~/.claude/projects/<encode(cwd)>/<sessionId>.jsonl，编码规则 = cwd 绝对路径
// 里每个 '/' 与 '.' 换成 '-'（实测：/home/you/Projects/kite → -home-you-Projects-kite；含 . 的段如
// 0.2.1 → 0-2-1、/.claude → /-claude）。直接拼出路径命中即返回。
//
// 兜底：编码规则边角（特殊字符 / 大小写 / claude 版本差异）可能让直拼 miss，而 sessionId 是全局唯一 uuid
// →在 ~/.claude/projects/*/<sessionId>.jsonl 上 glob 一把必能找到（不靠脆弱的精确编码）。
func locateClaudeTranscript(workspace, sessionID string) (string, error) {
	configDir := claudeConfigDir(homeDir())
	if configDir == "" {
		return "", os.ErrNotExist
	}
	projects := filepath.Join(configDir, "projects")
	// 主路：直拼编码目录。
	direct := filepath.Join(projects, encodeClaudeCwd(workspace), sessionID+".jsonl")
	if st, err := os.Stat(direct); err == nil && !st.IsDir() {
		return direct, nil
	}
	// 兜底：uuid 唯一，跨所有 project 目录 glob。
	matches, _ := filepath.Glob(filepath.Join(projects, "*", sessionID+".jsonl"))
	if len(matches) > 0 {
		return matches[0], nil
	}
	return "", os.ErrNotExist
}

// encodeClaudeCwd 将工作区绝对路径中的斜杠和点换成短横线，得到 Claude 项目的子目录名。
func encodeClaudeCwd(cwd string) string {
	r := strings.NewReplacer("/", "-", ".", "-")
	return r.Replace(cwd)
}

// gzipBytes 把一段字节 gzip 压缩（归档上行省带宽）。
func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
