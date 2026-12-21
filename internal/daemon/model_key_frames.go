package daemon

// model_key_frames.go —— 规范键（C22）在收发帧处的换算（A4）。
//
// 入站：session.start / session.switch-model / remote.agent.request 里的 model，在 relay 声明了 model.key.v1 时是规范键，
// 进 daemon 先按目录 NativeOfKey 还原成原生值，之后一切（启动参数、TTY 注入、ACP 选项、协议换模型、探测与对端比对）都用原生值；
// 目录里没有这个键 -> 拒绝（原因码沿用 not-listed 语义）。没见到 model.key.v1（旧 relay）时值本来就是原生值，原样走旧路径。
// 出站：快照、换模型回执、用量帧的 model 经 keyOfNative 换成键（只在见到 model.key.v1 之后）。
//
// 目录取法：ACP 会话内用会话自己的 s.modelOptionsLocked()；其余用 l.catalogOptions(agent)（经 p.modelCatalog 取）。

import (
	"errors"
	"strings"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

// catalogFor 取这台机器该智能体当前的目录（含 Native）。能力集里的名字是规范厂商串，别名再退一步按厂商串找。
func (p *ProcSupervisor) catalogFor(agent string) []wire.ModelOption {
	if p == nil || p.modelCatalog == nil {
		return nil
	}
	if options := p.modelCatalog(agent); len(options) > 0 {
		return options
	}
	if vendor := wire.VendorOf(agent); vendor != agent {
		return p.modelCatalog(vendor)
	}
	return nil
}

// sessionStartNative 把起会话帧里的规范键还原成原生值。ok=false 表示目录里没有这个键（调用方拒起）。
// 自定义智能体、终端（shell）、DSH（relay 已按它的就绪目录发原始选项串，daemon 不缓存该目录）、团队通道（模型是团队目录的 route/id，不是目录键）不换。
func (p *ProcSupervisor) sessionStartNative(cmd wire.SessionStart) (wire.SessionStart, bool) {
	if cmd.Model == "" || !p.modelKeysOn() || cmd.Kind == wire.SessionKindShell || strings.HasPrefix(cmd.Agent, "custom:") ||
		planRunOptions(wire.VendorOf(cmd.Agent)) || p.cfg != nil && p.cfg.ContainerChannel == "team" && usesPlanKey(wire.VendorOf(cmd.Agent)) {
		return cmd, true
	}
	agent := cmd.Agent
	if agent == "" {
		agent = legacyDefaultAgent
	}
	native, ok := nativeOfKey(p.catalogFor(agent), cmd.Model)
	if !ok {
		return cmd, false
	}
	cmd.Model = native
	return cmd, true
}

// sessionStartNativeOrReject 是起会话入口用的一步：还原成原生值；目录里没有就发 not-listed 的会话错误并拒起。
func (p *ProcSupervisor) sessionStartNativeOrReject(cmd wire.SessionStart) (wire.SessionStart, error) {
	native, ok := p.sessionStartNative(cmd)
	if !ok {
		p.emitSessionErrorForRequest(cmd.RequestID, "", wire.SwitchReasonModelNotListed, "", "")
		return cmd, errors.New(wire.SwitchReasonModelNotListed)
	}
	return native, nil
}

// remoteAgentNative 同上，给无人值守（headless）请求。
func (l *RelayLink) remoteAgentNative(req wire.RemoteAgentRequest) (wire.RemoteAgentRequest, bool) {
	if req.Model == "" || !l.modelKeyOn() || planRunOptions(wire.VendorOf(req.Agent)) || l.cfg != nil && l.cfg.ContainerChannel == "team" && usesPlanKey(wire.VendorOf(req.Agent)) {
		return req, true
	}
	agent := req.Agent
	if agent == "" {
		agent = legacyDefaultAgent
	}
	options := l.catalogOptions(agent)
	if len(options) == 0 {
		options = l.catalogOptions(wire.VendorOf(agent))
	}
	native, ok := nativeOfKey(options, req.Model)
	if !ok {
		return req, false
	}
	req.Model = native
	return req, true
}

// switchModelContext 取一次换模型要用的厂商与目录：ACP 会话用它自己的目录，其余用这台机器该智能体的目录。
func (p *ProcSupervisor) switchModelContext(sessionID string) (vendor string, options []wire.ModelOption) {
	if s := p.acpSessionFor(sessionID); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.vendor, s.modelOptionsLocked()
	}
	p.mu.Lock()
	meta := p.sessMeta[sessionID]
	p.mu.Unlock()
	vendor = meta.vendor
	if vendor == "" {
		vendor = meta.agent
	}
	agent := meta.agent
	if agent == "" {
		agent = vendor
	}
	return vendor, p.catalogFor(agent)
}

// keyedModel 把原生值换成键（只在见到 model.key.v1 时）；同时给出显式厂商。没见到、或换不出来原样返回。
func (p *ProcSupervisor) keyedModel(vendor, native string) (key, provider string) {
	if native == "" || !p.modelKeysOn() {
		return native, ""
	}
	if ref, ok := modelRefOfNative(vendor, native); ok && ref.Valid() {
		return ref.Key(), ref.Provider
	}
	return native, ""
}

// runtimeOptionsOut 返回换成键写法的快照副本（模型、显式 Provider）；没见到 model.key.v1 时原样。
func (p *ProcSupervisor) runtimeOptionsOut(vendor string, options wire.RuntimeOptions) wire.RuntimeOptions {
	if options.Model != "" {
		options.Model, options.Provider = p.keyedModel(vendor, options.Model)
	}
	return options
}

// usageModelOut 把用量帧里的模型（可带 @offpeak / @long 分档）换成「键@分档」。
func (p *ProcSupervisor) usageModelOut(v wire.SessionUsage) wire.SessionUsage {
	if v.Model == "" || !p.modelKeysOn() {
		return v
	}
	native, tier := usageagg.BucketParts(v.Model)
	vendor, _, _ := strings.Cut(v.Source, ".")
	key, _ := p.keyedModel(vendor, native)
	v.Model = usageagg.JoinBucket(key, tier)
	return v
}

// switchResultOut 把换模型回执里的原生模型换成键。
func (p *ProcSupervisor) switchResultOut(vendor string, res wire.SessionSwitchResult) wire.SessionSwitchResult {
	if res.Model != "" {
		res.Model, _ = p.keyedModel(vendor, res.Model)
	}
	return res
}

// usageModelLocked 是一轮结束时记到用量上的模型：见到 model.key.v1 记键，否则记原生值。调用方持 s.mu。
func (s *acpSession) usageModelLocked() string {
	if s.modelKeyOn() {
		if ref := s.modelRefLocked(); ref.Valid() {
			return ref.Key()
		}
	}
	return s.modelNativeLocked()
}
