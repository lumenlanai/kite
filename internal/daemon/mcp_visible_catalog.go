package daemon

import (
	"context"
	"time"
)

type visibleCatalogKey struct{}

// visibleCatalog is what one tools/list sees: the services catalog and the conversation
// tools are each taken once, and listing and deduplication all use this same copy.
type visibleCatalog struct {
	services        mcpCachedServices
	servicesLoaded  bool
	servicesOffered bool
	conversation    []mcpTool
	changes         uint64
}

func (s *mcpServer) withVisibleCatalog(ctx context.Context) context.Context {
	snapshot := visibleCatalog{changes: s.mcpServices.changes.Load(), servicesOffered: s.mcpServicesOffered()}
	snapshot.services, snapshot.servicesLoaded = s.visibleServices(ctx)
	snapshot.conversation = s.visibleConversationTools(ctx)
	return context.WithValue(ctx, visibleCatalogKey{}, snapshot)
}

// hubToolsChanges is the change count a memoized hub tool surface is keyed by. A catalog
// that changed after this listing took its snapshot is not memoized.
func (s *mcpServer) hubToolsChanges(ctx context.Context) (uint64, bool) {
	changes := s.mcpServices.changes.Load()
	if snapshot, ok := ctx.Value(visibleCatalogKey{}).(visibleCatalog); ok && changes != snapshot.changes {
		return 0, false
	}
	return changes, true
}

// dropHubTools forgets the memoized hub tool surface of one session, or of all when id is empty.
func (s *mcpServer) dropHubTools(id string) {
	s.hubToolsMu.Lock()
	defer s.hubToolsMu.Unlock()
	if id == "" {
		clear(s.hubTools)
	} else {
		delete(s.hubTools, id)
	}
}

// releaseSessionCatalogs runs after a session's last MCP connection went away and its
// services entry was dropped. Each lock is taken on its own: the conversation tools are
// dropped only if no connection registered in between.
func (s *mcpServer) releaseSessionCatalogs(id string, relGen uint64) {
	s.dropHubTools(id)
	state := s.mcpServices
	state.mu.Lock()
	released := len(state.emitters[id]) == 0 && state.gens[id] == relGen
	state.mu.Unlock()
	if released {
		s.conversationTools.releaseSession(id, &state.changes)
	}
}

// staleCatalogKeys names the catalog reads a session needs: an entry that is missing or
// due for a refresh, and not already retrying. The keys carry the connection and entry
// generations the read must still match when it writes back.
func (s *mcpServer) staleCatalogKeys(sessionID, profile string, now time.Time) (services, conversation catalogReadKey) {
	if sessionID != "" && s.mcpServicesOffered() {
		state := s.mcpServices
		state.mu.Lock()
		if !state.retrying[sessionID] && !now.Before(state.cache[sessionID].expires) {
			services = catalogReadKey{sessionID: sessionID, kind: "services", gen: state.version, entryGen: state.gens[sessionID]}
		}
		state.mu.Unlock()
	}
	if sessionID != "" && profile == "" && s.conversationToolsOffered() {
		state := s.conversationTools
		state.mu.Lock()
		if !state.retrying[sessionID] && !now.Before(state.cache[sessionID].expires) {
			conversation = catalogReadKey{sessionID: sessionID, kind: "conversation", gen: state.version, entryGen: state.gens[sessionID]}
		}
		state.mu.Unlock()
	}
	return services, conversation
}

// servicesRead refreshes the services catalog and retries a failed read.
func (s *mcpServer) servicesRead(sessionID string, version, gen uint64) func(context.Context) {
	return func(ctx context.Context) {
		state := s.mcpServices
		state.mu.Lock()
		stale := state.version != version || state.gens[sessionID] != gen ||
			state.retrying[sessionID] || time.Now().Before(state.cache[sessionID].expires)
		state.mu.Unlock()
		if stale {
			return
		}
		if _, changed, ok := s.fetchMCPServices(ctx, sessionID, version, gen); !ok {
			s.retryMCPServices(sessionID, version, gen)
		} else if changed {
			s.mcpServices.emit(sessionID)
		}
	}
}

// conversationRead refreshes the conversation tools and retries a failed read. Only a
// catalog that differs from the one already listed is announced.
func (s *mcpServer) conversationRead(sessionID string, version, gen uint64) func(context.Context) {
	return func(ctx context.Context) {
		state := s.conversationTools
		state.mu.Lock()
		stale := state.version != version || state.gens[sessionID] != gen ||
			state.retrying[sessionID] || time.Now().Before(state.cache[sessionID].expires)
		state.mu.Unlock()
		if stale {
			return
		}
		if catalog, ok := s.fetchConversationTools(ctx, sessionID, nil); ok {
			if changed, saved := s.cacheConversationTools(sessionID, version, gen, catalog); saved && changed {
				s.mcpServices.emit(sessionID)
			}
			return
		}
		s.retryConversationTools(sessionID, version, gen, nil)
	}
}
