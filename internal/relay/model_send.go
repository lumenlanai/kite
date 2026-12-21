package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// model_send.go —— 发送边界（C22 核心约定 4）。
//
// relay 内部一律用规范键。向某台机器发 SessionStart、SessionSwitchModel、RemoteAgentRequest 三类帧时，
// 在 hub 的共同发送点（sendToDaemonCheckedConn）复制一份再转换 model：
//   - 新 daemon（hello.Caps 含 model.key.v1）：原样发键，daemon 自己按目录还原；
//   - 旧 daemon：用该机器目录把键查回原生值；目录里没有这个键 → 拒发，回 model_not_listed；
//   - 团队工作区的 DeepSeek：启动与一次性请求换成团队目录的 route/id（teamLaunchModel），
//     会话内换模型换成 ACP 数组（teamSwitchNative）。
//
// 所有经 SendToDaemon* 的下发都走这里：网页启动（handleWebCommandCtx / routeSessionStartLocked）、MCP 启动
// （startUserSessionClassed）、自动化（runBotHeadless）、领队（invokeHeadlessLeadOnce）、agentStart、sendSwitchFrame。

// convertModelFrame 是 hub.convertModelFrame 的实现。非这三类帧、没带 model 的帧原样返回。
func (a *App) convertModelFrame(machine string, c *wsConn, f wire.Frame) (wire.Frame, error) {
	var agent, model string
	switch f.Type {
	case wire.TypeSessionStart:
		var v wire.SessionStart
		if f.Decode(&v) != nil || v.Kind == wire.SessionKindShell {
			return f, nil
		}
		agent, model = v.Agent, v.Model
	case wire.TypeRemoteAgentRequest:
		var v wire.RemoteAgentRequest
		if f.Decode(&v) != nil {
			return f, nil
		}
		agent, model = v.Agent, v.Model
	case wire.TypeSessionSwitchModel:
		var v wire.SessionSwitchModel
		if f.Decode(&v) != nil {
			return f, nil
		}
		sess, ok := a.sessions.Get(v.SessionID)
		if !ok {
			return f, nil
		}
		agent, model = sess.Agent, v.Model
	default:
		return f, nil
	}
	if strings.TrimSpace(model) == "" {
		return f, nil
	}
	converted, err := a.modelOnWire(machine, c, f.Type, agent, model)
	if err != nil {
		return f, err
	}
	if converted == model {
		return f, nil
	}
	return frameWithModel(f, converted)
}

// modelOnWire 是这个键在向这台机器发 typ 这类帧时应写的取值。
func (a *App) modelOnWire(machine string, c *wsConn, typ wire.Type, agent, key string) (string, error) {
	ctx, cancel := context.WithTimeout(withReadinessCacheOnly(context.Background()), 3*time.Second)
	defer cancel()
	oldDaemon := c == nil || !c.modelKeyCap
	if isDSHVendor(agent) && a.teamPolicy().TeamWorkspaceMachine(machine) {
		ref, ok := a.teamRefOfKey(ctx, machine, agent, key)
		if !ok {
			return key, nil // 团队目录由团队策略校验；认不出来的原样交给它
		}
		if typ == wire.TypeSessionSwitchModel {
			if !oldDaemon {
				return key, nil // 新 daemon 收键，由 SwitchModel 按会话目录还原
			}
			if native := teamSwitchNative(ref); native != "" {
				return native, nil
			}
			return "", errors.New(errSwitchModelNotListed)
		}
		if launch := teamLaunchModel(ref); launch != "" {
			return launch, nil
		}
		return "", errors.New(errSwitchModelNotListed)
	}
	// DSH 的起会话与一次性请求不看能力位：daemon 不缓存它的就绪目录，只有 relay 手里带 Native 的目录能把键还原成原始选项串。
	dshLaunch := isDSHVendor(agent) && typ != wire.TypeSessionSwitchModel
	if !oldDaemon && !dshLaunch {
		return key, nil
	}
	options := a.modelCatalogOptions(ctx, machine, agent)
	option, listed := wire.ModelOptionByKey(options, key)
	if listed && option.Native != "" {
		return option.Native, nil
	}
	if len(options) > 0 && !listed {
		return "", errors.New(errSwitchModelNotListed)
	}
	// 目录为空，或目录项没有 Native（只命中缓存）：按家规则退回旧写法，换得了就用；
	// 换不了时，没有目录可查就沿用基线原样交给 daemon（如团队目录的 route/id），有目录项却换不了才拒。
	if native, status := wire.LegacyNativeOfKey(agent, key); status != wire.LegacyNativeUnconvertible {
		return native, nil
	}
	if len(options) == 0 {
		return key, nil
	}
	return "", errors.New(errSwitchModelNotListed)
}

// frameWithModel 复制一份帧，只改 payload 里的 model 字段，其余字节级字段原样保留。
func frameWithModel(f wire.Frame, model string) (wire.Frame, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(f.Payload, &fields); err != nil {
		return f, err
	}
	raw, err := json.Marshal(model)
	if err != nil {
		return f, err
	}
	fields["model"] = raw
	payload, err := json.Marshal(fields)
	if err != nil {
		return f, err
	}
	out := f
	out.Payload = payload
	return out, nil
}
