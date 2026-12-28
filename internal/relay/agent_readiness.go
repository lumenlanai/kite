package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

type readinessCoordinator struct {
	store        ext.AgentReadinessStore
	waiters      *targetReplyRouter[wire.AgentReadiness]
	flights      map[string]*readinessFlight
	dshBalance   map[dshBalanceKey]dshBalanceEntry
	balanceScope map[string]readinessBalanceScope
	mu           sync.Mutex
	epochs       map[string]uint64
	dirty        map[string]bool
	ownerFacts   map[string]ext.AgentKeyAnswer
	kicked       map[string]time.Time // 只读视图最近一次触发后台核实的时刻（kickReadinessRefresh 节流）
}

func readinessToolTimeout() time.Duration { return 60 * time.Second }

func (a *App) readinessOwnsModelRefresh(agent string) bool { return isDSHVendor(agent) }

func sanitizeDSHReportedOptions(info *AgentInfo) {
	if info == nil || !isDSHVendor(info.Name) && !isDSHVendor(info.Vendor) {
		return
	}
	info.Models, info.Efforts, info.ModelEfforts, info.ModelLabels = nil, nil, nil, nil
	info.DefaultModel, info.DefaultEffort, info.ModelsRead = "", "", nil
}

func applyReadinessFleetAgent(info *AgentInfo, supported []SupportedAgentView) {
	if info == nil || !isDSHVendor(info.Name) && !isDSHVendor(info.Vendor) {
		return
	}
	sanitizeDSHReportedOptions(info)
	for _, view := range supported {
		if view.Name == info.Name || view.Vendor == info.Vendor {
			info.DefaultModel, info.DefaultEffort = view.DefaultModel, view.DefaultEffort
			return
		}
	}
}

func (a *App) applyReadinessResourceTargets(targets []ActionResourceTargetSnapshot) {
	for i := range targets {
		if !isDSHVendor(targets[i].Agent) {
			continue
		}
		view := SupportedAgentView{Name: targets[i].Agent, Installed: targets[i].Installed}
		a.applyReadinessAgentView(targets[i].MachineID, &view)
		targets[i].AvailableModels, targets[i].AvailableEfforts = view.Models, view.Efforts
	}
}

func (a *App) applyReadinessAgentView(machine string, view *SupportedAgentView) {
	if view == nil || !isDSHVendor(view.Name) && !isDSHVendor(view.Vendor) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	catalog := a.modelCatalogOf(ctx, machine, AgentInfo{Name: view.Name, Vendor: view.Vendor, Installed: view.Installed})
	view.applyModelCatalog(catalog)
}

// Fleet projection is cache-only: listing computers must not start probes.
func (a *App) readinessModelCatalog(ctx context.Context, machine string, installed bool) modelCatalog {
	if a.agentReadiness == nil || !installed {
		return modelCatalog{readState: modelsReadNever, models: []string{}}
	}
	if a.hub != nil && a.hub.DaemonOnline(machine) && !a.readinessSupported(machine, "deepseek") {
		return modelCatalog{readState: modelsReadFailed, reason: wire.DSRErrorClientOutdated, models: []string{}}
	}
	result, err := a.latestAgentReadiness(withReadinessCacheOnly(ctx), machine, "deepseek")
	if err != nil {
		return modelCatalog{readState: modelsReadNever, models: []string{}}
	}
	return modelCatalogFromReadiness(result)
}

func modelCatalogFromReadiness(result wire.AgentReadiness) modelCatalog {
	catalog := modelCatalog{readState: modelsReadFailed, reason: wire.DSRErrorCatalogUnavailable, models: []string{}}
	var runtimeCode string
	var catalogItem *wire.ReadinessItem
	for i := range result.Items {
		item := &result.Items[i]
		switch item.ID {
		case wire.ReadinessRuntime:
			if item.State == wire.ReadinessFailed {
				runtimeCode = item.Code
			}
		case wire.ReadinessCatalogItem:
			catalogItem = item
		}
	}
	if catalogItem != nil {
		if catalogItem.Code != "" {
			catalog.reason = catalogItem.Code
		}
		if catalogItem.State == wire.ReadinessOK && result.Catalog != nil {
			catalog.readState, catalog.reason = modelsReadOK, ""
		}
	}
	// The daemon stops at a failed runtime check and leaves the catalog item
	// as catalog_unavailable. Keep the runtime cause visible to settings views
	// that explain why models could not be listed.
	if catalog.readState == modelsReadFailed && (catalog.reason == "" || catalog.reason == wire.DSRErrorCatalogUnavailable) &&
		(runtimeCode == wire.DSRErrorRuntimeUnsupported || runtimeCode == wire.DSRErrorRuntimeInstalling) {
		catalog.reason = runtimeCode
	}
	if result.Catalog == nil {
		return catalog
	}
	catalog.defaultModel, catalog.defaultEffort = result.Catalog.Default.Model, result.Catalog.Default.Effort
	catalog.modelEfforts = make(map[string][]string, len(result.Catalog.Models))
	catalog.modelLabels = make(map[string]string, len(result.Catalog.Models))
	for _, model := range result.Catalog.Models {
		catalog.models = append(catalog.models, model.ID)
		catalog.modelEfforts[model.ID] = append([]string{}, model.Efforts...)
		if model.Label != "" {
			catalog.modelLabels[model.ID] = model.Label
		}
		if model.ID == catalog.defaultModel {
			catalog.efforts = append([]string{}, model.Efforts...)
		}
	}
	return catalog
}

func newReadinessCoordinator(deps AppDeps) *readinessCoordinator {
	var store ext.AgentReadinessStore = newMemoryReadinessStore()
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		store = mysqlReadinessStore{db: pg.db}
	}
	return &readinessCoordinator{store: store, waiters: newTargetReplyRouter(256, func(r wire.AgentReadiness) string { return r.CheckID }), epochs: make(map[string]uint64), dirty: make(map[string]bool), ownerFacts: make(map[string]ext.AgentKeyAnswer)}
}

func (a *App) invalidateReadiness(machine string) {
	if a.agentReadiness == nil || machine == "" {
		return
	}
	key := agentRunOptionsKey(machine, "deepseek")
	c := a.agentReadiness
	c.mu.Lock()
	c.epochs[key]++
	c.dirty[key] = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = c.store.Invalidate(ctx, machine, "deepseek")
	cancel()
	c.mu.Unlock()
}

func (a *App) removeMachineReadiness(ctx context.Context, machine string) error {
	if a.agentReadiness == nil {
		return nil
	}
	c := a.agentReadiness
	key := agentRunOptionsKey(machine, "deepseek")
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epochs[key]++
	c.dirty[key] = true
	return c.store.Delete(ctx, machine, "deepseek")
}

func (a *App) agentKeyReadinessChanged(owner string) {
	current := a.agentKeys.answer(owner)
	c := a.agentReadiness
	if c == nil {
		a.publishAgentKeyState(owner)
		return
	}
	c.mu.Lock()
	previous, found := c.ownerFacts[owner]
	changed := !found || previous.Check != current.Check || (previous.KeyVersion == nil) != (current.KeyVersion == nil)
	if previous.KeyVersion != nil && current.KeyVersion != nil && *previous.KeyVersion != *current.KeyVersion {
		changed = true
	}
	if !found && len(c.ownerFacts) >= 4096 {
		for existing := range c.ownerFacts {
			delete(c.ownerFacts, existing)
			break
		}
	}
	c.ownerFacts[owner] = current
	c.mu.Unlock()
	if !changed {
		a.publishAgentKeyState(owner)
		return
	}
	for _, machine := range a.registry.List() {
		actual, ok, err := lookupMachineOwner(a.authn, machine.ID)
		if err == nil && ok && actual == owner {
			a.invalidateReadiness(machine.ID)
			if a.hub.DaemonOnline(machine.ID) {
				a.scheduleReadinessCheck(machine.ID)
			}
		}
	}
	a.publishAgentKeyState(owner)
}

func (a *App) invalidateReadinessForTurn(machine string, done wire.TurnDone) {
	switch done.Code {
	case wire.DSRErrorAgentQuotaExhausted, wire.DSRErrorAgentAuthFailed, wire.DSRErrorAgentKeyMissing:
		a.invalidateReadiness(machine)
		a.scheduleReadinessKeyBalance(machine)
	}
}

func (a *App) scheduleReadinessCheck(machine string) {
	a.scheduleReadinessMode(machine, readinessFull)
}

func (a *App) scheduleReadinessKeyBalance(machine string) {
	a.scheduleReadinessMode(machine, readinessKeyBalanceRepair)
}

func (a *App) scheduleReadinessMode(machine string, mode readinessMode) {
	owner, ok, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !ok || owner == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = a.checkAgentReadinessMode(ctx, owner, machine, "deepseek", mode)
	}()
}

func readinessInitial(machine, agent string) wire.AgentReadiness {
	now := time.Now().UnixMilli()
	result := wire.AgentReadiness{Version: 1, CheckID: "rd_" + uuid.NewString(), MachineID: machine, Agent: agent, CheckedAt: now, ExpiresAt: now + wire.AgentReadinessTTLMillis, Items: []wire.ReadinessItem{}}
	for _, id := range []wire.ReadinessItemID{wire.ReadinessRuntime, wire.ReadinessKeyBound, wire.ReadinessKeyExchange, wire.ReadinessKeyValid, wire.ReadinessBalance, wire.ReadinessCatalogItem} {
		result.Items = append(result.Items, wire.ReadinessItem{ID: id, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable})
	}
	return result
}

func finishReadiness(result *wire.AgentReadiness) {
	result.Ready = len(result.Items) == 6
	seen := make(map[wire.ReadinessItemID]bool, len(result.Items))
	for _, item := range result.Items {
		if (item.State != wire.ReadinessOK && item.State != wire.ReadinessNotApplicable) || seen[item.ID] {
			result.Ready = false
		}
		seen[item.ID] = true
	}
	for _, id := range []wire.ReadinessItemID{wire.ReadinessRuntime, wire.ReadinessKeyBound, wire.ReadinessKeyExchange, wire.ReadinessKeyValid, wire.ReadinessBalance, wire.ReadinessCatalogItem} {
		if !seen[id] {
			result.Ready = false
		}
	}
}

func (a *App) readinessSupported(machine, agent string) bool {
	m, found := a.registry.Get(machine)
	if !found {
		return false
	}
	for _, info := range m.ReportedAgents {
		if (info.Name == agent || isDSHVendor(agent) && (isDSHVendor(info.Name) || isDSHVendor(info.Vendor))) && info.Readiness != nil && *info.Readiness {
			return true
		}
	}
	return false
}

func (a *App) handleReadinessResponse(machine string, f wire.Frame) {
	var response wire.AgentReadiness
	if f.Decode(&response) != nil || response.Version != wire.AgentReadinessVersion || response.MachineID != machine || response.CheckID == "" || response.Agent != "deepseek" {
		return
	}
	a.agentReadiness.waiters.deliver(machine, response)
}

func validReadinessCatalog(catalog *wire.ReadinessCatalog) bool {
	if catalog == nil || catalog.Digest == "" || catalog.Default.Model == "" || len(catalog.Models) == 0 || len(catalog.Models) > wire.EffortMatrixModels {
		return false
	}
	seen := make(map[string]bool, len(catalog.Models))
	for _, model := range catalog.Models {
		if model.ID == "" || model.Label == "" || len(model.Efforts) == 0 || seen[model.ID] || (model.Image != wire.ImageYes && model.Image != wire.ImageNo && model.Image != wire.ImageUnknown) {
			return false
		}
		seen[model.ID] = true
	}
	return seen[catalog.Default.Model]
}

type readinessMode int

const (
	readinessFull readinessMode = iota
	readinessKeyBalanceRepair
	readinessBalanceView
)

type readinessFlight struct {
	done   chan struct{}
	mode   readinessMode
	result wire.AgentReadiness
	err    error
}

func (a *App) checkAgentReadiness(ctx context.Context, owner, machine, agent string) (wire.AgentReadiness, error) {
	return a.checkAgentReadinessMode(ctx, owner, machine, agent, readinessFull)
}

// checkReadinessTarget：这个入口有就绪检查，且电脑确实归 owner。
func (a *App) checkReadinessTarget(owner, machine, agent string) error {
	if agent != "deepseek" || owner == "" || machine == "" {
		return errors.New("invalid_arguments")
	}
	actual, found, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !found || actual != owner {
		return errors.New("machine_denied")
	}
	return nil
}

func (a *App) checkAgentReadinessMode(ctx context.Context, owner, machine, agent string, mode readinessMode) (wire.AgentReadiness, error) {
	if err := a.checkReadinessTarget(owner, machine, agent); err != nil {
		return wire.AgentReadiness{}, err
	}
	coordinator := a.agentReadiness
	key := owner + "\x00" + machine + "\x00" + agent
	for attempt := 0; attempt < 4; attempt++ {
		coordinator.mu.Lock()
		flight := coordinator.flights[key]
		if flight == nil {
			flight = &readinessFlight{done: make(chan struct{}), mode: mode}
			if coordinator.flights == nil {
				coordinator.flights = make(map[string]*readinessFlight)
			}
			coordinator.flights[key] = flight
			go func(active *readinessFlight, activeKey string) {
				timeout := 55 * time.Second
				if active.mode == readinessBalanceView {
					timeout = 20 * time.Second
				}
				checkCtx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				active.result, active.err = a.runAgentReadiness(checkCtx, owner, machine, agent, active.mode)
				coordinator.mu.Lock()
				delete(coordinator.flights, activeKey)
				close(active.done)
				coordinator.mu.Unlock()
			}(flight, key)
		}
		coordinator.mu.Unlock()
		select {
		case <-flight.done:
			if mode == readinessFull && flight.mode != readinessFull ||
				mode == readinessKeyBalanceRepair && flight.mode == readinessBalanceView {
				continue
			}
			if flight.err != nil {
				if flight.err.Error() == "check_superseded" {
					continue
				}
				return wire.AgentReadiness{}, flight.err
			}
			return flight.result, nil
		case <-ctx.Done():
			return wire.AgentReadiness{}, ctx.Err()
		}
	}
	return wire.AgentReadiness{}, errors.New("check_superseded")
}

func (a *App) latestAgentReadiness(ctx context.Context, machine, agent string) (wire.AgentReadiness, error) {
	if a.agentReadiness == nil {
		return wire.AgentReadiness{}, errors.New("check_unavailable")
	}
	if isDSHVendor(agent) {
		agent = "deepseek"
	}
	c := a.agentReadiness
	key := agentRunOptionsKey(machine, agent)
	c.mu.Lock()
	dirty := c.dirty[key]
	result, found, err := c.store.Get(ctx, machine, agent)
	c.mu.Unlock()
	if err != nil {
		return wire.AgentReadiness{}, err
	}
	if found && !dirty && result.ExpiresAt > time.Now().UnixMilli() {
		outdated := a.hub != nil && a.hub.DaemonOnline(machine) && !a.readinessSupported(machine, agent)
		cachedOutdated := false
		for _, item := range result.Items {
			if item.ID == wire.ReadinessRuntime && item.Code == wire.DSRErrorClientOutdated {
				cachedOutdated = true
				break
			}
		}
		if outdated == cachedOutdated {
			return result, nil
		}
	}
	if readinessCacheOnly(ctx) {
		// 只读视图（机群快照、会话列表、模型选项展示）绝不现场核实：那会在 daemon 读循环里同步等
		// 另一台机器回话，而回话正要经同样被卡住的读循环送回来——全部机器一起 60 秒收不到 pong 掉线
		// （2026-11-07 生产实测：缓存每 10 分钟过期一次，机群就每 10 分钟整体断一次）。
		// 有旧结果就先用旧的，在后台补一次核实；核实成功后推一次新的机群快照。
		if a.hub != nil && a.hub.DaemonOnline(machine) {
			a.kickReadinessRefresh(machine)
		}
		if found {
			return result, nil
		}
		return wire.AgentReadiness{}, errReadinessPending
	}
	owner, ok, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !ok {
		return wire.AgentReadiness{}, errors.New("machine_denied")
	}
	return a.checkAgentReadiness(ctx, owner, machine, agent)
}

// errReadinessPending：只读读取时还没有任何可用的结果。
var errReadinessPending = errors.New("check_pending")

type readinessCacheOnlyKey struct{}

// withReadinessCacheOnly 标记这次读取只看已有结果、不现场核实（见 latestAgentReadiness）。
func withReadinessCacheOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, readinessCacheOnlyKey{}, true)
}

func readinessCacheOnly(ctx context.Context) bool {
	v, _ := ctx.Value(readinessCacheOnlyKey{}).(bool)
	return v
}

// readinessRefreshThrottle 是只读视图触发后台核实的最短间隔：核实失败时下一次快照不会立刻再起一次。
const readinessRefreshThrottle = 30 * time.Second

// kickReadinessRefresh 在后台起一次核实（不阻塞调用方）；同一台机器在节流窗口内只起一次。
func (a *App) kickReadinessRefresh(machine string) {
	c := a.agentReadiness
	if c == nil {
		return
	}
	key := agentRunOptionsKey(machine, "deepseek")
	now := time.Now()
	c.mu.Lock()
	if c.kicked == nil {
		c.kicked = make(map[string]time.Time)
	}
	if last, ok := c.kicked[key]; ok && now.Sub(last) < readinessRefreshThrottle {
		c.mu.Unlock()
		return
	}
	c.kicked[key] = now
	c.mu.Unlock()
	owner, ok, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !ok || owner == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := a.checkAgentReadinessMode(ctx, owner, machine, "deepseek", readinessFull); err == nil {
			a.broadcastFleet() // 新结果已落库：视图按它重算（这次是缓存命中，不会再触发核实）
		}
	}()
}

func (a *App) readinessModels(ctx context.Context, machine, agent string) []string {
	result, err := a.latestAgentReadiness(ctx, machine, agent)
	if err != nil || result.Catalog == nil {
		return nil
	}
	models := make([]string, 0, len(result.Catalog.Models))
	for _, model := range result.Catalog.Models {
		models = append(models, model.ID)
	}
	return models
}

func (a *App) readinessDefaultEffort(ctx context.Context, machine, agent, reported string) string {
	if !isDSHVendor(agent) {
		return safeDefaultEffort(reported)
	}
	result, err := a.latestAgentReadiness(ctx, machine, agent)
	if err != nil || result.Catalog == nil {
		return ""
	}
	return result.Catalog.Default.Effort
}

func (a *App) refreshReadinessRunOptions(ctx context.Context, machine, agent, actor string) (wire.AgentRunOptionsResponse, string, int) {
	owner, ok, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !ok || (actor != "system" && actor != owner) {
		return wire.AgentRunOptionsResponse{}, "machine_denied", http.StatusForbidden
	}
	result, err := a.checkAgentReadiness(ctx, owner, machine, "deepseek")
	if err != nil {
		return wire.AgentRunOptionsResponse{}, wire.DSRErrorCheckUnavailable, http.StatusBadGateway
	}
	a.audit.Log(AuditEntry{Kind: AuditAgentsRescan, MachineID: machine, Actor: actor})
	catalog := modelCatalogFromReadiness(result)
	response := wire.AgentRunOptionsResponse{Agent: agent, Status: wire.AgentRunOptionsUnavailable, Code: catalog.reason}
	if catalog.readState == modelsReadOK {
		response.Status, response.Code = wire.AgentRunOptionsOK, ""
		response.Models, response.Efforts, response.ModelEfforts, response.ModelLabels =
			catalog.models, catalog.efforts, catalog.modelEfforts, catalog.modelLabels
	}
	return response, "", 0
}

func (a *App) readinessModelEfforts(ctx context.Context, machine, agent string) map[string][]string {
	result, err := a.latestAgentReadiness(ctx, machine, agent)
	if err != nil || result.Catalog == nil {
		return nil
	}
	efforts := make(map[string][]string, len(result.Catalog.Models))
	for _, model := range result.Catalog.Models {
		efforts[model.ID] = append([]string{}, model.Efforts...)
	}
	return efforts
}

func (a *App) readinessEffortsForModel(ctx context.Context, machine, agent, model string) []string {
	result, err := a.latestAgentReadiness(ctx, machine, agent)
	if err != nil || result.Catalog == nil {
		return nil
	}
	if model == "" {
		model = result.Catalog.Default.Model
	}
	for _, item := range result.Catalog.Models {
		if item.ID == model {
			return append([]string{}, item.Efforts...)
		}
	}
	return nil
}

func (a *App) requireAgentReadiness(ctx context.Context, machine, agent string) error {
	if handled, err := a.containerAgentAdmission(ctx, machine, agent); handled {
		return err
	}
	if !isDSHVendor(agent) {
		return nil
	}
	result, err := a.latestAgentReadiness(ctx, machine, agent)
	if err != nil || !result.Ready {
		return errors.New("agent_not_ready")
	}
	return nil
}

func (a *App) readinessDispatchGate(machine string, frame wire.Frame) sessionRoute {
	var start wire.SessionStart
	if frame.Type != wire.TypeSessionStart || frame.Decode(&start) != nil || start.ActionRole != wire.ActionRoleWorker {
		return sessionRoute{Routed: true}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := a.requireAgentReadiness(ctx, machine, start.Agent); err != nil {
		return sessionRoute{KindCode: "agent_not_ready", KindMessage: "这台电脑还没准备好使用 DeepSeek。"}
	}
	return sessionRoute{Routed: true}
}

func (a *App) readinessStartCode(ctx context.Context, machine, agent string) string {
	if handled, err := a.containerAgentAdmission(ctx, machine, agent); handled {
		if err != nil {
			return err.Error()
		}
		return ""
	}
	if !isDSHVendor(agent) {
		return ""
	}
	result, err := a.latestAgentReadiness(ctx, machine, agent)
	if err != nil {
		return ""
	}
	for _, item := range result.Items {
		if item.State == wire.ReadinessFailed {
			if item.Code == "" {
				return wire.DSRErrorCheckUnavailable
			}
			return item.Code
		}
	}
	return ""
}

func (a *App) validateReadinessAttachments(ctx context.Context, session Session, attachments []wire.DeliverAttachment) error {
	if !isDSHVendor(session.Agent) || len(attachments) == 0 {
		return nil
	}
	hasImage := false
	for _, attachment := range attachments {
		mime := strings.ToLower(attachment.Mime)
		ext := strings.ToLower(filepath.Ext(attachment.Path))
		if strings.HasPrefix(mime, "image/") || mime == "" && (ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".webp" || ext == ".gif") {
			hasImage = true
		}
	}
	if !hasImage {
		return nil
	}
	result, err := a.latestAgentReadiness(ctx, session.MachineID, session.Agent)
	if err != nil || result.Catalog == nil {
		return nil
	}
	model := result.Catalog.Default.Model
	if session.RuntimeOptions != nil && session.RuntimeOptions.Model != "" {
		model = session.RuntimeOptions.Model
	}
	for _, candidate := range result.Catalog.Models {
		if candidate.ID == model && candidate.Image == wire.ImageNo {
			return errors.New(wire.DSRErrorAgentImageUnsupported)
		}
	}
	return nil
}

// readinessKeyGap is the only map from an account/machine key code to the
// readiness rows. blocking reports that the key cannot be used at all, so the
// rows that depend on it are not worth asking the daemon about.
func readinessKeyGap(code string) (index int, item wire.ReadinessItem, blocking bool) {
	failed := func(i int, id wire.ReadinessItemID, c string) (int, wire.ReadinessItem, bool) {
		return i, wire.ReadinessItem{ID: id, State: wire.ReadinessFailed, Code: c}, true
	}
	switch code {
	case "key_missing", "local_key_missing", "no_binding", "credential_missing", "not_managed":
		return failed(1, wire.ReadinessKeyBound, wire.DSRErrorKeyMissing)
	case wire.DSRErrorKeyNotAssigned:
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorKeyNotAssigned)
	case wire.DSRErrorRuntimeGuardUnavailable, "machine_unavailable":
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorRuntimeGuardUnavailable)
	case "key_presence_required":
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorKeyPresenceRequired)
	case "version_conflict":
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorKeySyncPending)
	case "key_not_allowed", "ai_access_none", "account_private", "not_connected", "not_permitted":
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorKeyNotAllowed)
	case wire.DSRErrorKeyPlatformUnsupported:
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorKeyPlatformUnsupported)
	case "injection_update_required":
		return failed(2, wire.ReadinessKeyExchange, wire.DSRErrorDaemonUpdateRequired)
	}
	return 2, wire.ReadinessItem{ID: wire.ReadinessKeyExchange, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}, false
}

func (a *App) runAgentReadiness(ctx context.Context, owner, machine, agent string, mode readinessMode) (wire.AgentReadiness, error) {
	result := readinessInitial(machine, agent)
	teamWorkspace := a.teamPolicy().TeamWorkspaceMachine(machine)
	keyBalanceOnly := mode != readinessFull
	if keyBalanceOnly {
		// A partial observation cannot be used as a full snapshot, even if the
		// process stops between writing it and persisting invalidation.
		result.ExpiresAt = result.CheckedAt
	}
	key := agentRunOptionsKey(machine, agent)
	balanceKey := dshBalanceKey{owner: owner, machine: machine}
	a.agentReadiness.mu.Lock()
	epoch := a.agentReadiness.epochs[key]
	a.agentReadiness.mu.Unlock()
	save := func() (wire.AgentReadiness, error) {
		finishReadiness(&result)
		if mode == readinessBalanceView {
			a.agentReadiness.mu.Lock()
			current := a.agentReadiness.epochs[key]
			a.agentReadiness.mu.Unlock()
			if current != epoch {
				return wire.AgentReadiness{}, errors.New("check_superseded")
			}
			return result, nil
		}
		storeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		a.agentReadiness.mu.Lock()
		defer a.agentReadiness.mu.Unlock()
		if a.agentReadiness.epochs[key] != epoch {
			return wire.AgentReadiness{}, errors.New("check_superseded")
		}
		if err := a.agentReadiness.store.Put(storeCtx, result); err != nil {
			return result, err
		}
		stored, found, err := a.agentReadiness.store.Get(storeCtx, machine, agent)
		if err != nil {
			return result, err
		}
		if !found {
			return wire.AgentReadiness{}, errors.New("check_superseded")
		}
		if keyBalanceOnly {
			if err := a.agentReadiness.store.Invalidate(storeCtx, machine, agent); err != nil {
				return wire.AgentReadiness{}, err
			}
			a.agentReadiness.dirty[key] = true
		} else {
			delete(a.agentReadiness.dirty, key)
			if stored.CheckID == result.CheckID && balanceKey.source != "" {
				if a.agentReadiness.balanceScope == nil {
					a.agentReadiness.balanceScope = make(map[string]readinessBalanceScope)
				}
				a.agentReadiness.balanceScope[machine] = readinessBalanceScope{dshBalanceKey: balanceKey, checkID: stored.CheckID}
			}
		}
		return stored, nil
	}
	if !a.hub.DaemonOnline(machine) {
		return save()
	}
	if !a.readinessSupported(machine, agent) {
		result.Items[0] = wire.ReadinessItem{ID: wire.ReadinessRuntime, State: wire.ReadinessFailed, Code: wire.DSRErrorClientOutdated}
		return save()
	}
	var plan ext.DSHPlan
	var code string
	var keyHandled bool
	if a.readinessKeyGapSource != nil {
		code, keyHandled = a.readinessKeyGapSource(ctx, owner, machine, agent)
	}
	if !keyHandled {
		plan, code = a.dshKeyPlan(ctx, owner, machine, "readinessProbe")
	}
	keyReady := keyHandled && code == ""
	balanceKey.source = plan.Source
	if keyReady {
		balanceKey.source = wire.AgentKeySourceLocal
	}
	if plan.Version != nil {
		balanceKey.version = *plan.Version
	}
	a.agentReadiness.mu.Lock()
	epoch = a.agentReadiness.epochs[key]
	a.agentReadiness.mu.Unlock()
	// A0：本机密钥（Source=local）由 daemon 判 key_bound；relay 只预置 ok，回包里再采纳 daemon 的答案（R17）。
	localKey := !keyHandled && code == "" && plan.Source == wire.AgentKeySourceLocal
	keyBlocking := false
	if keyReady || localKey {
		result.Items[1] = wire.ReadinessItem{ID: wire.ReadinessKeyBound, State: wire.ReadinessOK}
		result.Items[2] = wire.ReadinessItem{ID: wire.ReadinessKeyExchange, State: wire.ReadinessOK}
	} else if code != "" || plan.Source != wire.AgentKeySourceSaved || plan.Version == nil {
		if code == "" {
			result.Items[1] = wire.ReadinessItem{ID: wire.ReadinessKeyBound, State: wire.ReadinessFailed, Code: wire.DSRErrorKeyMissing}
		} else {
			var index int
			var item wire.ReadinessItem
			index, item, keyBlocking = readinessKeyGap(code)
			result.Items[index] = item
		}
	} else {
		result.Items[1] = wire.ReadinessItem{ID: wire.ReadinessKeyBound, State: wire.ReadinessOK}
		result.Items[2] = wire.ReadinessItem{ID: wire.ReadinessKeyExchange, State: wire.ReadinessOK}
	}
	wait, ok := a.agentReadiness.waiters.register(result.CheckID, machine)
	if !ok {
		return result, errors.New("readiness_busy")
	}
	defer a.agentReadiness.waiters.cancel(result.CheckID)
	keySource := wire.ReadinessKeySource{Kind: wire.ReadinessKeySourceBound, KeyVersion: plan.Version}
	if keyReady || localKey {
		keySource = wire.ReadinessKeySource{Kind: wire.ReadinessKeySourceLocal}
	}
	request := wire.AgentReadinessCheck{Version: 1, CheckID: result.CheckID, Agent: "dsh", Provider: "deepseek", KeySource: keySource, KeyBalanceOnly: keyBalanceOnly}
	frame, err := wire.NewFrame(wire.TypeAgentReadinessCheck, request)
	if err != nil {
		return result, err
	}
	if err = a.hub.SendToDaemonChecked(machine, frame); err != nil {
		return save()
	}
	select {
	case reply := <-wait:
		byID := make(map[wire.ReadinessItemID]wire.ReadinessItem, len(reply.Items))
		for _, item := range reply.Items {
			if _, exists := byID[item.ID]; exists {
				return result, errors.New("invalid_readiness")
			}
			byID[item.ID] = item
		}
		adopted := []int{0, 3, 4, 5}
		if teamWorkspace {
			adopted = []int{0}
		} else if localKey {
			adopted = []int{0, 1, 3, 4, 5} // kind=local：key_bound 由 daemon 判；kind=bound 时忽略回包里的 key_bound
		}
		for _, index := range adopted {
			item, exists := byID[result.Items[index].ID]
			if !exists || (item.State != wire.ReadinessOK && item.State != wire.ReadinessFailed && item.State != wire.ReadinessUnknown) {
				return result, errors.New("invalid_readiness")
			}
			result.Items[index] = item
		}
		if teamWorkspace {
			a.teamPolicy().TeamReadinessItems(ctx, owner, &result)
			return save()
		}
		if keyBlocking {
			// The key cannot be used, so the daemon's key-dependent answers carry no information.
			for _, index := range []int{3, 4, 5} {
				result.Items[index] = wire.ReadinessItem{ID: result.Items[index].ID, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}
			}
			result.Catalog = nil
			return save()
		}
		if result.Items[5].State == wire.ReadinessOK && !validReadinessCatalog(reply.Catalog) {
			return result, errors.New("invalid_readiness")
		}
		if result.Items[5].State == wire.ReadinessOK {
			result.Catalog = reply.Catalog
		}
		if a.agentKeys.answer(owner).Check == wire.DSRErrorKeyPresenceRequired {
			result.Items[2] = wire.ReadinessItem{ID: wire.ReadinessKeyExchange, State: wire.ReadinessFailed, Code: wire.DSRErrorKeyPresenceRequired}
		}
		return save()
	case <-ctx.Done():
		return save()
	}
}

// getLatestAgentReadiness 只读最近一次结果（过期的也给，expiresAt 原样），不等电脑回话；没有结果回 204。
func (a *App) getLatestAgentReadiness(c *gin.Context) {
	machine, agent, actor := c.Param("id"), c.Param("agent"), webActor(c)
	if !a.guardMachineOwner(c, machine, actor) {
		return
	}
	if a.checkReadinessTarget(actor, machine, agent) != nil {
		c.JSON(http.StatusBadGateway, gin.H{"code": "check_unavailable"})
		return
	}
	result, err := a.latestAgentReadiness(withReadinessCacheOnly(c.Request.Context()), machine, agent)
	if errors.Is(err, errReadinessPending) {
		c.Status(http.StatusNoContent)
		return
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"code": "check_unavailable"})
		return
	}
	c.JSON(http.StatusOK, result)
}

// postAgentReadiness 现场全查一次，等到这台电脑回话或到时限才返回。
func (a *App) postAgentReadiness(c *gin.Context) {
	machine, agent, actor := c.Param("id"), c.Param("agent"), webActor(c)
	if !a.guardMachineOwner(c, machine, actor) {
		return
	}
	result, err := a.checkAgentReadiness(c.Request.Context(), actor, machine, agent)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"code": "check_unavailable"})
		return
	}
	c.JSON(http.StatusOK, result)
}

func decodeReadinessArgs(raw json.RawMessage) (string, string, error) {
	var args struct {
		MachineID string `json:"machineId"`
		Agent     string `json:"agent"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil || args.MachineID == "" || args.Agent == "" {
		return "", "", errors.New("invalid_arguments")
	}
	return args.MachineID, args.Agent, nil
}

func (a *App) agentCheckReadiness(ctx context.Context, credential agentCredential, raw json.RawMessage) (any, error) {
	machine, agent, err := decodeReadinessArgs(raw)
	if err != nil {
		return nil, err
	}
	if !a.agentMachineAllowed(credential, machine) {
		return nil, errors.New("machine_denied")
	}
	return a.checkAgentReadiness(ctx, credential.Owner, machine, agent)
}

func (a *App) actionCheckReadiness(ctx context.Context, origin, session string, raw json.RawMessage) (any, error) {
	machine, agent, err := decodeReadinessArgs(raw)
	if err != nil {
		return nil, err
	}
	if owner, err := a.actionTrackingOwnerFor(origin, session); err == nil {
		if caller, ok := a.sessions.Get(session); ok && attendedSession(caller) {
			return a.agentCheckReadiness(ctx, localSessionAgent(owner, session), raw)
		}
	}
	identity, err := a.actionIdentityFor(ctx, origin, session)
	if err != nil || identity.role != wire.ActionRoleOrchestrator {
		return nil, errors.New("action_identity_denied")
	}
	snapshot, err := a.buildActionResourceSnapshot(ctx, identity.owner, identity.project)
	if err != nil {
		return nil, err
	}
	for _, target := range effectiveActionScope(snapshot).Targets {
		if target.MachineID == machine && target.Agent == agent {
			return a.checkAgentReadiness(ctx, identity.owner, machine, agent)
		}
	}
	return nil, errors.New("machine_denied")
}

func (a *App) dshKeyPlan(ctx context.Context, owner, machine, purpose string) (ext.DSHPlan, string) {
	if a.resolveAgentKeyPlan == nil {
		return ext.DSHPlan{}, "key_unreachable"
	}
	return a.resolveAgentKeyPlan(ctx, owner, machine, purpose)
}
