package relay

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// memCodeProjectRepo 是事实层的内存实现：单测用，dev / 无 DSN 也能跑通整条链（重启即丢）。
// 与 MySQL 实现共享同一批语义测试（见 code_project_repo_test.go），两边不许各说各话。
type memCodeProjectRepo struct {
	mu         sync.RWMutex
	projects   map[string]CodeProject          // id → 项目
	workspaces map[string]CodeProjectWorkspace // owner|machine|sha256(path) → 路径
}

func newMemCodeProjectRepo() *memCodeProjectRepo {
	return &memCodeProjectRepo{
		projects:   map[string]CodeProject{},
		workspaces: map[string]CodeProjectWorkspace{},
	}
}

var _ codeProjectRepo = (*memCodeProjectRepo)(nil)

func memWorkspaceKey(owner, machineID, path string) string {
	return owner + "|" + machineID + "|" + pathFingerprint(path)
}

func (r *memCodeProjectRepo) UpsertByFingerprint(
	_ context.Context, owner, fingerprint, displayName string,
) (CodeProject, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return CodeProject{}, errCodeProjectInvalid
	}
	fingerprint = strings.TrimSpace(fingerprint)
	r.mu.Lock()
	defer r.mu.Unlock()
	if fingerprint != "" {
		for _, project := range r.projects {
			if project.Owner == owner && project.Fingerprint == fingerprint {
				return project, nil
			}
		}
	}
	now := time.Now().UTC()
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = projectDisplayNameFromRemote(fingerprint, "")
	}
	project := CodeProject{
		ID: "prj_" + uuid.NewString(), Owner: owner,
		DisplayName: name, Fingerprint: fingerprint,
		CreatedAt: now, UpdatedAt: now,
	}
	r.projects[project.ID] = project
	return project, nil
}

func (r *memCodeProjectRepo) GetProject(_ context.Context, owner, id string) (CodeProject, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	project, ok := r.projects[id]
	if !ok || project.Owner != owner {
		return CodeProject{}, false, nil
	}
	return project, true, nil
}

func (r *memCodeProjectRepo) ListProjects(_ context.Context, owner string) ([]CodeProject, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]CodeProject, 0, len(r.projects))
	for _, project := range r.projects {
		if project.Owner == owner {
			out = append(out, project)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (r *memCodeProjectRepo) UpdateProject(
	_ context.Context, owner, id, displayName string, aliases []string,
) (CodeProject, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	project, ok := r.projects[id]
	if !ok || project.Owner != owner {
		return CodeProject{}, errCodeProjectNotFound
	}
	if name := strings.TrimSpace(displayName); name != "" {
		project.DisplayName = name
	}
	if aliases != nil {
		project.Aliases = normalizeProjectAliases(aliases)
	}
	project.UpdatedAt = time.Now().UTC()
	r.projects[id] = project
	return project, nil
}

func (r *memCodeProjectRepo) DeleteProject(_ context.Context, owner, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	project, ok := r.projects[id]
	if !ok || project.Owner != owner {
		return errCodeProjectNotFound
	}
	delete(r.projects, id)
	for key, ws := range r.workspaces {
		if ws.Owner == owner && ws.ProjectID == id {
			delete(r.workspaces, key)
		}
	}
	return nil
}

func (r *memCodeProjectRepo) RememberWorkspace(_ context.Context, ws CodeProjectWorkspace) error {
	if strings.TrimSpace(ws.Owner) == "" || strings.TrimSpace(ws.MachineID) == "" ||
		strings.TrimSpace(ws.Path) == "" || strings.TrimSpace(ws.ProjectID) == "" {
		return errCodeProjectInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if project, ok := r.projects[ws.ProjectID]; !ok || project.Owner != ws.Owner {
		return errCodeProjectNotFound
	}
	key := memWorkspaceKey(ws.Owner, ws.MachineID, ws.Path)
	now := time.Now().UTC()
	if existing, ok := r.workspaces[key]; ok {
		ws.CreatedAt = existing.CreatedAt
	} else {
		ws.CreatedAt = now
	}
	if ws.LastUsedAt == nil {
		ws.LastUsedAt = &now
	}
	r.workspaces[key] = ws
	return nil
}

func (r *memCodeProjectRepo) ListWorkspaces(
	_ context.Context, owner, projectID string,
) ([]CodeProjectWorkspace, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]CodeProjectWorkspace, 0, 4)
	for _, ws := range r.workspaces {
		if ws.Owner == owner && ws.ProjectID == projectID {
			out = append(out, ws)
		}
	}
	sortWorkspacesByRecency(out)
	return out, nil
}

func (r *memCodeProjectRepo) ListWorkspacesByMachine(
	_ context.Context, owner, machineID string,
) ([]CodeProjectWorkspace, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]CodeProjectWorkspace, 0, 4)
	for _, ws := range r.workspaces {
		if ws.Owner == owner && ws.MachineID == machineID {
			out = append(out, ws)
		}
	}
	sortWorkspacesByRecency(out)
	return out, nil
}

func (r *memCodeProjectRepo) ListWorkspacesByOwner(_ context.Context, owner string) ([]CodeProjectWorkspace, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]CodeProjectWorkspace, 0, 16)
	for _, ws := range r.workspaces {
		if ws.Owner == owner {
			out = append(out, ws)
		}
	}
	sortWorkspacesByRecency(out)
	return out, nil
}

func (r *memCodeProjectRepo) ForgetWorkspace(_ context.Context, owner, machineID, path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.workspaces, memWorkspaceKey(owner, machineID, path))
	return nil
}

func (r *memCodeProjectRepo) LookupByNameOrRemote(
	_ context.Context, owner, query string,
) ([]CodeProject, error) {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return nil, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]CodeProject, 0, 2)
	for _, project := range r.projects {
		if project.Owner == owner && codeProjectMatches(project, needle) {
			out = append(out, project)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// codeProjectMatches 是 lookup_workspace 的匹配口径：显示名 / 别名 / 归一化 remote，
// 三者任一命中即算。大小写不敏感、允许部分匹配——智能体拿到的是用户的原话
// （「顺手把云鸢那边也改了」），不是精确的项目 id。
func codeProjectMatches(project CodeProject, loweredQuery string) bool {
	if strings.Contains(strings.ToLower(project.DisplayName), loweredQuery) {
		return true
	}
	for _, alias := range project.Aliases {
		if strings.Contains(strings.ToLower(alias), loweredQuery) {
			return true
		}
	}
	if project.Fingerprint != "" {
		if strings.Contains(project.Fingerprint, loweredQuery) {
			return true
		}
		// 用户可能贴的是完整 remote（`git@github.com:lumenlanai/kite.git`），
		// 归一化之后再比一次，两种写法都认。
		if normalized := NormalizeGitRemote(loweredQuery); normalized != "" &&
			strings.EqualFold(project.Fingerprint, normalized) {
			return true
		}
	}
	return false
}

// sortWorkspacesByRecency 按「上次用过」倒序：下次默认选中的就是最上面那条。
// 从没用过的（LastUsedAt 空）排在后面，同档按建的时间倒序。
func sortWorkspacesByRecency(list []CodeProjectWorkspace) {
	sort.Slice(list, func(i, j int) bool {
		left, right := list[i].LastUsedAt, list[j].LastUsedAt
		switch {
		case left != nil && right != nil:
			if !left.Equal(*right) {
				return left.After(*right)
			}
		case left != nil:
			return true
		case right != nil:
			return false
		}
		return list[i].CreatedAt.After(list[j].CreatedAt)
	})
}

// normalizeProjectAliases 去空白、去重、保序，并挡住空串。
func normalizeProjectAliases(aliases []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}
	return out
}
