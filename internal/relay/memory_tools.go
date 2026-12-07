package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// ── 记忆与工作区的工具面─────────────────────────────────────
//
// 🔴 总纪律：**云鸢是工具提供方，不做流程、不做方案。** 流程写在方法论里，
// 不写死进 relay 的状态机；云鸢只出工具，和一份行动指南。
//
// 🔴 **不按角色分权**：领队、执行体、用户自己开的会话拿到的是同一套工具。
// 同一个工具在不同会话里行为不同，既难解释也难调试。写入的风险改用
// 「可追溯 + 可撤销」兜底（每条记忆都存得住来历，一键可撤）。
//
// 因此这些方法**不要求行动身份**：actionIdentityFor 要的是「这个会话属于哪场行动的谁」，
// 而记忆跟行动没关系。这里只认一件事——这个会话属于哪个账号。

const (
	// memoryMethodCheckWorkspace 是「这个目录在那台机器上在不在」。
	// 它和记忆没关系，走这条路只因为判据一样：**只认账号**，不问角色、不问哪场行动。
	memoryMethodCheckWorkspace    = "kite_check_workspace"
	memoryMethodLookupWorkspace   = "kite_lookup_workspace"
	memoryMethodListWorkspaces    = "kite_list_workspaces"
	memoryMethodRememberWorkspace = "kite_remember_workspace"
	memoryMethodSearch            = "kite_search_memory"
	memoryMethodWrite             = "kite_write_memory"
	memoryMethodForget            = "kite_forget_memory"
	// memoryMethodUpdate 是「改一条」：避免记忆腐败的正解是改对，
	// 而不是删了重开——删了重开会把创建时间与既有依据一并丢掉，那两样正是
	// 判断「这条还作不作数」的凭据。
	memoryMethodUpdate = "kite_update_memory"
	// memoryMethodOverview 是「记忆现在都有什么」：
	// 三层各有多少、上下文层开没开、上次整理是什么时候、还有多少归档没纳入。
	// 它是自然读取记忆的第一跳——不必先猜该调哪个工具。
	memoryMethodOverview = "kite_get_memory_overview"
)

// isMemoryToolMethod 说明这条调用走「只认账号」的那条路，不进行动身份解析。
func isMemoryToolMethod(method string) bool {
	switch method {
	case memoryMethodCheckWorkspace,
		memoryMethodLookupWorkspace, memoryMethodListWorkspaces, memoryMethodRememberWorkspace,
		memoryMethodSearch, memoryMethodWrite, memoryMethodForget,
		memoryMethodUpdate, memoryMethodOverview,
		memoryMethodArchiveList, memoryMethodArchiveSearch,
		memoryMethodArchiveRead, memoryMethodArchiveMarkDigested, sessiontools.TeamProposeMemory:
		return true
	}
	return false
}

// memoryToolOwnerFor 解析「这次调用属于哪个账号」。
// 与行动身份的区别只有一处：不问角色，也不问它属于哪场行动。
//
// 上下文有两种，各有各的权威事实源：
//   - 真 TUI：`s_…` 会话号，权威事实在会话表——那把会话得活着、且真在这台机器上。
//   - 一次性调用：`hl_…` 调用号，**它不是会话**，会话表里永远查不到。权威事实在
//     headless 注册表：那次调用还在跑、且目标机就是发起这次工具调用的这台。
//
// 少了后半句，领队的工具面就是死的：它每问一句都会被判成「没有匹配的账号身份」。
// 拿会话那套去量一次性调用，正是 修过的同一类错。
func (a *App) memoryToolOwnerFor(originMachine, sessionID string) (string, error) {
	owner, owned, err := lookupMachineOwner(a.authn, originMachine)
	if err != nil || !owned || owner == "" {
		return "", errActionSessionIdentity
	}
	if strings.HasPrefix(sessionID, headlessLeadReqPrefix) {
		if !a.headlessLeadReqs.ownsCall(owner, sessionID, originMachine) {
			return "", errActionSessionIdentity
		}
		return owner, nil
	}
	session, found := a.sessions.Get(sessionID)
	if !found || !session.Running || session.MachineID != originMachine {
		return "", errActionSessionIdentity
	}
	if a.hasTeamPolicy() && session.StartedBy != "" {
		return session.StartedBy, nil
	}
	return owner, nil
}

// handleMemoryToolRequest 分派记忆三层的工具请求：
// 事实层（工作区）、上下文层（四类记忆）、归档层（上下文层的原始来源）。
func (a *App) handleMemoryToolRequest(
	ctx context.Context, owner, sessionID, method string, arguments json.RawMessage,
) (any, error) {
	switch method {
	case sessiontools.TeamProposeMemory:
		return a.teamMemoryProposals().CallTeamMemoryProposal(ctx, owner, sessionID, arguments, "unattended")
	case memoryMethodWrite, memoryMethodUpdate, memoryMethodForget, memoryMethodSearch:
		// 记忆的写 / 改 / 忘 / 查：拒绝一律带码、字段与上限，三条通道（会话内、远程凭据）读到的是同一个错误。
		data, err := a.handleMemoryContextTool(ctx, owner, sessionID, method, arguments)
		return data, asMemoryToolError(err)
	case memoryMethodCheckWorkspace:
		return a.checkWorkspaceTool(ctx, owner, arguments)
	case memoryMethodLookupWorkspace:
		return a.lookupWorkspaceTool(ctx, owner, arguments)
	case memoryMethodListWorkspaces:
		return a.listWorkspacesTool(ctx, owner, arguments)
	case memoryMethodRememberWorkspace:
		return a.rememberWorkspaceTool(ctx, owner, sessionID, arguments)
	case memoryMethodOverview:
		return a.memoryOverviewTool(ctx, owner)
	case memoryMethodArchiveList:
		return a.archiveListTool(ctx, owner, arguments)
	case memoryMethodArchiveSearch:
		return a.archiveSearchTool(ctx, owner, sessionID, arguments)
	case memoryMethodArchiveRead:
		return a.archiveReadTool(ctx, owner, sessionID, arguments)
	case memoryMethodArchiveMarkDigested:
		return a.archiveMarkDigestedTool(ctx, owner, sessionID, arguments)
	}
	return nil, fmt.Errorf("unknown memory method")
}

func (a *App) handleMemoryContextTool(
	ctx context.Context, owner, sessionID, method string, arguments json.RawMessage,
) (any, error) {
	switch method {
	case memoryMethodSearch:
		return a.memorySearchTool(ctx, owner, arguments)
	case memoryMethodWrite:
		return a.memoryWriteTool(ctx, owner, sessionID, arguments)
	case memoryMethodForget:
		return a.memoryForgetTool(ctx, owner, arguments)
	default:
		return a.memoryUpdateTool(ctx, owner, sessionID, arguments)
	}
}

// ── ① lookup_workspace：这个项目记在哪儿了 ────────────────────────────────

type lookupWorkspaceArgs struct {
	// Query 是用户的原话或项目名（「云鸢」「kite」「github.com/lumenlanai/kite」）。
	Query string `json:"query"`
}

type workspaceHit struct {
	ProjectID   string `json:"projectId"`
	DisplayName string `json:"displayName"`
	Remote      string `json:"remote,omitempty"`
	MachineID   string `json:"machineId"`
	MachineName string `json:"machineName,omitempty"`
	Path        string `json:"path"`
	Online      bool   `json:"online"`
	LastUsedAt  string `json:"lastUsedAt,omitempty"`
}

func (a *App) lookupWorkspaceTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args lookupWorkspaceArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return nil, errors.New("query is required")
	}
	projects, err := a.codeProjects.LookupByNameOrRemote(ctx, owner, query)
	if err != nil {
		return nil, err
	}
	hits := make([]workspaceHit, 0, 4)
	for _, project := range projects {
		workspaces, err := a.codeProjects.ListWorkspaces(ctx, owner, project.ID)
		if err != nil {
			return nil, err
		}
		for _, ws := range workspaces {
			if !a.workspaceMachineAllowed(ctx, owner, ws.MachineID) {
				continue
			}
			hit := workspaceHit{
				ProjectID: project.ID, DisplayName: project.DisplayName,
				Remote: ws.Remote, MachineID: ws.MachineID, Path: ws.Path,
				Online: a.hub.DaemonOnline(ws.MachineID),
			}
			hit.MachineName = a.machineDisplayName(ws.MachineID)
			if ws.LastUsedAt != nil {
				hit.LastUsedAt = ws.LastUsedAt.UTC().Format(time.RFC3339)
			}
			hits = append(hits, hit)
		}
	}
	source := "memory"
	truncated := false
	var machines []machineRepoList
	if len(hits) == 0 {
		source = "scan"
		var err error
		machines, truncated, err = a.scanWorkspaces(ctx, owner, listWorkspacesArgs{Query: query, Limit: sessiontools.WorkspaceDefaultLimit})
		if err != nil {
			return nil, err
		}
		for _, machine := range machines {
			for _, repo := range machine.Repos {
				hits = append(hits, workspaceHit{DisplayName: repo.Name, Remote: repo.Remote, MachineID: machine.MachineID, MachineName: machine.MachineName, Path: repo.Path, Online: machine.Online})
			}
		}
	}
	return map[string]any{
		"query": query, "found": len(hits) > 0, "workspaces": hits,
		"source": source, "truncated": truncated, "machines": machines,
		"nextStep": lookupNextStepHint(len(hits)),
	}, nil
}

func lookupNextStepHint(count int) string {
	if count > 0 {
		return "confirm_with_user_or_use_most_recent"
	}
	return "call_list_workspaces"
}

// ── ② list_workspaces：现场看机群上真实有什么 ─────────────────────────────
//
// 🔴 这是冷启动那条路：记忆里没有、或者用户把上下文层关了，智能体照样能看到真实机群。
// **记忆是简化，不是前提**——这条链必须自洽（判据 G4 / 红线 2）。
// 它**不吃记忆**：结果全部来自这一刻的真实扫描。

type listWorkspacesArgs struct {
	// MachineID 为空 = 全部在线机器。
	MachineID string `json:"machineId,omitempty"`
	Query     string `json:"query,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type machineRepoList struct {
	MachineID   string              `json:"machineId"`
	MachineName string              `json:"machineName,omitempty"`
	Online      bool                `json:"online"`
	Repos       []wire.GitRepoEntry `json:"repos"`
	Truncated   bool                `json:"truncated,omitempty"`
	// Unavailable 如实说明这台机器为什么没扫成（离线 / 超时 / 无权限），不假装它没有仓库。
	Unavailable string `json:"unavailable,omitempty"`
}

func (a *App) listWorkspacesTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args listWorkspacesArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	args.Query = strings.TrimSpace(args.Query)
	if args.Limit == 0 {
		args.Limit = sessiontools.WorkspaceDefaultLimit
	}
	results, truncated, err := a.scanWorkspaces(ctx, owner, args)
	if err != nil {
		return nil, err
	}
	return map[string]any{"machines": results, "query": args.Query, "limit": args.Limit, "truncated": truncated}, nil
}

// workspaceMachineAllowed applies the remote credential boundary before any scan or memory hit.
func (a *App) workspaceMachineAllowed(ctx context.Context, owner, machineID string) bool {
	if !a.ownsMachine(owner, machineID) {
		return false
	}
	if c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok {
		return c.Owner == owner && a.agentMachineAllowed(c, machineID)
	}
	return true
}

func (a *App) scanWorkspaces(ctx context.Context, owner string, args listWorkspacesArgs) ([]machineRepoList, bool, error) {
	if args.Limit < 1 || args.Limit > sessiontools.WorkspaceMaxLimit {
		return nil, false, errors.New("invalid_limit")
	}
	only := strings.TrimSpace(args.MachineID)
	if only != "" && !a.workspaceMachineAllowed(ctx, owner, only) {
		return nil, false, errors.New("machine_scope_denied")
	}
	targets := a.ownedMachineIDs(owner, only)
	allowed := targets[:0]
	for _, id := range targets {
		if a.workspaceMachineAllowed(ctx, owner, id) {
			allowed = append(allowed, id)
		}
	}
	results := make([]machineRepoList, len(allowed))
	var wg sync.WaitGroup
	for i, id := range allowed {
		wg.Add(1)
		go func(i int, id string) { defer wg.Done(); results[i] = a.scanMachineRepos(ctx, owner, id) }(i, id)
	}
	wg.Wait()
	remaining, truncated := args.Limit, false
	for i := range results {
		row := &results[i]
		filtered := make([]wire.GitRepoEntry, 0)
		for _, repo := range row.Repos {
			if !workspaceRepoMatches(repo, args.Query) {
				continue
			}
			if remaining == 0 {
				row.Truncated = true
				continue
			}
			filtered = append(filtered, repo)
			remaining--
		}
		row.Repos = filtered
		truncated = truncated || row.Truncated
	}
	return results, truncated, nil
}

func workspaceRepoMatches(repo wire.GitRepoEntry, query string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	path := strings.ReplaceAll(strings.TrimRight(repo.Path, "/\\"), "\\", "/")
	dirname := path[strings.LastIndex(path, "/")+1:]
	remote := NormalizeGitRemote(repo.Remote)
	repoName := remote[strings.LastIndex(remote, "/")+1:]
	if strings.Contains(strings.ToLower(repo.Name), query) || strings.Contains(strings.ToLower(dirname), query) || strings.Contains(strings.ToLower(repoName), query) {
		return true
	}
	// Full remote queries use the same normalization as remembered repositories.
	normalizedQuery := strings.ToLower(NormalizeGitRemote(query))
	if normalizedQuery == "" && !strings.Contains(query, ":") {
		normalizedQuery = strings.ToLower(NormalizeGitRemote("https://" + query))
	}
	return strings.Contains(query, "/") && normalizedQuery != "" && remote != "" && strings.Contains(strings.ToLower(remote), normalizedQuery)
}

// ── check_workspace：这个目录在那台机器上在不在────────────

type checkWorkspaceArgs struct {
	MachineID string `json:"machineId"`
	Path      string `json:"path"`
}

// checkWorkspaceTool 把问题原样转给那台机器，把它的回答原样交回来。
//
// 🔴 三种结果**必须分得清**，它们对调用方意味着完全不同的事：
//   - exists=true            —— 目录在，附上那台机器认可的规范路径。
//   - exists=false + reason  —— 目标机明确回答了「不行」（不存在 / 不是目录 / 不在授权范围内）。
//   - unknown=true           —— **问不出来**：机器离线、这台 daemon 还兜不住工作区限制、超时。
//
// 把第三种说成第二种，就是凭一次网络抖动在领队面前判一台好机器死刑；反过来把第二种
// 说成第三种，领队又会照样把活派过去。宁可说「问不出来」，也不替目标机回答。
func (a *App) checkWorkspaceTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args checkWorkspaceArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	machineID, path := strings.TrimSpace(args.MachineID), strings.TrimSpace(args.Path)
	if machineID == "" || path == "" {
		return nil, errors.New("machineId 与 path 都要给")
	}
	// owner 边界：只准问自己名下的机器。
	if len(a.ownedMachineIDs(owner, machineID)) == 0 {
		return nil, errors.New("这台机器不在你名下")
	}
	response, err := a.resolveActionWorkspaceResponse(ctx, owner, machineID, path, "")
	if err != nil {
		return map[string]any{
			"machineId": machineID, "path": path,
			"unknown": true, "reason": "现在问不到这台机器（离线或没有回应）",
		}, nil
	}
	if response.ErrorCode != "" || response.CanonicalWorkspace == "" {
		reason := strings.TrimSpace(response.Message)
		if reason == "" {
			reason = "目标机没有接受这个目录"
		}
		return map[string]any{
			"machineId": machineID, "path": path, "exists": false, "reason": reason,
		}, nil
	}
	return map[string]any{
		"machineId": machineID, "path": path, "exists": true,
		"canonicalPath": response.CanonicalWorkspace,
	}, nil
}

// ownedMachineIDs 列出该账号的机器（only 非空时只取那一台）。
func (a *App) ownedMachineIDs(owner, only string) []string {
	out := make([]string, 0, 4)
	for _, m := range a.registry.List() {
		machineOwner, _, err := lookupMachineOwner(a.authn, m.ID)
		if err != nil || machineOwner != owner {
			continue
		}
		if only != "" && m.ID != only {
			continue
		}
		out = append(out, m.ID)
	}
	sort.Strings(out)
	return out
}

func (a *App) machineDisplayName(machineID string) string {
	for _, m := range a.registry.List() {
		if m.ID == machineID {
			if strings.TrimSpace(m.DisplayName) != "" {
				return m.DisplayName
			}
			return m.Hostname
		}
	}
	return ""
}

// ── ③ remember_workspace：把定下来的记一笔 ────────────────────────────────

type rememberWorkspaceArgs struct {
	MachineID string `json:"machineId"`
	Path      string `json:"path"`
	// Remote 可空。给了就参与自动认亲；没给且 daemon 也扫不到，项目照样成立。
	Remote string `json:"remote,omitempty"`
	// DisplayName 可空，空则从 remote 或路径末段取。
	DisplayName string `json:"displayName,omitempty"`
	// ProjectID 可空。给了就往那个项目上挂（别的机器上已有的项目，手动关联用）。
	ProjectID string `json:"projectId,omitempty"`
}

func (a *App) rememberWorkspaceTool(
	ctx context.Context, owner, sessionID string, raw json.RawMessage,
) (any, error) {
	var args rememberWorkspaceArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	machineID := strings.TrimSpace(args.MachineID)
	path := strings.TrimSpace(args.Path)
	if machineID == "" || path == "" || !portableAbsolutePath(path) {
		return nil, errors.New("machineId and an absolute path are required")
	}
	if _, owned := a.machineBelongsTo(owner, machineID); !owned {
		return nil, errActionSessionIdentity
	}
	project, err := a.resolveCodeProjectFor(ctx, owner, args.ProjectID, args.Remote, args.DisplayName, path)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if err := a.codeProjects.RememberWorkspace(ctx, CodeProjectWorkspace{
		Owner: owner, ProjectID: project.ID, MachineID: machineID, Path: path,
		Remote: strings.TrimSpace(args.Remote), LastUsedAt: &now,
	}); err != nil {
		return nil, err
	}
	// 这台机器上刚多了一个工作目录：派发那边记着的
	// 「这一步在这台机器上没有目录」就此过期，忘掉它，让下一轮重新问一次。
	// 不忘的话，用户照界面的指引把仓库放上去之后，那一步照旧派不出去。
	a.forgetNodeWorkspaceUnreachableOnMachine(machineID)
	a.auditMemoryWrite(owner, sessionID, "workspace", project.ID,
		fmt.Sprintf("%s → %s", project.DisplayName, path))
	return map[string]any{
		"projectId": project.ID, "displayName": project.DisplayName,
		"machineId": machineID, "path": path,
	}, nil
}

// resolveCodeProjectFor 找到（或新建）这条路径该挂在哪个项目上。
func (a *App) resolveCodeProjectFor(
	ctx context.Context, owner, projectID, remote, displayName, path string,
) (CodeProject, error) {
	if id := strings.TrimSpace(projectID); id != "" {
		project, found, err := a.codeProjects.GetProject(ctx, owner, id)
		if err != nil {
			return CodeProject{}, err
		}
		if !found {
			return CodeProject{}, errCodeProjectNotFound
		}
		return project, nil
	}
	fingerprint := NormalizeGitRemote(remote)
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = projectDisplayNameFromRemote(fingerprint, path)
	}
	return a.codeProjects.UpsertByFingerprint(ctx, owner, fingerprint, name)
}

// ── ④⑤⑥ 记忆的查 / 写 / 忘 ────────────────────────────────────────────────────

type memorySearchArgs = ext.MemorySearchArgs

func (a *App) memorySearchTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args memorySearchArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	if a.hasTeamPolicy() {
		var teamQuery struct {
			Layers []MemoryLayer `json:"layers"`
			Repo   string        `json:"repo"`
		}
		if len(raw) > 0 && json.Unmarshal(raw, &teamQuery) != nil {
			return nil, errors.New("invalid arguments")
		}
		args.Layers, args.Repo = teamQuery.Layers, teamQuery.Repo
		return a.teamPolicy().SearchTeamMemory(ctx, owner, args)
	}
	return a.searchPersonalMemory(ctx, owner, args)
}

func (a *App) searchPersonalMemory(ctx context.Context, owner string, args memorySearchArgs) (any, error) {
	if args.Depth < 0 || args.Depth > 8 {
		e := memoryFieldInvalid("depth", memReasonRange)
		e.limit, e.length = 8, args.Depth
		return nil, e
	}
	if len(args.IDs) > 100 {
		return nil, memoryTooMany("ids", 100, len(args.IDs))
	}
	category := MemoryCategory(strings.TrimSpace(args.Category))
	if category != "" && !validMemoryCategory(category) {
		return nil, errors.New("unknown category")
	}
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		return nil, err
	}
	if args.IndexOnly {
		all := []MemoryEntry{}
		if settings.ContextEnabled {
			all, err = a.memories.List(ctx, owner, category, args.IncludeDisabled)
			if err != nil {
				return nil, err
			}
		}
		if !args.IncludeDisabled {
			active := []MemoryEntry{}
			for _, entry := range all {
				if entry.Library.ExpiresAt == nil || entry.Library.ExpiresAt.After(time.Now()) {
					active = append(active, entry)
				}
			}
			all = active
		}
		facts, err := a.memoryFactsFor(ctx, owner)
		if err != nil {
			return nil, err
		}
		dirs, err := a.memories.ListDirectories(ctx, owner)
		if err != nil {
			return nil, err
		}
		return map[string]any{"library": filterMemoryDirectoryIndex(memoryDirectoryIndex(all, dirs, facts.Projects...), args), "contextMemoryEnabled": settings.ContextEnabled}, nil
	}
	// Disabling inferred context never disables recorded project/workspace facts.
	if !settings.ContextEnabled {
		out := map[string]any{"memories": []MemoryEntry{}, "contextMemoryEnabled": false}
		if len(args.IDs) == 0 && (args.Folder == "projects" || args.Kind == "project" || args.Kind == "workspace") {
			facts, err := a.memoryFactsFor(ctx, owner)
			if err != nil {
				return nil, err
			}
			out["projects"] = memoryProjectsMatching(facts.Projects, args.ProjectID)
		}
		return out, nil
	}
	entries, err := a.memories.Query(ctx, owner, memoryQueryOptions{
		IDs: args.IDs, Folder: strings.TrimSpace(args.Folder), Scene: strings.TrimSpace(args.Scene), Kind: args.Kind, IncludeGlobal: args.IncludeGlobal,
		Category: category, ProjectID: args.ProjectID, Query: args.Query,
		Sort: args.Sort, IncludeDisabled: args.IncludeDisabled, Limit: args.Limit,
	})
	if err != nil {
		return nil, err
	}
	a.touchMemoriesRead(owner, entries)
	out := map[string]any{"memories": entries, "contextMemoryEnabled": true, "sort": normalizeMemorySort(args.Sort)}
	if len(args.IDs) == 0 && (args.Folder == "projects" || args.Kind == "project" || args.Kind == "workspace") && (args.Scene == "" || args.Scene == "general" || args.IncludeGlobal) {
		facts, e := a.memoryFactsFor(ctx, owner)
		if e != nil {
			return nil, e
		}
		out["projects"] = memoryProjectsMatching(facts.Projects, args.ProjectID)
	}
	return out, nil
}

func memoryProjectsMatching(projects []memoryFactProject, id string) []memoryFactProject {
	if id == "" {
		return projects
	}
	matched := []memoryFactProject{}
	for _, project := range projects {
		if project.ID == id {
			matched = append(matched, project)
		}
	}
	return matched
}

// touchMemoriesRead 把「这几条刚被真的回给了调用方」记下来。
//
// 🔴 **异步、不阻塞检索**：统计错一次没有后果，检索因为统计写不进去而变慢或失败才是真问题。
// 界面上的浏览不走这条路——那是用户在看自己的记忆，不是记忆在被使用。
func (a *App) touchMemoriesRead(owner string, entries []MemoryEntry) {
	if len(entries) == 0 {
		return
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), memoryAPITimeout)
		defer cancel()
		if err := a.memories.TouchRead(ctx, owner, ids, time.Now().UTC()); err != nil {
			a.log.Warn("relay: 记忆的读取次数没记上", zap.Error(err))
		}
	}()
}

type memoryWriteArgs struct {
	Library   MemoryLibraryPatch `json:"library,omitempty"`
	Category  string             `json:"category"`
	Content   string             `json:"content"`
	ProjectID string             `json:"projectId,omitempty"`
	Evidence  []MemoryEvidence   `json:"evidence,omitempty"`
}

func (a *App) memoryWriteTool(
	ctx context.Context, owner, sessionID string, raw json.RawMessage,
) (any, error) {
	var args memoryWriteArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, memoryDecodeError(err)
		}
	}
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		return nil, err
	}
	// 关着就不写。做不到就如实说，不静默丢——调用方据此知道这一项没生效。
	if !settings.ContextEnabled {
		return nil, errMemoryDisabled
	}
	evidence := args.Evidence
	if len(evidence) == 0 && sessionID != "" {
		// 智能体没给依据时，至少把「哪次会话写的」记上：一条记忆必须说得出凭什么。
		evidence = []MemoryEvidence{{Kind: "session", ID: sessionID, At: time.Now().UTC()}}
	}
	source := MemorySourceSession
	if agent, ok := ctx.Value(agentMemoryContextKey{}).(agentCredential); ok {
		source = MemorySourceAgent
		evidence = []MemoryEvidence{{Kind: "agent", ID: agent.ID, Label: agent.Name, At: time.Now().UTC()}}
	}
	entry, err := a.memories.Put(ctx, MemoryEntry{
		Owner: owner, Category: MemoryCategory(strings.TrimSpace(args.Category)),
		ProjectID: strings.TrimSpace(args.ProjectID), Content: args.Content, Library: args.Library.apply(MemoryLibrary{}),
		Evidence: evidence, Source: source, SourceRef: sessionID,
	})
	if err != nil {
		return nil, err
	}
	a.auditMemoryWrite(owner, sessionID, string(entry.Category), entry.ID, entry.Content)
	return entry, nil
}

type memoryForgetArgs struct {
	ID string `json:"id"`
	// Mode: disable（停用，默认）/ delete（删掉）。
	// 停用是独立于删除的一档：用户往往只是「这次不想要」。
	Mode string `json:"mode,omitempty"`
}

func (a *App) memoryForgetTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args memoryForgetArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, errors.New("id is required")
	}
	switch strings.TrimSpace(args.Mode) {
	case "", "disable":
		entry, err := a.memories.SetState(ctx, owner, id, MemoryStateDisabled)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": entry.ID, "state": entry.State}, nil
	case "delete":
		if err := a.memories.Delete(ctx, owner, id); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "state": "deleted"}, nil
	}
	return nil, errors.New("mode must be disable or delete")
}

// ── ⑦ update_memory：改一条，而不是删了重开 ────────────────────────────

type memoryUpdateArgs struct {
	// Library 按字段修改：给了哪个键就改哪个键，没给的保持原值。
	Library *MemoryLibraryPatch `json:"library,omitempty"`
	// ExpectedLibraryVersion 可省：省了就用这次读到的版本做 CAS。只有 RemoveEvidence 必须带。
	ExpectedLibraryVersion *uint64 `json:"expectedLibraryVersion,omitempty"`
	ID                     string  `json:"id"`
	Content                string  `json:"content,omitempty"`
	Category               string  `json:"category,omitempty"`
	// ProjectID 用指针：不给 = 不动；给空串 = 从项目上摘下来。
	ProjectID      *string               `json:"projectId,omitempty"`
	Evidence       []MemoryEvidence      `json:"evidence,omitempty"`
	State          string                `json:"state,omitempty"`
	RemoveEvidence memoryEvidenceIndices `json:"removeEvidence,omitempty"`
}

// memoryEvidenceIndices distinguishes an omitted field from an empty request and
// rejects null (including null elements), fractions and non-integer values.
type memoryEvidenceIndices []int

func (indices *memoryEvidenceIndices) UnmarshalJSON(raw []byte) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return memoryFieldInvalid("removeEvidence", memReasonBadType)
	}
	out := make(memoryEvidenceIndices, 0, len(items))
	for _, item := range items {
		n, err := strconv.Atoi(string(item))
		if err != nil {
			return memoryFieldInvalid("removeEvidence", memReasonBadType)
		}
		out = append(out, n)
	}
	*indices = out
	return nil
}

type memoryUpdateResult struct {
	MemoryEntry
	RemovedEvidence []MemoryEvidence `json:"removedEvidence"`
}

var errMemoryDisabled = errors.New("context memory is turned off")

func (a *App) memoryUpdateTool(ctx context.Context, owner, sessionID string, raw json.RawMessage) (any, error) {
	var args memoryUpdateArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, memoryDecodeError(err)
	}
	return a.updateMemoryEntry(ctx, owner, sessionID, args, true)
}

// updateMemoryEntry is shared by REST and MCP. A deletion is based on the exact
// evidence order read by the caller; the repository CAS protects the whole edit.
func (a *App) updateMemoryEntry(ctx context.Context, owner, sessionID string, args memoryUpdateArgs, fromTool bool) (any, error) {
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, memoryFieldInvalid("id", memReasonEmpty)
	}
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		return nil, err
	}
	if !settings.ContextEnabled {
		return nil, errMemoryDisabled
	}
	// 按序号删依据：序号只对「读到的那一份清单」有意义，所以这一件必须带版本。
	// 改 library、改正文不需要——没带版本就按这次读到的版本做 CAS，读写之间被改了会回 memory_conflict。
	if args.RemoveEvidence != nil && args.ExpectedLibraryVersion == nil {
		return nil, memoryVersionRequired()
	}
	entry, found, err := a.memories.Get(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errMemoryNotFound
	}
	if args.ExpectedLibraryVersion != nil && entry.LibraryVersion != *args.ExpectedLibraryVersion {
		return nil, memoryConflictAt(entry.LibraryVersion)
	}
	removed := []MemoryEvidence{}
	if args.RemoveEvidence != nil {
		indices := make(map[int]bool, len(args.RemoveEvidence))
		for _, index := range args.RemoveEvidence {
			if index < 0 || index >= len(entry.Evidence) {
				e := memoryFieldInvalid("removeEvidence", memReasonRange)
				e.limit = len(entry.Evidence)
				return nil, e
			}
			if indices[index] {
				return nil, memoryFieldInvalid("removeEvidence", memReasonDuplicate)
			}
			indices[index] = true
		}
		kept := make([]MemoryEvidence, 0, len(entry.Evidence)-len(indices))
		for i, evidence := range entry.Evidence {
			if indices[i] {
				removed = append(removed, evidence)
			} else {
				kept = append(kept, evidence)
			}
		}
		entry.Evidence = kept
	} else {
		// Repository snapshots may share slice storage. Never mutate it before CAS.
		entry.Evidence = append([]MemoryEvidence{}, entry.Evidence...)
	}
	contentChanged := false
	if content := strings.TrimSpace(args.Content); content != "" {
		contentChanged = content != entry.Content
		entry.Content = content
	}
	if category := strings.TrimSpace(args.Category); category != "" {
		entry.Category = MemoryCategory(category)
	}
	if args.ProjectID != nil {
		entry.ProjectID = strings.TrimSpace(*args.ProjectID)
	}
	entry.Evidence = append(entry.Evidence, args.Evidence...)
	if state := strings.TrimSpace(args.State); state != "" {
		entry.State = state
	}
	if args.Library != nil {
		entry.Library = args.Library.apply(entry.Library)
	}
	if fromTool {
		entry.Source, entry.SourceRef = MemorySourceSession, sessionID
		if agent, ok := ctx.Value(agentMemoryContextKey{}).(agentCredential); ok {
			entry.Source = MemorySourceAgent
			if args.RemoveEvidence == nil || contentChanged {
				entry.Evidence = append(entry.Evidence, MemoryEvidence{Kind: "agent", ID: agent.ID, Label: agent.Name, At: time.Now().UTC()})
			}
		}
	}
	if _, err := normalizeMemoryEntry(entry); err != nil {
		return nil, err
	}
	// Even legacy updates use the version of the read snapshot: a stale append
	// must not resurrect evidence deleted by a concurrent request.
	version := entry.LibraryVersion
	if args.ExpectedLibraryVersion != nil {
		version = *args.ExpectedLibraryVersion
	}
	updated, err := a.memories.UpdateLibrary(ctx, owner, id, entry.Library, version, entry)
	if err != nil {
		if errors.Is(err, errMemoryConflict) {
			// 读到与写入之间被别人改了：告诉调用方现在是第几版，它重新读一次就能接着改。
			if latest, found, getErr := a.memories.Get(ctx, owner, id); getErr == nil && found {
				return nil, memoryConflictAt(latest.LibraryVersion)
			}
		}
		return nil, err
	}
	if args.RemoveEvidence != nil {
		a.auditMemoryWrite(owner, sessionID, string(updated.Category), updated.ID, fmt.Sprintf("removedEvidence=%d", len(removed)))
		return memoryUpdateResult{MemoryEntry: updated, RemovedEvidence: removed}, nil
	}
	a.auditMemoryWrite(owner, sessionID, string(updated.Category), updated.ID, updated.Content)
	return updated, nil
}

// ── ⑧ get_memory_overview：三层现在各有什么 ─────────────────────────────────

// memoryOverviewTool 一次讲清记忆的三层：
// 事实层记了哪些项目、上下文层开没开与四类各几条、归档层还有多少条没纳入记忆。
//
// 🔴 它只回**事实**，不回建议：先读哪条、要不要现在整理，都归调用方自己判断。
func (a *App) memoryOverviewTool(ctx context.Context, owner string) (any, error) {
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		return nil, err
	}
	normalizeMemoryDigestState(&settings, time.Now().UTC())
	contextLayer := map[string]any{"enabled": settings.ContextEnabled}
	if settings.ContextEnabled {
		entries, listErr := a.memories.List(ctx, owner, "", true)
		if listErr != nil {
			return nil, listErr
		}
		counts := map[string]int{}
		active, disabled := 0, 0
		for _, entry := range entries {
			if entry.State == MemoryStateActive {
				counts[string(entry.Category)]++
				active++
				continue
			}
			disabled++
		}
		dirs, err := a.memories.ListDirectories(ctx, owner)
		if err != nil {
			return nil, err
		}
		contextLayer["library"] = memoryDirectoryIndex(entries, dirs)
		contextLayer["counts"] = counts
		contextLayer["active"] = active
		contextLayer["disabled"] = disabled
	}
	facts := map[string]any{}
	if projects, projErr := a.codeProjects.ListProjects(ctx, owner); projErr == nil {
		names := make([]string, 0, len(projects))
		for i, project := range projects {
			if i >= 20 {
				break
			}
			names = append(names, project.DisplayName)
		}
		facts["projects"] = len(projects)
		facts["projectNames"] = names
	}
	archives := map[string]any{}
	if list, archErr := a.visibleArchives(ctx, owner, archiveToolFetchCap); archErr == nil {
		pending := 0
		for _, row := range list {
			if row.DigestedAt == nil {
				pending++
			}
		}
		archives["total"] = len(list)
		archives["pending"] = pending
	}
	lastRun := map[string]any{"running": settings.DigestStartedAt != nil}
	if settings.LastRunAt != nil {
		lastRun["at"] = settings.LastRunAt.UTC().Format(time.RFC3339)
		lastRun["status"] = settings.LastRunStatus
		lastRun["trigger"] = normalizeMemoryTrigger(settings.LastRunTrigger)
		lastRun["archives"] = settings.LastRunArchives
		lastRun["millis"] = settings.LastRunMillis
	}
	if settings.DigestStartedAt != nil {
		lastRun["startedAt"] = settings.DigestStartedAt.UTC().Format(time.RFC3339)
	}
	overview := map[string]any{
		"contextMemory": contextLayer, "facts": facts, "archives": archives, "lastRun": lastRun,
	}
	// 行动代号（牵线 J3）：现算「进行中 / 没人主持 / 定稿未启动」，不写进记忆（避免存两份）。
	if codenames := a.codenameOverview(ctx, owner); codenames != nil {
		overview["actionCodenames"] = codenames
	}
	// 账号守则：只数不展开，且与 contextMemory 的开关无关；展开用 list_rules。
	if a.rules != nil {
		overview["rules"] = a.ruleOverview(ctx, owner)
	}
	if a.hasTeamPolicy() {
		for _, layer := range []MemoryLayer{MemoryLayerTeam, MemoryLayerOrg} {
			scope, err := a.teamPolicy().TeamMemoryAccess(ctx, owner, TeamMemoryLayerRef{Layer: layer})
			if err != nil {
				return nil, err
			}
			index, err := a.teamPolicy().TeamMemoryOverviewIndex(ctx, scope)
			if err != nil {
				return nil, err
			}
			overview[string(layer)] = index
		}
	}
	return overview, nil
}

// auditMemoryWrite 把每一次写入记进审计。
// 记忆是会影响后续决策的东西，来历必须查得到——写入与撤销都进同一条审计，
// 手工写的、会话写的、记忆整理写的，分得清是谁。
func (a *App) auditMemoryWrite(owner, sessionID, category, targetID, summary string) {
	if a.audit == nil {
		return
	}
	length := len([]rune(summary))
	if length > 200 {
		summary = string([]rune(summary)[:200]) + "…"
	}
	a.audit.Log(AuditEntry{
		At: time.Now().UTC(), Kind: AuditMemoryWrite, Actor: owner, SessionID: sessionID,
		Target: targetID, Result: "ok",
		Detail:        fmt.Sprintf("memory=%s %s", category, summary),
		ContentLength: length,
	})
}

// codenameOverview 现算账号下还没结束的代号行动，给 get_memory_overview 用：用户嘴里的短名多半是行动代号。
func (a *App) codenameOverview(ctx context.Context, owner string) map[string]any {
	if a.tasks == nil {
		return nil
	}
	list, err := a.listCodenameActions(ctx, owner)
	if err != nil || len(list) == 0 {
		return nil
	}
	groups := map[string][]map[string]any{actionStateActive: {}, actionStateUnhosted: {}, actionStateDraft: {}}
	for _, h := range list {
		if rows, ok := groups[h.State]; ok && len(rows) < 30 {
			groups[h.State] = append(rows, map[string]any{"id": h.ID, "codename": h.Codename, "brief": textx.TruncRunes(h.Brief, 80)})
		}
	}
	return map[string]any{
		"active": groups[actionStateActive], "unhosted": groups[actionStateUnhosted], "draft": groups[actionStateDraft],
		"hint": "用户提到的短名可能是会话代号：先用 find_action 查，再用 get_action_resume_pack 取续接包。",
	}
}
