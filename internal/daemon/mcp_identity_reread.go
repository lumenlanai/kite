package daemon

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 身份要等 relay 登记好对话才问得到，而起会话前的那次预取早于登记。两条补救：relay 确认登记后立即
// 再问一次；问失败了沿用服务目录读失败的重试办法。

// registered 在 relay 确认登记了这条会话之后调用。
func (r *mcpIdentityRegistry) registered(sessionID string) {
	if r != nil && r.onRegistered != nil {
		r.onRegistered(sessionID)
	}
}

// identityRetryKey 区分重试链：换了连接或登记过一次之后，旧链不挡新链。
type identityRetryKey struct {
	ident      *mcpIdentity
	gen, epoch uint64
}

func (ident *mcpIdentity) registrationEpoch() uint64 {
	if ident == nil {
		return 0
	}
	return ident.registrations.Load()
}

// identityReadKey 带上登记次数：登记后的读取不并进登记前还没结束的那一次。
func identityReadKey(sessionID string, gen uint64, identity *mcpIdentity) catalogReadKey {
	return catalogReadKey{sessionID: sessionID, kind: "identity", gen: gen, entryGen: identity.registrationEpoch(), identity: identity}
}

// storeRelayIdentity 记下一次回答。读取发出后会话换了凭据、又登记过或换了连接（current=false）的，回答作废。
func (s *mcpServer) storeRelayIdentity(sessionID string, epoch uint64, facts relayIdentity) (prev relayIdentity, had, current bool) {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	if s.catalogGeneration() != facts.gen || s.identities.lookup(sessionID) != facts.identity || facts.identity.registrationEpoch() != epoch {
		return relayIdentity{}, false, false
	}
	prev, had = s.relayIdentities[sessionID]
	if s.relayIdentities == nil {
		s.relayIdentities = make(map[string]relayIdentity)
	}
	s.relayIdentities[sessionID] = facts
	return prev, had, true
}

// rereadRegistered 让登记前的回答失效并重读；读到的工具面变了会发 list_changed。
func (s *mcpServer) rereadRegistered(sessionID string) {
	ident := s.identities.lookup(sessionID)
	if ident == nil {
		return
	}
	s.catalogMu.Lock()
	ident.registrations.Add(1)
	if facts, ok := s.relayIdentities[sessionID]; ok {
		facts.at = time.Time{}
		s.relayIdentities[sessionID] = facts
	}
	s.catalogMu.Unlock()
	s.prefetchRemoteCatalog(sessionID)
}

// identityReadFailed 记一条读取失败（只记返回码与第几次，不记内容）并安排重读。
func (s *mcpServer) identityReadFailed(ident *mcpIdentity, gen, epoch uint64, r wire.ActionToolResponse, err error) {
	if ident == nil || s.identities.lookup(ident.sessionID) != ident {
		return
	}
	sessionID := ident.sessionID
	s.log.Info("MCP session identity read failed", zap.String("session", sessionID),
		zap.String("status", r.Status), zap.String("errorCode", r.ErrorCode), zap.NamedError("transport", err),
		zap.Int32("attempt", ident.identityFailures.Add(1)))
	s.retryRelayIdentity(identityRetryKey{ident: ident, gen: gen, epoch: epoch})
}

// retryRelayIdentity 按退避档位重读身份。同一个键只有一路；读到回答、凭据作废、连接换代、
// 会话重新登记或档位用完即停。过期的失败不起重试。
func (s *mcpServer) retryRelayIdentity(key identityRetryKey) {
	ident, sessionID := key.ident, key.ident.sessionID
	// catalogGeneration 取链路锁，断线路径持着它来取 state.mu：必须在锁外问。
	stale := func() bool {
		return s.catalogGeneration() != key.gen || ident.registrationEpoch() != key.epoch
	}
	if stale() {
		return
	}
	state := s.mcpServices
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.identityRetrying[key] {
		return
	}
	if state.identityRetrying == nil {
		state.identityRetrying = make(map[identityRetryKey]bool)
	}
	state.identityRetrying[key] = true
	disconnected, delays := state.retryPlanLocked()
	failedAt := time.Now()
	answered := func() bool {
		facts, ok := s.cachedRelayIdentity(sessionID)
		return ok && facts.at.After(failedAt)
	}
	go func() {
		defer func() {
			state.mu.Lock()
			delete(state.identityRetrying, key)
			state.mu.Unlock()
		}()
		for _, delay := range delays {
			timer := time.NewTimer(delay)
			select {
			case <-disconnected:
				timer.Stop()
				return
			case <-timer.C:
			}
			if s.identities.lookup(sessionID) != ident || stale() || answered() {
				return
			}
			readKey := identityReadKey(sessionID, key.gen, ident)
			s.catalogMu.Lock()
			done := s.startReadLocked(readKey, sessionID, func(ctx context.Context) {
				s.fetchRelayIdentity(ctx, sessionID, key.gen, ident)
			})
			s.catalogMu.Unlock()
			<-done
			if answered() {
				return
			}
		}
	}()
}
