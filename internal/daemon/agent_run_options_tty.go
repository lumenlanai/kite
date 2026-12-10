package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	vt "github.com/charmbracelet/x/vt"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// 拿模型清单的第二条路：**起一次 PTY 问 CLI 自己**。
//
// `--help` 那条路（agent_run_options.go）快，但九家里只有 codebuddy 会在 help 里列模型。
// 用户指出还有一条路——像额度探针那样起一次真的 TUI，发它自己的只读斜杠命令，读那一屏。
// 2026-08-20 本机真机验证成立（claude 2.1.238 的 `/model` 选择器列出全部模型，
// 同屏还带 effort 档位），**不发 prompt、零推理、零计费**，全程约十几秒。
//
// 🔴 因此它**不进常规能力探测**：那条路是九家一起、几十毫秒；这条要起一个真进程，
// 只在用户在设置里点「刷新」时按「这台机器 × 这一家」跑一次。
//
// ⚠️ 三条踩过的边界，写在这里免得下一个人重犯：
//
//  1. **屏幕名 ≠ 参数值**。屏幕上是给人看的展示名（`Opus (1M context)` / `Fable`），
//     而 `--model` 收的是别名或全名。映射逐家真机核实（见 claudeModelPickerAliases），
//     核实不到的项**宁可不进清单**——手填那条路一直都在，编一个错的值比不给更糟。
//  2. **`Default (recommended)` 根本不可传**：它等于「不指定」，对应我们的「留空走默认」。
//  3. **每家的选择器屏幕都不一样**，要各写一份 parse。本轮只核实了 claude；
//     copilot / codex / codebuddy 的 `/model` 形态未核实，一律如实回 unsupported。

const (
	// 一次 PTY 探测的总上限。额度探针是 25s；这一屏比额度面板简单（本机实测约 8–10 秒到屏），
	// 但 CLI 冷启动 + 首屏渲染仍可能慢，给到 30s 再判超时。
	runOptionsTTYTimeout = 30 * time.Second
	// 选择器屏幕稳定下来的静默期：Ink 那类 TUI 一屏会分多次写出来，
	// 不等一等会把只渲染了一半的清单当成全部。
	runOptionsTTYQuietDelay = 900 * time.Millisecond
	// 斜杠命令发出后，这段时间里始终解析不出选择器就快速失败，不把探针挂到硬超时。
	runOptionsTTYParseGrace = 12 * time.Second
	runOptionsTTYStartup    = 8 * time.Second
	// runOptionsTTYSlowStartup 给启动要联网、或者起始界面重的那几家（见 startupBudget）。
	runOptionsTTYSlowStartup = 25 * time.Second
	// 斜杠命令的文本发出去之后，隔这么久再发回车。给 TUI 一点时间把补全菜单收掉——
	// 紧挨着拍回车，copilot / codebuddy 会把它当成「选中补全项」而不是「执行这条命令」。
	runOptionsTTYCommitDelay = 900 * time.Millisecond
	runOptionsTTYMaxBytes    = 512 << 10
)

// runOptionsTTYContract 描述「怎么问这一家要它的模型清单」。
// 与额度探针的 quotaTTYContract 同款结构：vendor / readyMarkers / prepare / parse。
type runOptionsTTYContract struct {
	guardConfig bool
	denied      func(string) bool

	// needsLoginMarkers 是这一家说「你还没登录」时屏幕上的话（小写匹配）。
	//
	// 🔴 没登录与「那一屏认不出来」是两回事，而它们此前回同一个码。
	// 差别对用户是决定性的：前者他去那台机器上登录一次就好，后者他什么也做不了。
	//
	// 但它**不是一看到就成立的结论**：命中这张表先按重试处理，重试用尽后仍是这一屏
	// 才判 needs_login（见循环里那段）。2026-08-22 真机连跑两轮，copilot 1.0.80
	// 第一轮说「You must be logged in to select a model.」、第二轮就拿到 13 个模型——
	// 登录态一直在，只是启动时还没从系统凭据存储读进来。
	needsLoginMarkers []string
	// retryMarkers 是这一家说「现在还不能问，等会儿再来」时屏幕上的话（小写匹配）。
	//
	// 🔴 与 needsLogin 相反：这是**时间问题**，重发一次就好，不该判失败。
	// Codex 在启动尚未完成时可能对 /model 返回
	// 「Model selection is disabled until startup completes.」——横幅 "openai codex"
	// 出现得比启动完成早得多，命令于是敲在了拒绝窗口里，探针干等到宽限期结束判
	// picker_unrecognized。它是间歇的：机器快的时候启动早就完成了，所以三门都拦不住它。
	retryMarkers []string
	vendor       string
	readyMarkers []string
	prepare      func(tempDir string, spec AgentSpec) (quotaPTYInvocation, error)
	// command 是那一条**内置的只读**斜杠命令的**文本**（不含回车）。输入白名单只有它、
	// 信任提示的应答键与退出键，任何自然语言都到不了模型那里。
	//
	// 🔴 回车单独发、且要隔一小会儿（runOptionsTTYCommitDelay）。一次性把 "/model\r" 拍进去，
	// copilot 与 codebuddy 会停在斜杠命令的补全菜单上，那一屏永远不来——2026-08-21 真机实撞：
	// fixture 全绿、真机两家 picker_unrecognized。claude / codex 两种发法都行，统一成分两步。
	command         string
	parse           func(screen string) []string
	parseWithLabels func(screen string) ([]string, map[string]string)
	// explainEmpty 在选择器已打开却解析不出任何取值时，给出比 picker_unrecognized 更准的成因码（空串 = 说不出）。
	//
	// 🔴 「这一屏认不出来」与「这一屏本来就没有可选清单」是两回事：前者是我们该补解析，
	// 后者补什么都没用。2026-10-10 mac 实证（claude 2.1.235）：用户给 claude 配了自定义模型，
	// 选择器每一档都写着 `Custom … model`、展示名全是同一个自定义名，根本没有可列的 Claude 型号。
	explainEmpty func(screen string) string
	// trustAnswer 是这一家的工作目录信任提示怎么答（2026-08-21 逐家真机核实，各不相同）：
	// claude 是 y/n 行，copilot / codebuddy / qoder 是**方向键选择 + 回车**（默认项就是「信任」），
	// codex 根本不问。答错键的后果是那一屏永远不走，探针挂到超时。
	trustAnswer string
	// startupBudget 是这一家从起进程到「能收命令」的预算（零值回落 runOptionsTTYStartup）。
	//
	// 🔴 它必须按家给。全局那个 8 秒是照 claude 的启动速度定的，而：
	// codex 0.151.0 每次启动都联网刷新 `~/.codex/models_cache.json`（217 KB），
	// 并且对未信任目录先弹一个信任选单；copilot 1.0.82 换了一个带页签的起始界面。
	// 两家在冷启动或有负载时都超过 8 秒，探针到点判 probe_not_ready，落盘的最后一屏
	// 正是那个还没画完的启动屏。2026-09-04 用户在设置页实撞：codex 列不出可选模型，
	// 点「重新读取」仍然读不到；而同一个探针暖机之后 2 秒就拿到 7 个模型。
	startupBudget time.Duration
	// commitKeys 是「把输入框里那条命令真的执行掉」要按的键，按序每隔一拍发一个。
	//
	// 🔴 默认就一个回车。qoder 要先 Esc 再回车：它的斜杠补全菜单开着时，回车是「选中补全项」
	// 而不是「执行」——直接回车会把命令名再插一遍，变成 `/model /model`，然后被当成
	// 「切换到名叫 /model 的模型」执行掉（2026-08-21 真机实撞，它回了 Model "/model" not found）。
	commitKeys []string
}

// defaultCommitKeys：绝大多数家一个回车就执行。
var defaultCommitKeys = []string{"\r"}

// startup 取这一家的启动预算。
func (c runOptionsTTYContract) startup() time.Duration {
	if c.startupBudget > 0 {
		return c.startupBudget
	}
	return runOptionsTTYStartup
}

func (c runOptionsTTYContract) commits() []string {
	if len(c.commitKeys) == 0 {
		return defaultCommitKeys
	}
	return c.commitKeys
}

// defaultTrustAnswer 沿用 claude 的 y/n 形态；别的家在 contract 里各自覆盖。
const defaultTrustAnswer = "y\r"

func (c runOptionsTTYContract) trustKeys() string {
	if c.trustAnswer == "" {
		return defaultTrustAnswer
	}
	return c.trustAnswer
}

// probeAgentRunOptionsTTY 起一次隔离 PTY，问这一家要它的模型清单。
func probeAgentRunOptionsTTY(
	ctx context.Context,
	vendor, bin string,
	open quotaPTYFactory,
) (models []string, status, code string) {
	return probeAgentRunOptionsTTYWithLabels(ctx, vendor, bin, open, nil)
}

func probeAgentRunOptionsTTYWithLabels(
	ctx context.Context, vendor, bin string, open quotaPTYFactory, labels *map[string]string,
) (models []string, status, code string) {
	contract, known := ttyContractFor(wire.VendorOf(vendor))
	if !known {
		return nil, wire.AgentRunOptionsUnsupported, "no_verified_reader"
	}
	// codex 的选择器一确认就会把选择写回用户的配置：探针前后看住它，改了就原样还原并报告。
	if ttyGuardsConfig(wire.VendorOf(vendor)) {
		guard := snapshotAgentConfig(vendor)
		if !guard.complete() {
			return nil, wire.AgentRunOptionsUnavailable, "config_unprotected" // 备份不完整就不去碰它的选择器
		}
		defer func() {
			if guard.restore() && status == wire.AgentRunOptionsOK {
				code = codexConfigRestoredCode
			}
		}()
	}
	if open == nil {
		open = startAgentQuotaPTY
	}
	tempDir, ephemeral, err := quotaProbeWorkspace(contract.vendor)
	if err != nil {
		return nil, wire.AgentRunOptionsUnavailable, "probe_workspace_failed"
	}
	if ephemeral {
		defer os.RemoveAll(tempDir)
	}
	invocation, err := contract.prepare(tempDir, AgentSpec{Bin: bin})
	if err != nil {
		return nil, wire.AgentRunOptionsUnavailable, "probe_prepare_failed"
	}
	invocation.env = envWith(ttyProbeEnv(wire.VendorOf(vendor)), envSliceMap(invocation.extraEnv))
	probeCtx, cancelProbe := context.WithTimeout(ctx, runOptionsTTYTimeout)
	defer cancelProbe()
	backend, err := open(probeCtx, invocation)
	if err != nil {
		return nil, wire.AgentRunOptionsUnavailable, "probe_start_failed"
	}

	emulator := vt.NewEmulator(quotaPTYCols, quotaPTYRows)
	var emuSan emuStringSanitizer // 标题里的汉字不能被屏幕模型截成正文（见 term_emu_sanitize.go）
	emulator.SetScrollbackSize(128)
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
	// 拆除顺序与额度探针一致：先关输入管、再杀进程收尸、两个泵 join 完才关模拟器。
	// 反过来会与还阻塞在 Read 里的 io.Copy 撞上模拟器的非原子关闭标志。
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

	startupTimer := time.NewTimer(contract.startup())
	defer startupTimer.Stop()
	var quietTimer *time.Timer
	var quietC <-chan time.Time
	var graceTimer *time.Timer
	var graceC <-chan time.Time
	var commitTimer *time.Timer
	var commitC <-chan time.Time
	// 🔴 重试由**定时器**驱动，不是「等下一帧再看」：对面在这几秒里可能一帧都不重绘
	// （真机上 TUI 一直在动，所以这个坑在真机上看不见；桩一推完就静了，当场现形）。
	// 等下一帧等于把重试的时机交给对面，而它恰恰是我们在等的那一方。
	var retryTimer *time.Timer
	var retryC <-chan time.Time
	defer func() {
		for _, timer := range []*time.Timer{quietTimer, graceTimer, commitTimer, retryTimer} {
			if timer != nil {
				timer.Stop()
			}
		}
	}()
	var raw strings.Builder
	// 🔴 探针一直在收 raw，却从来没有把它交出去过：那一屏长什么样只有探针自己知道，
	// 于是 `picker_unrecognized` 这类失败在真机门上只剩一个码，改哪一处全靠猜
	// 设了这个环境变量就把现场落盘，生产上不设、一个字节都不写。
	if dumpDir := strings.TrimSpace(os.Getenv(runOptionsProbeDumpDirEnv)); dumpDir != "" {
		defer func() {
			dumpRunOptionsProbe(dumpDir, contract.vendor, status, code, raw.String(), emulator.String())
		}()
	}
	var candidate []string
	seen := make(map[string]struct{}, 16)
	commandSent := false
	trustAnswered := false
	// 「等会儿再来」最多重发这么多次；再多就说明不是启动慢，而是别的问题。
	retriesLeft := runOptionsTTYMaxRetries
	// pendingRetry 记着「已经决定要重发，正在等间隔」，避免同一屏反复起定时器。
	pendingRetry := false
	commits := contract.commits()
	commitAt := 0
	// 🔴 「还没准备好 / 还没登录」只认**这一次发命令之后对面新输出**的那几句。
	//
	// 那句提示发出来之后会一直留在屏幕上。只看「屏幕上有没有」，选择器已经打开了探针还以为没准备好，
	// 于是又敲一遍命令加回车——回车落进选择器，把当前选中项确认掉（2026-10-03 本机 codex 0.159.2 实撞：
	// 屏幕上出现「Model changed to gpt-6-astra medium」，选择器随之关闭、一行都没读到，判 picker_unrecognized）。
	// 也不能数屏幕上有几句：整屏重画的 CLI 被再拒一次时，那句话在原位重画，句数不变。
	// 所以记下发命令时收到第几个字节，只在那之后的输出里找。
	sentAt := 0
	markSent := func() { sentAt = raw.Len() }
	sinceSent := func(markers []string) bool {
		return quotaTTYOutputHas(raw.String()[sentAt:], markers)
	}
	// 探完一定要把这一屏退掉再走：选择器停在那里，下一次探测会撞上一个已经开着的选择器。
	leave := func() {
		_, _ = backend.Write([]byte("\x1b"))
		_, _ = backend.Write([]byte("/exit\r"))
	}

	for {
		select {
		case <-probeCtx.Done():
			return nil, wire.AgentRunOptionsUnavailable, "probe_timeout"
		case <-startupTimer.C:
			if !commandSent {
				return nil, wire.AgentRunOptionsUnavailable, "probe_not_ready"
			}
		case <-commitC:
			// 命令文本已经在输入框里了，现在按键把它执行掉（有的家要先关补全菜单）。
			if err := writeQuotaSlashCommand(backend, commits[commitAt]); err != nil {
				return nil, wire.AgentRunOptionsUnavailable, "probe_write_failed"
			}
			commitAt++
			if commitAt < len(commits) {
				commitTimer.Reset(runOptionsTTYCommitDelay)
				continue
			}
			commitC = nil
		case <-graceC:
			// 命令发出去了，但宽限期内始终解析不出选择器：这一版 CLI 的那一屏变了样子。
			// 快速、诚实地失败，不假装拿到了空清单。
			if len(candidate) == 0 {
				explained := ""
				if contract.explainEmpty != nil {
					explained = contract.explainEmpty(emulator.String())
				}
				leave()
				if explained != "" {
					return nil, wire.AgentRunOptionsUnsupported, explained
				}
				return nil, wire.AgentRunOptionsUnsupported, "picker_unrecognized"
			}
		case <-retryC:
			// 间隔到了：**当场**把命令再发一次。
			//
			// 🔴 不绕回「等下一帧命中就绪标记再发」：对面此刻可能一帧都不再画，
			// 那样重试就永远不会发生，最后只剩一个 probe_not_ready。
			// 我们等的是它的启动/认证，不是它的重绘。
			retryC = nil
			pendingRetry = false
			retriesLeft--
			commitAt = 0
			markSent()
			if err := writeQuotaSlashCommand(backend, contract.command); err != nil {
				return nil, wire.AgentRunOptionsUnavailable, "probe_write_failed"
			}
			for _, timer := range []*time.Timer{commitTimer, graceTimer} {
				if timer != nil {
					timer.Stop()
				}
			}
			commitTimer = time.NewTimer(runOptionsTTYCommitDelay)
			commitC = commitTimer.C
			graceTimer = time.NewTimer(runOptionsTTYParseGrace)
			graceC = graceTimer.C
		case <-quietC:
			if len(candidate) > 0 {
				leave()
				return candidate, wire.AgentRunOptionsOK, ""
			}
		case read, ok := <-reads:
			if !ok || read.err != nil {
				if len(candidate) > 0 {
					return candidate, wire.AgentRunOptionsOK, ""
				}
				return nil, wire.AgentRunOptionsUnavailable, "probe_closed"
			}
			if len(read.data) == 0 {
				continue
			}
			if raw.Len()+len(read.data) > runOptionsTTYMaxBytes {
				return nil, wire.AgentRunOptionsUnavailable, "probe_output_too_large"
			}
			raw.Write(read.data)
			writeSanitized(emulator, &emuSan, read.data)
			screen := emulator.String()
			lowerScreen := strings.ToLower(screen)
			// 当前账号的模型策略拒绝是明确终态，不能当成慢启动或解析未知屏。
			// 也在启动阶段识别：1.0.91 可能尚未执行 /model 就拒绝加载目录。
			if denied := ttyDenied(wire.VendorOf(vendor)); denied != nil && denied(screen) {
				leave()
				return nil, wire.AgentRunOptionsUnavailable, "models_unavailable_policy"
			}
			// 未信任的工作目录会先弹信任对话框，它的文案里也有 "Claude Code"——
			// 不先把它答掉，斜杠命令会被敲进 y/n 行，那一屏永远不来。
			trustVisible := quotaTTYTrustPrompt(lowerScreen)
			if trustVisible && !trustAnswered {
				if err := writeQuotaSlashCommand(backend, contract.trustKeys()); err != nil {
					return nil, wire.AgentRunOptionsUnavailable, "probe_write_failed"
				}
				trustAnswered = true
				if !startupTimer.Stop() {
					select {
					case <-startupTimer.C:
					default:
					}
				}
				startupTimer.Reset(contract.startup())
				// 🔴 信任框答完之后，命令要**从头再发一次**。
				//
				// copilot 会先把输入框渲染出来、几百毫秒后才弹信任对话框：就绪标记那时已经命中，
				// 命令于是敲进了对话框、随它一起消失，而探针以为自己发过了，干等 12 秒后
				// 判 picker_unrecognized（2026-08-21 实测：同一台机器第一次 12.8s 失败、
				// 紧接着第二次 3.7s 成功——差别正是「这一次弹没弹信任框」）。
				commandSent = false
				commitAt = 0
				commitC, graceC = nil, nil
				for _, timer := range []*time.Timer{commitTimer, graceTimer} {
					if timer != nil {
						timer.Stop()
					}
				}
				continue
			}
			if !commandSent && !trustVisible && quotaTTYReady(screen, contract.readyMarkers) {
				markSent()
				if err := writeQuotaSlashCommand(backend, contract.command); err != nil {
					return nil, wire.AgentRunOptionsUnavailable, "probe_write_failed"
				}
				commandSent = true
				commitTimer = time.NewTimer(runOptionsTTYCommitDelay)
				commitC = commitTimer.C
				graceTimer = time.NewTimer(runOptionsTTYParseGrace)
				graceC = graceTimer.C
				continue
			}
			if !commandSent {
				continue
			}
			// 🔴 这一家说「你还没登录」时，别再干等到宽限期结束然后报「那一屏认不出来」。
			// 两者对用户是决定性的差别：没登录他去那台机器上登录一次就好。
			// 「还没准备好」与「还没登录」都先当**时间问题**重发，不急着下结论。
			//
			// 🔴 「还没登录」看着像个终局，其实常常不是：2026-08-22 真机连跑两轮，
			// copilot 1.0.80 第一轮说「You must be logged in」、第二轮就拿到了 13 个模型——
			// 登录态一直在，只是启动时还没把它从系统凭据存储读进来。一看到这句就下结论，
			// 会把一台登录好的机器说成没登录，用户照着去登录一遍还是老样子。
			// 选择器已经在屏幕上：无论旁边还留着哪句旧提示，都不再重发——再敲一次回车就是替用户选模型。
			pickerOpen := strings.Contains(lowerScreen, "select model")
			newLogin := sinceSent(contract.needsLoginMarkers)
			notReadyYet := !pickerOpen && (sinceSent(contract.retryMarkers) || newLogin)
			if notReadyYet && retriesLeft > 0 && !pendingRetry {
				// 排一次重发，等对面把启动/认证做完；间隔到了在下面那个 case 里真发。
				pendingRetry = true
				if retryTimer == nil {
					retryTimer = time.NewTimer(runOptionsTTYRetryDelay)
				} else {
					retryTimer.Reset(runOptionsTTYRetryDelay)
				}
				retryC = retryTimer.C
				continue
			}
			if notReadyYet && pendingRetry {
				// 已经在等这一次重发了，同一屏不必再排一次。
				continue
			}
			// 重试用尽了还是这一屏：那才是真的没登录。这时说出来才对用户有用——
			// 他去那台机器上登录一次就好，而不是干等一个笼统的「读不到」。
			if !pickerOpen && newLogin {
				leave()
				return nil, wire.AgentRunOptionsUnavailable, "needs_login"
			}
			var parsed []string
			if labels != nil && contract.parseWithLabels != nil {
				var names map[string]string
				parsed, names = contract.parseWithLabels(screen)
				if len(names) > 0 {
					if *labels == nil {
						*labels = make(map[string]string)
					}
					maps.Copy(*labels, names)
				}
			} else {
				parsed = contract.parse(screen)
			}
			if len(parsed) > 0 {
				// 🔴 并集累积，不是覆盖：这一屏可能只显示得下一部分（qoder 的列表就带滚动条），
				// 而 TUI 重绘时屏幕内容会变。覆盖会让先看到的那几项在下一帧丢掉。
				grew := false
				for _, value := range parsed {
					if _, duplicate := seen[value]; duplicate {
						continue
					}
					seen[value] = struct{}{}
					candidate = append(candidate, value)
					grew = true
				}
				if !grew {
					continue
				}
				if quietTimer == nil {
					quietTimer = time.NewTimer(runOptionsTTYQuietDelay)
				} else {
					if !quietTimer.Stop() {
						select {
						case <-quietTimer.C:
						default:
						}
					}
					quietTimer.Reset(runOptionsTTYQuietDelay)
				}
				quietC = quietTimer.C
			}
		}
	}
}

// claudeModelPickerLine 抠出 `/model` 选择器里的一行，例如：
//
//  2. Opus (1M context) — Opus 5 with 1M context · Best for everyday, complex tasks
//
// 只取破折号之前的展示名；说明部分会折行，跟着解析只会拿到半句话。
//
// 行首允许有边框字符：同一屏在 `--ax-screen-reader` 下是纯文本，别的渲染档会带 `│`。
var claudeModelPickerLine = regexp.MustCompile(`(?m)^[\s│|>*-]*\d+\.[ \t]+([^—│|\n]+?)[ \t]*(?:—|│|\||$)`)

// claudeModelPickerAliases 是**真机核实过**的「屏幕展示名 → `--model` 取值」映射
// （claude 2.1.238，2026-08-21 本机逐个起 PTY 验过，均被接受且不报未知模型）。
//
// 展示名与命令行取值不同。例如 `Opus (1M context)` 的小写形式
// `opus (1m context)` 不是任何一个合法取值，真正被接受的写法是 `opus[1m]`。
//
// 🔴 `Default (recommended)` 故意不在表里：它等于「不指定」，对应界面上的「留空走默认」。
// 把它列进下拉，用户选了会得到一个传不出去的值。
//
// 表里没有的项（例如这家日后新增一个模型）**不进清单**：手填那条路一直都在，
// 而一个猜出来的取值，claude 收下之后既不报错也不真的换模型——2026-08-21 实测，
// 无效名它只打印一句「不认识这个名字，按 200k 上下文处理」，会话照常跑。
// 那正是最坏的形态：用户以为换了模型，其实没有。
var claudeModelPickerAliases = map[string]string{
	// 2.1.202（2026-10-10 Windows 真机）的选择器把 Opus 列成纯 `Opus`；`--model opus` 是矩阵里实测过的别名。
	"opus":              "opus",
	"opus (1m context)": "opus[1m]",
	"fable":             "fable",
	"sonnet":            "sonnet",
	"haiku":             "haiku",
}

// claudeVersionedModel 认 claude 2.1.28x 起选择器上「系列 + 版本号」的展示名（`Opus 5.5` / `Haiku 4.5` / `Sonnet 5`）。
//
// 🔴 这一版起选择器不再列 `Opus (1M context)` / `Fable` 那几个别名，而是逐个版本列出来，
// 上面那张别名表于是一个都对不上，清单整个变空、界面说「这一家列不出可选项」（2026-10-03 用户在 ubuntu 实撞）。
// 取值规则逐个真机核实（claude 2.1.288，`--model claude-<系列>-<版本，点换横线>`，起 TUI 不发 prompt，
// 启动画面如实显示同一个模型，12 项里 11 项全部核过：Opus 5.5 / 5 / 4.8 / 4.7 / 4.6、Fable 5.1 / 5、
// Sonnet 5.5 / 5 / 4.6、Haiku 4.5）；写错的名字 claude 会说「isn't described by this version's model catalog」。
// 只认这四个系列：认不出的展示名照旧不进清单，宁缺不编。
var claudeVersionedModel = regexp.MustCompile(`^(?i)(opus|sonnet|haiku|fable)\s+(\d+(?:\.\d+)?)$`)

func claudeModelValue(display string) (string, bool) {
	if value, ok := claudeModelPickerAliases[strings.ToLower(display)]; ok && value != "" {
		return value, true
	}
	if m := claudeVersionedModel.FindStringSubmatch(display); m != nil {
		return "claude-" + strings.ToLower(m[1]) + "-" + strings.ReplaceAll(m[2], ".", "-"), true
	}
	return "", false
}

// claudeCustomModelLine 认选择器里 `… — Custom … model` 这一类行：这个槽位被用户配成了自定义模型。
var claudeCustomModelLine = regexp.MustCompile(`(?im)^[\s│|>*-]*\d+\.[ \t]+.*?(?:—|-)[ \t]*custom\b`)

// explainClaudeEmptyPicker：选择器开着、却一个型号都解析不出时，判断是不是「用户把 claude 配成了自定义模型」。
// 是 → custom_model_only（没有可切换的清单，会话只能用它自己配置的模型）；否则返回空，沿用 picker_unrecognized。
func explainClaudeEmptyPicker(screen string) string {
	if !strings.Contains(strings.ToLower(screen), "select model") {
		return ""
	}
	if len(claudeCustomModelLine.FindAllString(screen, -1)) == 0 {
		return ""
	}
	return "custom_model_only"
}

// parseClaudeModelPicker 把 claude 的 `/model` 选择器屏幕解析成一串**可以直接进 argv** 的取值。
func parseClaudeModelPicker(screen string) []string {
	models, _ := parseClaudeModelPickerWithLabels(screen)
	return models
}

func parseClaudeModelPickerWithLabels(screen string) ([]string, map[string]string) {
	if !strings.Contains(strings.ToLower(screen), "select model") {
		return nil, nil
	}
	seen := make(map[string]struct{}, 8)
	out := make([]string, 0, 8)
	labels := make(map[string]string)
	for _, match := range claudeModelPickerLine.FindAllStringSubmatch(screen, -1) {
		display := strings.TrimSpace(match[1])
		// 当前选中项前面会多一个 "(selected)" 标记，它不是名字的一部分。
		display = strings.TrimSpace(strings.TrimPrefix(display, "(selected)"))
		value, verified := claudeModelValue(display)
		if !verified {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
		if name := sanitizeACPText(display, 128); name != "" {
			labels[value] = name
		}
	}
	return out, labels
}

// ── codex ────────────────────────────────────────────────────────────────────

// prepareCodexRunOptionsPTY 起一个只读、不自更新的 codex。
//
// 🔴 `check_for_update_on_startup=false` 不是可选项：不关掉它，codex 会在启动时**自己**去下载
// 新版本（2026-08-21 探测时实撞：屏幕直接变成 `==> Updating Codex CLI from … to …`）。
// 探一次清单顺手把用户机器上的 CLI 换一个版本，是绝不能有的副作用。
func prepareCodexRunOptionsPTY(tempDir string, spec AgentSpec) (quotaPTYInvocation, error) {
	return quotaPTYInvocation{
		bin: spec.Bin, dir: tempDir,
		args: []string{
			"--sandbox", "read-only",
			"-c", "check_for_update_on_startup=false",
			// 🔴 把探针自己那个目录登记成已信任。
			//
			// codex 0.151.0 对未信任目录先弹「Do you trust the contents of this directory?」
			// 数字选单——契约注释里那句「codex 根本不问」是 0.145.0 的事实，已经过期。
			// 那一屏要多花几秒才画出来，探针于是在信任提示上超时（2026-09-04 用户实撞）。
			// 探针目录是云鸢自己建的空目录，信任它没有任何风险；答不答那一屏也就不再是变量。
			"-c", `projects."` + tempDir + `".trust_level="trusted"`,
			// 探针不该把用户配的 MCP server 拉起来：那会连外部服务、也拖慢启动。
			// 我们只读一屏，什么工具都不需要。
			"-c", "mcp_servers={}",
		},
	}, nil
}

// parseCodexModelPicker 解析 codex 的模型选择器（设计 KZ2 C7、I6）。
//
// 选择器那一屏只用来确认「模型清单此刻已就绪」；取值一律读 Codex 自己的模型目录
// `models_cache.json`（只取 visibility=list 的 slug），不再从屏幕上推：选择器里非当前项是逐格跳写的，
// 带空格的显示名可能在某一帧被截断，从屏幕推断的值不可靠。
// 目录读不到就回空，按「这一家给不出清单」如实处理，不猜。
func parseCodexModelPicker(screen string) []string {
	if !strings.Contains(strings.ToLower(screen), "select model") {
		return nil
	}
	raw, err := readCodexCatalog()
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range codexCatalogSlugs(raw) {
		out = append(out, m.slug)
	}
	return out
}

// codexCatalogModel 是 Codex 模型目录里的一项：slug 是 `--model` 认的取值，display 是选择器上印的名字。
type codexCatalogModel struct{ slug, display string }

// readCodexCatalog 读 Codex 自己的模型目录（$CODEX_HOME/models_cache.json，默认 ~/.codex）。只读，有大小上限；测试可替换。
var readCodexCatalog = func() ([]byte, error) {
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		home = filepath.Join(dir, ".codex")
	}
	f, err := os.Open(filepath.Join(home, "models_cache.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 8<<20))
}

// readCodexCatalogModels only trusts a catalog produced by the installed CLI version.
func readCodexCatalogModels(cliVer string) ([]string, bool) {
	raw, err := readCodexCatalog()
	if err != nil {
		return nil, false
	}
	var catalog struct {
		ClientVersion string `json:"client_version"`
	}
	if json.Unmarshal(raw, &catalog) != nil {
		return nil, false
	}
	fields := strings.Fields(cliVer)
	if len(fields) != 2 || fields[0] != "codex-cli" || fields[1] == "" || fields[1] != catalog.ClientVersion {
		return nil, false
	}
	var models []string
	for _, model := range codexCatalogSlugs(raw) {
		models = append(models, model.slug)
	}
	return models, len(models) > 0
}

// codexCatalogSlugs 取目录里 visibility=list 的模型，按目录原顺序；slug 不合法的跳过。
func codexCatalogSlugs(raw []byte) []codexCatalogModel {
	var doc struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			Visibility  string `json:"visibility"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []codexCatalogModel
	for _, m := range doc.Models {
		slug := strings.TrimSpace(m.Slug)
		if m.Visibility != "list" || slug == "" || seen[slug] || !wire.ModelValueValid(slug) {
			continue
		}
		seen[slug] = true
		out = append(out, codexCatalogModel{slug: slug, display: strings.TrimSpace(m.DisplayName)})
	}
	return out
}

// ── copilot ──────────────────────────────────────────────────────────────────

// prepareCopilotRunOptionsPTY 起一个不给任何工具放行的 copilot。
//
// `--screen-reader` 让它把分组与选中项渲染成可解析的纯文本（与 claude 的 --ax-screen-reader 同理）；
// `--log-level none` 免得日志混进屏幕。不给任何 --allow-* ：探针只读一屏，不需要任何工具。
func prepareCopilotRunOptionsPTY(tempDir string, spec AgentSpec) (quotaPTYInvocation, error) {
	return quotaPTYInvocation{
		bin: spec.Bin, dir: tempDir,
		// `--disable-builtin-mcps`：探针只读一屏，不需要任何工具，更不该把 MCP server 拉起来。
		args: []string{"--screen-reader", "--log-level", "none", "--disable-builtin-mcps"},
	}, nil
}

// copilotModelPickerLine 抠 copilot `/model` 屏幕上的一行。`--screen-reader` 下形如：
//
//	Recent models: Claude Opus 4.8 (current)
//	Other models: GPT-5.5
//	Unavailable models: claude-opus-5
//
// 不锚行首：当前选中的那一行前面还会多一段 `Current selection: `，锚了行首就漏掉它
// （2026-08-21 第一版正则正是这么漏掉 `Claude Opus 4.8` 的）。
var copilotModelPickerLine = regexp.MustCompile(`(?m)([A-Za-z][A-Za-z ]*models):[ \t]+(.+?)[ \t]*$`)

// copilotModelAliases 是**真机核实过**的「屏幕展示名 → `--model` 取值」映射
// （copilot 1.0.80，2026-08-21 本机逐个起 PTY 验过：无效名它会打印
// `Model "…" from --model flag is not available. Using "…" instead.`，据此判定有效性，零计费）。
//
// 🔴 为什么不靠「小写化 + 空格转连字符」推：14 个候选里有 2 个不成立。
// `Gemini 3.1 Pro (Preview)` 的真值是 `gemini-3.1-pro-preview`（括号也参与），而
// `MAI-Code-1-Flash` 试了四种写法（mai-code-1-flash / mai-code-1 / mai-code-1-1-flash /
// mai-code-flash）**一个都不认**——它因此不进清单，留给用户手填。
var copilotModelAliases = map[string]string{
	"claude opus 4.8":          "claude-opus-4.8",
	"claude opus 4.7":          "claude-opus-4.7",
	"claude sonnet 4.6":        "claude-sonnet-4.6",
	"claude sonnet 4.5":        "claude-sonnet-4.5",
	"claude haiku 4.5":         "claude-haiku-4.5",
	"gpt-5.5":                  "gpt-5.5",
	"gpt-5.4":                  "gpt-5.4",
	"gpt-5.4 mini":             "gpt-5.4-mini",
	"gpt-5 mini":               "gpt-5-mini",
	"gpt-5.3-codex":            "gpt-5.3-codex",
	"gemini 3.5 flash":         "gemini-3.5-flash",
	"gemini 3.1 pro (preview)": "gemini-3.1-pro-preview",
	"mai-code-1.1-flash":       "mai-code-1.1-flash",
	// "auto" 故意不列：`--model auto` 与 `--effort` 互斥（已核实），
	// 而束策略两栏是各填各的，列进来会让两项一起选时当场失败。
}

// parseCopilotModelPicker 解析 copilot 的模型选择器。
//
// 🔴 跳过 `Unavailable models` 那一组：copilot 自己把它们标成不可用（本账号没有权限或已下架），
// 列进下拉等于请用户去选一个必然失败的值。
func parseCopilotModelPicker(screen string) []string {
	lower := strings.ToLower(screen)
	if !strings.Contains(lower, "recommended models") && !strings.Contains(lower, "other models") {
		return nil
	}
	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 16)
	for _, match := range copilotModelPickerLine.FindAllStringSubmatch(screen, -1) {
		group := strings.ToLower(strings.TrimSpace(match[1]))
		if strings.Contains(group, "unavailable") {
			continue
		}
		display := strings.TrimSpace(match[2])
		// 「当前用的是哪个」只是个标记，不是名字的一部分。
		display = strings.TrimSpace(strings.TrimSuffix(display, "(current)"))
		value, verified := copilotModelAliases[strings.ToLower(display)]
		if !verified {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// ── codebuddy ────────────────────────────────────────────────────────────────

func prepareCodebuddyRunOptionsPTY(tempDir string, spec AgentSpec) (quotaPTYInvocation, error) {
	return quotaPTYInvocation{
		bin: spec.Bin, dir: tempDir,
		// 与 claude 同源的一整套隔离：禁掉全部内置工具、只认空的 MCP 配置、不读用户/项目设置、
		// 关掉 hooks。探针只发一条内置斜杠命令读一屏，这些一样都用不上——
		// 加载它们只会拖慢启动，还会把用户的 MCP server 连带拉起来。
		args: []string{
			"--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
			"--setting-sources", "", "--settings", `{"disableAllHooks":true}`,
			"--permission-mode", "default", "--session-id", uuid.NewString(),
		},
	}, nil
}

// codebuddyModelPickerLine 抠 codebuddy `/model` 屏幕上的一行。它**同屏给出展示名与 ID**：
//
//	GLM-5.3              【glm-5.3】                  (x0.79 credits)
//	❯ Deepseek-V4-Flash  【deepseek-v4-flash】        (x0.17 credits) ✔
//
// 取【】里的那个——它就是 `--model` 收的 ID，不需要映射表。
var codebuddyModelPickerLine = regexp.MustCompile(`【([A-Za-z0-9][A-Za-z0-9._-]*)】`)

// parseCodebuddyModelPicker 解析 codebuddy 的模型选择器。
//
// 这一家的 `--help` 也列模型（12 个），但**屏幕比 help 多一个**（`hy3-x`，2026-08-21 实测）——
// 起一次 PTY 拿到的是更全的那一份。
func parseCodebuddyModelPicker(screen string) []string {
	if !strings.Contains(strings.ToLower(screen), "select model") {
		return nil
	}
	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 16)
	for _, match := range codebuddyModelPickerLine.FindAllStringSubmatch(screen, -1) {
		value := strings.TrimSpace(match[1])
		if value == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// ── qoder ────────────────────────────────────────────────────────────────────

// qoderModelPickerLine 抠 qoder `/model` 选择器的一行。它的每一行都以倍率结尾：
//
//	  Cantus vision                            3.20x Credit
//	❯ Qwen3.8-Max ✓ ◑ vision                   0.50x Credit
//	  Kimi-K2.7-Code vision                    0.30x Credit
//
// 名字是行首那一个 token（后面跟着的 `✓` `◑` `vision` 是能力徽标，不是名字的一部分）。
var qoderModelPickerLine = regexp.MustCompile(`(?m)^[\s❯▼▲>*·-]*([A-Za-z][A-Za-z0-9._-]*)[^\n]*?[\d.]+x\s+Credit`)

// parseQoderModelPicker 解析 qoder 的模型选择器。
//
// 🔴 这一家也**不需要映射表**：屏幕上的展示名就是 `-m` 收的值（`qodercli --help` 写着
// 「Default and New Models use model name」，2026-08-21 逐个真机核实过屏幕上可见的八项，
// 全部被接受；随便编一个则回 `Model "…" is not available right now; using "qmodel_38max" instead.`）。
//
// ⚠️ 一处诚实边界：这个列表**带滚动条**，一屏放不下时只拿得到可见的那些。
// 探针不替用户翻页（方向键翻页要按家写，还得防止误改配置），漏掉的项走手填那条路。
func parseQoderModelPicker(screen string) []string {
	lower := strings.ToLower(screen)
	if !strings.Contains(lower, "credit") || !strings.Contains(lower, "search models") {
		return nil
	}
	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 16)
	for _, match := range qoderModelPickerLine.FindAllStringSubmatch(screen, -1) {
		value := strings.TrimSpace(match[1])
		if len(value) < 2 {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

const (
	// runOptionsTTYMaxRetries 是「等会儿再来」的重发上限。
	// 有上限是因为：重发解决的是启动慢，解决不了别的；无上限只会把一次失败拖成一次超时。
	runOptionsTTYMaxRetries = 3
	// runOptionsTTYRetryDelay 是两次重发之间的间隔。
	//
	// 🔴 没有它，重试是**负作用**：那一屏在每一帧里都在，三次机会瞬间就用完，
	// 探针于是比原来（等满 12 秒宽限）更早放弃。要等的东西是对面的异步认证与启动，
	// 那按秒计（copilot 日志实证：`GitHub MCP server configured after authentication`
	// 说明认证是启动之后才完成的），不是按帧计。
	runOptionsTTYRetryDelay = 3 * time.Second
)

// runOptionsProbeDumpDirEnv 打开探针现场落盘。**只在排查时设**：
// 那一屏可能带着工作目录路径与模型名，不该在生产上无条件写盘。
const runOptionsProbeDumpDirEnv = "KITE_RUN_OPTIONS_DUMP_DIR"

// dumpRunOptionsProbe 把这一次探测的现场原样写下来：裸字节 + 终端最后那一屏。
// 写不下去就算了——诊断能力不该反过来影响被诊断的那件事。
func dumpRunOptionsProbe(dir, vendor, status, code, raw, screen string) {
	slug := strings.ToLower(strings.NewReplacer(" ", "-", "/", "-").Replace(vendor))
	name := filepath.Join(dir, fmt.Sprintf("%s-%s.txt", slug, nonEmptyOr(code, status)))
	body := fmt.Sprintf(
		"vendor=%s status=%s code=%s\n\n===== 终端最后那一屏 =====\n%s\n\n===== 裸字节 =====\n%s\n",
		vendor, status, code, screen, raw)
	_ = os.WriteFile(name, []byte(body), 0o600)
}

func nonEmptyOr(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

// 只识别已取证的模型拒绝，普通 403、MCP 策略与登录提示不构成模型策略结论。
func copilotModelPolicyDenied(screen string) bool {
	text := strings.Join(strings.Fields(strings.ToLower(screen)), " ")
	return strings.Contains(text, "access denied by copilot policy") ||
		(strings.Contains(text, "model catalog failed to load") && strings.Contains(text, "not authorized to use this copilot feature"))
}
