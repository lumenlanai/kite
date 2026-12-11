package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

// agent_model_refresh.go —— 智能体经 MCP 让机器重新读一次可选模型（refresh_model_options，AI Native 硬门）。
//
// 与网页机器设置里的「重新读取可选项」是同一件事、同一份服务端状态：都走 refreshAgentRunOptions
// （守门、审计、落参数矩阵缓存一处），读到的结果同样经 daemon 上报盖进能力集。
// 区别只有两点：智能体的调用要过频率限制（这一趟要在用户机器上起一个真进程十几秒，不能被脚本循环打），
// 以及返回里直接给出 readState / reason（与 list_action_options 的 modelOptions 同口径）。

const (
	errModelRefreshRateLimited = "rate_limited"
	errModelRefreshUnsupported = "model_options_unsupported"

	// 同一账号、同一台机器、同一个智能体：5 分钟内最多 3 次。
	modelRefreshWindow = 5 * time.Minute
	modelRefreshBurst  = 3
)

// modelRefreshLimiter 是纯内存的滑动窗口闸（按 relay 实例计，防滥用的粗闸，不是计费口径）。被拒的尝试不占名额。
type modelRefreshLimiter struct {
	mu   sync.Mutex
	now  func() time.Time
	seen map[string][]time.Time
}

func newModelRefreshLimiter(now func() time.Time) *modelRefreshLimiter {
	if now == nil {
		now = time.Now
	}
	return &modelRefreshLimiter{now: now, seen: map[string][]time.Time{}}
}

// take 占一个名额。放行返回 (true, 0)；超限返回 (false, 还要等多久才有名额)。
func (l *modelRefreshLimiter) take(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-modelRefreshWindow)
	recent := l.seen[key][:0]
	for _, at := range l.seen[key] {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	if len(recent) >= modelRefreshBurst {
		l.seen[key] = recent
		return false, recent[0].Add(modelRefreshWindow).Sub(now)
	}
	l.seen[key] = append(recent, now)
	if len(l.seen) > 4096 { // 机会式回收：别让 map 只增不减。
		for k, v := range l.seen {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.seen, k)
			}
		}
	}
	return true, 0
}

// modelsReadFromResponse 把一次读取的响应折成与 modelOptions 同口径的 readState / reason。
func modelsReadFromResponse(response wire.AgentRunOptionsResponse, models []string) (state, reason string) {
	if response.Status == wire.AgentRunOptionsOK && len(models) > 0 {
		return modelsReadOK, ""
	}
	reason = sanitizeReasonCode(response.Code)
	if reason == "" && response.Status == wire.AgentRunOptionsOK {
		reason = "empty_list"
	}
	return modelsReadFailed, reason
}

// agentRefreshModelOptions 实现 refresh_model_options。普通写操作：不预览、不确认，但有频率限制。
func (a *App) agentRefreshModelOptions(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		MachineID string `json:"machineId"`
		Agent     string `json:"agent"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errors.New("invalid_arguments")
	}
	p.MachineID, p.Agent = strings.TrimSpace(p.MachineID), strings.TrimSpace(p.Agent)
	if p.MachineID == "" || p.Agent == "" || len(p.MachineID) > 160 || len(p.Agent) > 64 {
		return nil, errors.New("invalid_arguments")
	}
	if !a.agentMachineAllowed(c, p.MachineID) {
		return nil, errors.New("machine_denied")
	}
	// 只对「这台机器上装着、且开放选模型」的智能体读：与 modelOptions 里 supported 的那些行一致。
	acpSelectable := a.acpModelSelectable(p.MachineID, p.Agent)
	modelSupported := wire.InteractiveModelSupported(p.Agent) || acpSelectable
	// DSH model discovery is an ACP capability, not a TUI model switch.
	if isDSHVendor(p.Agent) {
		modelSupported = a.machineDeclaresDSHACP(p.MachineID)
	}
	if !modelSupported || !a.machineHasInstalledAgent(p.MachineID, p.Agent) {
		return nil, hintedError{code: errModelRefreshUnsupported, hint: "这台机器上没有这个智能体，或它不开放选模型。先用 list_action_options 看 modelOptions 里 supported=true 的行，machineId 与 agent 原样取自那一行。"}
	}
	if a.modelRefreshRate != nil && !isDevEscapeActor(c.Owner) {
		if ok, wait := a.modelRefreshRate.take(c.Owner + "\x00" + p.MachineID + "\x00" + p.Agent); !ok {
			seconds := int(wait/time.Second) + 1
			return nil, hintedError{code: errModelRefreshRateLimited, hint: "这台机器上这个智能体刚刚读过几次了（5 分钟内最多 3 次），约 " + strconv.Itoa(seconds) + " 秒后再试；这期间如实告诉用户读不到，只能用智能体默认，不要循环重试。"}
		}
	}
	response, code, _ := a.refreshAgentRunOptions(ctx, p.MachineID, p.Agent, c.Owner)
	if code != "" {
		return nil, hintedError{code: code, hint: modelRefreshHint(code)}
	}
	models := normalizeModelList(response.Models)
	if isDSHVendor(p.Agent) {
		models = response.Models
	}
	state, reason := modelsReadFromResponse(response, models)
	if acpSelectable {
		if state != modelsReadOK {
			models = a.reportedAgentModels(ctx, p.MachineID, p.Agent)
		}
		info := AgentInfo{ModelsRead: &wire.ModelsRead{Status: response.Status, Code: response.Code}}
		state, reason = acpModelsReadState(info, len(models) > 0)
	}
	out := map[string]any{
		"machineId": p.MachineID, "agent": p.Agent,
		"readState": state, "models": models,
	}
	if info, ok := a.reportedAgentInfo(p.MachineID, p.Agent); ok {
		out["cliVersion"] = info.Version
	}
	if labels := labelsForModelCatalog(p.Agent, models, "", response.ModelLabels); len(labels) > 0 {
		out["modelLabels"] = labels
	}
	if len(response.ModelEfforts) > 0 {
		out["modelEfforts"] = response.ModelEfforts
	}
	if reason != "" {
		out["reason"] = reason
	}
	return out, nil
}

// machineHasInstalledAgent 看机器上报的能力集里这一家装没装。
func (a *App) machineHasInstalledAgent(machineID, agent string) bool {
	machine, ok := a.registry.Get(machineID)
	if !ok {
		return false
	}
	reported := machine.ReportedAgents
	if len(reported) == 0 {
		reported = machine.Agents
	}
	for _, info := range reported {
		if info.Name == agent && agentRuntimeUsable(info) {
			return true
		}
	}
	return false
}

func modelRefreshHint(code string) string {
	switch code {
	case "machine_offline":
		return "那台机器现在不在线，读不到。如实告诉用户，等它上线后再试。"
	case "prober_busy":
		return "这台机器上正在读可选模型，等十几秒再试，不要重复发。"
	case "probe_timeout":
		return "这一次没读成（超时）。如实告诉用户这台电脑上暂时读不到可选模型，只能用智能体默认；稍后再试一次即可，不要循环重试。"
	default:
		return "这一次没读成。如实告诉用户这台电脑上暂时读不到可选模型，只能用智能体默认，不要自己编模型名。"
	}
}
