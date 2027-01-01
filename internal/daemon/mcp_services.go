package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

var mcpServiceToolPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,15}__`)
var mcpAddonToolPattern = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}_[a-z][a-z0-9_]{1,40}$`)

type mcpCachedServices struct {
	list    wire.MCPServicesList
	expires time.Time
	addons  map[string]bool
}

type addonRoute uint8

const (
	addonRouteNotAddon addonRoute = iota
	addonRouteAddon
	addonRouteUnknown
)

func (s *mcpServer) addonRoute(ctx context.Context, name string) addonRoute {
	if !mcpAddonToolPattern.MatchString(name) || len(name) > 48 || s.plugins.localToolOffered(name) {
		return addonRouteNotAddon
	}
	prefix, _, _ := strings.Cut(name, "_")
	switch prefix {
	case "kite", "lumenlan", "mcp", "get", "search", "load", "call":
		return addonRouteNotAddon
	}
	cached, full := s.addonSnapshot(ctx)
	if !full {
		return addonRouteUnknown
	}
	if cached.addons[name] {
		return addonRouteAddon
	}
	return addonRouteNotAddon
}

func (s *mcpServer) addonSnapshot(ctx context.Context) (mcpCachedServices, bool) {
	id := mcpSessionIDFrom(ctx)
	if id == "" || !s.mcpServicesOffered() {
		return mcpCachedServices{}, false
	}
	state := s.mcpServices
	state.mu.Lock()
	cached, found := state.cache[id]
	state.mu.Unlock()
	return cached, found && time.Now().Before(cached.expires) && cached.list.AddonToolsComplete
}

func (s *mcpServer) refreshAddonRoute(ctx context.Context, name string) addonRoute {
	id := mcpSessionIDFrom(ctx)
	if id == "" || !s.mcpServicesOffered() {
		return addonRouteUnknown
	}
	state := s.mcpServices
	state.mu.Lock()
	version, gen := state.version, state.gens[id]
	state.mu.Unlock()
	refetch, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, changed, _ := s.fetchMCPServices(refetch, id, version, gen); changed {
		state.emit(id)
	}
	return s.addonRoute(ctx, name)
}

type mcpServiceEmitter struct {
	mu   sync.Mutex
	emit func()
}

// A session's services catalog is in one of three states: not read yet (no cache
// entry), failed (retrying holds it until a read succeeds or the connection changes), or
// loaded (a cache entry with a revision; its list may be empty). An expired catalog
// stays visible while a refresh is pending.
type mcpServiceState struct {
	// changes 每发一次目录变更（emit）或作废一次缓存就前进，握手记下的工具面据此失效。
	changes       atomic.Uint64
	mu            sync.Mutex
	cache         map[string]mcpCachedServices
	gens          map[string]uint64
	onLastRelease func(string, uint64)
	dropHubTools  func(string)
	retrying      map[string]bool
	retryDelays   []time.Duration
	// identityRetrying marks the identity reads being retried.
	identityRetrying map[identityRetryKey]bool
	emitters         map[string]map[*mcpServiceEmitter]struct{}
	version          uint64
	// disconnected is closed when the connection changes (invalidate): pending retries stop at once.
	disconnected chan struct{}
	// refetch reads the remote catalogs again for every running session: set by the MCP
	// server, run once the relay accepted a connection. Arriving catalogs send list_changed.
	refetch atomic.Pointer[func()]
	// reread reads one session's catalogs again, set by the MCP server: a catalog change is
	// announced once the new catalog is in the cache, so the list that follows has it.
	reread atomic.Pointer[func(sessionID string)]
}

func (s *mcpServiceState) linkReady() {
	if refetch := s.refetch.Load(); refetch != nil {
		go (*refetch)()
	}
}

func (l *RelayLink) MCPServicesOffered() bool { return l.mcpServicesOffered.Load() }

func (s *mcpServer) mcpServicesOffered() bool {
	provider, ok := s.del.(interface{ MCPServicesOffered() bool })
	return ok && provider.MCPServicesOffered()
}

func (s *mcpServiceState) invalidate() {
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

func (s *mcpServiceState) dropLocked() {
	s.version++
	clear(s.cache)
	clear(s.retrying)
	s.changes.Add(1)
}

var defaultCatalogRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}

// retryPlanLocked returns what ends a retry early (the connection changing) and its backoff.
func (s *mcpServiceState) retryPlanLocked() (<-chan struct{}, []time.Duration) {
	if s.disconnected == nil {
		s.disconnected = make(chan struct{})
	}
	if s.retryDelays == nil {
		return s.disconnected, defaultCatalogRetryDelays
	}
	return s.disconnected, s.retryDelays
}

// retryMCPServices reads a failed catalog again until it loads, then announces it. A new
// connection changes the version and ends the retries; hello.ack reads it afresh.
func (s *mcpServer) retryMCPServices(id string, version, gen uint64) {
	state := s.mcpServices
	state.mu.Lock()
	if state.version != version || state.gens[id] != gen || state.retrying[id] || !s.mcpServicesOffered() || time.Now().Before(state.cache[id].expires) {
		state.mu.Unlock()
		return
	}
	if state.retrying == nil {
		state.retrying = make(map[string]bool)
	}
	state.retrying[id] = true
	disconnected, delays := state.retryPlanLocked()
	state.mu.Unlock()
	go func() {
		defer func() {
			state.mu.Lock()
			if state.version == version && state.gens[id] == gen {
				delete(state.retrying, id)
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
			state.mu.Lock()
			stale := state.version != version || state.gens[id] != gen || time.Now().Before(state.cache[id].expires)
			state.mu.Unlock()
			if stale {
				return
			}
			if _, changed, ok := s.fetchMCPServices(context.Background(), id, version, gen); ok {
				if changed {
					state.emit(id)
				}
				return
			}
		}
	}()
}

func (s *mcpServiceState) addEmitter(session string, emit func()) func() {
	emitter := &mcpServiceEmitter{emit: emit}
	s.mu.Lock()
	if s.emitters == nil {
		s.emitters = make(map[string]map[*mcpServiceEmitter]struct{})
	}
	if len(s.emitters[session]) == 0 {
		if s.gens == nil {
			s.gens = make(map[string]uint64)
		}
		s.gens[session]++
		delete(s.retrying, session)
		s.emitters[session] = make(map[*mcpServiceEmitter]struct{})
	}
	s.emitters[session][emitter] = struct{}{}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		_, registered := s.emitters[session][emitter]
		delete(s.emitters[session], emitter)
		last := registered && len(s.emitters[session]) == 0
		var relGen uint64
		if last {
			delete(s.emitters, session)
			delete(s.cache, session)
			s.gens[session]++
			delete(s.retrying, session)
			relGen = s.gens[session]
			s.changes.Add(1)
		}
		s.mu.Unlock()
		if last && s.onLastRelease != nil {
			s.onLastRelease(session, relGen)
		}
		emitter.mu.Lock()
		emitter.emit = nil
		emitter.mu.Unlock()
	}
}

func (l *RelayLink) handleMCPServicesChanged(f wire.Frame) {
	var changed wire.MCPServicesChanged
	if f.Decode(&changed) != nil {
		return
	}
	state := &l.mcpServices
	state.mu.Lock()
	if state.gens == nil {
		state.gens = make(map[string]uint64)
	}
	for _, id := range changed.SessionIDs {
		state.gens[id]++
		delete(state.retrying, id)
		if entry, found := state.cache[id]; found {
			entry.expires = time.Time{}
			state.cache[id] = entry
		}
	}
	state.mu.Unlock()
	reread := state.reread.Load()
	for _, id := range changed.SessionIDs {
		if reread != nil {
			go (*reread)(id)
		}
	}
}

func (s *mcpServiceState) emit(session string) {
	s.changes.Add(1)
	s.mu.Lock()
	emitters := make([]*mcpServiceEmitter, 0, len(s.emitters[session]))
	for e := range s.emitters[session] {
		emitters = append(emitters, e)
	}
	s.mu.Unlock()
	for _, e := range emitters {
		go func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.emit != nil {
				e.emit()
			}
		}()
	}
}

func (s *mcpServiceState) emitAll() {
	s.mu.Lock()
	sessions := make([]string, 0, len(s.emitters))
	for id := range s.emitters {
		sessions = append(sessions, id)
	}
	s.mu.Unlock()
	for _, id := range sessions {
		s.emit(id)
	}
}

func (s *mcpServer) mcpServicesFor(ctx context.Context) (wire.MCPServicesList, bool) {
	if snapshot, ok := ctx.Value(visibleCatalogKey{}).(visibleCatalog); ok {
		return snapshot.services.list, snapshot.servicesLoaded
	}
	entry, loaded := s.visibleServices(ctx)
	return entry.list, loaded
}

func (s *mcpServer) visibleServices(ctx context.Context) (mcpCachedServices, bool) {
	id := mcpSessionIDFrom(ctx)
	profile := mcpToolProfileFrom(ctx)
	if id == "" || profile == wire.ToolProfileLead || profile == wire.ToolProfileMemory {
		return mcpCachedServices{}, false
	}
	state := s.mcpServices
	state.mu.Lock()
	defer state.mu.Unlock()
	if !s.mcpServicesOffered() {
		return mcpCachedServices{}, false
	}
	cached, found := state.cache[id]
	return cached, found
}

func (s *mcpServer) fetchMCPServices(ctx context.Context, id string, version, gen uint64) (wire.MCPServicesList, bool, bool) {
	state := s.mcpServices
	readCtx, cancel := context.WithTimeout(ctx, remoteCatalogReadTimeout)
	defer cancel()
	response, err := s.del.ActionCall(readCtx, id, wire.MethodMCPServicesList, nil)
	var list wire.MCPServicesList
	if err != nil || response.Status != wire.ActionToolStatusOK || json.Unmarshal(response.Data, &list) != nil || list.Rev == "" {
		return wire.MCPServicesList{}, false, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.version != version || state.gens[id] != gen || !s.mcpServicesOffered() {
		return wire.MCPServicesList{}, false, false
	}
	changed := state.cache[id].list.Rev != list.Rev
	if state.cache == nil {
		state.cache = make(map[string]mcpCachedServices)
	}
	now := time.Now()
	for sid, entry := range state.cache {
		if sid != id && len(state.emitters[sid]) == 0 && !now.Before(entry.expires) {
			delete(state.cache, sid)
			state.changes.Add(1)
		}
	}
	addons := make(map[string]bool, len(list.AddonTools))
	for _, name := range list.AddonTools {
		addons[name] = true
	}
	state.cache[id] = mcpCachedServices{list: list, expires: now.Add(time.Minute), addons: addons}
	if changed {
		state.changes.Add(1)
	}
	return list, changed, true
}

func (s *mcpServer) serviceTools(ctx context.Context, worker bool) []mcpTool {
	if mcpSessionIDFrom(ctx) == "" {
		return nil
	}
	snapshot, captured := ctx.Value(visibleCatalogKey{}).(visibleCatalog)
	if (captured && !snapshot.servicesOffered) || (!captured && !s.mcpServicesOffered()) {
		return nil
	}
	profile := mcpToolProfileFrom(ctx)
	if profile == wire.ToolProfileLead || profile == wire.ToolProfileMemory {
		return nil
	}
	list, loaded := s.mcpServicesFor(ctx)
	tools := mcpServiceCatalogTools(list)
	for _, v := range sessiontools.MCPServiceTools() {
		if (v.Name == sessiontools.GetMCPLimits || v.Name == sessiontools.PreviewMCPLimitsChange) &&
			(!loaded || !list.LimitsManageable) {
			continue
		}
		guide := mcpGuideTool(v.Name) || v.Name == sessiontools.CallMCPTool ||
			worker && loaded && (sessiontools.IsOps(v.Name) || sessiontools.IsPluginTool(v.Name))
		if !guide && (worker || !loaded) {
			continue
		}
		tools = append(tools, mcpTool{Name: v.Name, Description: v.Description, Annotations: v.Annotations, InputSchema: s.plugins.amendToolSchema(v.Name, v.InputSchema)})
	}
	return tools
}

func (s *mcpServer) serviceToolsForHub(ctx context.Context) []mcpTool {
	list, _ := s.mcpServicesFor(ctx)
	tools, _ := s.localToolListResult(mcpServiceCatalogTools(list))["tools"].([]mcpTool)
	return tools
}

func mcpServiceCatalogTools(list wire.MCPServicesList) []mcpTool {
	tools := make([]mcpTool, 0, len(list.Tools))
	for _, v := range list.Tools {
		validName := mcpServiceToolPattern.MatchString(v.Name)
		if v.Plugin != "" {
			validName = mcpAddonToolPattern.MatchString(v.Name)
		}
		if len(v.Name) > 48 || !validName {
			continue
		}
		var schema map[string]any
		if json.Unmarshal(v.InputSchema, &schema) != nil || schema == nil {
			continue
		}
		var annotations *sessiontools.ToolAnnotations
		if v.ReadOnly {
			annotations = sessiontools.ReadOnly()
		}
		tools = append(tools, mcpTool{Name: v.Name, Description: v.Description, Annotations: annotations, InputSchema: schema})
	}
	return tools
}

func mcpGuideTool(name string) bool {
	switch name {
	case sessiontools.ReadSkill:
		return true
	default:
		return false
	}
}

func (s *mcpServer) callServiceTool(ctx context.Context, name string, args json.RawMessage) any {
	if s.del == nil || mcpSessionIDFrom(ctx) == "" ||
		mcpToolProfileFrom(ctx) == wire.ToolProfileLead || mcpToolProfileFrom(ctx) == wire.ToolProfileMemory {
		result := textResult("mcp_tool_not_found", true)
		result.StructuredContent = wire.MCPServicesDenied{Code: "mcp_tool_not_found"}
		return result
	}
	if !s.mcpServicesOffered() {
		result := textResult("mcp_feature_off", true)
		result.StructuredContent = wire.MCPServicesDenied{Code: "mcp_feature_off"}
		return result
	}
	call := wire.MCPServicesCall{Name: name, Arguments: args}
	if name == sessiontools.CallMCPTool {
		if json.Unmarshal(args, &call) != nil || call.Name == "" {
			result := textResult("mcp_input_invalid", true)
			result.StructuredContent = wire.MCPServicesDenied{Code: "mcp_input_invalid"}
			return result
		}
	}
	payload, err := json.Marshal(call)
	if err != nil {
		return textResult("mcp_input_invalid", true)
	}
	callCtx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	response, err := s.del.ActionCall(callCtx, mcpSessionIDFrom(ctx), wire.MethodMCPServicesCall, payload)
	if err != nil {
		return textResult("mcp_upstream_unreachable", true)
	}
	if response.Status == wire.ActionToolStatusOK && json.Valid(response.Data) {
		return json.RawMessage(response.Data)
	}
	result := textResult(response.Message, true)
	if json.Valid(response.Detail) {
		result.StructuredContent = response.Detail
	}
	return result
}

func (s *mcpServer) skillIndexSection(ctx context.Context, locale agenttext.Locale, hub bool) string {
	list, ok := s.mcpServicesFor(ctx)
	if !ok || (len(list.Skills) == 0 && list.Omitted == 0) {
		return ""
	}
	var result strings.Builder
	if len(list.Skills) > 0 {
		title := agenttext.T(locale, "mcp.skill.index.title", nil)
		result.WriteString("\n\n" + title + "\n")
	}
	omitted := list.SkillsOmitted
	for i, skill := range list.Skills {
		line := fmt.Sprintf("- %s · %s · %s\n", skill.Name, strings.Join(strings.Fields(skill.Title), " "), strings.Join(strings.Fields(skill.Summary), " "))
		if i >= 20 || result.Len()+len(line) > 3900 || !utf8.ValidString(line) {
			omitted++
			continue
		}
		result.WriteString(line)
	}
	if omitted > 0 {
		result.WriteString(agenttext.T(locale, "mcp.skill.index.omitted", agenttext.P{"count": fmt.Sprint(omitted)}) + "\n")
	}
	if list.Omitted > 0 {
		key := "mcp.service.index.omitted"
		if hub {
			key = "mcp.service.index.omitted.hub"
		}
		result.WriteString(agenttext.T(locale, key, agenttext.P{"count": fmt.Sprint(list.Omitted)}) + "\n")
	}
	return result.String()
}
