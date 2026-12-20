package daemon

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/wire"
)

// secret_egress.go —— 密钥交付的出口守卫 ⑤：**所有离开 daemon 进程的字节**按本机全部有效值与
// 指纹扫描。
//
// 离开 daemon 的字节在以下位置过滤：
//   - 普通上行帧：RelayLink.enqueueOrdinaryJSON（emit / emitSecretFrame 等都经由它）；
//   - 关键帧：eventOutbox.Enqueue，在 persistAtomic 落盘之前（event-outbox.json 因此不会有值）；
//   - 二进制 term.output：RelayLink.enqueueOrdinaryBinary（③ 已在会话输出处过滤——见 secret_output.go，
//     这里是兜底）；
//   - daemon 日志：secretLogSink 包住日志 writer；
//   - 云鸢工具返回值：mcpServer.encode（E2，范围取全部会话）；
//   - 会话记录：buildRecordPayload（E1，范围取全部会话）；
//   - HTTP 上行（附件、跨机文件、文件预览、抽取正文、存储上传）：文本先遮后传，二进制命中就拒收
//     （E3，见 secret_upload.go）；归档另走 ⑦（archive.go）；
//   - 截断后再上行的文字（stderr 尾巴、错误信息、工具结果内联段）：先遮再截（E4，truncateACPRunes 等），
//     否则值跨在切点上时截下来的半截认不出来；
//   - 调试隧道 enqueueTunnelFrame **不扫**：页面内容属于「主动发给云鸢」。
//
// 守卫是进程级的单例：daemon 里只有一份已交付值与指纹（secretguard.Guard），各出口都看它。没装（能力关着、
// 单测最小 RelayLink）时全部走快速路径原样放行。

// 出口名：secret.guard_hit 只报这个，不报内容、长度与位置。
const (
	secretExitOrdinaryJSON   = "enqueueOrdinaryJSON"
	secretExitOrdinaryBinary = "enqueueOrdinaryBinary"
	secretExitEventOutbox    = "eventOutbox"
	secretExitPTY            = "pty_output"
	secretExitPTYCollapsed   = "pty_collapsed" // ③ 的塌帧路径（备用屏整屏重绘塌成一帧之前）
	secretExitDSH            = "dsh_output"    // ③ 在 DeepSeek 会话上（终端输出不经 PTY）
	secretExitTurnDelta      = "turn_delta"    // ③ 在 turn.delta 文本流上（Kimi ACP 与旧 adapter）
	secretExitScreen         = "rendered_screen"
	secretExitMCPArgs        = "mcp_args"
	secretExitMCPResult      = "mcp_result"     // 云鸢工具返回值（E2，范围取全部会话）
	secretExitRecord         = "session_record" // 会话记录（E1，范围取全部会话）
	secretExitDSHRecord      = "dsh_record"     // DeepSeek 本机账本与记录（E7）
	secretExitArchive        = "archive"
	secretExitLog            = "log"
	secretExitUpload         = "http_upload"
)

type secretEgressState struct {
	g *secretguard.Guard
	// m 用来上报 guard_hit（可为 nil：本机能力关着、只装了旧指纹的守卫时不上报）。
	m *daemonext.GuardSink

	mu      sync.Mutex
	lastHit map[string]time.Time // 「会话|出口」→ 上次上报时间：同一处一分钟内只报一次，免得刷屏
}

var secretEgress atomic.Pointer[secretEgressState]
var secretEgressScanHook func(exit string)
var secretEgressScanMu sync.RWMutex

// installSecretEgress 装上（或换掉）进程级守卫。g 为 nil 时卸下。
func installSecretEgress(g *secretguard.Guard, m *daemonext.GuardSink) {
	if g == nil {
		secretEgress.Store(nil)
		return
	}
	secretEgress.Store(&secretEgressState{g: g, m: m, lastHit: map[string]time.Time{}})
}

// secretEgressGuard 返回当前守卫（没有时 nil，Guard 的方法 nil 安全）。
func secretEgressGuard() *secretguard.Guard {
	if st := secretEgress.Load(); st != nil {
		return st.g
	}
	return nil
}

// secretGuardsChanged 通知管理器对可持久化的守卫变更去抖落盘。
func secretGuardsChanged() {
	if st := secretEgress.Load(); st != nil && st.m != nil {
		st.m.PersistSoon()
	}
}

// secretEgressActive 是热路径上的快速判定：没有任何需要遮挡的条目时为 false。
func secretEgressActive() bool { return secretEgressGuard().Active() }

// noteSecretHit 记一次命中并（限频后）异步上报 secret.guard_hit。异步：上报帧本身也要经过入队点，
// 在入队点里同步再入会死锁。日志出口命中时不写日志（写日志又会回到日志出口）。
func noteSecretHit(sessionID, exit string) {
	st := secretEgress.Load()
	if st == nil || st.m == nil {
		return
	}
	key := sessionID + "|" + exit
	now := time.Now()
	st.mu.Lock()
	if last, ok := st.lastHit[key]; ok && now.Sub(last) < time.Minute {
		st.mu.Unlock()
		return
	}
	st.lastHit[key] = now
	if len(st.lastHit) > 4096 {
		st.lastHit = map[string]time.Time{key: now}
	}
	st.mu.Unlock()
	go st.m.NoteGuardHit(sessionID, exit)
}

// scannedFrame 是已过出口守卫的上行帧。同包内约定只经 scanEgress 构造（字面量 scannedFrame{…} 只允许出现在 scanEgress 里）。
type scannedFrame struct {
	frame wire.Frame
	exit  string
	guard time.Duration // 扫描耗时，填进 emitTiming.guard
}

// scanEgress 是上行普通队列唯一的扫描入口；scannedFrame 只经它构造。
func scanEgress(f wire.Frame, exit string) scannedFrame {
	start := time.Now()
	out := secretEgressFrame(f, exit)
	return scannedFrame{frame: out, exit: exit, guard: time.Since(start)}
}

// secretEgressFrame 改写一条 JSON 帧：解码后的字符串字段里命中的变形换成遮罩。没有命中原样返回。
func secretEgressFrame(f wire.Frame, exit string) wire.Frame {
	g := secretEgressGuard()
	if !g.Active() || len(f.Payload) == 0 {
		return f
	}
	secretEgressScanMu.RLock()
	hook := secretEgressScanHook
	secretEgressScanMu.RUnlock()
	if hook != nil {
		hook(exit)
	}
	out, n := g.JSON(f.Payload)
	if n == 0 {
		return f
	}
	if !json.Valid(out) {
		// 改写后的载荷不是合法 JSON（原载荷本来就不合法、只能按字节遮）：宁可丢掉内容，也不让值出去。
		out = []byte(`{}`)
	}
	f.Payload = json.RawMessage(out)
	noteSecretHit(frameSessionID(out), exit)
	return f
}

// frameSessionID 从载荷顶层取 sessionId（拿不到返回空）。只用来给命中上报标会话。
func frameSessionID(payload []byte) string {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(payload, &p)
	return p.SessionID
}

// secretEgressBinary 检查一条二进制 term.output 帧（检查编码前的原始字节，按帧所属会话的指纹）。
// 解不开帧头时按整块字节扫。
func secretEgressBinary(b []byte) []byte {
	g := secretEgressGuard()
	if !g.Active() || len(b) == 0 {
		return b
	}
	sessionID, seq, data, err := wire.DecodeTermOutputBinary(b)
	if err != nil {
		out, n := g.Bytes(b)
		if n > 0 {
			noteSecretHit("", secretExitOrdinaryBinary)
		}
		return out
	}
	masked, n := g.BytesIn(sessionID, data)
	if n == 0 {
		return b
	}
	noteSecretHit(sessionID, secretExitOrdinaryBinary)
	return wire.EncodeTermOutputBinary(sessionID, seq, masked)
}

// secretEgressText 批量扫一段渲染后的文本 / 归档内容（含换行 base64），指纹只用 sessionID 的。
func secretEgressText(sessionID string, b []byte, exit string) []byte {
	g := secretEgressGuard()
	if !g.Active() || len(b) == 0 {
		return b
	}
	out, n := g.TextIn(sessionID, b)
	if n > 0 {
		noteSecretHit(sessionID, exit)
	}
	return out
}

// secretEgressDetect 只检测、不改写（HTTP 上行的文件内容）：命中就上报，返回是否命中。
func secretEgressDetect(sessionID string, b []byte, exit string) bool {
	g := secretEgressGuard()
	if !g.Active() || len(b) == 0 {
		return false
	}
	if _, n := g.TextIn(sessionID, b); n > 0 {
		noteSecretHit(sessionID, exit)
		return true
	}
	return false
}

// secretArgsRejected 是 ⑥ MCP 参数守卫拒绝时给智能体的话：不说是哪个值、在哪个字段。
const secretArgsRejected = "这次调用的参数里带了交给你的密钥，没有发出。密钥只能经 secret run 交给命令使用，不要把它写进参数、对话或文件。"

// secretEgressArgsHit 是 ⑥ MCP 参数守卫：参数里带了交给会话的值（任一已知变形）就返回 true。
func secretEgressArgsHit(sessionID string, args json.RawMessage) bool {
	g := secretEgressGuard()
	if !g.Active() || len(args) == 0 {
		return false
	}
	// 不限会话：参数里出现别的会话的值同样不许发出去。
	if _, n := g.JSON(args); n > 0 {
		noteSecretHit(sessionID, secretExitMCPArgs)
		return true
	}
	if secretEgressDecodedArgsHit(args) {
		noteSecretHit(sessionID, secretExitMCPArgs)
		return true
	}
	return false
}

// secretLogSink 包住 daemon 日志的 writer（zapcore.WriteSyncer）：每条日志在写出之前过一遍守卫。
// 命中不上报日志（会回到这里），只走 guard_hit。
type secretLogSink struct {
	w interface {
		Write([]byte) (int, error)
		Sync() error
	}
}

var (
	logInflightMu    sync.Mutex
	logInflightCount int
	logInflightSince atomic.Int64
)

func (s secretLogSink) Write(p []byte) (int, error) {
	logInflightMu.Lock()
	if logInflightCount == 0 {
		logInflightSince.Store(time.Now().UnixNano())
	}
	logInflightCount++
	logInflightMu.Unlock()
	defer func() {
		logInflightMu.Lock()
		logInflightCount--
		if logInflightCount == 0 {
			logInflightSince.Store(0)
		}
		logInflightMu.Unlock()
	}()

	g := secretEgressGuard()
	if !g.Active() {
		return s.w.Write(p)
	}
	out, n := g.Text(p)
	if n > 0 {
		noteSecretHit("", secretExitLog)
	}
	if _, err := s.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s secretLogSink) Sync() error { return s.w.Sync() }

// secretEgressDecodedArgsHit scans every JSON string view that argument
// normalization may expose, including quoted scalars and repeatedly encoded
// objects/arrays. It inspects only; forwarded arguments remain unchanged.
func secretEgressDecodedArgsHit(args json.RawMessage) bool {
	g := secretEgressGuard()
	if !g.Active() {
		return false
	}
	var visit func(any) bool
	decode := func(s string) bool {
		if !json.Valid([]byte(s)) {
			return false
		}
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		var v any
		return d.Decode(&v) == nil && visit(v)
	}
	visit = func(v any) bool {
		switch v := v.(type) {
		case string:
			if _, n := g.Text([]byte(v)); n > 0 {
				return true
			}
			return decode(v)
		case []any:
			for _, child := range v {
				if visit(child) {
					return true
				}
			}
		case map[string]any:
			for k, child := range v {
				if _, n := g.Text([]byte(k)); n > 0 {
					return true
				}
				if visit(child) {
					return true
				}
			}
		}
		return false
	}
	return decode(string(args))
}

// guardLegacyData reports local data that still needs the legacy read path:
// guard entries without the modern prefilter. Nothing when there is no guard.
func guardLegacyData() []string {
	if g := secretEgressGuard(); g != nil && g.LegacyCount() > 0 {
		return []string{wire.LegacyDataGuardPrefilter}
	}
	return nil
}
