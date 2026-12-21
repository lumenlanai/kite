package daemon

import (
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 在 OpenCode 2.x 对话中切换模型。
//
// 不走屏幕驱动：经插件桥发 switch-model，由插件核对清单、调 ctx.session.switchModel，结论只认
// session.model.selected 之后的读回（I4）。上限是 wire.SwitchTxMax：到点没有读回、或桥断了，一律报没能确认。

// opencodeSwitchWait 是等插件读回的上限（测试可缩短）。
var opencodeSwitchWait = wire.SwitchTxMax

func (p *ProcSupervisor) switchOpenCodeModel(cmd wire.SessionSwitchModel, ps *ptySession) (res wire.SessionSwitchResult) {
	res = wire.SessionSwitchResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Outcome: wire.SwitchOutcomeNotApplied}
	if cmd.RequestID == "" || cmd.Model == "" && cmd.Effort == "" ||
		cmd.Model != "" && !wire.ModelValueValid(cmd.Model) || cmd.Effort != "" && !wire.EffortValueValid(cmd.Effort) {
		return res
	}
	p.switchMu.Lock()
	if done, ok := p.switchDone[cmd.SessionID]; ok && done.RequestID == cmd.RequestID {
		p.switchMu.Unlock()
		return done
	}
	if active, busy := p.switchActive[cmd.SessionID]; busy {
		p.switchMu.Unlock()
		if active == cmd.RequestID {
			res.Outcome = "" // 同一请求还在跑：它做完自己会回报
		}
		return res
	}
	if p.switchActive == nil {
		p.switchActive = map[string]string{}
	}
	p.switchActive[cmd.SessionID] = cmd.RequestID
	p.switchMu.Unlock()
	defer func() {
		p.switchMu.Lock()
		delete(p.switchActive, cmd.SessionID)
		if p.switchDone == nil {
			p.switchDone = map[string]wire.SessionSwitchResult{}
		}
		p.switchDone[cmd.SessionID] = res
		p.switchMu.Unlock()
	}()

	st := ps.openCodeConv
	if st == nil {
		return res
	}
	provider, model := "", ""
	if cmd.Model != "" {
		var ok bool
		provider, model, ok = strings.Cut(cmd.Model, "/") // I5：按第一个斜杠切
		if !ok || provider == "" || model == "" {
			return res
		}
	}
	replies := st.sendSwitch(cmd.RequestID, map[string]any{
		"cmd": "switch-model", "requestId": cmd.RequestID, "providerID": provider, "modelID": model, "variant": cmd.Effort,
	})
	if replies == nil {
		res.Outcome = wire.SwitchOutcomeUnconfirmed // 桥不在（M4）
		return res
	}
	defer st.forgetSwitch(cmd.RequestID)
	timer := time.NewTimer(opencodeSwitchWait)
	defer timer.Stop()
	for {
		select {
		case reply, open := <-replies:
			if !open {
				res.Outcome = wire.SwitchOutcomeUnconfirmed // 桥断了（B4）
				return res
			}
			switch reply.State {
			case "armed":
				continue
			case "rejected":
				switch reply.Reason {
				case wire.SwitchReasonModelNotListed:
					res.Reason = wire.SwitchReasonModelNotListed
				case "session_unknown":
					// 2.x 首条消息才建根会话，之前插件无从换起：就是「没换」，用现有的 not_applied（Q5）。
					res.Reason = wire.SwitchReasonNotApplied
				}
				return res
			case "applied", "not_applied":
				p.applyOpenCodeReadback(cmd, &res, reply)
				return res
			}
		case <-timer.C:
			res.Outcome = wire.SwitchOutcomeUnconfirmed // M4：30 s 内没有读回
			return res
		}
	}
}

// applyOpenCodeReadback 按读回定结局并写快照（source=opencode_readback）：读到的值就是实际值，请求值不冒充。
func (p *ProcSupervisor) applyOpenCodeReadback(cmd wire.SessionSwitchModel, res *wire.SessionSwitchResult, reply openCodeSwitchReply) {
	if reply.Model == nil || reply.Model.ProviderID == "" || reply.Model.ID == "" {
		res.Outcome = wire.SwitchOutcomeUnconfirmed
		return
	}
	actual := reply.Model.ProviderID + "/" + reply.Model.ID
	effort := strings.TrimSpace(reply.Model.Variant)
	if !wire.EffortValueValid(effort) {
		effort = ""
	}
	res.Model, res.Effort = actual, effort
	modelOK := cmd.Model == "" || actual == cmd.Model
	switch {
	case !modelOK:
		res.Outcome = wire.SwitchOutcomeNotApplied
	case cmd.Effort != "" && effort != cmd.Effort:
		res.Outcome = wire.SwitchOutcomePartial // 目标模型没有这一档：深度清空
		res.ClearEffort = effort == ""
	default:
		res.Outcome = wire.SwitchOutcomeApplied
	}
	p.readbackOpenCodeOptions(cmd.SessionID, actual, effort, time.Now().UTC())
	if p.log != nil {
		p.log.Info("session.switch-model 结束（OpenCode 读回）", zap.String("session", cmd.SessionID), zap.String("request", cmd.RequestID),
			zap.String("outcome", res.Outcome))
	}
}

// readbackOpenCodeOptions 把读回的模型与深度写进会话快照与恢复记录，并上报一帧。换模型的结局与插件桥上的
// model-state（起会话第一次认出根会话、每次根会话 session.model.selected，C8）都走这里。
func (p *ProcSupervisor) readbackOpenCodeOptions(sessionID, model, effort string, at time.Time) {
	p.runtimeOptionsMu.Lock()
	state := p.runtimeOptions[sessionID]
	if state == nil {
		p.runtimeOptionsMu.Unlock()
		return
	}
	options := state.options
	if wire.RuntimeModelValueValid(state.vendor, model) {
		options.Model = model
	}
	options.Effort = effort
	options.Source, options.At = wire.RuntimeSourceReadback, at
	options.ModelUnknown, options.EffortUnknown = "", "" // 读回就是事实：不再是「第一轮还没出现」（C8）
	state.options, state.initialChecked = options, true
	vendor := state.vendor
	p.runtimeOptionsMu.Unlock()
	p.persistSwitchedOptions(sessionID, model, effort, effort == "")
	options.ClearEffort = effort == ""
	p.emitRuntimeOptions(sessionID, p.runtimeOptionsOut(vendor, options))
}
