package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── agent 参数矩阵的缓存────────────────────────────────
//
// 🔴 用户 2026-08-25：「提供机器和 agent 的时候需要把可用模型列表和思考深度当作
// agent 参数矩阵给到领队」。
//
// 缘由：那天一场行动把「读六篇 docs app 原文 + 核对整仓合规」的活整块派给了一台
// 设成 gpt-5.6-luna（快模型）的 codex，连着两轮被同一个理由打回。领队不是选错了——
// 它**不知道那台机器上还有 sol**：候选清单里只有寻址位与用户手写的三样话，
// 而可选清单是**按需探针**（用户在设置页点「重新读取可选项」才去问一次），
// 探完直接回给那次 HTTP 请求，一个字节都没留下。
//
// 为什么不在拟计划时现探：一次探要在目标机上真起一个 CLI 进程、十几秒，还可能 busy
// 或超时；领队一轮要看整份清单，几个候选就是几分钟。
//
// 所以留一份缓存：设置页那次刷新顺手落一份（零新增成本——用户点的本来就是「去问一遍」），
// 拟计划时读它。**没探过、探失败、unsupported 的一律不给这一段**（同「认不出的码一律
// 不显示」的纪律）：宁可这一句不说，不摆一个我们并不知道的清单。
//
// 陈旧值仍然给：模型清单不是每小时变的东西，而「有得换」这个判断只要方向对就有用；
// 真填错了有 WorkOrder.UnappliedOptions 兜着——目标机会如实回报「这一项没生效」。

// agentRunOptionsSnapshot 是「这台机器上这一家能用哪些模型、哪些思考深度」的一份缓存。
type agentRunOptionsSnapshot struct {
	MachineID string
	Agent     string
	Status    string
	Code      string
	Models    []string
	Efforts   []string
	// ModelEfforts 是「按模型给的思考深度」（opencode 2.x，C49）；其它厂商为空。
	ModelEfforts map[string][]string
	ProbedAt     time.Time
}

// usable 报告这份缓存能不能拿去给领队看。
//
// 只有曾经成功读到的非空清单可用。最近一次读取失败时保留旧清单，
// Status 和 Code 仍记录最新结局；从未成功读取时清单为空。
func (s agentRunOptionsSnapshot) usable() bool {
	return len(s.Models) > 0 || len(s.Efforts) > 0 || len(s.ModelEfforts) > 0
}

// wireAgentRunOptionsOK 与 wire.AgentRunOptionsOK 同值；单独取名是为了让这份缓存
// 在读到历史行时不必依赖 wire 包的取值仍然可读。
const wireAgentRunOptionsOK = "ok"

// agentRunOptionsStore 是参数矩阵的持久化面。
//
// 没实现它的部署（内存兜底）一切照跑，只是拟计划时没有这一段——如实降级，不假装有。
type agentRunOptionsStore interface {
	// PutAgentRunOptions 落一份探测结果（同一台机同一家覆盖上一份）。
	PutAgentRunOptions(ctx context.Context, snapshot agentRunOptionsSnapshot) error
	// ListAgentRunOptions 按「机器 × 家」批量读回。读不到的键不出现在结果里。
	ListAgentRunOptions(ctx context.Context, machineIDs []string) (map[string]agentRunOptionsSnapshot, error)
}

// agentRunOptionsKey 是缓存的键：一台机器上的一家。
func agentRunOptionsKey(machineID, agent string) string {
	return strings.TrimSpace(machineID) + "\x00" + strings.TrimSpace(agent)
}

// ── 内存实现（无库部署与测试）───────────────────────────────────────────────

type memAgentRunOptionsStore struct {
	mu sync.RWMutex
	m  map[string]agentRunOptionsSnapshot
}

func newMemAgentRunOptionsStore() *memAgentRunOptionsStore {
	return &memAgentRunOptionsStore{m: make(map[string]agentRunOptionsSnapshot)}
}

func (s *memAgentRunOptionsStore) PutAgentRunOptions(
	_ context.Context,
	snapshot agentRunOptionsSnapshot,
) error {
	if !normalizeAgentRunOptionsSnapshot(&snapshot) {
		return errActionRuntimeInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := agentRunOptionsKey(snapshot.MachineID, snapshot.Agent)
	previous := s.m[key]
	if snapshot.Status != wireAgentRunOptionsOK || len(snapshot.Models) == 0 {
		snapshot.Models = previous.Models
	}
	if snapshot.Status != wireAgentRunOptionsOK || len(snapshot.Efforts) == 0 {
		snapshot.Efforts = previous.Efforts
	}
	if snapshot.Status != wireAgentRunOptionsOK || len(snapshot.ModelEfforts) == 0 {
		snapshot.ModelEfforts = previous.ModelEfforts
	}
	s.m[key] = snapshot
	return nil
}

func (s *memAgentRunOptionsStore) ListAgentRunOptions(
	_ context.Context,
	machineIDs []string,
) (map[string]agentRunOptionsSnapshot, error) {
	wanted := make(map[string]bool, len(machineIDs))
	for _, id := range machineIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			wanted[trimmed] = true
		}
	}
	out := make(map[string]agentRunOptionsSnapshot)
	if len(wanted) == 0 {
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, snapshot := range s.m {
		if wanted[snapshot.MachineID] {
			out[key] = snapshot
		}
	}
	return out, nil
}

// normalizeAgentRunOptionsSnapshot 收口写入形状：键不能空，清单去空白、去重、有上限。
func normalizeAgentRunOptionsSnapshot(snapshot *agentRunOptionsSnapshot) bool {
	snapshot.MachineID = strings.TrimSpace(snapshot.MachineID)
	snapshot.Agent = strings.TrimSpace(snapshot.Agent)
	snapshot.Status = strings.TrimSpace(snapshot.Status)
	snapshot.Code = strings.TrimSpace(snapshot.Code)
	if snapshot.MachineID == "" || snapshot.Agent == "" || snapshot.Status == "" {
		return false
	}
	// 模型清单里是规范键，上限是键的 80 字节（不是深度那种 64 字符的短取值）。
	snapshot.Models = normalizeAgentRunOptionListMax(snapshot.Models, wire.ModelKeyMaxLen)
	snapshot.Efforts = normalizeAgentRunOptionList(snapshot.Efforts)
	snapshot.ModelEfforts = normalizeAgentModelEfforts(snapshot.ModelEfforts)
	if snapshot.Status == wireAgentRunOptionsOK && len(snapshot.Models) == 0 && len(snapshot.Efforts) == 0 && len(snapshot.ModelEfforts) == 0 {
		snapshot.Status, snapshot.Code = wire.AgentRunOptionsUnavailable, "empty_list"
	}
	if snapshot.ProbedAt.IsZero() {
		snapshot.ProbedAt = time.Now().UTC()
	}
	snapshot.ProbedAt = snapshot.ProbedAt.UTC()
	return true
}

// maxAgentRunOptionEntries 是单边清单的条数上限。
//
// 它不是性能考虑：这份清单要进领队的提示词，而提示词的每一个字都在花上下文。
// 一家 CLI 真列出几十个模型时，全塞进去只会把「这一步交给谁」淹掉。
const maxAgentRunOptionEntries = 24

// maxAgentRunOptionRunes 是单条取值的长度上限（模型标识不该有这么长）。
const maxAgentRunOptionRunes = 64

// normalizeAgentModelEfforts 与 daemon 共用 wire.EffortMatrixModels / Variants 这组上限；
// 超限时按模型名排序后截断，保证不同 map 迭代顺序下结果一致。
func normalizeAgentModelEfforts(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	models := make([]string, 0, len(in))
	for model := range in {
		model = strings.TrimSpace(model)
		if !wire.ModelValueValid(model) {
			continue
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil
	}
	if len(models) > wire.EffortMatrixModels {
		sort.Strings(models)
		models = models[:wire.EffortMatrixModels]
	}
	out := make(map[string][]string, len(models))
	for _, model := range models {
		variants := make([]string, 0, len(in[model]))
		seen := make(map[string]bool, len(in[model]))
		for _, value := range in[model] {
			value = strings.TrimSpace(value)
			if wire.EffortValueValid(value) && !seen[value] {
				seen[value] = true
				variants = append(variants, value)
			}
		}
		if len(variants) > wire.EffortMatrixVariants {
			sort.Strings(variants)
			variants = variants[:wire.EffortMatrixVariants]
		}
		out[model] = variants
	}
	return out
}

func normalizeAgentRunOptionList(values []string) []string {
	return normalizeAgentRunOptionListMax(values, maxAgentRunOptionRunes)
}

func normalizeAgentRunOptionListMax(values []string, maxRunes int) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || seen[trimmed] || len([]rune(trimmed)) > maxRunes {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	if len(out) > maxAgentRunOptionEntries {
		sort.Strings(out)
		out = out[:maxAgentRunOptionEntries]
	}
	return out
}

// ── MySQL 实现（挂在既有会话仓上，与 archiveRescrubStateStore 同一模式）──────

var _ agentRunOptionsStore = (*mysqlSessionRepo)(nil)

func (r *mysqlSessionRepo) PutAgentRunOptions(
	ctx context.Context,
	snapshot agentRunOptionsSnapshot,
) error {
	if !normalizeAgentRunOptionsSnapshot(&snapshot) {
		return errActionRuntimeInvalid
	}
	if snapshot.Status != wireAgentRunOptionsOK {
		snapshot.Models, snapshot.Efforts, snapshot.ModelEfforts = nil, nil, nil
	}
	models, err := json.Marshal(snapshot.Models)
	if err != nil {
		return err
	}
	efforts, err := json.Marshal(snapshot.Efforts)
	if err != nil {
		return err
	}
	modelEfforts := []byte("null")
	if len(snapshot.ModelEfforts) > 0 {
		modelEfforts, err = json.Marshal(snapshot.ModelEfforts)
		if err != nil {
			return err
		}
	}
	_, err = r.pg.db.ExecContext(ctx,
		`INSERT INTO agent_run_options
		   (machine_id, agent, status, code, models_json, efforts_json, model_efforts_json, probed_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   status=VALUES(status), code=VALUES(code),
		   models_json=IF(VALUES(status)='ok' AND JSON_TYPE(VALUES(models_json))='ARRAY' AND JSON_LENGTH(VALUES(models_json)) > 0, VALUES(models_json), models_json),
		   efforts_json=IF(VALUES(status)='ok' AND JSON_TYPE(VALUES(efforts_json))='ARRAY' AND JSON_LENGTH(VALUES(efforts_json)) > 0, VALUES(efforts_json), efforts_json),
		   model_efforts_json=IF(VALUES(status)='ok' AND JSON_TYPE(VALUES(model_efforts_json))='OBJECT' AND JSON_LENGTH(VALUES(model_efforts_json)) > 0, VALUES(model_efforts_json), model_efforts_json),
		   probed_at=VALUES(probed_at)`,
		snapshot.MachineID, snapshot.Agent, snapshot.Status, snapshot.Code,
		string(models), string(efforts), string(modelEfforts), snapshot.ProbedAt,
	)
	return err
}

func (r *mysqlSessionRepo) ListAgentRunOptions(
	ctx context.Context,
	machineIDs []string,
) (map[string]agentRunOptionsSnapshot, error) {
	out := make(map[string]agentRunOptionsSnapshot)
	ids := make([]any, 0, len(machineIDs))
	seen := make(map[string]bool, len(machineIDs))
	for _, id := range machineIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		ids = append(ids, trimmed)
	}
	if len(ids) == 0 {
		return out, nil
	}
	query := `SELECT machine_id, agent, status, code, models_json, efforts_json, model_efforts_json, probed_at
	            FROM agent_run_options WHERE machine_id IN (?` +
		strings.Repeat(",?", len(ids)-1) + `)`
	rows, err := r.pg.db.QueryContext(ctx, query, ids...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var snapshot agentRunOptionsSnapshot
		var models, efforts, modelEfforts sql.NullString
		if err := rows.Scan(
			&snapshot.MachineID, &snapshot.Agent, &snapshot.Status, &snapshot.Code,
			&models, &efforts, &modelEfforts, &snapshot.ProbedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(models.String), &snapshot.Models)
		_ = json.Unmarshal([]byte(efforts.String), &snapshot.Efforts)
		if modelEfforts.Valid {
			_ = json.Unmarshal([]byte(modelEfforts.String), &snapshot.ModelEfforts)
		}
		canonSnapshotKeys(&snapshot)
		out[agentRunOptionsKey(snapshot.MachineID, snapshot.Agent)] = snapshot
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// canonSnapshotKeys 读出缓存时把模型清单与按模型深度的索引换成规范键：0.51 之前写下的行是各家原生写法，
// 之后写下的已经是键（经 wire.LegacyModelRef 读，键原样通过）。这是缓存，换不了的保持原样，下次上报会覆盖。
func canonSnapshotKeys(s *agentRunOptionsSnapshot) {
	vendor := modelVendor(s.Agent)
	keyOf := func(model string) string {
		if ref, ok := legacyRef(vendor, model, nil); ok && ref.Valid() {
			return ref.Key()
		}
		return model
	}
	for i, model := range s.Models {
		s.Models[i] = keyOf(model)
	}
	if len(s.ModelEfforts) > 0 {
		converted := make(map[string][]string, len(s.ModelEfforts))
		for model, variants := range s.ModelEfforts {
			converted[keyOf(model)] = variants
		}
		s.ModelEfforts = converted
	}
}
