package daemon

import (
	"slices"

	"github.com/lumenlanai/kite/wire"
)

// observeClaudePermission 把 Claude Code 记录里的权限档换成启动时用的叫法再记下。逐条确认在它的记录里
// 写作 default：没指定档启动的对话照记 default，指定过档的记 manual。
func (p *ProcSupervisor) observeClaudePermission(sessionID, native string) {
	p.mu.Lock()
	launched := p.sessMeta[sessionID].permissionMode
	p.mu.Unlock()
	if native == "default" {
		if launched != "" && launched != "default" {
			native = "manual"
		}
		p.observePermission(sessionID, native, true)
		return
	}
	if !slices.Contains(wire.PermissionModeVocabulary("claude-code"), native) {
		p.observePermission(sessionID, "", false)
		return
	}
	p.observePermission(sessionID, native, true)
}
