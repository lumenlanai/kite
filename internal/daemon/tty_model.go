package daemon

import (
	"encoding/json"

	"github.com/lumenlanai/kite/wire"
)

// 交互会话启动时的模型参数（派发会话可选模型）。
//
// 这张表与思考深度（tty_effort.go）同一条纪律：只收**真机核实过**的写法：
//
//	claude-code  `--model <alias|id>`   （一次性调用同一写法已核实，见 headless_spec.go；交互真机见 real_cli_tty_model_test.go）
//	codex        `-c model="<id>"`      （codex 的 `-m` 只在 exec 子命令上，全局只能走 -c；值写成 TOML 字符串，字符集已排除引号与反斜杠）
//	opencode     （2.x：OPENCODE_CONFIG_CONTENT.model，内存环境变量，不落文件；E17 已证配置 model 胜过用户记忆模型）
//
// 厂商集合与 wire.InteractiveModelSupported 是同一份口径（tty_model_test.go 钉住）。
// opencode 的启用还要再叠一层二进制判定：只有 2.x（--standalone=yes）才有这条路；1.x 保持现状（不开放）。
func claudeTTYModel(model string) ttyLaunchInjection {
	return ttyLaunchInjection{args: []string{"--model", model}}
}

func codexTTYModel(model string) ttyLaunchInjection {
	return ttyLaunchInjection{args: []string{"-c", `model="` + model + `"`}}
}

func openCodeTTYModel(model string) ttyLaunchInjection {
	data, err := json.Marshal(map[string]string{"model": model})
	if err != nil {
		return ttyLaunchInjection{}
	}
	return ttyLaunchInjection{env: []string{"OPENCODE_CONFIG_CONTENT=" + string(data)}}
}

// ttyModelInjection 返回交互启动要用的模型注入。applied=false 表示这一家没有已核实写法、
// 取值形态不对，或（opencode）这个二进制不是 2.x。model 为空时不需要任何注入，applied=true。
func ttyModelInjection(vendor, model string, oc opencodeFeatures) (ttyLaunchInjection, bool) {
	if model == "" {
		return ttyLaunchInjection{}, true
	}
	row, _ := rowFor(vendor)
	form := row.tty.modelForm
	if form == nil || !wire.ModelValueValid(model) {
		return ttyLaunchInjection{}, false
	}
	if row.carrierSelect != nil && !oc.usesStandalone() {
		return ttyLaunchInjection{}, false
	}
	return form(model), true
}

// sessionModel 以会话指定的模型为准。通用 ACP 会话使用对端的默认模型。
func sessionModel(cfg *Config, vendor string, transport wire.SessionTransport, requested string) string {
	if requested != "" || cfg == nil {
		return requested
	}
	row := agentRows[vendor]
	if transport != wire.SessionTransportACP || row.acp != nil && row.acp.startManaged == nil {
		return ""
	}
	return cfg.Model
}
