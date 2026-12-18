package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type cachedConversationTools struct {
	tools    []mcpTool
	rev      string
	expires  time.Time
	attached bool
}

type conversationToolState struct {
	mu           sync.Mutex
	version      uint64
	cache        map[string]cachedConversationTools
	gens         map[string]uint64
	retrying     map[string]bool
	retryDelays  []time.Duration
	disconnected chan struct{}
}

func (s *conversationToolState) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disconnected != nil {
		close(s.disconnected)
		s.disconnected = nil
	}
	s.version++
	clear(s.retrying)
	for id, entry := range s.cache {
		entry.expires = time.Time{}
		s.cache[id] = entry
	}
}

func (s *conversationToolState) dropLocked(changes *atomic.Uint64) {
	s.version++
	clear(s.cache)
	clear(s.retrying)
	changes.Add(1)
}

func (s *conversationToolState) releaseSession(id string, changes *atomic.Uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gens == nil {
		s.gens = make(map[string]uint64)
	}
	delete(s.cache, id)
	s.gens[id]++
	delete(s.retrying, id)
	changes.Add(1)
}

func (l *RelayLink) ConversationToolsOffered() bool { return l.conversationToolsCap.Load() }

func (s *mcpServer) conversationToolsOffered() bool {
	offer, ok := s.del.(interface{ ConversationToolsOffered() bool })
	return ok && offer.ConversationToolsOffered()
}

func (s *mcpServer) conversationToolForCall(ctx context.Context, name string) (found, listUnavailable bool) {
	id := mcpSessionIDFrom(ctx)
	if id == "" || !s.conversationToolsOffered() || mcpToolProfileFrom(ctx) != "" {
		return false, false
	}
	state := s.conversationTools
	state.mu.Lock()
	entry, version, gen := state.cache[id], state.version, state.gens[id]
	state.mu.Unlock()
	if !time.Now().Before(entry.expires) {
		// 本地工具已在调用入口处理，tools/list 则按本地可见的工具名去重。
		catalog, ok := s.fetchConversationTools(ctx, id, nil)
		if !ok {
			return false, true
		}
		changed, saved := s.cacheConversationTools(id, version, gen, catalog)
		if !saved {
			return false, true
		}
		if changed {
			s.mcpServices.emit(id)
		}
		entry = catalog
	}
	return slices.ContainsFunc(entry.tools, func(tool mcpTool) bool {
		return tool.Name == name
	}), false
}

func (s *mcpServer) conversationToolsFor(ctx context.Context, localNames map[string]bool) []mcpTool {
	snapshot, ok := ctx.Value(visibleCatalogKey{}).(visibleCatalog)
	if !ok {
		snapshot.conversation = s.visibleConversationTools(ctx)
	}
	return s.withoutLocalTools(mcpSessionIDFrom(ctx), slices.Clone(snapshot.conversation), localNames)
}

func (s *mcpServer) visibleConversationTools(ctx context.Context) []mcpTool {
	id := mcpSessionIDFrom(ctx)
	if id == "" || mcpToolProfileFrom(ctx) != "" {
		return nil
	}
	state := s.conversationTools
	state.mu.Lock()
	defer state.mu.Unlock()
	if !s.conversationToolsOffered() {
		return nil
	}
	entry, found := state.cache[id]
	if found && !entry.attached {
		entry.attached = true
		state.cache[id] = entry
	}
	return entry.tools
}

func (s *mcpServer) withoutLocalTools(id string, tools []mcpTool, localNames map[string]bool) []mcpTool {
	return slices.DeleteFunc(tools, func(tool mcpTool) bool {
		if localNames[tool.Name] {
			s.log.Warn("conversation tool matches a local tool", zap.String("tool", tool.Name), zap.String("sessionId", id))
			return true
		}
		return false
	})
}

func (s *mcpServer) fetchConversationTools(ctx context.Context, id string, localNames map[string]bool) (cachedConversationTools, bool) {
	ctx, cancel := context.WithTimeout(ctx, remoteCatalogReadTimeout)
	defer cancel()
	response, err := s.del.ActionCall(ctx, id, wire.MethodConversationToolsList, nil)
	var catalog wire.ConversationTools
	if err != nil || response.Status != wire.ActionToolStatusOK || json.Unmarshal(response.Data, &catalog) != nil || catalog.Rev == "" {
		return cachedConversationTools{}, false
	}
	tools := make([]mcpTool, 0, len(catalog.Tools))
	for _, raw := range catalog.Tools {
		var tool mcpTool
		if json.Unmarshal(raw, &tool) != nil || tool.Name == "" {
			return cachedConversationTools{}, false
		}
		tools = append(tools, tool)
	}
	return cachedConversationTools{tools: s.withoutLocalTools(id, tools, localNames), rev: catalog.Rev}, true
}

func (s *mcpServer) cacheConversationTools(id string, version, gen uint64, catalog cachedConversationTools) (changed, saved bool) {
	state := s.conversationTools
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.version != version || state.gens[id] != gen || !s.conversationToolsOffered() {
		return false, false
	}
	previous := state.cache[id]
	changed = previous.rev != catalog.rev
	catalog.attached = previous.attached
	now := time.Now()
	if state.cache == nil {
		state.cache = make(map[string]cachedConversationTools)
	}
	for sid, entry := range state.cache {
		if sid != id && !entry.attached && !now.Before(entry.expires) {
			delete(state.cache, sid)
			s.mcpServices.changes.Add(1)
		}
	}
	catalog.expires = now.Add(time.Minute)
	state.cache[id] = catalog
	if changed {
		s.mcpServices.changes.Add(1)
	}
	return changed, true
}

func (s *mcpServer) retryConversationTools(id string, version, gen uint64, localNames map[string]bool) {
	state := s.conversationTools
	state.mu.Lock()
	if state.version != version || state.gens[id] != gen || !s.conversationToolsOffered() || state.retrying[id] || time.Now().Before(state.cache[id].expires) {
		state.mu.Unlock()
		return
	}
	if state.retrying == nil {
		state.retrying = make(map[string]bool)
	}
	state.retrying[id] = true
	if state.disconnected == nil {
		state.disconnected = make(chan struct{})
	}
	disconnected := state.disconnected
	delays := state.retryDelays
	if delays == nil {
		delays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}
	}
	state.mu.Unlock()

	go func() {
		defer func() {
			state.mu.Lock()
			defer state.mu.Unlock()
			if state.version == version && state.gens[id] == gen {
				delete(state.retrying, id)
			}
		}()
		for _, delay := range delays {
			timer := time.NewTimer(delay)
			select {
			case <-disconnected:
				timer.Stop()
				return
			case <-timer.C:
			}
			state.mu.Lock()
			done := state.version != version || state.gens[id] != gen || time.Now().Before(state.cache[id].expires)
			state.mu.Unlock()
			if done {
				return
			}
			if catalog, ok := s.fetchConversationTools(context.Background(), id, localNames); ok {
				if changed, saved := s.cacheConversationTools(id, version, gen, catalog); saved {
					if changed {
						s.mcpServices.emit(id)
					}
					return
				}
			}
		}
	}()
}
