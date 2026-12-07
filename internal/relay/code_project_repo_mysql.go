package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// mysqlCodeProjectRepo 是事实层的持久实现（迁移 0081）。
type mysqlCodeProjectRepo struct {
	pg *MySQLStore
}

func NewMysqlCodeProjectRepo(pg *MySQLStore) *mysqlCodeProjectRepo {
	return &mysqlCodeProjectRepo{pg: pg}
}

var _ codeProjectRepo = (*mysqlCodeProjectRepo)(nil)

// nullableFingerprint 把空指纹写成 NULL。
// 🔴 不能写空串：唯一索引 (owner, fingerprint) 会把所有「没有 remote」的项目挤成一条，
// 而判据 G3 要的恰恰是「没 remote 的目录各自成项目」。MySQL 的唯一索引不约束 NULL。
func nullableFingerprint(fingerprint string) any {
	if strings.TrimSpace(fingerprint) == "" {
		return nil
	}
	return fingerprint
}

func (r *mysqlCodeProjectRepo) UpsertByFingerprint(
	ctx context.Context, owner, fingerprint, displayName string,
) (CodeProject, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return CodeProject{}, errCodeProjectInvalid
	}
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint != "" {
		existing, found, err := r.findByFingerprint(ctx, owner, fingerprint)
		if err != nil {
			return CodeProject{}, err
		}
		if found {
			return existing, nil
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
	aliasesJSON, err := json.Marshal([]string{})
	if err != nil {
		return CodeProject{}, err
	}
	_, err = r.pg.db.ExecContext(ctx,
		`INSERT INTO code_projects (id, owner, display_name, aliases_json, fingerprint, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?)`,
		project.ID, owner, project.DisplayName, aliasesJSON,
		nullableFingerprint(fingerprint), now, now,
	)
	if err != nil {
		// 并发下另一条连接先认了同一个指纹：认亲成功比插入成功重要，回读那一条。
		if existing, found, lookupErr := r.findByFingerprint(ctx, owner, fingerprint); lookupErr == nil && found {
			return existing, nil
		}
		return CodeProject{}, err
	}
	return project, nil
}

func (r *mysqlCodeProjectRepo) findByFingerprint(
	ctx context.Context, owner, fingerprint string,
) (CodeProject, bool, error) {
	row := r.pg.db.QueryRowContext(ctx,
		`SELECT id, owner, display_name, aliases_json, fingerprint, created_at, updated_at
		   FROM code_projects WHERE owner=? AND fingerprint=?`, owner, fingerprint)
	return scanCodeProject(row)
}

func (r *mysqlCodeProjectRepo) GetProject(ctx context.Context, owner, id string) (CodeProject, bool, error) {
	row := r.pg.db.QueryRowContext(ctx,
		`SELECT id, owner, display_name, aliases_json, fingerprint, created_at, updated_at
		   FROM code_projects WHERE owner=? AND id=?`, owner, id)
	return scanCodeProject(row)
}

func (r *mysqlCodeProjectRepo) ListProjects(ctx context.Context, owner string) ([]CodeProject, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT id, owner, display_name, aliases_json, fingerprint, created_at, updated_at
		   FROM code_projects WHERE owner=? ORDER BY updated_at DESC LIMIT 500`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCodeProjects(rows)
}

func (r *mysqlCodeProjectRepo) UpdateProject(
	ctx context.Context, owner, id, displayName string, aliases []string,
) (CodeProject, error) {
	current, found, err := r.GetProject(ctx, owner, id)
	if err != nil {
		return CodeProject{}, err
	}
	if !found {
		return CodeProject{}, errCodeProjectNotFound
	}
	if name := strings.TrimSpace(displayName); name != "" {
		current.DisplayName = name
	}
	if aliases != nil {
		current.Aliases = normalizeProjectAliases(aliases)
	}
	aliasesJSON, err := json.Marshal(current.Aliases)
	if err != nil {
		return CodeProject{}, err
	}
	current.UpdatedAt = time.Now().UTC()
	if _, err := r.pg.db.ExecContext(ctx,
		`UPDATE code_projects SET display_name=?, aliases_json=?, updated_at=? WHERE owner=? AND id=?`,
		current.DisplayName, aliasesJSON, current.UpdatedAt, owner, id,
	); err != nil {
		return CodeProject{}, err
	}
	return current, nil
}

func (r *mysqlCodeProjectRepo) DeleteProject(ctx context.Context, owner, id string) error {
	result, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM code_projects WHERE owner=? AND id=?`, owner, id)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return errCodeProjectNotFound
	}
	return nil
}

func (r *mysqlCodeProjectRepo) RememberWorkspace(ctx context.Context, ws CodeProjectWorkspace) error {
	if strings.TrimSpace(ws.Owner) == "" || strings.TrimSpace(ws.MachineID) == "" ||
		strings.TrimSpace(ws.Path) == "" || strings.TrimSpace(ws.ProjectID) == "" {
		return errCodeProjectInvalid
	}
	now := time.Now().UTC()
	lastUsed := ws.LastUsedAt
	if lastUsed == nil {
		lastUsed = &now
	}
	_, err := r.pg.db.ExecContext(ctx,
		`INSERT INTO code_project_workspaces
		   (owner, project_id, machine_id, path, path_sha256, remote, last_used_at, created_at)
		 VALUES (?,?,?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE
		   project_id=VALUES(project_id), remote=VALUES(remote),
		   last_used_at=GREATEST(COALESCE(code_project_workspaces.last_used_at, VALUES(last_used_at)), VALUES(last_used_at))`,
		ws.Owner, ws.ProjectID, ws.MachineID, ws.Path, pathFingerprint(ws.Path),
		ws.Remote, *lastUsed, now,
	)
	return err
}

func (r *mysqlCodeProjectRepo) ListWorkspaces(
	ctx context.Context, owner, projectID string,
) ([]CodeProjectWorkspace, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT owner, project_id, machine_id, path, remote, last_used_at, created_at
		   FROM code_project_workspaces WHERE owner=? AND project_id=?
		  ORDER BY last_used_at DESC LIMIT 200`, owner, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCodeProjectWorkspaces(rows)
}

func (r *mysqlCodeProjectRepo) ListWorkspacesByMachine(
	ctx context.Context, owner, machineID string,
) ([]CodeProjectWorkspace, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT owner, project_id, machine_id, path, remote, last_used_at, created_at
		   FROM code_project_workspaces WHERE owner=? AND machine_id=?
		  ORDER BY last_used_at DESC LIMIT 200`, owner, machineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCodeProjectWorkspaces(rows)
}

func (r *mysqlCodeProjectRepo) ListWorkspacesByOwner(ctx context.Context, owner string) ([]CodeProjectWorkspace, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT owner, project_id, machine_id, path, remote, last_used_at, created_at
		   FROM code_project_workspaces WHERE owner=?
		  ORDER BY last_used_at DESC LIMIT 5000`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCodeProjectWorkspaces(rows)
}

func (r *mysqlCodeProjectRepo) ForgetWorkspace(ctx context.Context, owner, machineID, path string) error {
	_, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM code_project_workspaces WHERE owner=? AND machine_id=? AND path_sha256=?`,
		owner, machineID, pathFingerprint(path))
	return err
}

func (r *mysqlCodeProjectRepo) LookupByNameOrRemote(
	ctx context.Context, owner, query string,
) ([]CodeProject, error) {
	needle := strings.TrimSpace(query)
	if needle == "" {
		return nil, nil
	}
	// 别名存在 JSON 列里，交给 MySQL 做 LIKE 会连引号一起匹配；候选集本来就只有几十条，
	// 取回来用与内存实现同一个判定函数过一遍，两边的口径因此不可能漂移。
	all, err := r.ListProjects(ctx, owner)
	if err != nil {
		return nil, err
	}
	lowered := strings.ToLower(needle)
	out := make([]CodeProject, 0, 2)
	for _, project := range all {
		if codeProjectMatches(project, lowered) {
			out = append(out, project)
		}
	}
	return out, nil
}

func scanCodeProject(row rowScanner) (CodeProject, bool, error) {
	var out CodeProject
	var aliasesJSON []byte
	var fingerprint sql.NullString
	err := row.Scan(&out.ID, &out.Owner, &out.DisplayName, &aliasesJSON,
		&fingerprint, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CodeProject{}, false, nil
	}
	if err != nil {
		return CodeProject{}, false, err
	}
	out.Fingerprint = fingerprint.String
	if len(aliasesJSON) > 0 {
		if err := json.Unmarshal(aliasesJSON, &out.Aliases); err != nil {
			return CodeProject{}, false, err
		}
	}
	return out, true, nil
}

func scanCodeProjects(rows *sql.Rows) ([]CodeProject, error) {
	out := make([]CodeProject, 0, 8)
	for rows.Next() {
		project, _, err := scanCodeProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, project)
	}
	return out, rows.Err()
}

func scanCodeProjectWorkspaces(rows *sql.Rows) ([]CodeProjectWorkspace, error) {
	out := make([]CodeProjectWorkspace, 0, 8)
	for rows.Next() {
		var ws CodeProjectWorkspace
		var lastUsed sql.NullTime
		if err := rows.Scan(&ws.Owner, &ws.ProjectID, &ws.MachineID, &ws.Path,
			&ws.Remote, &lastUsed, &ws.CreatedAt); err != nil {
			return nil, err
		}
		if lastUsed.Valid {
			used := lastUsed.Time
			ws.LastUsedAt = &used
		}
		out = append(out, ws)
	}
	return out, rows.Err()
}
