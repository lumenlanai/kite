package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type cachedConversationTools struct {
	tools   []mcpTool
	rev     string
	expires time.Time
}

type conversationToolState struct {
	mu           sync.Mutex
	version      uint64
	cache        map[string]cachedConversationTools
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
	clear(s.cache)
	clear(s.retrying)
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
	entry, version := state.cache[id], state.version
	state.mu.Unlock()
	if !time.Now().Before(entry.expires) {
		// 本地工具已在调用入口处理，tools/list 则按本地可见的工具名去重。
		catalog, ok := s.fetchConversationTools(ctx, id, nil)
		if !ok {
			return false, true
		}
		changed, saved := s.cacheConversationTools(id, version, catalog)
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
	id := mcpSessionIDFrom(ctx)
	if id == "" || !s.conversationToolsOffered() || mcpToolProfileFrom(ctx) != "" ||
		s.actionRoleForSession(ctx) == wire.ActionRoleWorker {
		return nil
	}
	state := s.conversationTools
	state.mu.Lock()
	entry, version := state.cache[id], state.version
	if time.Now().Before(entry.expires) {
		entry.tools = s.withoutLocalTools(id, slices.Clone(entry.tools), localNames)
		state.cache[id] = entry
		state.mu.Unlock()
		return entry.tools
	}
	state.mu.Unlock()

	if catalog, ok := s.fetchConversationTools(ctx, id, localNames); ok {
		if _, saved := s.cacheConversationTools(id, version, catalog); saved {
			return catalog.tools
		}
		return nil
	}
	s.retryConversationTools(id, version, localNames)
	return nil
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
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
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

func (s *mcpServer) cacheConversationTools(id string, version uint64, catalog cachedConversationTools) (changed, saved bool) {
	state := s.conversationTools
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.version != version || !s.conversationToolsOffered() {
		return false, false
	}
	changed = state.cache[id].rev != catalog.rev
	now := time.Now()
	if state.cache == nil {
		state.cache = make(map[string]cachedConversationTools)
	}
	for sid, entry := range state.cache {
		if !now.Before(entry.expires) {
			delete(state.cache, sid)
		}
	}
	catalog.expires = now.Add(time.Minute)
	state.cache[id] = catalog
	return changed, true
}

func (s *mcpServer) retryConversationTools(id string, version uint64, localNames map[string]bool) {
	state := s.conversationTools
	state.mu.Lock()
	if state.version != version || state.retrying[id] || time.Now().Before(state.cache[id].expires) {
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
			if state.version == version {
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
			done := state.version != version || time.Now().Before(state.cache[id].expires)
			state.mu.Unlock()
			if done {
				return
			}
			if catalog, ok := s.fetchConversationTools(context.Background(), id, localNames); ok {
				if _, saved := s.cacheConversationTools(id, version, catalog); saved {
					s.mcpServices.emit(id)
					return
				}
			}
		}
	}()
}
