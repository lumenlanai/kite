package relay

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// ── 记忆的 web 面─────────────────────────────
//
// 用户对记忆的控制权：看 / 改 / 停用 / 删 / 关 / 导出。
// **关只关上下文层**——事实层没有开关，只能逐条改删（里程碑 README §记忆分两层）。
//
// 🔴 relay 只回码不回文案：服务端没有账号语言这个概念。失效原因、空态说明这些
// 一律由前端按码查文案（红线）。

const memoryAPITimeout = 6 * time.Second

// memoryFactsResponse 是「项目与目录」那一页的数据：事实层用表格呈现。
type memoryFactsResponse struct {
	Projects []memoryFactProject `json:"projects"`
}

type memoryFactProject = ext.MemoryFactProject

type memoryFactWorkspace = ext.MemoryFactWorkspace

func (a *App) getMemoryFacts(c *gin.Context) {
	if delegatedTicket(c) && !a.humanActionIdentity(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "scope_denied"})
		return
	}
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	out, err := a.memoryFactsFor(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) memoryFactsFor(ctx context.Context, owner string) (memoryFactsResponse, error) {
	projects, err := a.codeProjects.ListProjects(ctx, owner)
	if err != nil {
		return memoryFactsResponse{}, err
	}
	out := memoryFactsResponse{Projects: make([]memoryFactProject, 0, len(projects))}
	byProject, err := a.workspacesByProject(ctx, owner)
	if err != nil {
		return memoryFactsResponse{}, err
	}
	for _, project := range projects {
		workspaces := byProject[project.ID]
		row := memoryFactProject{
			ID: project.ID, DisplayName: project.DisplayName, Aliases: project.Aliases,
			Remote:     project.Fingerprint,
			Workspaces: make([]memoryFactWorkspace, 0, len(workspaces)),
		}
		for _, ws := range workspaces {
			entry := memoryFactWorkspace{
				MachineID: ws.MachineID, MachineName: a.machineDisplayName(ws.MachineID),
				Path: ws.Path,
			}
			if ws.LastUsedAt != nil {
				entry.LastUsedAt = ws.LastUsedAt.UTC().Format(time.RFC3339)
			}
			if !a.hub.DaemonOnline(ws.MachineID) {
				entry.Stale, entry.StaleReason = true, "machine_offline"
			}
			row.Workspaces = append(row.Workspaces, entry)
		}
		out.Projects = append(out.Projects, row)
	}
	return out, nil
}

type patchMemoryProjectBody struct {
	DisplayName string   `json:"displayName,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
}

func (a *App) patchMemoryProject(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body patchMemoryProjectBody
	if c.ShouldBindJSON(&body) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	project, err := a.codeProjects.UpdateProject(ctx, actor, c.Param("id"), body.DisplayName, body.Aliases)
	if errors.Is(err, errCodeProjectNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	a.auditMemoryWrite(actor, "", "project", project.ID, project.DisplayName)
	c.JSON(http.StatusOK, project)
}

func (a *App) deleteMemoryProject(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	id := c.Param("id")
	if err := a.codeProjects.DeleteProject(ctx, actor, id); err != nil {
		if errors.Is(err, errCodeProjectNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	a.auditMemoryForget(actor, "project", id)
	c.Status(http.StatusNoContent)
}

type deleteMemoryWorkspaceBody struct {
	MachineID string `json:"machineId"`
	Path      string `json:"path"`
}

func (a *App) deleteMemoryWorkspace(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body deleteMemoryWorkspaceBody
	if c.ShouldBindJSON(&body) != nil ||
		strings.TrimSpace(body.MachineID) == "" || strings.TrimSpace(body.Path) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	if err := a.codeProjects.ForgetWorkspace(ctx, actor, body.MachineID, body.Path); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	a.auditMemoryForget(actor, "workspace", body.MachineID+":"+body.Path)
	c.Status(http.StatusNoContent)
}

// ── 上下文层 ────────────────────────────────────────────────────────────────

type memoryContextResponse struct {
	Directories []MemoryDirectory `json:"directories"`
	Library     []map[string]any  `json:"library"`
	// Enabled 关着时前端照样把这一格显示出来，只是下面三类改成说明 + 开关。
	// **关掉时这一格仍在**——把功能藏起来会让人以为坏了。
	Enabled  bool           `json:"enabled"`
	Settings MemorySettings `json:"settings"`
	Entries  []MemoryEntry  `json:"entries"`
	// Counts 是左栏每一类的条数：有内容显实心点，没有显空心点。
	Counts            map[string]int `json:"counts"`
	DigestBlockedCode string         `json:"digestBlockedCode,omitempty"`
}

func (a *App) getMemoryContext(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	settings, err := a.memories.GetSettings(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	// 停用的条目也要列出来：用户要看得到自己停用过什么，才谈得上再打开。
	entries, err := a.memories.List(ctx, actor, MemoryCategory(c.Query("category")), true)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	counts := map[string]int{}
	for _, category := range memoryCategoryOrder {
		counts[string(category)] = 0
	}
	for _, entry := range entries {
		if entry.State == MemoryStateActive {
			counts[string(entry.Category)]++
		}
	}
	// 陈旧的「正在整理」在交给界面之前就抹掉：界面只认「有没有值」，
	// 判断陈旧这件事收敛在一处，不在前端再写一遍。
	normalizeMemoryDigestState(&settings, time.Now())
	facts, err := a.memoryFactsFor(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	dirs, err := a.memories.ListDirectories(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	response := memoryContextResponse{
		Enabled: settings.ContextEnabled, Settings: settings, Entries: entries, Counts: counts, Directories: dirs, Library: memoryDirectoryIndex(entries, dirs, facts.Projects...),
	}
	if a.hasTeamPolicy() {
		if _, _, _, _, err := a.teamMemoryDigestTarget(ctx, actor); err != nil {
			response.DigestBlockedCode = err.Error()
		}
	}
	c.JSON(http.StatusOK, response)
}

type putMemorySettingsBody struct {
	ContextEnabled bool   `json:"contextEnabled"`
	AgentMachineID string `json:"agentMachineId,omitempty"`
	Agent          string `json:"agent,omitempty"`
	Cadence        string `json:"cadence"`
	Revision       uint64 `json:"revision"`
	// PurgeOnDisable：关掉这一层时顺手把已经读出来的清掉。
	// 界面会问一句「已经读出来的要不要一起清掉」，这里如实执行用户的回答。
	PurgeOnDisable bool `json:"purgeOnDisable,omitempty"`
}

func (a *App) putMemorySettings(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body putMemorySettingsBody
	if c.ShouldBindJSON(&body) != nil || !validMemoryCadence(body.Cadence) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if machineID := strings.TrimSpace(body.AgentMachineID); !a.hasTeamPolicy() && machineID != "" {
		if _, owned := a.machineBelongsTo(actor, machineID); !owned {
			c.JSON(http.StatusForbidden, gin.H{"error": "machine_not_owned"})
			return
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	current, err := a.memories.GetSettings(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	next := current
	next.ContextEnabled = body.ContextEnabled
	if !a.hasTeamPolicy() {
		next.AgentMachineID = strings.TrimSpace(body.AgentMachineID)
		next.Agent = strings.TrimSpace(body.Agent)
	}
	next.Cadence = body.Cadence
	next.Revision = body.Revision
	stored, err := a.memories.PutSettings(ctx, actor, next)
	if errors.Is(err, errMemoryConflict) {
		c.JSON(http.StatusConflict, gin.H{"error": "revision_conflict"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	if !body.ContextEnabled && body.PurgeOnDisable {
		if _, purgeErr := a.memories.DeleteCategory(ctx, actor, ""); purgeErr != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
			return
		}
		a.auditMemoryForget(actor, "all", "purge_on_disable")
	}
	normalizeMemoryDigestState(&stored, time.Now())
	c.JSON(http.StatusOK, stored)
}

type patchMemoryEntryBody struct {
	Library                *MemoryLibraryPatch `json:"library,omitempty"`
	ExpectedLibraryVersion *uint64             `json:"expectedLibraryVersion,omitempty"`
	Content                string              `json:"content,omitempty"`
	// State: active / disabled。停用是独立于删除的一档。
	State          string                `json:"state,omitempty"`
	Evidence       []MemoryEvidence      `json:"evidence,omitempty"`
	RemoveEvidence memoryEvidenceIndices `json:"removeEvidence,omitempty"`
}

func (a *App) patchMemoryEntry(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body patchMemoryEntryBody
	if bindErr := c.ShouldBindJSON(&body); bindErr != nil {
		var me *memoryError
		if errors.As(bindErr, &me) {
			respondMemoryEntryError(c, me)
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	id := c.Param("id")
	if body.Content == "" && body.State == "" && body.Library == nil && body.RemoveEvidence == nil && len(body.Evidence) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	entry, err := a.updateMemoryEntry(ctx, actor, "", memoryUpdateArgs{
		ID: id, Content: body.Content, State: body.State, Library: body.Library,
		ExpectedLibraryVersion: body.ExpectedLibraryVersion, Evidence: body.Evidence, RemoveEvidence: body.RemoveEvidence,
	}, false)
	if err != nil {
		respondMemoryEntryError(c, err)
		return
	}
	c.JSON(http.StatusOK, entry)
}

// respondMemoryEntryError：拒绝带码、字段与上限（memoryError.detail），网页按码查文案。
// 区域与设置的并发冲突仍回 revision_conflict；一条记忆自己的版本冲突回 memory_conflict 并带 currentVersion。
func respondMemoryEntryError(c *gin.Context, err error) {
	err = normalizeMemoryLibraryPatchError(err)
	var me *memoryError
	switch {
	case errors.As(err, &me):
		status := http.StatusBadRequest
		switch me.code {
		case memCodeConflict, memCodeDisabled:
			status = http.StatusConflict
		case memCodeNotFound:
			status = http.StatusNotFound
		}
		c.JSON(status, me.detail())
	case errors.Is(err, errMemoryDisabled):
		c.JSON(http.StatusConflict, gin.H{"error": memCodeDisabled})
	case errors.Is(err, errMemoryConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "revision_conflict"})
	case errors.Is(err, errMemoryNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": memCodeNotFound})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
	}
}

func (a *App) deleteMemoryEntry(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	id := c.Param("id")
	if err := a.memories.Delete(ctx, actor, id); err != nil {
		respondMemoryEntryError(c, err)
		return
	}
	a.auditMemoryForget(actor, "entry", id)
	c.Status(http.StatusNoContent)
}

// deleteMemoryCategory 按类清空 / 全部忘掉（的「删：单条 / 按类 / 全部」）。
func (a *App) deleteMemoryCategory(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	category := MemoryCategory(strings.TrimSpace(c.Query("category")))
	if category != "" && !validMemoryCategory(category) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	removed, err := a.memories.DeleteCategory(ctx, actor, category)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	a.auditMemoryForget(actor, string(category), "bulk")
	c.JSON(http.StatusOK, gin.H{"removed": removed})
}

// getMemoryExport 导出一份用户拿得走的全文（判据 G14）。
// 两层一起给：事实层是表，上下文层是条目，各自带来历。
func (a *App) getMemoryExport(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	projects, err := a.codeProjects.ListProjects(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	facts := make([]map[string]any, 0, len(projects))
	byProject, wsErr := a.workspacesByProject(ctx, actor)
	if wsErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	for _, project := range projects {
		workspaces := byProject[project.ID]
		paths := make([]map[string]any, 0, len(workspaces))
		for _, ws := range workspaces {
			row := map[string]any{"machine": a.machineDisplayName(ws.MachineID), "path": ws.Path}
			if ws.LastUsedAt != nil {
				row["lastUsedAt"] = ws.LastUsedAt.UTC().Format(time.RFC3339)
			}
			paths = append(paths, row)
		}
		facts = append(facts, map[string]any{
			"displayName": project.DisplayName, "aliases": project.Aliases,
			"remote": project.Fingerprint, "paths": paths,
		})
	}
	entries, err := a.memories.List(ctx, actor, "", true)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	dirs, err := a.memories.ListDirectories(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].CreatedAt.Before(entries[j].CreatedAt) })
	c.JSON(http.StatusOK, gin.H{
		"exportedAt":  time.Now().UTC().Format(time.RFC3339),
		"library":     memoryDirectoryIndex(entries, dirs),
		"directories": dirs,
		"facts":       facts,
		"context":     entries,
	})
}

func (a *App) auditMemoryForget(owner, category, targetID string) {
	if a.audit == nil {
		return
	}
	a.audit.Log(AuditEntry{
		At: time.Now().UTC(), Kind: AuditMemoryForget, Actor: owner,
		Target: targetID, Result: "ok", Detail: "memory=" + category,
	})
}

// workspacesByProject 一次取出账号的全部工作区并按项目归组（每个项目最多保留最近 200 条，与逐项目查询同口径）。
//
// 此前记忆页对每个代码项目各查一次库：项目几十个时，首屏要等几十次往返。
func (a *App) workspacesByProject(ctx context.Context, owner string) (map[string][]CodeProjectWorkspace, error) {
	all, err := a.codeProjects.ListWorkspacesByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]CodeProjectWorkspace)
	for _, ws := range all {
		if len(out[ws.ProjectID]) < 200 {
			out[ws.ProjectID] = append(out[ws.ProjectID], ws)
		}
	}
	return out, nil
}

func (a *App) machineBelongsTo(actor, machineID string) (string, bool) {
	actor = strings.TrimSpace(actor)
	machineID = strings.TrimSpace(machineID)
	if actor == "" || machineID == "" {
		return "", false
	}
	owner, known, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		// 问不出归属时 fail closed：不确定就不放行，绝不猜。
		return "", false
	}
	if !known {
		// 无主机器（dev 逃生）不接受委托执行——委托面的每一次写入都要能说清是谁的名义。
		return "", false
	}
	if owner != actor {
		return "", false
	}
	return owner, true
}
