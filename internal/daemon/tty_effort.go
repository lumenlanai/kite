package daemon

import "github.com/lumenlanai/kite/wire"

// 交互会话启动时的思考深度参数。
//
// 此前 session.start 里的 Effort 在真 TUI 这条路上被整个丢掉，而 session.started 又把它原样回报，
// 界面上显示「已选 high」，进程实际跑的是默认档。这张表只收**真机核实过**的写法：
//
//	claude-code  `--effort <level>`                     （claude 2.1.289，2026-10-05 真机：启动后状态行显示所选档位）
//	codex        `-c model_reasoning_effort=<level>`     （codex-cli 0.159.2，2026-10-05 真机：/status 显示所选档位；
//	                                                      与一次性调用同一个配置键，见 headless_spec.go）
//	opencode     （2.x，无 argv/env：完成插件在首条消息发出前 switchModel，并用 session.model.selected 读回）
//
// 厂商集合与 wire.InteractiveEffortSupported 是同一份口径（tty_effort_test.go 钉住）。
// opencode 的启用还要再叠一层二进制的判定：只有 2.x（--standalone=yes）才有这条路；1.x 没有
// 已核实的启动档位写法，不拼、不冒充。
func claudeTTYEffort(level string) ttyLaunchInjection {
	return ttyLaunchInjection{args: []string{"--effort", level}}
}

func codexTTYEffort(level string) ttyLaunchInjection {
	return ttyLaunchInjection{args: []string{"-c", "model_reasoning_effort=" + level}}
}

func openCodeTTYEffort(string) ttyLaunchInjection { return ttyLaunchInjection{} }

// ttyLaunchInjection 是一项启动设定真正落进进程的形态：前置 argv 与/或追加环境变量。
// 两家 CLI 的机制不同（claude/codex 走 flag，opencode 只能走内存里的 OPENCODE_CONFIG_CONTENT），
// 差异收在这一处，调用方只按 args/env 落位，不再按家写分支。
type ttyLaunchInjection struct {
	args []string
	env  []string
}

// ttyEffortInjection 返回交互启动要用的深度注入。applied=false 表示这一家没有已核实写法、
// 取值形态不对，或（opencode）这个二进制不是 2.x。level 为空时不需要任何注入，applied=true。
func ttyEffortInjection(vendor, level string, oc opencodeFeatures) (ttyLaunchInjection, bool) {
	if level == "" {
		return ttyLaunchInjection{}, true
	}
	row, _ := rowFor(vendor)
	form := row.tty.effortForm
	if form == nil || !wire.EffortValueValid(level) {
		return ttyLaunchInjection{}, false
	}
	if row.carrierSelect != nil && !oc.usesStandalone() {
		return ttyLaunchInjection{}, false
	}
	return form(level), true
}

// sessionEffort 决定这次会话要用的深度：会话指定的优先；只有ACP 承载
// 才回落机器配置 KITE_DAEMON_EFFORT。PTY 这条路深度会真实拼进启动参数，relay 回显的「智能体默认」必须真是默认。
func sessionEffort(cfg *Config, vendor string, transport wire.SessionTransport, requested string) string {
	if requested != "" || cfg == nil {
		return requested
	}
	if transport != wire.SessionTransportACP {
		return ""
	}
	return cfg.Effort
}
