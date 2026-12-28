package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"

	"github.com/gin-gonic/gin"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// 安装表接口与「这台电脑上每家编码工具装到哪一步」的读模型。
//
// 安装表是 daemon 编译进产物的那份锁定清单；relay 从同一个 Go 包里读同一份表，
// 所以接口给出的 lockedVersion / kind / source 与 daemon 实际会做的事永远一致——
// 不存在「relay 说能装、daemon 说没这一家」的中间态。

// agentCatalogItem 是 GET /v1/agent-catalog 的一条。不含任何下载地址与校验值：
// relay 只告诉界面「有哪几家、锁的是哪一版、怎么装」，下载源只在 daemon 里。
type agentCatalogItem struct {
	Vendor        string   `json:"vendor"`
	Display       string   `json:"display"`
	Platforms     []string `json:"platforms"`
	LockedVersion string   `json:"lockedVersion"`
	Kind          string   `json:"kind"`
	Source        string   `json:"source"`
}

func agentCatalogItems() ([]agentCatalogItem, error) {
	list, err := agents.Catalog()
	if err != nil {
		return nil, err
	}
	out := make([]agentCatalogItem, 0, len(list))
	for _, l := range list {
		out = append(out, agentCatalogItem{
			Vendor:        l.Vendor,
			Display:       l.Display,
			Platforms:     l.Platforms(),
			LockedVersion: l.Version,
			Kind:          l.KindName(),
			Source:        l.SourceName(),
		})
	}
	return out, nil
}

// getAgentCatalog 是设备页「编码工具」区的静态部分：有哪几家、每家锁的是哪一版。
func (a *App) getAgentCatalog(c *gin.Context) {
	items, err := agentCatalogItems()
	if err != nil {
		// 安装表是发布产物，坏了说明这个 relay 构建本身有问题：如实回码，不返回半张表。
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "catalog_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"agents": items})
}

// agentReportedVersion 把 daemon 上报的版本（探测首行原文，如 `codex-cli 0.167.0`、`2.1.319 (Claude Code)`）
// 按这一家的版本格式解析成不带 v 的 semver。解析不出来就如实回 false，绝不拿整行直接比。
func agentReportedVersion(lock agents.Lock, raw string) (string, bool) {
	v, ok := lock.VersionFromSelfCheck(raw)
	if !ok || !semver.IsValid("v"+v) {
		return "", false
	}
	return v, true
}

// agentVersionBehind 报告已装版本是否低于目标版本；known=false 表示两边至少有一个解析不出来。
func agentVersionBehind(lock agents.Lock, raw, target string) (behind, known bool) {
	v, ok := agentReportedVersion(lock, raw)
	if !ok || !semver.IsValid("v"+target) {
		return false, false
	}
	return semver.Compare("v"+v, "v"+target) < 0, true
}

// installPatchPending 报告 daemon 已明确算出待下补丁：DSH 的配对按 revision 区分，
// 同版本号换 revision 时版本比较看不出落后，只有 daemon 报的 InstallPlan.DownloadBytes 说明
// 本机当前那份不是锁定配对。其余各家的计划只表示安装整包大小，不能据此判待更新。
func installPatchPending(lock agents.Lock, facts AgentInfo) bool {
	if lock.Vendor != agents.SelfVendor || facts.InstallPlan == nil || facts.InstallPlan.DownloadBytes <= 0 {
		return false
	}
	return installSourceOf(facts, true) == wire.AgentInstallSourceManaged
}

// installViewState 把 daemon 的安装事实投影成界面五态（英文码）。
// 与 apps/kite-web/src/util/agentInstall.ts 的 installView() 是同一套口径；
// relay 这一份供智能体工具与预览使用。请求空窗的叠加在调用方做（它不是 daemon 事实）。
func installViewState(facts AgentInfo, lock agents.Lock, lockedVersion string) string {
	switch facts.InstallState {
	case wire.AgentInstallStatePreparing, wire.AgentInstallStateRepairing, wire.AgentInstallStateUpdating:
		return "installing"
	case wire.AgentInstallStateFailed, wire.AgentInstallStateUpdateFailed:
		return "failed"
	case "":
		// 旧 daemon（没有 InstallState）只有 Install 三值。
		switch facts.Install {
		case wire.AgentInstallRequested, wire.AgentInstalling:
			return "installing"
		case wire.AgentInstallFailed:
			return "failed"
		}
	}
	// ready（云鸢那份装好了）或 absent 但电脑上有用户自己装的那份：已装版本低于锁定就是可升级
	// ——锁定版本随云鸢新版前移之后，旧版要如实显示可升级。
	if facts.InstallState != wire.AgentInstallStateReady && !facts.Installed {
		return "not_installed"
	}
	if behind, _ := agentVersionBehind(lock, facts.Version, lockedVersion); behind || installPatchPending(lock, facts) {
		return "update_available"
	}
	return "installed"
}

// installSourceOf 回这一家现在用的是云鸢装的那份（managed）还是用户自己装的那份（self）。
//
// 以 daemon 明确上报的 InstallSource 为准：安装状态说的是云鸢那份装到哪一步，不说现在用的是哪一份
// （标记丢失而目录还在、受管安装失败而自装副本仍在，两者都会不一致）。
// 下面的推导只为没有上报 InstallSource 的旧 daemon 保留；新 daemon 不会走到。
//
// selfOnly 是 DSH：它从不回落到 PATH 里的用户副本（DS-T23），所以只要是它就不是 self。
func installSourceOf(facts AgentInfo, selfOnly bool) string {
	switch facts.InstallSource {
	case wire.AgentInstallSourceManaged, wire.AgentInstallSourceSelf:
		return facts.InstallSource
	}
	// 以下仅旧 daemon。
	switch facts.InstallState {
	case wire.AgentInstallStateReady, wire.AgentInstallStateUpdating,
		wire.AgentInstallStateUpdateFailed, wire.AgentInstallStateRepairing:
		if facts.Installed {
			return wire.AgentInstallSourceManaged
		}
	}
	if !facts.Installed {
		return ""
	}
	if selfOnly {
		return wire.AgentInstallSourceManaged
	}
	return wire.AgentInstallSourceSelf
}

// agentInstallSource 是 installSourceOf 按厂商串定好 selfOnly 的那一份（网页快照与读模型共用）。
func agentInstallSource(facts AgentInfo) string {
	return installSourceOf(facts, wire.VendorOf(facts.Vendor) == agents.SelfVendor)
}

const wbListAgentInstalls = sessiontools.ListAgentInstalls

// agentInstallItem 是一条读模型（智能体工具与网页快照共用）。
type agentInstallItem struct {
	Agent            string                     `json:"agent"`
	Display          string                     `json:"display"`
	State            string                     `json:"state"`
	Reason           string                     `json:"reason,omitempty"`
	InstalledVersion string                     `json:"installedVersion,omitempty"`
	LockedVersion    string                     `json:"lockedVersion,omitempty"`
	Source           string                     `json:"source,omitempty"`
	Download         *wire.UpdateDownload       `json:"download,omitempty"`
	Progress         *wire.AgentInstallProgress `json:"progress,omitempty"`
	RetryAt          int64                      `json:"retryAt,omitempty"`
	// Installable 为真 = 安装表里的一家（云鸢能装 / 升级）；为假 = 用户自己装的、云鸢只读它的版本。
	Installable bool `json:"installable"`
}

// workbenchListAgentInstalls 读一台电脑上安装表里每一家的状态，其后附上电脑上报已装、不在安装表里的家（只读）。
func (a *App) workbenchListAgentInstalls(ctx context.Context, owner, credential string, raw json.RawMessage) (any, error) {
	var args struct {
		MachineID string `json:"machineId"`
		Agent     string `json:"agent"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil || strings.TrimSpace(args.MachineID) == "" {
		return nil, errors.New("invalid_arguments")
	}
	m, err := a.ownedMachine(owner, args.MachineID)
	if err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, m.ID) {
		return nil, errors.New("machine_scope_denied")
	}
	if !m.Online {
		return nil, errors.New(installCodeOffline)
	}
	list, err := agents.Catalog()
	if err != nil {
		return nil, errors.New("catalog_unavailable")
	}
	byVendor := map[string]AgentInfo{}
	for _, ag := range m.ReportedAgents {
		byVendor[ag.Vendor] = ag
	}
	// 不在安装表、电脑上报已装的家：按登记表顺序，只读。
	var selfOwned []agentInstallItem
	for _, spec := range wire.SupportedVendors {
		if _, ok := agents.Lookup(spec.Vendor); ok {
			continue
		}
		if facts := byVendor[spec.Vendor]; facts.Installed {
			selfOwned = append(selfOwned, agentInstallItem{Agent: spec.Vendor, Display: spec.Display, State: "installed", InstalledVersion: facts.Version, Source: wire.AgentInstallSourceSelf})
		}
	}
	filter := ""
	if strings.TrimSpace(args.Agent) != "" {
		filter = wire.VendorOf(args.Agent)
		if _, ok := agents.Lookup(filter); !ok {
			for _, it := range selfOwned {
				if it.Agent == filter {
					return map[string]any{"machineId": m.ID, "agents": []agentInstallItem{it}}, nil
				}
			}
			return nil, errors.New("not_installable")
		}
	}
	items := make([]agentInstallItem, 0, len(list))
	for _, lock := range list {
		if filter != "" && lock.Vendor != filter {
			continue
		}
		facts := byVendor[lock.Vendor]
		locked := lock.Version
		if facts.InstallVersion != "" {
			locked = facts.InstallVersion
		}
		item := agentInstallItem{
			Download:         copyUpdateDownload(facts.InstallDownload),
			Agent:            lock.Vendor,
			Display:          lock.Display,
			State:            installViewState(facts, lock, locked),
			LockedVersion:    locked,
			InstalledVersion: facts.Version,
			Source:           installSourceOf(facts, lock.Vendor == agents.SelfVendor),
			Installable:      true,
		}
		if v, ok := agentReportedVersion(lock, facts.Version); ok {
			item.InstalledVersion = v
		}
		// relay 的请求空窗也要算「安装中」：帧已发出、daemon 还没上报接住的那一段，无论原来是未安装、
		// 可升级、改用云鸢维护的版本还是失败重试，第二个请求都不能看到旧状态而再下发一帧。
		overlay := item.State != "installing" && a.agentInstallInflight(m.ID, lock.Vendor)
		if overlay {
			item.State = "installing"
		}
		if item.State == "failed" {
			item.Reason = facts.InstallReason
		}
		if item.State == "installing" && !overlay {
			item.Progress = copyInstallProgress(facts.InstallProgress)
		}
		// 失败后的自动重试时间（下载退避）只在 daemon 说了「会再试」时给；已经有人点了重试就不再报旧的时间。
		if !overlay && (item.State == "failed" || item.State == "installing") {
			item.RetryAt = facts.InstallRetryAt
		}
		items = append(items, item)
	}
	if filter == "" {
		items = append(items, selfOwned...)
	}
	return map[string]any{"machineId": m.ID, "agents": items}, nil
}
