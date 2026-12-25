package daemon

import (
	"slices"

	"github.com/lumenlanai/kite/wire"
)

// observeClaudePermission 把 Claude Code 记录里的权限档换成启动时用的叫法再记下。逐条确认在它的记录里
// 写作 default：没指定档启动的对话照记 default，指定过档的记 manual。
//
// 两个来源：对话记录（hookAtMs=0）与一轮结束钩子（hookAtMs 为钩子触发时刻）。记录读到即生效；
// 钩子值只在它触发之后没有读到过别的权限档时生效。
func (p *ProcSupervisor) observeClaudePermission(sessionID, native string, hookAtMs int64) {
	p.mu.Lock()
	launched := p.sessMeta[sessionID].permissionMode
	p.mu.Unlock()
	if native == "default" {
		if launched != "" && launched != "default" {
			native = "manual"
		}
		p.observePermission(sessionID, native, true, hookAtMs)
		return
	}
	if !slices.Contains(wire.PermissionModeVocabulary("claude-code"), native) {
		if hookAtMs != 0 {
			return // 钩子里没带或认不出：保留已读到的值
		}
		p.observePermission(sessionID, "", false, hookAtMs)
		return
	}
	p.observePermission(sessionID, native, true, hookAtMs)
}

// observeClaudeStopPermission 在一轮结束时从钩子读回权限档：在确认框里换的档要到下一条输入
// 才写进对话记录。
func (p *ProcSupervisor) observeClaudeStopPermission(sess *ptySession, vendor string, record tuiCompletionRecord) {
	if sess != nil && carrierExact(sess.convVendor) == carrierClaudeTx && carrierFor(vendor) == carrierClaudeTx && record.ObservedAtMs > 0 {
		p.observeClaudePermission(sess.sessionID, record.PermissionMode, record.ObservedAtMs)
	}
}
