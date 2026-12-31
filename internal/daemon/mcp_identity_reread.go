package daemon

import (
	"context"
	"sync"
	"time"
)

// 身份要等 relay 登记好对话才问得到，而起会话前的那次预取早于登记。两条补救：relay 确认登记后立即
// 再问一次；问失败了按下面的间隔重问，次数有上限。

var defaultIdentityRereadDelays = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

type identityRereadState struct {
	mu      sync.Mutex
	running map[*mcpIdentity]bool
	// delays 为 nil 时用 defaultIdentityRereadDelays。
	delays []time.Duration
}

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

// retryRelayIdentity 在一次身份读取失败后重问。同一份凭据只有一路；读到回答、凭据作废、
// relay 连接换代或次数用完即停。
func (s *mcpServer) retryRelayIdentity(sessionID string, gen uint64) {
	ident := s.identities.lookup(sessionID)
	if ident == nil {
		return
	}
	state := &s.identityRereads
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.running[ident] {
		return
	}
	if state.running == nil {
		state.running = make(map[*mcpIdentity]bool)
	}
	state.running[ident] = true
	delays := state.delays
	if delays == nil {
		delays = defaultIdentityRereadDelays
	}
	failedAt := time.Now()
	go func() {
		for _, delay := range delays {
			time.Sleep(delay) // poll-ok: relay 确认登记（rereadRegistered）是主信号，这里只兜读取失败
			if s.identities.lookup(sessionID) != ident || s.catalogGeneration() != gen {
				break
			}
			if facts, ok := s.cachedRelayIdentity(sessionID); ok && facts.at.After(failedAt) {
				break
			}
			s.catalogMu.Lock()
			done := s.startReadLocked(catalogReadKey{sessionID: sessionID, kind: "identity", gen: gen}, sessionID, func(ctx context.Context) {
				s.fetchRelayIdentity(ctx, sessionID, gen)
			})
			s.catalogMu.Unlock()
			<-done
		}
		state.mu.Lock()
		delete(state.running, ident)
		state.mu.Unlock()
	}()
}
