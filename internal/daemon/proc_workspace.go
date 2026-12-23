package daemon

import "strings"

// firstLine 取多行输出的首行并裁空白（--version 常只一行，防意外多行污染）。
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// sessionWorkspace 返回存活会话的工作目录（已规范化）；没有这个会话返回 false。
func (p *ProcSupervisor) sessionWorkspace(sessionID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	meta, ok := p.sessMeta[sessionID]
	if !ok || meta.workspace == "" {
		return "", false
	}
	return meta.workspace, true
}
