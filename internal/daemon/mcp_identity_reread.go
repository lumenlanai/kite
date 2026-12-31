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

// rereadRegistered 让登记前的回答失效并重读；读到的工具面变了会发 list_changed。
func (s *mcpServer) rereadRegistered(sessionID string) {
	if s.identities.lookup(sessionID) == nil {
		return
	}
	s.catalogMu.Lock()
	if facts, ok := s.relayIdentities[sessionID]; ok {
		facts.at = time.Time{}
		s.relayIdentities[sessionID] = facts
	}
	s.catalogMu.Unlock()
	s.prefetchRemoteCatalog(sessionID)
}

// identityReadFailed 记一条读取失败（只记返回码与第几次，不记内容）并安排重读。
func (s *mcpServer) identityReadFailed(sessionID string, gen uint64, r wire.ActionToolResponse, err error) {
	ident := s.identities.lookup(sessionID)
	if ident == nil {
		return
	}
	s.log.Info("MCP session identity read failed", zap.String("session", sessionID),
		zap.String("status", r.Status), zap.String("errorCode", r.ErrorCode), zap.NamedError("transport", err),
		zap.Int32("attempt", ident.identityFailures.Add(1)))
	s.retryRelayIdentity(ident, gen)
}

// retryRelayIdentity 按退避档位重读身份。同一份凭据在一条连接上只有一路；读到回答、凭据作废、
// relay 连接换代或档位用完即停。
func (s *mcpServer) retryRelayIdentity(ident *mcpIdentity, gen uint64) {
	sessionID := ident.sessionID
	state := s.mcpServices
	state.mu.Lock()
	defer state.mu.Unlock()
	disconnected, delays := state.retryPlanLocked()
	if state.identityRetrying[ident] == disconnected {
		return
	}
	if state.identityRetrying == nil {
		state.identityRetrying = make(map[*mcpIdentity]<-chan struct{})
	}
	state.identityRetrying[ident] = disconnected
	failedAt := time.Now()
	go func() {
		defer func() {
			state.mu.Lock()
			if state.identityRetrying[ident] == disconnected {
				delete(state.identityRetrying, ident)
			}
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
			if s.identities.lookup(sessionID) != ident || s.catalogGeneration() != gen {
				return
			}
			if facts, ok := s.cachedRelayIdentity(sessionID); ok && facts.at.After(failedAt) {
				return
			}
			s.catalogMu.Lock()
			done := s.startReadLocked(catalogReadKey{sessionID: sessionID, kind: "identity", gen: gen}, sessionID, func(ctx context.Context) {
				s.fetchRelayIdentity(ctx, sessionID, gen)
			})
			s.catalogMu.Unlock()
			<-done
		}
	}()
}
