package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// agent_models_refresh.go —— daemon 自己刷新各智能体的可选模型清单。
//
// claude / codex 的 `--help` 里没有模型清单，要「起 PTY 问 CLI 自己」（`/model`，十几秒、零计费、要起真进程）。
// 此前这一趟只在用户去机器设置里点「重新读取可选项」时才跑，没点过的机器上选模型的下拉就是空的。
//
// 清单按 CLI 版本与读法修订号记住；成功不按时间或云鸢版本过期。
// 失败按 10 分钟 → 1 小时 → 6 小时 → 24 小时退避，手动读取随时可用。
// 读到的清单与**最近一次读取的结局**（成败、失败码、CLI 版本）落盘（agent-models.json，与 tui-sessions.json 同目录），
// 下次启动立刻盖回能力集；结局随 AgentInfo.ModelsRead 上报，relay 据此如实告诉用户「读没读成、为什么」。
// 用户点「重新读取可选项」仍然立即读一次（不看间隔）。
// relay 的读接口只读这份上报与缓存，不会替用户在机器上起任何进程。

const (
	modelsReaderRev = "2"
	// modelsCatalogRev 是缓存里清单的写法版本：带规范目录所需字段（分组等）的缓存才算数；
	// 没有这一版标记的旧缓存在启动盖回时作废，重新读取（见 dropStaleCatalogs）。
	modelsCatalogRev        = "1"
	modelsRefreshStartDelay = 20 * time.Second
	// modelsRefreshTick 是复查「有没有到期的」的节拍；比最短的退避（10 分钟）短，到期的在下一拍就读。
	modelsRefreshTick = 2 * time.Minute
	acpModelsSoftTTL  = 24 * time.Hour
)

// modelsFailureBackoff 是连续读失败后的重试间隔：第 n 次失败之后等 backoff[n-1]，超出取最后一档。
var modelsFailureBackoff = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// modelsRetryAfter 返回连续失败 fails 次之后该等多久再读。
func modelsRetryAfter(fails int) time.Duration {
	if fails <= 0 {
		return 0
	}
	if fails > len(modelsFailureBackoff) {
		fails = len(modelsFailureBackoff)
	}
	return modelsFailureBackoff[fails-1]
}

type agentModelsRecord struct {
	ReaderRev string    `json:"readerRev,omitempty"`
	BinStamp  string    `json:"binStamp,omitempty"`
	ReadAt    time.Time `json:"readAt"`           // 上一次自动读的时间（退避的起点）
	Version   string    `json:"version"`          // 兼容旧 daemon：降级后按旧 Version 重读一次
	Models    []string  `json:"models,omitempty"` // 最近一次读成功的清单（失败不抹掉）
	// Efforts / ModelEfforts：和清单一起读到的思考深度（默认模型的扁平档位 / 每个模型各自的档位），随清单一起落盘与替换。
	Efforts            []string                          `json:"efforts,omitempty"`
	ModelLabels        map[string]string                 `json:"modelLabels,omitempty"`
	ModelEfforts       map[string][]string               `json:"modelEfforts,omitempty"`
	CatalogRev         string                            `json:"catalogRev,omitempty"`
	ModelGroups        map[string]wire.ModelGroup        `json:"modelGroups,omitempty"` // ACP 选项自带的分组（原生值 -> 分组）
	Fails              int                               `json:"fails,omitempty"`       // 连续读失败的次数；读成功清零
	Status             string                            `json:"status,omitempty"`      // 最近一次读取的结局（wire.AgentRunOptions*）
	Code               string                            `json:"code,omitempty"`        // 最近一次失败的成因码
	At                 time.Time                         `json:"at,omitempty"`          // 最近一次读取的时间（含用户手动点的）
	ProbeSession       string                            `json:"probeSession,omitempty"`
	ProbeReusable      bool                              `json:"probeReusable,omitempty"`
	ProbeNewAt         time.Time                         `json:"probeNewAt,omitzero"`
	CLIVer             string                            `json:"cliVer,omitempty"` // 读的时候那个 CLI 的版本；变了即到期
	PermissionFailures map[string]permissionStartFailure `json:"permissionFailures,omitempty"`
}

// failed 报告最近一次读取是不是没读成（没清单，或结局不是 ok）。
func (r agentModelsRecord) failed() bool {
	return r.Status != "" && (r.Status != wire.AgentRunOptionsOK || len(r.Models) == 0)
}

type agentModelsFile struct {
	Agents map[string]agentModelsRecord `json:"agents"`
}

// agentModelsCache 是各智能体上次读到的清单与读取时间，整文件原子重写；取不到配置目录时只在内存里。
type agentModelsCache struct {
	mu   sync.Mutex
	path string
	data agentModelsFile
}

func agentModelsPath() string {
	if p := tuiSessionsPath(); p != "" {
		return filepath.Join(filepath.Dir(p), "agent-models.json")
	}
	return ""
}

func newAgentModelsCache() *agentModelsCache {
	c := &agentModelsCache{path: agentModelsPath(), data: agentModelsFile{Agents: map[string]agentModelsRecord{}}}
	if c.path == "" {
		return c
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return c
	}
	var loaded agentModelsFile
	if json.Unmarshal(raw, &loaded) == nil && loaded.Agents != nil {
		for agent := range loaded.Agents {
			if planRunOptions(wire.VendorOf(agent)) {
				delete(loaded.Agents, agent)
			}
		}
		c.data = loaded
	}
	return c
}

// due 只看读取身份与失败退避；旧文件身份未知，保留清单并读一次。
func (c *agentModelsCache) due(agent, cliVer string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.data.Agents[agent]
	if !ok || rec.ReaderRev != modelsReaderRev {
		return true
	}
	if cliVer != "" && rec.CLIVer != "" && cliVer != rec.CLIVer {
		return true
	}
	if acpModelsHandshake(wire.VendorOf(agent)) && rec.Status == wire.AgentRunOptionsOK {
		if rec.ProbeNewAt.IsZero() {
			return true
		}
		if rec.ProbeReusable && now.Sub(rec.ReadAt) >= acpModelsSoftTTL {
			return true
		}
	}
	return rec.failed() && now.Sub(rec.ReadAt) >= modelsRetryAfter(rec.Fails)
}

func (c *agentModelsCache) probeState(agent string) acpProbeState {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.data.Agents[agent]
	return acpProbeState{session: rec.ProbeSession, reusable: rec.ProbeReusable, newAt: rec.ProbeNewAt}
}

func (c *agentModelsCache) setProbeState(agent string, state acpProbeState) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.data.Agents[agent]
	rec.ProbeSession, rec.ProbeReusable, rec.ProbeNewAt = state.session, state.reusable, state.newAt
	c.data.Agents[agent] = rec
	return c.flushLocked()
}

// states 返回每个读过的智能体最近一次读取的结局（没有结局记录的老文件不出现）。
func (c *agentModelsCache) states() map[string]wire.ModelsRead {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]wire.ModelsRead, len(c.data.Agents))
	for agent, rec := range c.data.Agents {
		if rec.Status == "" {
			continue
		}
		status, code := rec.Status, rec.Code
		if status == wire.AgentRunOptionsOK && len(rec.Models) == 0 {
			status, code = wire.AgentRunOptionsUnavailable, "empty_list"
		}
		out[agent] = wire.ModelsRead{Status: status, Code: code, At: rec.At, CLIVer: rec.CLIVer}
	}
	return out
}

// setEfforts 把这次读到的思考深度记在清单所属的记录上。只在记录里的清单正是这次读到的那一份时才写，
// 被残缺保护挡下的读取不会把深度写到别人的清单上。
func (c *agentModelsCache) setEfforts(agent string, models, efforts []string, modelEfforts map[string][]string) {
	c.mu.Lock()
	rec, ok := c.data.Agents[agent]
	if !ok || rec.Status != wire.AgentRunOptionsOK || !slices.Equal(rec.Models, models) {
		c.mu.Unlock()
		return
	}
	rec.Efforts = append([]string(nil), efforts...)
	rec.ModelEfforts = copyModelEfforts(modelEfforts)
	c.data.Agents[agent] = rec
	c.mu.Unlock()
	c.flush()
}

// effortsOf 返回落盘的深度：扁平档位与按模型的档位。
func (c *agentModelsCache) effortsOf() (map[string][]string, map[string]map[string][]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	flat, per := map[string][]string{}, map[string]map[string][]string{}
	for agent, rec := range c.data.Agents {
		if len(rec.Models) == 0 {
			continue
		}
		if len(rec.Efforts) > 0 {
			flat[agent] = append([]string(nil), rec.Efforts...)
		}
		if len(rec.ModelEfforts) > 0 {
			per[agent] = copyModelEfforts(rec.ModelEfforts)
		}
	}
	return flat, per
}

// pruneModelGroups 只留清单里还在的取值的分组。
func pruneModelGroups(groups map[string]wire.ModelGroup, models []string) map[string]wire.ModelGroup {
	var out map[string]wire.ModelGroup
	for _, model := range models {
		if group, ok := groups[model]; ok {
			if out == nil {
				out = make(map[string]wire.ModelGroup, len(groups))
			}
			out[model] = group
		}
	}
	return out
}

// setGroups 把这次读到的选项自带分组记在清单所属的记录上（理由同 setEfforts：只写给正是这份清单的记录）。
func (c *agentModelsCache) setGroups(agent string, models []string, groups map[string]wire.ModelGroup) {
	c.mu.Lock()
	rec, ok := c.data.Agents[agent]
	if !ok || rec.Status != wire.AgentRunOptionsOK || !slices.Equal(rec.Models, models) {
		c.mu.Unlock()
		return
	}
	rec.ModelGroups = pruneModelGroups(groups, models)
	c.data.Agents[agent] = rec
	c.mu.Unlock()
	c.flush()
}

// groupsOf 返回这一家落盘的选项自带分组（原生值 -> 分组）；缓存为空 / 没有记录返回 nil。
func (c *agentModelsCache) groupsOf(agent string) map[string]wire.ModelGroup {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.data.Agents[agent].ModelGroups)
}

// dropStaleCatalogs 作废没有当前写法版本的旧缓存：清单、标签、深度、分组与上次读取的结局都清掉，
// 并让它立刻到期重读；探测会话、二进制指纹、权限拒绝记录不动。
func (c *agentModelsCache) dropStaleCatalogs() {
	c.mu.Lock()
	changed := false
	for agent, rec := range c.data.Agents {
		if rec.CatalogRev == modelsCatalogRev {
			continue
		}
		rec.Models, rec.Efforts, rec.ModelLabels, rec.ModelEfforts, rec.ModelGroups = nil, nil, nil, nil, nil
		rec.Status, rec.Code, rec.ReaderRev, rec.CatalogRev = "", "", "", modelsCatalogRev
		c.data.Agents[agent] = rec
		changed = true
	}
	if changed {
		_ = c.flushLocked()
	}
	c.mu.Unlock()
}

func copyModelEfforts(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for model, list := range in {
		out[model] = append([]string{}, list...)
	}
	return out
}

func (c *agentModelsCache) has(agent string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.data.Agents[agent]
	return ok
}

// models 返回所有读到过的非空清单（到期不等于作废：旧清单继续可用，直到新的读到）。
func (c *agentModelsCache) models() map[string][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string][]string, len(c.data.Agents))
	for agent, rec := range c.data.Agents {
		if len(rec.Models) > 0 {
			out[agent] = append([]string(nil), rec.Models...)
		}
	}
	return out
}

// record 记一次读取。成功且有清单：覆盖清单、失败计数清零；否则**不抹掉上次读到的清单**，失败计数加一。
// manual=true 是用户手动点的读取：只更新结局，不动退避的起点与计数（他马上还会再点，不该被间隔挡住，
// 也不该因为他多点了几次就把自动重试推得更远）。
func (c *agentModelsCache) record(agent string, models []string, status, code, cliVer string, manual bool, now time.Time, labels ...map[string]string) {
	c.mu.Lock()
	rec := c.data.Agents[agent]
	if status == wire.AgentRunOptionsOK && len(models) == 0 {
		status, code = wire.AgentRunOptionsUnavailable, "empty_list"
	}
	good := status == wire.AgentRunOptionsOK && len(models) > 0
	if good {
		rec.Models = append([]string(nil), models...)
		rec.ModelLabels = nil
		if len(labels) > 0 {
			for _, model := range models {
				if label := labels[0][model]; label != "" {
					if rec.ModelLabels == nil {
						rec.ModelLabels = make(map[string]string)
					}
					rec.ModelLabels[model] = label
				}
			}
		}
		rec.Efforts, rec.ModelEfforts = nil, nil // 深度跟着清单走：新清单的深度由紧接着的 setEfforts 写入
		rec.ModelGroups = pruneModelGroups(rec.ModelGroups, models)
		rec.Fails = 0
	}
	if !manual || good {
		rec.ReadAt, rec.Version = now.UTC(), buildOptions.Version
		if !good {
			rec.Fails++
		}
	}
	rec.Status, rec.Code, rec.At = status, code, now.UTC()
	if good || !manual {
		rec.ReaderRev, rec.CLIVer, rec.CatalogRev = modelsReaderRev, cliVer, modelsCatalogRev
		if version := permissionCLIVersion(cliVer); version != "" {
			for key := range rec.PermissionFailures {
				if !strings.HasPrefix(key, version+"/") {
					delete(rec.PermissionFailures, key)
				}
			}
		}
	}
	if good {
		rec.Code = ""
	}
	c.data.Agents[agent] = rec
	_ = c.flushLocked()
	c.mu.Unlock()
}

// flush 把当前记录写回磁盘（失败静默：缓存只是加速，丢了就重读）。
func (c *agentModelsCache) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.flushLocked()
}

func (c *agentModelsCache) flushLocked() error {
	if c.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(c.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

// seedModelsFromCache 把落盘的清单与读取结局盖回能力集（启动时调一次）。
func (l *RelayLink) seedModelsFromCache() {
	if l.modelsCache == nil {
		return
	}
	l.modelsCache.dropStaleCatalogs()
	cached := l.modelsCache.models()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ttyModels == nil {
		l.ttyModels = make(map[string][]string, len(cached))
	}
	for agent, list := range cached {
		l.ttyModels[agent] = list
	}
	// 落盘的思考深度跟清单一起盖回来：重启后不必重读也能按所选模型给档位。
	flat, per := l.modelsCache.effortsOf()
	if len(flat) > 0 && l.ttyEfforts == nil {
		l.ttyEfforts = make(map[string][]string, len(flat))
	}
	for agent, list := range flat {
		if !planRunOptions(wire.VendorOf(agent)) {
			l.ttyEfforts[agent] = list
		}
	}
	if len(per) > 0 && l.ttyModelEfforts == nil {
		l.ttyModelEfforts = make(map[string]map[string][]string, len(per))
	}
	for agent, table := range per {
		l.ttyModelEfforts[agent] = table
	}
	l.agents = l.overlayModels(l.agents)
}

func (c *agentModelsCache) modelLabels(agent string, models []string) (map[string]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.data.Agents[agent]
	if !ok || !slices.Equal(rec.Models, models) {
		return nil, false
	}
	return maps.Clone(rec.ModelLabels), true
}

// overlayModels 把「起 PTY 问出来的」清单与最近一次读取的结局盖到能力集上，返回新的一份。调用方持 l.mu。
func (l *RelayLink) overlayModels(agents []wire.AgentInfo) []wire.AgentInfo {
	agents = applyTTYModels(agents, l.ttyModels)
	agents = applyModelEfforts(agents, l.ttyModelEfforts)
	agents = applyFlatEfforts(agents, l.ttyEfforts)
	if l.modelsCache == nil {
		return agents
	}
	agents = slices.Clone(agents)
	for i := range agents {
		if agents[i].Custom != nil {
			continue
		}
		if labels, ok := l.modelsCache.modelLabels(agents[i].Name, agents[i].Models); ok {
			agents[i].ModelLabels = labels
		}
		vendor := wire.VendorOf(agents[i].Name)
		sandbox := l.sandboxStates[agents[i].Name]
		failures := permissionStartFailures{cache: l.modelsCache, fingerprint: sandbox.fingerprint}
		if sandbox.fingerprint != "" && agents[i].Installed {
			agents[i].Sandbox = sandbox.sandboxState(failures.refused(vendor, permissionCLIVersion(agents[i].Version), "auto"))
		} else {
			agents[i].Sandbox = nil
		}
		if agents[i].Caps == nil {
			continue
		}
		caps := *agents[i].Caps
		caps.AutoApproval = agentAutoApproval(vendor, agents[i].Version, failures, l.cfg.PermissionModeEnabled(vendor))
		agents[i].Caps = &caps
	}
	states := l.modelsCache.states()
	for agent := range l.modelsQueued {
		state := states[agent]
		state.Reading = true
		states[agent] = state
	}
	for agent := range l.runOptionsProbing {
		state := states[agent]
		state.Reading = true
		states[agent] = state
	}
	// Clear a previous transient Reading flag when a read has finished without a cached result.
	for _, info := range agents {
		if _, ok := states[info.Name]; !ok && info.ModelsRead != nil {
			state := *info.ModelsRead
			state.Reading = false
			states[info.Name] = state
		}
	}
	return applyModelsRead(agents, states)
}

func applyFlatEfforts(agents []wire.AgentInfo, efforts map[string][]string) []wire.AgentInfo {
	if len(efforts) == 0 {
		return agents
	}
	out := append([]wire.AgentInfo(nil), agents...)
	for i := range out {
		if list, ok := efforts[out[i].Name]; ok && !planRunOptions(wire.VendorOf(out[i].Name)) && len(out[i].Efforts) == 0 {
			out[i].Efforts = append([]string(nil), list...)
		}
	}
	return out
}

// applyModelEfforts 把随模型清单读到的按模型档位盖到能力集上，返回**新的一份**。
// 只覆盖本来就有这一项的厂商；其它厂商保持原样（不把空 map 塞给不需要的家）。
func applyModelEfforts(agents []wire.AgentInfo, efforts map[string]map[string][]string) []wire.AgentInfo {
	if len(efforts) == 0 {
		return agents
	}
	out := append([]wire.AgentInfo(nil), agents...)
	for i := range out {
		values, ok := efforts[out[i].Name]
		if !ok {
			continue
		}
		copied := make(map[string][]string, len(values))
		for model, list := range values {
			copied[model] = append([]string{}, list...) // 空数组 = 这个模型不能调深度，不能退化成 nil
		}
		out[i].ModelEfforts = copied
	}
	return out
}

// applyModelsRead 把各智能体最近一次读可选模型的结局盖到能力集上，返回**新的一份**（理由同 applyTTYModels）。
func applyModelsRead(agents []wire.AgentInfo, states map[string]wire.ModelsRead) []wire.AgentInfo {
	if len(states) == 0 {
		return agents
	}
	out := append([]wire.AgentInfo(nil), agents...)
	for i := range out {
		if state, found := states[out[i].Name]; found {
			copied := state
			out[i].ModelsRead = &copied
		}
	}
	return out
}

// readAgentModels 读一次这个智能体的可选模型：有「列模型」子命令的先走它，没有再起 PTY 问（十几秒）。
func (l *RelayLink) readAgentModels(ctx context.Context, agent, bin string, labels ...*map[string]string) (models []string, status, code string, modelEfforts map[string][]string) {
	vendor := wire.VendorOf(agent)
	if acpModelsHandshake(vendor) {
		if l.modelsCache == nil || l.modelsCache.path == "" {
			return nil, wire.AgentRunOptionsUnavailable, "handshake_failed", nil
		}
		spec := AgentSpec{Bin: bin}
		failures := permissionStartFailures{cache: l.modelsCache, changed: l.emitModelsReading}
		if l.cfg != nil {
			spec.ExtraArgs = l.cfg.AgentSpecFor(vendor).ExtraArgs
		}
		if agentRows[vendor].tty.sandboxUserns && runtime.GOOS == "linux" {
			if l.cfg != nil {
				spec = l.cfg.AgentSpecFor(vendor)
			}
			failures.changed = nil // storeReadModels publishes the probe result and sandbox state together.
			failures.sandboxProbe = func(bin string) (string, sandboxDetection, bool) {
				return l.scanSandboxSupport(agent, bin, true)
			}
		}
		probeCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		result := probeACPModels(probeCtx, vendor, spec, l.modelsCache.probeState(agent), func(state acpProbeState) {
			if err := l.modelsCache.setProbeState(agent, state); err != nil {
				cancel()
				l.log.Warn("ACP 探测会话状态落盘失败", zap.String("agent", agent))
			}
		}, failures)
		if len(labels) > 0 && labels[0] != nil {
			*labels[0] = result.modelLabels
		}
		// 选项自带的分组交给紧随其后的 storeReadModels 一起落盘（同一家同时只有一个读取在跑）。
		l.mu.Lock()
		if l.acpGroups == nil {
			l.acpGroups = make(map[string]map[string]wire.ModelGroup, 2)
		}
		l.acpGroups[agent] = result.groups
		l.mu.Unlock()
		return result.models, result.status, result.code, result.modelEfforts
	}
	if catalogFor := modelCatalog(vendor); catalogFor != nil {
		l.mu.Lock()
		var version string
		for _, info := range l.agents {
			if info.Name == agent {
				version = info.Version
				break
			}
		}
		l.mu.Unlock()
		if catalog, ok := catalogFor(version); ok {
			return catalog, wire.AgentRunOptionsOK, "", nil
		}
	}
	models = probeAgentModelsByCommand(ctx, agent, bin)
	if len(models) > 0 {
		return models, wire.AgentRunOptionsOK, "", nil
	}
	probe := l.ttyProbe
	if probe == nil {
		var names *map[string]string
		if len(labels) > 0 {
			names = labels[0]
		}
		models, status, code = probeAgentRunOptionsTTY(ctx, agent, bin, nil, names)
		return models, status, code, nil
	}
	models, status, code = probe(ctx, agent, bin, nil)
	return models, status, code, nil
}

// storeReadModels 记下一次读取的结局，并把它盖进覆盖层、补一次 agents-updated、落盘。
// 失败也要补发：relay 与网页靠它知道「读了、没读成、为什么」，不能只在成功时才吭声。
// manual=true 是用户手动点的读取（见 agentModelsCache.record）。
func (l *RelayLink) storeReadModels(agent, cliVer string, models []string, status, code string, manual bool, now time.Time, efforts []string, modelEfforts map[string][]string, labels ...map[string]string) {
	l.mu.Lock()
	delete(l.runOptionsProbing, agent)
	delete(l.modelsQueued, agent)
	agents := l.storeReadModelsLocked(agent, cliVer, models, status, code, manual, now, efforts, modelEfforts, labels...)
	l.mu.Unlock()
	l.emitReadModels(agents)
	l.startSandboxProbe(agent)
}

func (l *RelayLink) storeReadModelsLocked(agent, cliVer string, models []string, status, code string, manual bool, now time.Time, efforts []string, modelEfforts map[string][]string, labels ...map[string]string) []wire.AgentInfo {
	if l.modelsCache != nil {
		l.modelsCache.record(agent, models, status, code, cliVer, manual, now, labels...)
		if status == wire.AgentRunOptionsOK && len(models) > 0 && (len(efforts) > 0 || len(modelEfforts) > 0) {
			l.modelsCache.setEfforts(agent, models, efforts, modelEfforts)
		}
		if groups, read := l.acpGroups[agent]; read && status == wire.AgentRunOptionsOK && len(models) > 0 {
			l.modelsCache.setGroups(agent, models, groups)
		}
	}
	delete(l.acpGroups, agent)
	if status == wire.AgentRunOptionsOK && len(models) > 0 {
		if l.ttyModels == nil {
			l.ttyModels = make(map[string][]string, 2)
		}
		l.ttyModels[agent] = append([]string(nil), models...)
	}
	if status == wire.AgentRunOptionsOK && len(models) > 0 && len(efforts) > 0 && !planRunOptions(wire.VendorOf(agent)) {
		if l.ttyEfforts == nil {
			l.ttyEfforts = make(map[string][]string, 2)
		}
		l.ttyEfforts[agent] = append([]string(nil), efforts...)
	}
	if status == wire.AgentRunOptionsOK && len(models) > 0 && (len(modelEfforts) > 0 || acpModelsHandshake(wire.VendorOf(agent))) {
		if l.ttyModelEfforts == nil {
			l.ttyModelEfforts = make(map[string]map[string][]string, 2)
		}
		copied := make(map[string][]string, len(modelEfforts))
		for model, list := range modelEfforts {
			copied[model] = append([]string{}, list...) // 空数组 = 这个模型不能调深度，不能退化成 nil
		}
		l.ttyModelEfforts[agent] = copied
	}
	l.agents = l.overlayModels(l.agents)
	return l.agents
}

func (l *RelayLink) observeACPSessionModels(agent string, models []string) {
	if len(models) == 0 {
		return
	}
	l.mu.Lock()
	if slices.Equal(l.ttyModels[agent], models) {
		l.mu.Unlock()
		return
	}
	var version string
	for _, info := range l.agents {
		if info.Name == agent {
			version = info.Version
			break
		}
	}
	delete(l.modelsQueued, agent)
	agents := l.storeReadModelsLocked(agent, version, models, wire.AgentRunOptionsOK, "", false, time.Now(), nil, l.ttyModelEfforts[agent])
	l.mu.Unlock()
	l.emitReadModels(agents)
}

func (l *RelayLink) emitReadModels(agents []wire.AgentInfo) {
	if frame, err := wire.NewFrame(wire.TypeAgentsUpdated, l.reportedCustomAgents(agents)); err == nil {
		l.emit(frame)
	}
}

// RefreshModelsIfDue 读所有「该读」的智能体的清单（逐个、串行）。该读 = 装了、有 PTY 读法，且
// （从没读过而能力集里也没有清单，或已记录过而到期）。help / 子命令就列得出清单的家（codebuddy、opencode…）不在此列。
func (l *RelayLink) RefreshModelsIfDue(ctx context.Context, now time.Time) {
	if l.modelsCache == nil {
		return
	}
	l.mu.Lock()
	if l.modelsRefreshing {
		l.mu.Unlock()
		return
	}
	l.modelsRefreshing = true
	agents := append([]wire.AgentInfo(nil), l.agents...)
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.modelsRefreshing = false
		l.mu.Unlock()
	}()
	for _, info := range agents {
		l.refreshSandboxSupport(info.Name)
	}
	agents = l.refreshModelsBinaryVersions(ctx, agents)
	sort.SliceStable(agents, func(i, j int) bool { return agents[i].Name < agents[j].Name })
	for _, info := range agents {
		if ctx.Err() != nil {
			return
		}
		if !info.Installed || info.Path == "" {
			continue
		}
		if planRunOptions(wire.VendorOf(info.Name)) {
			// A DSH process requires a fresh relay-authored plan; relay requests drive its model reads.
			continue
		}
		vendor := wire.VendorOf(info.Name)
		acpRead := acpModelsHandshake(vendor)
		_, ttyRead := ttyContractFor(vendor)
		if !autoReadsModels(vendor) || !acpRead && (!ttyRead || !wire.InteractiveModelSupported(info.Name)) {
			continue
		}
		known := l.modelsCache.has(info.Name)
		if !acpRead && !known && len(info.Models) > 0 {
			continue // 常规探测（help / 子命令）已经给出清单
		}
		l.mu.Lock()
		sandboxDue := l.sandboxProbes[info.Name]
		l.mu.Unlock()
		if !sandboxDue && !l.modelsCache.due(info.Name, info.Version, now) {
			continue
		}
		l.mu.Lock()
		_, _, reserved := l.reserveRunOptionsProbeLocked(info.Name)
		l.mu.Unlock()
		if !reserved {
			continue
		}
		if !sandboxDue {
			l.emitModelsReading()
		}
		if catalogFor := modelCatalog(wire.VendorOf(info.Name)); catalogFor != nil {
			models, ok := catalogFor(info.Version)
			status, code := wire.AgentRunOptionsOK, ""
			if !ok {
				status, code = wire.AgentRunOptionsUnavailable, wire.ModelsCatalogStale
			}
			l.storeReadModels(info.Name, info.Version, models, status, code, false, now, nil, nil)
			continue
		}
		readCtx, cancel := context.WithTimeout(ctx, agentModelsReadTimeout(vendor))
		var labels map[string]string
		models, status, code, modelEfforts := l.readAgentModels(readCtx, info.Name, info.Path, &labels)
		cancel()
		l.log.Info("自动读取可选模型", zap.String("agent", info.Name), zap.String("status", status),
			zap.String("code", code), zap.Int("models", len(models)))
		l.storeReadModels(info.Name, info.Version, models, status, code, false, now, nil, modelEfforts, labels)
	}
}

// scanSandboxSupport serializes observations from the timer, probe and admin
// callback. The first probe for a new fingerprint starts a fresh ACP session.
func (l *RelayLink) scanSandboxSupport(agent, bin string, probing bool) (string, sandboxDetection, bool) {
	l.sandboxScanMu.Lock()
	bin, state := l.sandboxFS.orSystem().sandboxLaunchBin(wire.VendorOf(agent), bin)
	l.mu.Lock()
	previous := l.sandboxStates[agent]
	changed := previous.fingerprint != state.fingerprint
	if previous != state {
		if l.sandboxStates == nil {
			l.sandboxStates = make(map[string]sandboxDetection)
		}
		l.sandboxStates[agent] = state
	}
	if changed && bin != "" && l.modelsCache != nil && l.modelsCache.path != "" {
		if l.sandboxProbes == nil {
			l.sandboxProbes = make(map[string]bool)
		}
		l.sandboxProbes[agent] = true
	}
	pending := l.sandboxProbes[agent]
	if probing || bin == "" {
		delete(l.sandboxProbes, agent)
	}
	var emit []wire.AgentInfo
	if !probing && previous != state && (!pending || bin == "") {
		l.agents = l.overlayModels(l.agents)
		emit = l.agents
	}
	l.mu.Unlock()
	l.sandboxScanMu.Unlock()
	if emit != nil {
		l.emitReadModels(emit)
	}
	return bin, state, pending
}

func (l *RelayLink) refreshSandboxSupport(agent string) string {
	vendor := wire.VendorOf(agent)
	if runtime.GOOS != "linux" || !agentRows[vendor].tty.sandboxUserns {
		return ""
	}
	var bin string
	for _, info := range l.currentAgents() {
		if wire.VendorOf(info.Name) == vendor && info.Custom == nil {
			agent = info.Name
			if info.Installed && info.Path != "" {
				bin = info.Path
				if l.cfg != nil {
					bin = l.cfg.AgentSpecFor(vendor).Bin
				}
			}
			break
		}
	}
	l.scanSandboxSupport(agent, bin, false)
	return agent
}

func (l *RelayLink) startSandboxProbe(agent string) {
	l.mu.Lock()
	if !l.sandboxProbes[agent] {
		l.mu.Unlock()
		return
	}
	bin, efforts, reserved := l.reserveRunOptionsProbeLocked(agent)
	l.mu.Unlock()
	if reserved {
		go l.runAgentRunOptionsProbe(wire.AgentRunOptionsRequest{}, agent, bin, efforts)
	}
}

// scheduleModelsRefresh 在连上 relay 后稍等片刻先读一轮，之后每隔 modelsRefreshTick 复查有没有到期的
// （失败退避的 10 分钟 / 1 小时 / 6 小时要靠这个节拍兑现，只在连接时读一次等于永远不重试）。
// 随连接的 ctx 结束；重连会重新起一个。
func (l *RelayLink) scheduleModelsRefresh(ctx context.Context) {
	l.queueModelsRead()
	l.emitModelsReading()
	defer func() { l.mu.Lock(); l.modelsQueued = nil; l.mu.Unlock(); l.emitModelsReading() }()

	timer := time.NewTimer(modelsRefreshStartDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		l.RefreshModelsIfDue(ctx, time.Now())
		timer.Reset(modelsRefreshTick)
	}
}

// emitModelsReading publishes daemon-authored transient state, never an inferred relay state.
func (l *RelayLink) emitModelsReading() {
	l.mu.Lock()
	l.agents = l.overlayModels(l.agents)
	agents := l.agents
	l.mu.Unlock()
	if frame, err := wire.NewFrame(wire.TypeAgentsUpdated, l.reportedCustomAgents(agents)); err == nil {
		l.emit(frame)
	}
}

// Stat follows symlinks. Inode is optional on platforms whose FileInfo does not expose it.
func modelsBinaryStamp(bin string) string {
	info, err := os.Stat(bin)
	if err != nil {
		return ""
	}
	var inode uint64
	sys := reflect.ValueOf(info.Sys())
	if sys.Kind() == reflect.Pointer && !sys.IsNil() {
		sys = sys.Elem()
	}
	if sys.IsValid() && sys.Kind() == reflect.Struct {
		v := sys.FieldByName("Ino")
		if v.IsValid() && v.CanUint() {
			inode = v.Uint()
		}
	}
	return fmt.Sprintf("%d:%d:%d", info.Size(), info.ModTime().UnixNano(), inode)
}

func mergeProbedFacts(dst *wire.AgentInfo, fresh wire.AgentInfo) {
	dst.Path, dst.Version, dst.Installed = fresh.Path, fresh.Version, fresh.Installed
	dst.Diagnostic, dst.Conversation = fresh.Diagnostic, fresh.Conversation
	dst.Models, dst.Efforts, dst.ModelEfforts = fresh.Models, fresh.Efforts, fresh.ModelEfforts
	dst.ModelLabels = fresh.ModelLabels
	dst.DefaultModel, dst.DefaultEffort = fresh.DefaultModel, fresh.DefaultEffort
	dst.ReportChannel, dst.LeadCapable, dst.AccountStatus = fresh.ReportChannel, fresh.LeadCapable, fresh.AccountStatus
	dst.Caps, dst.RunIDEcho = fresh.Caps, fresh.RunIDEcho
	dst.Terminal, dst.Readiness, dst.DeliveredOn = fresh.Terminal, fresh.Readiness, fresh.DeliveredOn
	features := maps.Clone(dst.Features)
	for _, key := range [...]string{agentFeatureOpencodeStandalone, agentFeatureOpencodeProbe} {
		if value, ok := fresh.Features[key]; ok {
			if features == nil {
				features = make(map[string]string)
			}
			features[key] = value
		} else {
			delete(features, key)
		}
	}
	dst.Features = features
}

func (l *RelayLink) refreshModelsBinaryVersions(ctx context.Context, agents []wire.AgentInfo) []wire.AgentInfo {
	updatedAgents := false
	for i, info := range agents {
		vendor := wire.VendorOf(info.Name)
		row, _ := rowFor(vendor)
		if !info.Installed || !row.models.autoRead && row.carrierSelect == nil {
			continue
		}
		stamp := modelsBinaryStamp(info.Path)
		l.modelsCache.mu.Lock()
		rec := l.modelsCache.data.Agents[info.Name]
		l.modelsCache.mu.Unlock()
		if stamp == "" || stamp == rec.BinStamp {
			continue
		}
		// Associate the fingerprint with the version probe, never with the end of a model read:
		// a CLI update during that read must still be detected on the next tick.
		probe := l.modelsVersionProbe
		if probe == nil {
			probe = probeOneAgent
		}
		fresh := l.probeAgent(ctx, info.Name, []string{info.Path}, probe)
		if !fresh.Installed {
			continue
		}
		fresh = markDSRAgentCapabilities(markReadinessCapability([]wire.AgentInfo{fresh}))[0]
		mergeProbedFacts(&agents[i], fresh)
		l.modelsCache.mu.Lock()
		rec = l.modelsCache.data.Agents[info.Name]
		if acpModelsHandshake(wire.VendorOf(info.Name)) && rec.BinStamp != "" {
			rec.ReaderRev = ""
		}
		rec.BinStamp = stamp
		l.modelsCache.data.Agents[info.Name] = rec
		l.modelsCache.mu.Unlock()
		l.mu.Lock()
		for j := range l.agents {
			if l.agents[j].Name == info.Name {
				updated := append([]wire.AgentInfo(nil), l.agents...)
				mergeProbedFacts(&updated[j], fresh)
				l.agents = l.overlayModels(updated)
				updatedAgents = true
				break
			}
		}
		l.mu.Unlock()
		l.modelsCache.flush()
	}
	if updatedAgents {
		l.emitReadModels(l.currentAgents())
	}
	return agents
}

func agentModelsReadTimeout(vendor string) time.Duration {
	if acpModelsHandshake(vendor) {
		return acpModelsProbeTimeout + 5*time.Second
	}
	return runOptionsTTYTimeout + 5*time.Second
}

func (l *RelayLink) queueModelsRead() {
	l.mu.Lock()
	l.modelsQueued = map[string]bool{}
	for _, info := range l.agents {
		if info.Installed && info.Path != "" && autoReadsModels(wire.VendorOf(info.Name)) && l.modelsCache != nil && (acpModelsHandshake(wire.VendorOf(info.Name)) || l.modelsCache.has(info.Name) || len(info.Models) == 0) && l.modelsCache.due(info.Name, info.Version, time.Now()) {
			l.modelsQueued[info.Name] = true
		}
	}
	l.mu.Unlock()
}
