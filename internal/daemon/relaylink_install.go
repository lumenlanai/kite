package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// decodeInstallAgent 固定 v1 字段集，先完整验证再交给安装器。
// 即使当前过渡版本尚未声明 agent.runtime.v1，也拒绝下载源与未来字段；
// 旧 relay 的 agent/requestId 两字段帧仍合法。
func decodeInstallAgent(f wire.Frame) (wire.InstallAgent, error) {
	var req wire.InstallAgent
	raw := bytes.TrimSpace(f.Payload)
	if len(raw) == 0 || raw[0] != '{' {
		return req, fmt.Errorf("install-agent payload must be an object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return wire.InstallAgent{}, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return wire.InstallAgent{}, fmt.Errorf("install-agent payload must contain one object")
	}
	return req, nil
}

// handleInstallAgent 处理 relay 下发的「请求安装」（P5）。
//
// 能不能装只看编译进的安装表：表里有这一家就进入安装并回一次结果（平台没有条目由安装流水线如实回
// platform_unsupported）。受管标记与此无关——它在装好之后才写，只决定以后启动用哪一份；
// 用它来挡安装帧，第一次安装就永远发生不了。
//
// 帧里带了 version 就必须与本机锁定一致（DSH 与其余各家同一条规则）：不一致回 lock_mismatch，
// 不下载、不动盘上的任何版本，同一个 requestId 只回一次结果。
//
// 安装要下载并核对运行环境，绝不能占着读循环，所以放后台。进度不另开上行帧：安装中 / 没装成写在
// AgentInfo 上，随 agents-updated 告诉 relay；装完再整机重探一次，让「已装 + 版本」这些由探测得出的事实一起更新。
func (l *RelayLink) handleInstallAgent(req wire.InstallAgent) {
	vendor := wire.VendorOf(req.Agent)
	if _, ok := agents.Lookup(vendor); !ok {
		l.log.Warn("拒绝安装：这一家不在本机安装表里", zap.String("agent", req.Agent), zap.String("request", req.RequestID))
		return
	}
	ctx := l.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if !isSelfRuntime(vendor) {
		r := agentRuntimeFor(vendor)
		if r == nil {
			l.log.Warn("拒绝安装：这一家的安装目录不可用", zap.String("agent", req.Agent), zap.String("request", req.RequestID))
			return
		}
		l.bindVendorRuntime(r)
		if req.Version != "" && req.Version != r.lock.Version {
			// relay 读到的锁定版本与本机不同（通常是 daemon 刚升级）：不按帧里的版本下载，
			// 如实回 lock_mismatch，让 relay 重新读一次。
			r.rejectInstall(req.RequestID, wire.AgentInstallReasonLockMismatch)
			l.publishManagedInstallState()
			return
		}
		l.log.Info("请求安装智能体", zap.String("agent", req.Agent), zap.String("request", req.RequestID), zap.String("version", r.lock.Version))
		if err := r.install(ctx, req.RequestID, "user", req.Retry); err != nil {
			l.log.Warn("智能体安装没成功", zap.String("agent", req.Agent), zap.String("request", req.RequestID),
				zap.String("reason", vendorInstallReasonOrEmpty(err)), zap.Error(err))
		}
		l.publishManagedInstallState()
		l.rescanAgents()
		return
	}
	m := dshManaged()
	if m == nil || m.runtime == nil {
		l.log.Error("拒绝安装：锁定文件不可用", zap.String("request", req.RequestID))
		return
	}
	l.bindDSHResult(m.runtime)
	m.setOnChange(l.publishManagedInstallState)
	if req.Version != "" && req.Version != m.lock.Version {
		m.runtime.rejectInstall(req.RequestID, wire.AgentInstallReasonLockMismatch)
		return
	}
	l.log.Info("请求安装智能体", zap.String("agent", req.Agent), zap.String("request", req.RequestID), zap.String("version", m.lock.Version))
	if err := m.runtime.install(ctx, req.RequestID, "user", req.Retry); err != nil {
		l.log.Warn("智能体安装没成功", zap.String("agent", req.Agent), zap.String("request", req.RequestID),
			zap.String("reason", dshInstallReasonOf(err)), zap.Error(err))
	}
	if state, _ := m.State(); state == wire.AgentInstalling {
		return // 另一份请求还在装，由它收尾
	}
	l.rescanAgents()
}

// afterBackgroundInstall 在安装完成后重探本机智能体。
func (l *RelayLink) afterBackgroundInstall() {
	l.rescanAgents()
}

// publishManagedInstallState 把自管安装的进度补进已缓存的能力集并上报。只改这一家的安装字段，
// 不重跑探测——安装中途要的是立刻让界面转圈，不是等所有家探完。整份替换，不就地改元素。
func (l *RelayLink) publishManagedInstallState() {
	if containerImageAgents.Load() {
		return
	}
	l.runtimeKeys.resetLocal()
	l.mu.Lock()
	next := make([]wire.AgentInfo, len(l.agents))
	copy(next, l.agents)
	changed := false
	for i := range next {
		vendor := wire.VendorOf(next[i].Vendor)
		lock, ok := agents.Lookup(vendor)
		if !ok {
			continue
		}
		if _, ok := lock.PlatformArtifact(runtimePlatform(runtime.GOOS, runtime.GOARCH)); !ok {
			continue
		}
		next[i].SelfInstall = true
		next[i].InstallVersion = lock.Version
		if isSelfRuntime(vendor) {
			if !agentRows[vendor].self.installState(&next[i]) {
				continue
			}
		} else if r := agentRuntimeFor(vendor); r != nil {
			r.apply(&next[i])
			next[i].InstallSource = vendorInstallSourceAfterChange(r, next[i].InstallSource)
		}
		changed = true
	}
	if changed {
		l.agents = next
	}
	l.mu.Unlock()
	if !changed {
		return
	}
	f, err := wire.NewFrame(wire.TypeAgentsUpdated, l.reportedCustomAgents(next))
	if err != nil {
		l.log.Warn("构 agents-updated 帧失败", zap.Error(err))
		return
	}
	l.emit(f)
}

// applyManagedInstallState 把安装表里这一家的静态事实与当前进度写进一条探测结果。
//
// 安装表里的每一家都报 SelfInstall=true（界面给「安装」，不给安装命令），即使此刻用的是
// 用户自己装的那份（InstallState=absent）——那正是「改用云鸢维护的版本」这个入口的判据。
func applyManagedInstallState(info *wire.AgentInfo) {
	if containerImageAgents.Load() {
		return
	}
	vendor := wire.VendorOf(info.Vendor)
	lock, ok := agents.Lookup(vendor)
	if !ok {
		return // 不在安装表里：这家没有云鸢安装入口
	}
	if _, ok := lock.PlatformArtifact(runtimePlatform(runtime.GOOS, runtime.GOARCH)); !ok {
		return // 本平台没有条目：给按钮就是给了个点了必失败的入口
	}
	info.SelfInstall = true
	info.InstallVersion = lock.Version
	if isSelfRuntime(vendor) {
		agentRows[vendor].self.installState(info)
		return
	}
	if r := agentRuntimeFor(vendor); r != nil {
		r.apply(info)
	}
}

// vendorInstallSourceAfterChange 是安装中途（不重跑 PATH 探测）对来源的更新：受管那份可用就是 managed；
// 原来报的是 self 就仍是 self（用户自己装的那份没被动过）；原来是 managed 而现在不可用，就先不报，
// 等装完那次整机重探给出准确结论。
func vendorInstallSourceAfterChange(r *agentVendorRuntime, previous string) string {
	if r.managedUsable() {
		return wire.AgentInstallSourceManaged
	}
	if previous == wire.AgentInstallSourceSelf {
		return previous
	}
	return ""
}
