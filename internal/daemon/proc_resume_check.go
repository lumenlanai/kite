package daemon

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 「继续」的现查：打开一条历史对话时 relay 现问一次那台电脑「还能不能接上」。
// 结果不缓存——原生记录、工作目录、本机会话记录任一项都可能在对话结束后消失。
//
// 现查与续接执行共用同一组判断：这里说是、reopen 时才接得上；这里说不是，按钮就不出现。

// CheckResumable 现算一段已结束的对话现在还能不能接上。available=false 时 reason 是码（不是文案）。
func (p *ProcSupervisor) CheckResumable(sessionID string) (bool, string) {
	if p == nil || p.state == nil || sessionID == "" {
		return false, wire.ContinueReasonNoRecord
	}
	p.mu.Lock()
	_, active := p.sessions[sessionID]
	p.mu.Unlock()
	if active {
		return false, wire.ContinueReasonNoRecord
	}
	if session, found, err := p.dshResumeState(sessionID); err != nil {
		return false, wire.ContinueReasonNativeMissing
	} else if found {
		if !acpStateResumable(session) {
			return false, wire.ContinueReasonUnsupported
		}
		// The resumable list (retention window, most recent records) is the one fact that the
		// cleanup keeps by: outside it the state may be deleted, so it is not offered.
		if !slices.Contains(p.acpResumableIDs(), sessionID) {
			return false, wire.ContinueReasonNoRecord
		}
		if info, err := os.Stat(session.Workspace); err != nil || !info.IsDir() {
			return false, wire.ContinueReasonWorkspaceMissing
		}
		return true, ""
	}
	r, ok := p.state.get(sessionID)
	if !ok || !r.Ended {
		// 没有本机记录，或这段对话其实还在跑：两种都不是「已结束且能接上」。
		return false, wire.ContinueReasonNoRecord
	}
	spec := ttySpecFor(r.Vendor)
	if !spec.canResume() {
		return false, wire.ContinueReasonUnsupported
	}
	if carrierFor(r.Vendor) == carrierACP {
		return false, wire.ContinueReasonNativeMissing
	}
	if strings.TrimSpace(r.Workspace) != "" {
		if st, err := os.Stat(r.Workspace); err != nil || !st.IsDir() {
			return false, wire.ContinueReasonWorkspaceMissing
		}
	}
	if strings.TrimSpace(r.ResumeKey) == "" {
		return false, wire.ContinueReasonNativeMissing
	}
	if carrierFor(r.Vendor) == carrierClaudeTx {
		path, err := locateClaudeTranscript(r.Workspace, r.ResumeKey)
		if err != nil {
			return false, wire.ContinueReasonNativeMissing
		}
		st, err := os.Stat(path)
		if err != nil || st.IsDir() || st.Size() == 0 {
			return false, wire.ContinueReasonNativeMissing
		}
	}
	switch spec.resumeKeyScan {
	case scanCodexRollout:
		if _, err := locateCodexRollout(r.ResumeKey); err != nil {
			return false, wire.ContinueReasonNativeMissing
		}
	case scanOpenCode:
		if !p.opencodeSessionExists(wire.VendorOf(r.Vendor), r.Workspace, r.ResumeKey) {
			return false, wire.ContinueReasonNativeMissing
		}
	}
	return true, ""
}

// opencodeSessionExists 核对 workspace 下的 opencode 会话列表里还有这个 id（8 秒预算沿用回扫）。
// 拿不到列表（未装 / 旧版 / 超时）按「不在」处理——按钮不出现好过点了接不上。
func (p *ProcSupervisor) opencodeSessionExists(vendor, workspace, id string) bool {
	if p.cfg == nil || workspace == "" || id == "" {
		return false
	}
	bin := strings.TrimSpace(p.cfg.AgentSpecFor(vendor).Bin)
	if bin == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), opencodeSessionListTimeout)
	defer cancel()
	out, err := runOpencodeCmd(bin)(ctx, workspace, "session", "list", "--format", "json", "-n", "200")
	if err != nil {
		return false
	}
	var list []opencodeSession
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &list) != nil {
		return false
	}
	for _, s := range list {
		if s.ID == id {
			return true
		}
	}
	return false
}

// CheckResumableAndReply 是 relay 的 session.resume.check 帧入口：现查一次并把结果回给 relay。
func (p *ProcSupervisor) CheckResumableAndReply(cmd wire.SessionResumeCheck) {
	available, reason := p.CheckResumable(cmd.SessionID)
	if p.emit == nil {
		return
	}
	f, err := wire.NewFrame(wire.TypeSessionResumeCheckResult, wire.SessionResumeCheckResult{
		SessionID: cmd.SessionID,
		RequestID: cmd.RequestID,
		Available: available,
		Reason:    reason,
	})
	if err == nil {
		p.emit(f)
	}
}
