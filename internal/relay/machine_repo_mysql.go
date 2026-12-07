package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

// MachineRecord 是机群注册表的持久化行（machines 表）。online 不落库（重启即 false，等重连转 true）。
// DisplayName 是用户网页改的别名，与 hostname 正交、daemon 心跳不覆盖。
// Agents 是 daemon 自报的**完整能力集**（scope 过滤前）：跨重启回填离线机已知 agents，
// 并供 scope 改动时就地重算可见 agents（可见 = 已装 ∩ scope）。daemon 重连覆盖为最新能力集。
type MachineRecord struct {
	Retired     bool
	ID          string
	Hostname    string
	OS          string // 该机操作系统（daemon hello.OS）；落库供离线机恢复引导。
	Workspace   string
	DisplayName string
	Agents      []AgentInfo
	LastSeen    time.Time
}

// MachineRepo 持久化机群注册表：重启后 Registry.Hydrate 从此回填已知机器，
// online=false 占位等 daemon 重连。nil repo（DSN 空）退回纯内存，Registry 不落库（重启即丢）。
type MachineRepo interface {
	// EnsureMachine 为刚完成入册、尚未 hello 的机器插入离线占位；已存在时绝不覆盖 daemon
	// 上报的 hostname/workspace/agents/last_seen。新占位先标 pending，owner/token 确认前不得被 Hydrate。
	// 返回 inserted 供入册失败时精确回滚本次新占位。
	EnsureMachine(m MachineRecord) (inserted bool, err error)
	// ConfirmEnrollment 在 owner/token 已原子落库后确认占位。只有确认行才可跨重启回填并对 owner 可见。
	ConfirmEnrollment(id string) error
	// SaveMachine upsert 一台机器（接入 / 能力重报时调，心跳不写库）。不覆盖 display_name。
	SaveMachine(m MachineRecord) error
	// UpdateLastSeenBatch checkpoints all currently online IDs in one UPDATE.
	UpdateLastSeenBatch(ctx context.Context, ids []string, at time.Time) error
	// LoadMachines 读全部已知机器（启动回填用）。
	LoadMachines() ([]MachineRecord, error)
	// UpdateDisplayName 只更新一台机器的显示名（用户改名用）。
	UpdateDisplayName(id, name string) error
	// UpdateMachineOS 只更新一台机器的 OS（daemon 接入时据 hello.OS）。
	UpdateMachineOS(id, os string) error
	// RemoveMachine 永久删除一台机器记录（web 移除机器）。
	// 仅删 machines 行；其 token 的吊销 / removed 标记由 authn.Remove 负责（两件事分层）。
	RemoveMachine(id string) error
}

// mysqlMachineRepo 是 MachineRepo 的 MySQL 实现。
type mysqlMachineRepo struct {
	pg          *MySQLStore
	residentCA1 *cache.Resident
}

// NewMysqlMachineRepo 构建 MySQL 机群仓。
func NewMysqlMachineRepo(pg *MySQLStore) *mysqlMachineRepo {
	r := &mysqlMachineRepo{pg: pg}
	// The standalone repository owns no in-memory rows; App replaces this
	// declaration with its registry projection and purge callback at binding.
	r.residentCA1 = cache.DeclareResident(cache.NewRegistry(cache.NoopBus(), nil), cache.ResidentSpec{Name: "ca1.machines.repo", Table: "machines", Size: func() int { return 0 }, Purge: func(context.Context, string) error { return nil }})
	return r
}

func (r *mysqlMachineRepo) ensureMachineRawCA1(ctx context.Context, m MachineRecord) (bool, error) {
	if m.LastSeen.IsZero() {
		m.LastSeen = time.Now()
	}
	agentsJSON, err := marshalMachineAgents(m.Agents)
	if err != nil {
		return false, err
	}
	res, err := r.pg.db.ExecContext(ctx, `
		INSERT IGNORE INTO machines (id, hostname, workspace, display_name, agents, last_seen, enrollment_pending)
		VALUES (?,?,?,?,?,?,TRUE)
	`, m.ID, m.Hostname, m.Workspace, m.DisplayName, string(agentsJSON), m.LastSeen)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *mysqlMachineRepo) confirmEnrollmentRawCA1(ctx context.Context, id string) error {
	res, err := r.pg.db.ExecContext(ctx, `UPDATE machines SET enrollment_pending=FALSE WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	// MySQL 对“本来就是 FALSE”的幂等 UPDATE 返回 0；只有记录确实不存在才算失败。
	var exists bool
	if err := r.pg.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines WHERE id=?)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("确认入册失败：机器记录 %q 不存在", id)
	}
	return nil
}

func (r *mysqlMachineRepo) saveMachineRawCA1(ctx context.Context, m MachineRecord) error {
	if m.LastSeen.IsZero() {
		m.LastSeen = time.Now()
	}
	// agents 存完整能力集 JSON；nil → '[]'（与列默认一致）。
	agentsJSON, err := marshalMachineAgents(m.Agents)
	if err != nil {
		return err
	}
	// display_name 仅在首次 INSERT 落（Connect 路径传 ''）；ON DUPLICATE **不更新它**——
	// daemon 心跳/重连不得覆盖用户改的别名。
	// agents 则**随重连更新**（daemon 每次接入自报最新能力集，覆盖旧值）。
	// os 不在此 upsert 写（os 列靠 DEFAULT '' 占位 + Registry.SetMachineOS 经 UpdateMachineOS 单独落，
	// 职责单一、且避免 daemon 心跳 upsert 误清 os）；display_name 同样仅首 INSERT 落、ON DUPLICATE 不覆盖。
	_, err = r.pg.db.ExecContext(ctx, `
		INSERT INTO machines (id, hostname, workspace, display_name, agents, last_seen, enrollment_pending)
		VALUES (?,?,?,?,?,?,FALSE)
		ON DUPLICATE KEY UPDATE
			hostname=VALUES(hostname),
			workspace=VALUES(workspace),
			agents=VALUES(agents),
			enrollment_pending=FALSE
	`, m.ID, m.Hostname, m.Workspace, m.DisplayName, string(agentsJSON), m.LastSeen)
	return err
}

func (r *mysqlMachineRepo) updateLastSeenBatchRawCA1(ctx context.Context, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, 1, len(ids)+1)
	args[0] = at
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := r.pg.db.ExecContext(ctx, `UPDATE machines SET last_seen=GREATEST(last_seen,?) WHERE enrollment_pending=FALSE AND id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, args...)
	return err
}

func (r *mysqlMachineRepo) LoadMachines() ([]MachineRecord, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT id, hostname, os, workspace, display_name, agents, last_seen, retired_at IS NOT NULL
		FROM machines WHERE enrollment_pending=FALSE
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MachineRecord
	for rows.Next() {
		var m MachineRecord
		var agentsJSON []byte
		if err := rows.Scan(&m.ID, &m.Hostname, &m.OS, &m.Workspace, &m.DisplayName, &agentsJSON, &m.LastSeen, &m.Retired); err != nil {
			return nil, err
		}
		// agents 容错解析：解析失败 / 空 → 空切片（不阻断回填，仅该机 agents 暂空等重连）。
		m.Agents, _ = unmarshalMachineAgents(agentsJSON)
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateDisplayName 只改一台机器的显示名；不动 hostname/workspace/last_seen。
func (r *mysqlMachineRepo) updateDisplayNameRawCA1(ctx context.Context, id, name string) error {
	_, err := r.pg.db.ExecContext(ctx, `UPDATE machines SET display_name=? WHERE id=?`, name, id)
	return err
}

// UpdateMachineOS 只更新一台机器的 OS；不动 hostname/workspace/agents/last_seen。
func (r *mysqlMachineRepo) updateMachineOSRawCA1(ctx context.Context, id, os string) error {
	_, err := r.pg.db.ExecContext(ctx, `UPDATE machines SET os=? WHERE id=?`, os, id)
	return err
}

// RemoveMachine 永久删除一台机器记录；token 的吊销 / removed 由 authn.Remove 负责。
func (r *mysqlMachineRepo) removeMachineRawCA1(ctx context.Context, id string) error {
	_, err := r.pg.db.ExecContext(ctx, `DELETE FROM machines WHERE id=?`, id)
	return err
}

func (r *mysqlMachineRepo) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.pg.ctx, 10*time.Second)
}

// 安装事实只在出站投影时降级；数据库 JSON 保留原始字段，不使用 web 的 json:"-" 视图。
// 嵌入 AgentInfo 保持历史公开字段的存储形状；没有新 SQL 列或 wire 字段。
type machineAgentRecord struct {
	AgentInfo
	Features         map[string]string          `json:"features,omitempty"`
	AccountStatus    wire.AgentAccountStatus    `json:"accountStatus,omitempty"`
	SelfInstall      bool                       `json:"selfInstall,omitempty"`
	Install          string                     `json:"install,omitempty"`
	InstallReason    string                     `json:"installReason,omitempty"`
	InstallState     string                     `json:"installState,omitempty"`
	InstallVersion   string                     `json:"installVersion,omitempty"`
	InstallProgress  *wire.AgentInstallProgress `json:"installProgress,omitempty"`
	InstallPlan      *wire.AgentInstallPlan     `json:"installPlan,omitempty"`
	InstallNeedBytes int64                      `json:"installNeedBytes,omitempty"`
	InstallPlatform  string                     `json:"installPlatform,omitempty"`
	InstallRetryAt   int64                      `json:"installRetryAt,omitempty"`
	InstallSource    string                     `json:"installSource,omitempty"`
}

func marshalMachineAgents(agents []AgentInfo) ([]byte, error) {
	records := make([]machineAgentRecord, 0, len(agents))
	for _, a := range agents {
		records = append(records, machineAgentRecord{AgentInfo: a, Features: a.Features, AccountStatus: a.AccountStatus, SelfInstall: a.SelfInstall, Install: a.Install, InstallReason: a.InstallReason, InstallState: a.InstallState, InstallVersion: a.InstallVersion,
			InstallProgress: a.InstallProgress, InstallPlan: a.InstallPlan, InstallNeedBytes: a.InstallNeedBytes, InstallPlatform: a.InstallPlatform, InstallRetryAt: a.InstallRetryAt, InstallSource: a.InstallSource})
	}
	return json.Marshal(records)
}

func unmarshalMachineAgents(raw []byte) ([]AgentInfo, error) {
	var records []machineAgentRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, err
	}
	agents := make([]AgentInfo, 0, len(records))
	for _, r := range records {
		a := r.AgentInfo
		a.Features = r.Features
		a.AccountStatus = r.AccountStatus
		a.SelfInstall, a.Install, a.InstallReason, a.InstallState, a.InstallVersion = r.SelfInstall, r.Install, r.InstallReason, r.InstallState, r.InstallVersion
		a.InstallProgress, a.InstallPlan, a.InstallNeedBytes, a.InstallPlatform, a.InstallRetryAt = r.InstallProgress, r.InstallPlan, r.InstallNeedBytes, r.InstallPlatform, r.InstallRetryAt
		a.InstallSource = r.InstallSource
		agents = append(agents, a)
	}
	return agents, nil
}
