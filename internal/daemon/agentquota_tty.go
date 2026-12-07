package daemon

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	vt "github.com/charmbracelet/x/vt"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

const (
	quotaPTYCols           = 120
	quotaPTYRows           = 48
	quotaPTYOutputMaxBytes = 256 << 10
	quotaPTYStartupTimeout = 4 * time.Second
	// Ink/Ratatui-style quota panels may reach the PTY in multiple writes even though they are one
	// render. Keep a real quiescence window after the latest parseable chunk so 5h/weekly and
	// plan/add-on/org rows cannot be truncated at the first line.
	quotaPTYResultQuietDelay = 750 * time.Millisecond
)

// /usage 发出后，若在此宽限期内始终解析不出任何窗口，直接返回快速、诚实的失败，而不是把探针 goroutine
// 挂到 25s 探针硬超时。账户无订阅额度窗口（如 API 计费账户）或 CLI 面板文案再次变化都会走到这里。取 6s：
// 远大于本地面板渲染耗时，又远小于 25s 硬顶。设为 var 以便测试缩短。
var quotaPTYParseGrace = 6 * time.Second

type quotaPTYInvocation struct {
	bin      string
	args     []string
	extraEnv []string
	// env 是额度探针的完整子进程环境，不是在 daemon 全量环境上追加。
	// TTY provider 需复用当前登录身份，但不应因此获得无关云厂商/DB/签名 secrets。
	env []string
	dir string
}

type quotaPTYFactory func(context.Context, quotaPTYInvocation) (ptyBackend, error)

type quotaTTYContract struct {
	agent        string
	vendor       string
	readyMarkers []string
	prepare      func(string, AgentSpec) (quotaPTYInvocation, error)
	parse        func(string) []wire.AgentQuotaBucket
}

type quotaPTYRead struct {
	data []byte
	err  error
}

// quotaProbeWorkspace 返回额度探针的工作目录（cwd）。优先复用 daemon 私有缓存下的稳定按 vendor 目录：
// claude 的交互探针会对未信任目录弹 workspace 信任对话框，探针答 y 通过后 claude 会把该目录写进
// ~/.claude.json 的 projects 信任表。用稳定目录使这条信任记录至多一条、后续探针复用即免再弹，避免每次
// MkdirTemp 都往共享配置里新增一条死路径信任项。取不到缓存目录时回落一次性临时目录（功能不受损，仅退回
// 旧的「每探针一条信任项」）。返回的 ephemeral=true 表示调用方应在结束后删除该目录。
func quotaProbeWorkspace(vendor string) (dir string, ephemeral bool, err error) {
	slug := quotaVendorSlug(vendor)
	if base, cerr := os.UserCacheDir(); cerr == nil && base != "" {
		stable := filepath.Join(base, "kite-daemon", "quota-probe", slug)
		if merr := os.MkdirAll(stable, 0o700); merr == nil {
			if cherr := os.Chmod(stable, 0o700); cherr == nil {
				return stable, false, nil
			}
		}
	}
	tmp, terr := os.MkdirTemp("", "kite-quota-")
	if terr != nil {
		return "", false, terr
	}
	if cherr := os.Chmod(tmp, 0o700); cherr != nil {
		_ = os.RemoveAll(tmp)
		return "", false, cherr
	}
	return tmp, true, nil
}

// quotaVendorSlug 把 vendor 名归一化为可做目录名的 [a-z0-9-] slug。
func quotaVendorSlug(vendor string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(vendor) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "probe"
	}
	return slug
}

// probeTTYAgentQuota is intentionally not a generic prompt runner. It starts one isolated TUI and
// its input allowlist consists of exactly two built-in slash commands: /usage, then /exit. Unknown
// isolation flags or unknown output fail closed; no natural-language prompt can reach the model.
func probeTTYAgentQuota(ctx context.Context, spec AgentSpec, contract quotaTTYContract, open quotaPTYFactory) quotaProbeResult {
	if open == nil {
		open = startAgentQuotaPTY
	}
	tempDir, ephemeral, err := quotaProbeWorkspace(contract.vendor)
	if err != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_workspace_failed", "无法创建隔离的额度探针目录")
	}
	if ephemeral {
		defer os.RemoveAll(tempDir)
	}

	invocation, err := contract.prepare(tempDir, spec)
	if err != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_prepare_failed", contract.vendor+" 额度探针准备失败")
	}
	invocation.env = envWith(ttyProbeEnv(contract.agent), envSliceMap(invocation.extraEnv))
	backend, err := open(ctx, invocation)
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) || errors.Is(err, exec.ErrNotFound) {
			return quotaFailure(wire.AgentQuotaStatusUnavailable, "cli_not_found", "本机未找到 "+contract.vendor+" CLI")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_start_failed", "无法启动 "+contract.vendor+" 额度探针")
	}
	emulator := vt.NewEmulator(quotaPTYCols, quotaPTYRows)
	var emuSan emuStringSanitizer // 标题里的汉字不能被屏幕模型截成正文（见 term_emu_sanitize.go）
	emulator.SetScrollbackSize(128)
	// Drain terminal-query responses back into the private PTY. Unlike the session snapshot
	// emulator, this emulator is the only terminal attached to the short-lived probe.
	responsePumpDone := make(chan struct{})
	go func() {
		defer close(responsePumpDone)
		_, _ = io.Copy(backend, emulator)
	}()

	probeDone := make(chan struct{})
	reads := make(chan quotaPTYRead, 8)
	readPumpDone := make(chan struct{})
	go func() {
		defer close(readPumpDone)
		readQuotaPTY(backend, reads, probeDone)
	}()
	// vt.Emulator.Close writes its non-atomic closed flag while Read checks that flag. Calling
	// Close while the response io.Copy is blocked in Read is therefore a real data race. Teardown
	// first closes the underlying input pipe (unblocks Read without touching that flag), terminates
	// and reaps the private PTY, joins both pumps, and only then closes the emulator.
	defer func() {
		close(probeDone)
		if inputCloser, ok := emulator.InputPipe().(io.Closer); ok {
			_ = inputCloser.Close()
		}
		_ = backend.ForceKill()
		_ = backend.Wait()
		_ = backend.Close()
		<-responsePumpDone
		<-readPumpDone
		_ = emulator.Close()
	}()

	startupTimer := time.NewTimer(quotaPTYStartupTimeout)
	defer startupTimer.Stop()
	var resultTimer *time.Timer
	var resultTimerC <-chan time.Time
	var parseGraceTimer *time.Timer
	var parseGraceC <-chan time.Time
	defer func() {
		if parseGraceTimer != nil {
			parseGraceTimer.Stop()
		}
	}()
	var raw strings.Builder
	var candidate []wire.AgentQuotaBucket
	usageSent := false
	trustAnswered := false

	for {
		select {
		case <-ctx.Done():
			return quotaFailureForTTYContext(ctx, contract.vendor)
		case <-startupTimer.C:
			if !usageSent {
				return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_not_ready", contract.vendor+" 未进入可安全读取额度的交互状态")
			}
		case <-parseGraceC:
			// /usage 已发出但宽限期内始终没解析出任何窗口：账户无订阅额度窗口（如 API 计费账户）或面板
			// 文案再次变化。返回快速、诚实的失败，而不是把探针挂到 25s ctx 硬超时。若期间已解析出窗口，
			// 交给 resultTimer 收口，这里不动。
			if len(candidate) == 0 {
				_, _ = backend.Write([]byte("/exit\r"))
				return quotaFailure(wire.AgentQuotaStatusUnsupported, "quota_format_unrecognized", contract.vendor+" 未返回可识别的额度窗口")
			}
		case <-resultTimerC:
			if len(candidate) > 0 {
				_, _ = backend.Write([]byte("/exit\r"))
				return quotaProbeResult{status: wire.AgentQuotaStatusOK, buckets: candidate}
			}
		case read, ok := <-reads:
			if !ok {
				if len(candidate) > 0 {
					_, _ = backend.Write([]byte("/exit\r"))
					return quotaProbeResult{status: wire.AgentQuotaStatusOK, buckets: candidate}
				}
				return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_closed", contract.vendor+" 在返回额度前已退出")
			}
			if len(read.data) > 0 {
				if raw.Len()+len(read.data) > quotaPTYOutputMaxBytes {
					return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_output_too_large", contract.vendor+" 额度输出超过安全上限")
				}
				raw.Write(read.data)
				writeSanitized(emulator, &emuSan, read.data)
				screen := emulator.String()
				combined := raw.String() + "\n" + screen
				if failure := classifyQuotaTTYFailure(combined, contract.vendor); failure != nil {
					return *failure
				}
				lowerScreen := strings.ToLower(screen)
				// 未信任的工作目录会触发 claude 的 workspace 信任对话框，其文案含 "Claude Code" 会误命中
				// ready marker。先应答一次信任提示（y），并把信任屏排除出 ready 判定——否则 /usage 会被敲进
				// 信任提示的 y/n 行、面板永不渲染、探针挂满 25s 超时（用户报的「读取额度一直超时」根因）。
				trustVisible := quotaTTYTrustPrompt(lowerScreen)
				if trustVisible && !trustAnswered {
					if err := writeQuotaSlashCommand(backend, "y\r"); err != nil {
						return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_write_failed", "无法确认 "+contract.vendor+" 工作目录信任提示")
					}
					trustAnswered = true
					// 信任应答后重置启动窗，给真实交互提示重新计时（避免刚好卡在 4s 边界误判 not_ready）。
					if !startupTimer.Stop() {
						select {
						case <-startupTimer.C:
						default:
						}
					}
					startupTimer.Reset(quotaPTYStartupTimeout)
				}
				if !usageSent && !trustVisible && quotaTTYReady(screen, contract.readyMarkers) {
					if err := writeQuotaSlashCommand(backend, "/usage\r"); err != nil {
						return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_write_failed", "无法向 "+contract.vendor+" 发送只读额度命令")
					}
					usageSent = true
					// 起解析宽限期：/usage 已发出后 quotaPTYParseGrace 内无窗口即快速失败（见 parseGraceC）。
					parseGraceTimer = time.NewTimer(quotaPTYParseGrace)
					parseGraceC = parseGraceTimer.C
				}
				if usageSent {
					if parsed := contract.parse(screen); len(parsed) > 0 {
						candidate = parsed
						if resultTimer == nil {
							resultTimer = time.NewTimer(quotaPTYResultQuietDelay)
						} else {
							if !resultTimer.Stop() {
								select {
								case <-resultTimer.C:
								default:
								}
							}
							resultTimer.Reset(quotaPTYResultQuietDelay)
						}
						resultTimerC = resultTimer.C
					}
				}
			}
			if read.err != nil {
				if len(candidate) > 0 {
					_, _ = backend.Write([]byte("/exit\r"))
					return quotaProbeResult{status: wire.AgentQuotaStatusOK, buckets: candidate}
				}
				return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_closed", contract.vendor+" 在返回额度前已退出")
			}
		}
	}
}

func readQuotaPTY(backend ptyBackend, output chan<- quotaPTYRead, done <-chan struct{}) {
	defer close(output)
	buffer := make([]byte, 16<<10)
	for {
		n, err := backend.Read(buffer)
		if n > 0 {
			chunk := append([]byte(nil), buffer[:n]...)
			select {
			case output <- quotaPTYRead{data: chunk, err: err}:
			case <-done:
				return
			}
		} else if err != nil {
			select {
			case output <- quotaPTYRead{err: err}:
			case <-done:
			}
		}
		if err != nil {
			return
		}
	}
}

func writeQuotaSlashCommand(backend ptyBackend, command string) error {
	n, err := backend.Write([]byte(command))
	if err != nil {
		return err
	}
	if n != len(command) {
		return io.ErrShortWrite
	}
	return nil
}

// quotaTTYReady 只看当前屏幕（不含 raw 累积）判断是否进入可读取额度的交互态。此前把 raw 也纳入判定，
// 会让信任对话框里出现过的 "Claude Code" 永久命中 ready，导致 /usage 在真实提示就绪前就被发出——故收窄为
// 当前屏，配合调用点的 trust 屏排除。
func quotaTTYReady(screen string, markers []string) bool {
	text := strings.ToLower(screen)
	for _, marker := range markers {
		if strings.Contains(text, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

// quotaTTYOutputHas 判断一段原始输出（含控制序列）里有没有这几句提示之一。
// 去掉控制序列、去掉全部空白再比：TUI 常用光标定位代替空格，词与词之间未必真有空格字节。
func quotaTTYOutputHas(raw string, markers []string) bool {
	if raw == "" {
		return false
	}
	squash := func(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), "") }
	text := squash(stripANSI([]byte(raw)))
	for _, marker := range markers {
		if m := squash(marker); m != "" && strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// quotaTTYTrustPrompt 判断当前屏是否为 claude 的 workspace 信任对话框（"trust this folder" / "do you
// trust" / 与 trust 同屏的 y/n 行）。命中后探针应答一次 y 而非把 /usage 敲进 y/n。
func quotaTTYTrustPrompt(lowerScreen string) bool {
	if strings.Contains(lowerScreen, "trust this folder") || strings.Contains(lowerScreen, "do you trust") {
		return true
	}
	return strings.Contains(lowerScreen, "enter y/n") && strings.Contains(lowerScreen, "trust")
}

func classifyQuotaTTYFailure(output, vendor string) *quotaProbeResult {
	lower := strings.ToLower(output)
	for _, marker := range []string{"unknown option", "unknown flag", "unrecognized option", "unrecognized argument", "invalid option"} {
		if strings.Contains(lower, marker) {
			failure := quotaFailure(wire.AgentQuotaStatusUnsupported, "unsafe_cli_version", "当前 "+vendor+" CLI 不支持额度探针所需的隔离参数")
			return &failure
		}
	}
	for _, marker := range []string{"unknown command /usage", "unknown slash command", "command not found: /usage", "unrecognized command /usage"} {
		if strings.Contains(lower, marker) {
			failure := quotaFailure(wire.AgentQuotaStatusUnsupported, "quota_command_not_supported", "当前 "+vendor+" CLI 不支持内置额度命令")
			return &failure
		}
	}
	for _, marker := range []string{"not logged in", "not authenticated", "authentication required", "please log in", "please login", "sign in to continue", "login required"} {
		if strings.Contains(lower, marker) {
			failure := quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", vendor+" 尚未登录或当前认证不提供订阅额度")
			return &failure
		}
	}
	return nil
}

func quotaFailureForTTYContext(ctx context.Context, vendor string) quotaProbeResult {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return quotaFailure(wire.AgentQuotaStatusTimeout, "probe_timeout", "读取 "+vendor+" 额度超时")
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_canceled", vendor+" 额度读取已取消")
}

func prepareClaudeQuotaPTY(tempDir string, spec AgentSpec) (quotaPTYInvocation, error) {
	return quotaPTYInvocation{
		bin: spec.Bin, dir: tempDir,
		// 保留最强隔离 --safe-mode（禁 CLAUDE.md/skills/plugins/hooks/MCP/agents）+ --tools "" + 空 MCP +
		// disableAllHooks；探针只发只读 /usage、/exit（不发 prompt、零推理、零计费）。仅去掉会把订阅用量区
		// 压掉的 --bare / --setting-sources ""，并把无效的 --permission-mode dontAsk 改为 default——实测坐实
		// 这样 /usage 才渲染订阅窗口而非回落 "API Usage Billing"（headless/隔离态被归类 API 计费，见
		// claude issue #43333/#45572）。不再设 DISABLE_NONESSENTIAL_TRAFFIC：订阅用量区需联网刷新。
		args: []string{
			"--safe-mode", "--ax-screen-reader", "--tools", "", "--strict-mcp-config",
			"--mcp-config", `{"mcpServers":{}}`, "--permission-mode", "default",
			"--settings", `{"disableAllHooks":true}`, "--session-id", uuid.NewString(),
		},
		extraEnv: []string{
			"CLAUDE_CODE_SKIP_PROMPT_HISTORY=1",
		},
	}, nil
}

func prepareQoderQuotaPTY(tempDir string, spec AgentSpec) (quotaPTYInvocation, error) {
	return quotaPTYInvocation{
		bin: spec.Bin, dir: tempDir,
		args: []string{
			"--tools", "", "--permission-mode", "dont_ask",
			"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
			"--setting-sources", "", "--settings", `{"disableAllHooks":true}`,
			"-w", tempDir, "--session-id", uuid.NewString(),
		},
		extraEnv: []string{"QODER_DISABLE_AUTO_UPDATE=1"},
	}, nil
}

func envSliceMap(entries []string) map[string]string {
	values := make(map[string]string, len(entries))
	for _, entry := range entries {
		if index := strings.IndexByte(entry, '='); index > 0 {
			values[entry[:index]] = entry[index+1:]
		}
	}
	return values
}

// quotaTTYEnvironment 给第三方 CLI 一份最小可用环境：保留起进程、TLS/代理、
// keyring 与该 provider 当前登录档所需字段，其它 daemon 环境秘密不下放。HOME/厂商
// config root 故意保留，因为 /usage 要读当前订阅身份；文件/工具/hooks/MCP 则由临时 cwd
// 和 prepare* 的空 settings/tools 契约禁用。解析器只接受官方英文标签，故 locale 固定为
// C.UTF-8，不随 daemon 的中文/日文 locale 漂移后静默变成“无窗口”。
func quotaTTYEnvironment(extra ...string) []string {
	allowed := []string{
		"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC",
		"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
		"TMPDIR", "TMP", "TEMP", "TZ",
	}
	allowed = append(allowed, extra...)
	allowSet := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allowSet[strings.ToUpper(key)] = struct{}{}
	}
	out := make([]string, 0, len(allowed)+4)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if _, ok := allowSet[strings.ToUpper(key)]; ok {
			out = append(out, entry)
		}
	}
	out = envWith(out, map[string]string{
		"TERM": "xterm-256color", "COLORTERM": "truecolor",
		"LANG": "C.UTF-8", "LANGUAGE": "C", "LC_ALL": "C.UTF-8", "LC_CTYPE": "C.UTF-8",
	})
	return mergeProxyEnv(out, detectSystemProxy())
}

var (
	// claudeQuotaPercentRe 取一行里的额度百分比。屏幕阅读器模式会把进度条本身也读成一个裸百分比
	// （真机实采 "3% 3% used"），故只认带 used/left/remaining 语义词的那个。
	claudeQuotaPercentRe = regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?)\s*%\s*(used|left|remaining)\b`)
	// 旧版（5-hour / weekly）标签文案，保留作向后兼容。
	claudeFiveHourLabelRe = regexp.MustCompile(`(?i)(?:5\s*[- ]?\s*hour|\b5h\b)`)
	claudeWeeklyLabelRe   = regexp.MustCompile(`(?i)(?:weekly|7\s*[- ]?\s*day|one\s+week)`)
	// claudeQuotaResetRe 认面板的重置行：可选月日 + 12 小时制时刻 + 括号内 IANA 时区，例如
	// "Resets 10pm (America/Los_Angeles)" / "Resets Jul 28, 4pm (America/Los_Angeles)"。
	// 面板只给该时区的墙上时间，绝对时刻由 daemon 按本机时钟换算成 UTC 上报，浏览器再按本地时区渲染。
	claudeQuotaResetRe = regexp.MustCompile(
		`(?i)resets\s+(?:([a-z]{3,9})\.?\s+([0-9]{1,2})\s*,?\s+)?([0-9]{1,2})(?::([0-9]{2}))?\s*(am|pm)\s*\(\s*([A-Za-z][A-Za-z0-9_+\-]*(?:/[A-Za-z0-9_+\-]+)+)\s*\)`)
	qoderPlanCreditsRe  = regexp.MustCompile(`(?im)plan\s+credits\s+used\s*:\s*([0-9][0-9,.]*)\s*/\s*([0-9][0-9,.]*)`)
	qoderAddonCreditsRe = regexp.MustCompile(`(?im)add[ -]?on\s+credits\s+used\s*:\s*([0-9][0-9,.]*)\s*/\s*([0-9][0-9,.]*)`)
	qoderOrgCreditsRe   = regexp.MustCompile(`(?im)org\s+resource\s+package\s*:\s*([0-9][0-9,.]*)\s*/\s*([0-9][0-9,.]*)`)
)

// claudeQuotaLookaheadLines 是一个窗口从标签行起向下允许跨越的最大行距。claude 2.1.x 的 /usage 把
// 标签、百分比、重置时间渲染成连续三行（"Current session" ⏎ "3% 3% used" ⏎ "Resets 10pm (…)"），旧版
// 曾把标签与百分比放同一行——故解析从标签行起向下再看几行，而不是要求同行（同行约束正是真机恒报
// 「未返回可识别的额度窗口」的根因）。相邻窗口的标签行是硬边界，不会越窗取数。
const claudeQuotaLookaheadLines = 3

// quotaNow 是额度解析的时钟（换算重置时刻用）。设为 var 以便测试注入固定时间。
var quotaNow = time.Now

func parseClaudeQuotaScreen(screen string) []wire.AgentQuotaBucket {
	lines := claudeQuotaScreenLines(screen)
	windows := make([]wire.AgentQuotaWindow, 0, 2)
	// 新旧两版标签都产出同一 five_hour / seven_day source 语义。
	if window, ok := claudeQuotaWindowFor(lines, claudeSessionQuotaLabel, "five_hour", 5*60); ok {
		windows = append(windows, window)
	}
	// 显式优先匹配 "Current week (all models)" 总窗，避免把 "Current week (Fable)" 等子限额误当成周总窗；
	// 取不到再回退任意首个周窗标签。
	if window, ok := claudeQuotaWindowFor(lines, claudeWeekAllQuotaLabel, "seven_day", 7*24*60); ok {
		windows = append(windows, window)
	} else if window, ok := claudeQuotaWindowFor(lines, claudeWeekQuotaLabel, "seven_day", 7*24*60); ok {
		windows = append(windows, window)
	}
	if len(windows) == 0 {
		return nil
	}
	return []wire.AgentQuotaBucket{{ID: "claude-plan", Name: "Claude plan", Windows: windows}}
}

// claudeQuotaLine 是屏幕上的一行。原文与小写副本都留着：标签匹配要小写，重置行里的 IANA 时区名
// （America/Los_Angeles）大小写敏感、必须按原文查表。
type claudeQuotaLine struct {
	text  string
	lower string
}

// claudeQuotaScreenLines 把屏幕切成去空白的行。
func claudeQuotaScreenLines(screen string) []claudeQuotaLine {
	normalized := strings.ReplaceAll(strings.ReplaceAll(screen, "\r\n", "\n"), "\r", "\n")
	raw := strings.Split(normalized, "\n")
	lines := make([]claudeQuotaLine, 0, len(raw))
	for _, line := range raw {
		text := strings.TrimSpace(line)
		lines = append(lines, claudeQuotaLine{text: text, lower: strings.ToLower(text)})
	}
	return lines
}

// claudeQuotaWindowFor 找到首个命中 isLabel 的窗口标签行，并在其后 claudeQuotaLookaheadLines 行内取该
// 窗口的百分比与重置时刻。遇到下一个窗口标签即止，避免把相邻窗口的数字算到本窗口头上。
func claudeQuotaWindowFor(lines []claudeQuotaLine, isLabel func(string) bool, source string, duration int64) (wire.AgentQuotaWindow, bool) {
	for index, line := range lines {
		if claudeQuotaNoiseLine(line.lower) || !isLabel(line.lower) {
			continue
		}
		var window wire.AgentQuotaWindow
		found := false
		for offset := 0; offset <= claudeQuotaLookaheadLines && index+offset < len(lines); offset++ {
			candidate := lines[index+offset]
			if offset > 0 && claudeQuotaAnyLabel(candidate.lower) {
				break
			}
			if !found {
				if parsed, ok := claudeQuotaWindowFromLine(candidate.lower, source, duration); ok {
					window, found = parsed, true
				}
				continue
			}
			// 重置行跟在百分比之后。取不到（文案变化 / 缺时区）就留空——宁可不显示，也不猜一个假时刻。
			if resetsAt, ok := claudeQuotaResetAt(candidate.text, quotaNow()); ok {
				window.ResetsAt = resetsAt
				break
			}
		}
		if found {
			return window, true
		}
	}
	return wire.AgentQuotaWindow{}, false
}

// claudeQuotaResetAt 把面板的墙上重置时间（含 IANA 时区）换算成 UTC 秒。面板只说 "Resets 10pm
// (America/Los_Angeles)"：日期缺省即该时区的下一个该时刻，年份缺省即使其落在 now 附近的那一年。
func claudeQuotaResetAt(line string, now time.Time) (int64, bool) {
	match := claudeQuotaResetRe.FindStringSubmatch(line)
	if match == nil {
		return 0, false
	}
	location, err := time.LoadLocation(match[6])
	if err != nil {
		return 0, false
	}
	hour, err := strconv.Atoi(match[3])
	if err != nil || hour < 1 || hour > 12 {
		return 0, false
	}
	minute := 0
	if match[4] != "" {
		if minute, err = strconv.Atoi(match[4]); err != nil || minute > 59 {
			return 0, false
		}
	}
	if strings.EqualFold(match[5], "pm") && hour != 12 {
		hour += 12
	} else if strings.EqualFold(match[5], "am") && hour == 12 {
		hour = 0
	}

	local := now.In(location)
	if match[1] == "" {
		// 只给了时刻：取该时区今天的这一刻，已过则是明天的。
		reset := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, location)
		if !reset.After(now) {
			reset = reset.AddDate(0, 0, 1)
		}
		return reset.Unix(), true
	}
	month, ok := claudeQuotaMonth(match[1])
	if !ok {
		return 0, false
	}
	day, err := strconv.Atoi(match[2])
	if err != nil || day < 1 || day > 31 {
		return 0, false
	}
	// 面板不给年份：取使该日期最贴近当前时间的那一年（跨年时 12 月看到 "Jan 3" 即明年）。
	reset := time.Date(local.Year(), month, day, hour, minute, 0, 0, location)
	if reset.Sub(now) < -180*24*time.Hour {
		reset = reset.AddDate(1, 0, 0)
	} else if reset.Sub(now) > 300*24*time.Hour {
		reset = reset.AddDate(-1, 0, 0)
	}
	if reset.Day() != day {
		return 0, false // 如 "Feb 30"：非真实日期，不冒充。
	}
	return reset.Unix(), true
}

func claudeQuotaMonth(name string) (time.Month, bool) {
	prefix := strings.ToLower(name)
	if len(prefix) > 3 {
		prefix = prefix[:3]
	}
	for month := time.January; month <= time.December; month++ {
		if strings.ToLower(month.String()[:3]) == prefix {
			return month, true
		}
	}
	return 0, false
}

// claudeSessionQuotaLabel 认新版 "Current session" 与旧版 5 小时窗文案。
func claudeSessionQuotaLabel(line string) bool {
	return strings.Contains(line, "current session") || claudeFiveHourLabelRe.MatchString(line)
}

// claudeWeekAllQuotaLabel 只认 "Current week (all models)" 周总窗。
func claudeWeekAllQuotaLabel(line string) bool {
	return strings.Contains(line, "current week") && strings.Contains(line, "all models")
}

// claudeWeekQuotaLabel 是周窗回退：任意 "Current week" 或旧版 weekly / 7-day 文案。
func claudeWeekQuotaLabel(line string) bool {
	return strings.Contains(line, "current week") || claudeWeeklyLabelRe.MatchString(line)
}

func claudeQuotaAnyLabel(line string) bool {
	return claudeSessionQuotaLabel(line) || claudeWeekQuotaLabel(line)
}

// claudeQuotaNoiseLine 排除会误命中窗口标签的宣传 / 更新文案，例如 "+50% weekly limits promo through
// Aug 19"——它含 weekly，若被当成周窗标签就会吞掉下方子模型窗口的百分比。
func claudeQuotaNoiseLine(line string) bool {
	for _, marker := range []string{"promo", "changelog", "release note", "now available", "is now a standard part"} {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

func claudeQuotaWindowFromLine(line, source string, duration int64) (wire.AgentQuotaWindow, bool) {
	match := claudeQuotaPercentRe.FindStringSubmatch(line)
	if len(match) != 3 {
		return wire.AgentQuotaWindow{}, false
	}
	percent, err := strconv.ParseFloat(match[1], 64)
	if err != nil || math.IsNaN(percent) || math.IsInf(percent, 0) || percent < 0 || percent > 100 {
		return wire.AgentQuotaWindow{}, false
	}
	semantic := strings.ToLower(match[2])
	if semantic == "left" || semantic == "remaining" {
		percent = 100 - percent
	} else if semantic != "used" {
		return wire.AgentQuotaWindow{}, false
	}
	return wire.AgentQuotaWindow{Source: source, WindowDurationMins: duration, UsedPercent: percent}, true
}

func parseQoderQuotaScreen(screen string) []wire.AgentQuotaBucket {
	type qoderCreditContract struct {
		expression *regexp.Regexp
		id         string
		name       string
	}
	contracts := []qoderCreditContract{
		{qoderPlanCreditsRe, "plan-credits", "Plan credits"},
		{qoderAddonCreditsRe, "addon-credits", "Add-on credits"},
		{qoderOrgCreditsRe, "org-resource-package", "Org resource package"},
	}
	buckets := make([]wire.AgentQuotaBucket, 0, len(contracts))
	for _, contract := range contracts {
		match := contract.expression.FindStringSubmatch(screen)
		if len(match) != 3 {
			continue
		}
		used, usedOK := parseQoderCreditNumber(match[1])
		total, totalOK := parseQoderCreditNumber(match[2])
		if !usedOK || !totalOK || total <= 0 || used < 0 || used > total {
			continue
		}
		buckets = append(buckets, wire.AgentQuotaBucket{
			ID: contract.id, Name: contract.name,
			Windows: []wire.AgentQuotaWindow{{Source: "credits", UsedPercent: used / total * 100}},
		})
	}
	return buckets
}

func parseQoderCreditNumber(value string) (float64, bool) {
	parsed, err := strconv.ParseFloat(strings.ReplaceAll(value, ",", ""), 64)
	return parsed, err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0)
}
