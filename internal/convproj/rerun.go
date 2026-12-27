package convproj

import "github.com/lumenlanai/kite/wire"

// LastFailedCommand 取刚结束的那一轮里最后一个动作：它是一条没有执行就失败的命令时返回编号与命令原文。
// 有一轮正开着、最后一个动作不是命令、命令成功了或执行过（带退出码），都返回空。
func (p *Projection) LastFailedCommand() (actionID, command string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.turnOpen || p.processExited || p.degraded != nil {
		return "", ""
	}
	for i := len(p.st.order) - 1; i >= 0; i-- {
		it := p.st.order[i]
		if it.Kind == wire.ConvKindTurn {
			return "", ""
		}
		if it.Kind != wire.ConvKindAction {
			continue
		}
		if it.Turn != p.turnID || it.State != wire.ConvActionFailed || it.Tool != "Bash" || it.Summary == nil || it.Result == nil || it.Result.ExitCode != nil {
			return "", ""
		}
		return it.ID, it.Summary.Command
	}
	return "", ""
}

// RetractWaiting 整张撤掉一张开着的等待卡：它问的事自己过去了，没有结论可记。
func (p *Projection) RetractWaiting(menuID string) {
	p.mu.Lock()
	p.retractWaitingLocked(p.waitingID(menuID))
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

func (p *Projection) retractWaitingLocked(id string) {
	cur := p.st.get(id)
	if cur == nil || cur.State != wire.ConvWaitOpen {
		return
	}
	if cur.ActionID != "" {
		p.clearAwaitingLocked(cur.ActionID)
	}
	p.retractItem(id)
}

// retractRerunsLocked 进程没了：轮次之外开着的确认卡不会再有人答。
func (p *Projection) retractRerunsLocked() {
	for id := range p.openWaits {
		if cur := p.st.get(id); cur != nil && cur.WaitQueued && cur.WaitKind == wire.ConvWaitApproval {
			p.retractWaitingLocked(id)
		}
	}
}
