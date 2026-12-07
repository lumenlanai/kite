package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// resolveTargetAlias 把一个已被合并掉的旧电脑编号换成合并目的地的编号。只查一跳、同一账号；
// 没命中（包括库暂时不可用）就原样返回，让后面各道校验照常回 not found，不会因此放宽任何东西。
// 必须放在一切目标校验之前，包括默认工作目录。
func (a *App) resolveTargetAlias(owner, ref string) (resolved string, routed bool) {
	if owner == "" || ref == "" || a.machineIdentityDB() == nil {
		return ref, false
	}
	if _, live := a.registry.Get(ref); live {
		return ref, false // 注册表里还在的编号不可能是已删除的旧编号
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := a.resolveMachineRef(ctx, owner, ref)
	if err != nil || res.Status != "routed" {
		return ref, false
	}
	return res.ID, true
}

// resolveTargetAliasFor 同上，账号取发起这台电脑的连接身份（不信帧里的自报）。
func (a *App) resolveTargetAliasFor(originMachine, ref string) (string, bool) {
	owner, _, err := lookupMachineOwner(a.authn, originMachine)
	if err != nil {
		return ref, false
	}
	return a.resolveTargetAlias(owner, ref)
}

// remoteOriginStillValid 在派发前最终复核时（已持发起方与目标的机器 stripe）确认发起方仍然有效：
// 密钥保管应用端发起的看凭据没有吊销、仍能碰这台目标；电脑发起的看连接还是当初那一条、会话仍属于它、两机仍同账号。
// 任何一项变了都不入队，也不借别名把发起方改写成别的电脑。
func (a *App) remoteOriginStillValid(w remoteWriteReq, originConn *wsConn) bool {
	if w.external != nil {
		if w.externalContext.Err() != nil {
			return false
		}
		current := *w.external
		// Hub credentials are request-local; stored credentials still require fresh revocation/expiry checks.
		if current.Source != "lumenlanmcp" {
			var err error
			current, err = a.agentAuth.changeCredential(w.externalContext, current.ID, current.Owner, false, func(c *agentCredential) error { return nil })
			if err != nil || current.Revoked || !a.agentAuth.now().Before(current.ExpiresAt) {
				return false
			}
		}
		return agentToolAllowed(current, w.externalToolName()) && a.agentMachineAllowed(current, w.target)
	}
	current, ok := a.hub.DaemonConn(w.originMachine)
	if !ok || current != originConn {
		return false
	}
	sessionAllowed := a.remoteSessionAllowed(w.originMachine, w.sessionID)
	if w.action == wire.RemoteActionFilePut || w.action == wire.RemoteActionFileRead {
		sessionAllowed = a.remoteFileSessionAllowed(w.originMachine, w.sessionID)
	}
	if !sessionAllowed {
		return false
	}
	_, match, err := a.sameOwner(w.originMachine, w.target)
	return err == nil && match
}

// machineRefIs 报告 ref 是不是就是 machine，或者是已被合并到 machine 的旧编号（一跳、同一账号）。
func (a *App) machineRefIs(owner, ref, machine string) bool {
	if ref == machine {
		return true
	}
	resolved, routed := a.resolveTargetAlias(owner, ref)
	return routed && resolved == machine
}
