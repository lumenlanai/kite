package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

// model-keys：0.51 自带的 relay 管理子命令，只用于降级回 0.51 之前的版本。
//
//	kite-relay model-keys --to-legacy --dry-run   逐表统计「键 → 原值」能换的条数、无需换的条数、换不了的条数，换不了的列清单
//	kite-relay model-keys --to-legacy             核对无误后去掉 --dry-run 执行
//
// 换算用该电脑目录里的原生值（Native）：离线读得到的是各机的就绪目录（DSH 的原始选项串只在这里）；
// claude / codex 的键按家规则去掉厂商前缀；其余家的键本身就是原生值。
// 存的行没有电脑（账号级分档、行动、计划节点）时取所有电脑目录的并集，各机给出的原生值不一致就算换不了。
// 换不了的行原样不动，回退后会显示为不可选，由用户重新选。
// 降级前请先让网页与 MCP 进入只读维护（停写分档、自动化与派活）。
//
// 不在这里换的存量：用量桶（旧版本读得了「键@分档」）、会话事件里的运行时快照、智能体参数缓存（回退后下次上报即重建）。

var modelKeysCommand = ext.RelaySubcommand{
	Match: func() bool { return len(os.Args) > 1 && os.Args[1] == "model-keys" },
	Run: func() {
		os.Exit(runModelKeys(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	},
}

func runModelKeys(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("model-keys", flag.ContinueOnError)
	flags.SetOutput(stderr)
	toLegacy := flags.Bool("to-legacy", false, "convert stored canonical model keys back to their pre-0.51 native values")
	dryRun := flags.Bool("dry-run", false, "count only, write nothing")
	if flags.Parse(args) != nil || flags.NArg() != 0 || !*toLegacy {
		fmt.Fprintln(stderr, "usage: kite-relay model-keys --to-legacy [--dry-run]")
		return 2
	}
	cfg, err := LoadConfig(relayEdition())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if cfg.DBDSN == "" {
		fmt.Fprintln(stderr, "model-keys needs the deployment database")
		return 1
	}
	pg, err := OpenMySQLRawWithPool(ctx, cfg.DBDSN, zap.NewNop(), DBPool{MaxOpenConns: 2})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer pg.Close()
	catalog, err := loadModelKeyCatalog(ctx, pg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	reports, err := downgradeModelKeys(ctx, pg.db, catalog, !*dryRun)
	writeModelKeyReports(stdout, reports, *dryRun)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// ── 目录与换算（纯函数，单元可测）──────────────────────────────────────────────

// modelKeyCatalog 是降级时「键 → 原值」的查表：电脑 → 智能体家族 → 目录项（带 Native）。
type modelKeyCatalog struct {
	machines map[string]map[string][]wire.ModelOption
}

func newModelKeyCatalog() modelKeyCatalog {
	return modelKeyCatalog{machines: map[string]map[string][]wire.ModelOption{}}
}

func (c modelKeyCatalog) add(machineID, agent string, options []wire.ModelOption) {
	if machineID == "" || len(options) == 0 {
		return
	}
	if c.machines[machineID] == nil {
		c.machines[machineID] = map[string][]wire.ModelOption{}
	}
	vendor := wire.VendorOf(agent)
	c.machines[machineID][vendor] = append(c.machines[machineID][vendor], options...)
}

// natives 列出一个键在目录里对应的原生值：machineID 为空时查所有电脑，agent 为空时各家都查。
func (c modelKeyCatalog) natives(machineID, agent, key string) []string {
	var out []string
	vendor := ""
	if agent != "" {
		vendor = wire.VendorOf(agent)
	}
	for id, byVendor := range c.machines {
		if machineID != "" && id != machineID {
			continue
		}
		for v, options := range byVendor {
			if vendor != "" && v != vendor {
				continue
			}
			if native, ok := wire.NativeOfKey(options, key); ok {
				out = append(out, native)
			}
		}
	}
	sort.Strings(out)
	distinct := out[:0]
	for i, n := range out {
		if i == 0 || n != out[i-1] {
			distinct = append(distinct, n)
		}
	}
	return distinct
}

type modelKeyStatus int

const (
	modelKeyConverted     modelKeyStatus = iota // 键，已换成原值
	modelKeyUnchanged                           // 空值，或本来就是原值，不用换
	modelKeyUnconvertible                       // 目录里查不到，换不了
)

// legacyModelValue 把存储里的一个模型取值换回 0.51 之前的原值。
//
//	① 目录里按键查到原生值：各机给的不一致算换不了，与存的值相同算无需换；
//	② 目录里没有：claude / codex 去掉「anthropic/」「openai/」前缀（没有前缀就本来是原值）；
//	③ DSH 的旧写法是 `["供应方","模型"]` 数组，已经是原值；其余形态目录里没有就换不了；
//	④ 其它家（OpenCode、Kimi 等）的键本身就是原生值，无需换。
func (c modelKeyCatalog) legacyModelValue(machineID, agent, value string) (string, modelKeyStatus) {
	value = strings.TrimSpace(value)
	if value == "" {
		return value, modelKeyUnchanged
	}
	switch natives := c.natives(machineID, agent, value); {
	case len(natives) == 1 && natives[0] == value:
		return value, modelKeyUnchanged
	case len(natives) == 1:
		return natives[0], modelKeyConverted
	case len(natives) > 1:
		return value, modelKeyUnconvertible
	}
	switch wire.VendorOf(agent) {
	case "claude-code":
		return stripKeyProvider(value, "anthropic")
	case "codex":
		return stripKeyProvider(value, "openai")
	case "deepseek-harness":
		if _, legacy := wire.LegacyModelRef(wire.VendorOf(agent), value, nil); legacy {
			return value, modelKeyUnchanged // 数组写法本来就是原值
		}
		return value, modelKeyUnconvertible
	case "":
		// 行里没有智能体（计划节点）：认得出的家规则前缀照样去掉，别的原样。
		if native, status := stripKeyProvider(value, "anthropic"); status == modelKeyConverted {
			return native, status
		}
		return stripKeyProvider(value, "openai")
	}
	return value, modelKeyUnchanged
}

func stripKeyProvider(key, provider string) (string, modelKeyStatus) {
	if native := wire.ModelPartOf(key, provider); native != key {
		return native, modelKeyConverted
	}
	return key, modelKeyUnchanged
}

// modelKeyItem 是换不了的一条：哪张表、哪一行、哪家智能体、存的是什么。
type modelKeyItem struct {
	Row, Agent, Value string
}

type modelKeyTableReport struct {
	Table         string
	Total         int
	Converted     int
	Unchanged     int
	Unconvertible int
	Items         []modelKeyItem
}

func (r *modelKeyTableReport) note(status modelKeyStatus, row, agent, value string) {
	r.Total++
	switch status {
	case modelKeyConverted:
		r.Converted++
	case modelKeyUnchanged:
		r.Unchanged++
	default:
		r.Unconvertible++
		r.Items = append(r.Items, modelKeyItem{Row: row, Agent: agent, Value: value})
	}
}

// downgradeCarrier 换一个承载里的模型，并去掉 0.51 才有的 provider / modelLabel 快照。changed 说明这个承载要重写。
func (c modelKeyCatalog) downgradeCarrier(rep *modelKeyTableReport, row string, carrier *LaneCarrier) (changed bool) {
	if carrier == nil || carrier.Model == "" {
		return false
	}
	native, status := c.legacyModelValue(carrier.MachineID, carrier.Agent, carrier.Model)
	rep.note(status, row, carrier.Agent, carrier.Model)
	if status == modelKeyConverted {
		carrier.Model, changed = native, true
	}
	if carrier.Provider != "" || carrier.ModelLabel != "" {
		carrier.Provider, carrier.ModelLabel, changed = "", "", true
	}
	return changed
}

// downgradePolicyJSON 换账号分档里每一档的模型。
func (c modelKeyCatalog) downgradePolicyJSON(rep *modelKeyTableReport, row string, raw []byte) ([]byte, bool, error) {
	var policy ext.DispatchPolicy
	if err := json.Unmarshal(raw, &policy); err != nil {
		return nil, false, err
	}
	changed := false
	for i := range policy.Tiers {
		tier := &policy.Tiers[i]
		if tier.Model == "" {
			continue
		}
		native, status := c.legacyModelValue("", tier.Agent, tier.Model)
		rep.note(status, row+"/"+tier.Key, tier.Agent, tier.Model)
		if status == modelKeyConverted {
			tier.Model, changed = native, true
		}
		if tier.Provider != "" || tier.ModelLabel != "" {
			tier.Provider, tier.ModelLabel, changed = "", "", true
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(policy)
	return out, true, err
}

// downgradeContractJSON 换行动成员契约里的 planned / actual 承载。
func (c modelKeyCatalog) downgradeContractJSON(rep *modelKeyTableReport, row string, raw []byte) ([]byte, bool, error) {
	var contract LaneContract
	if err := json.Unmarshal(raw, &contract); err != nil {
		return nil, false, err
	}
	changed := c.downgradeCarrier(rep, row+"/planned", contract.Planned)
	if c.downgradeCarrier(rep, row+"/actual", contract.Actual) {
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(contract)
	return out, true, err
}

// downgradeLaunchJSON 换行动的启动设定。
func (c modelKeyCatalog) downgradeLaunchJSON(rep *modelKeyTableReport, row string, raw []byte) ([]byte, bool, error) {
	var launch ext.ActionLaunchSpec
	if err := json.Unmarshal(raw, &launch); err != nil {
		return nil, false, err
	}
	if launch.Model == "" {
		return raw, false, nil
	}
	native, status := c.legacyModelValue(launch.MachineID, launch.Agent, launch.Model)
	rep.note(status, row, launch.Agent, launch.Model)
	if status != modelKeyConverted {
		return raw, false, nil
	}
	launch.Model = native
	out, err := json.Marshal(launch)
	return out, true, err
}

// downgradeMemberStartJSON 换群成员承载里的模型。
func (c modelKeyCatalog) downgradeMemberStartJSON(rep *modelKeyTableReport, row string, raw []byte) ([]byte, bool, error) {
	var start groupMemberStart
	if err := json.Unmarshal(raw, &start); err != nil {
		return nil, false, err
	}
	if start.Model == "" {
		return raw, false, nil
	}
	native, status := c.legacyModelValue(start.MachineID, start.Agent, start.Model)
	rep.note(status, row, start.Agent, start.Model)
	if status != modelKeyConverted {
		return raw, false, nil
	}
	start.Model = native
	out, err := json.Marshal(start)
	return out, true, err
}

// ── 读目录与逐表执行 ──────────────────────────────────────────────────────────

func loadModelKeyCatalog(ctx context.Context, pg *MySQLStore) (modelKeyCatalog, error) {
	catalog := newModelKeyCatalog()
	ctx = dbpolicy.WithCrossCut(ctx, "model_keys_cli.go", dbpolicy.CrossMigration)
	// DSH 的可选清单在就绪目录里：项的 ID 是键，Native 是原始选项串。
	rows, err := pg.db.QueryContext(ctx, `SELECT machine_id, agent, result_json FROM agent_readiness`)
	if err != nil {
		return catalog, fmt.Errorf("read agent_readiness: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var machineID, agent string
		var raw []byte
		if err := rows.Scan(&machineID, &agent, &raw); err != nil {
			return catalog, err
		}
		var readiness wire.AgentReadiness
		if json.Unmarshal(raw, &readiness) != nil || readiness.Catalog == nil {
			continue
		}
		options := make([]wire.ModelOption, 0, len(readiness.Catalog.Models))
		for _, model := range readiness.Catalog.Models {
			if model.Native == "" {
				continue
			}
			options = append(options, wire.ModelOption{Key: model.ID, Provider: model.Provider, Model: model.Model, Native: model.Native})
		}
		catalog.add(machineID, agent, options)
	}
	return catalog, rows.Err()
}

// modelKeyColumnTable 是一张「模型取值就是一列」的表。查询返回 4 列主键（不足补空串）、machine、agent、value。
type modelKeyColumnTable struct {
	name    string
	query   string
	update  string
	pkCount int
}

var modelKeyColumnTables = []modelKeyColumnTable{
	{"agent_tasks.model", `SELECT id, '', '', '', '', agent, model FROM agent_tasks WHERE model<>''`,
		`UPDATE agent_tasks SET model=? WHERE id=?`, 1},
	{"agent_task_lanes.model", `SELECT task_id, lane_key, '', '', '', agent, model FROM agent_task_lanes WHERE model<>''`,
		`UPDATE agent_task_lanes SET model=? WHERE task_id=? AND lane_key=?`, 2},
	{"work_orders.model", `SELECT id, '', '', '', target_machine, target_agent, model FROM work_orders WHERE model<>''`,
		`UPDATE work_orders SET model=? WHERE id=?`, 1},
	{"action_plan_nodes.model", `SELECT owner, project_id, plan_revision, node_id, '', '', model FROM action_plan_nodes WHERE model<>''`,
		`UPDATE action_plan_nodes SET model=? WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=?`, 4},
	{"kite_bots.model", `SELECT bot_id, '', '', '', machine_id, agent, model FROM kite_bots WHERE model<>''`,
		`UPDATE kite_bots SET model=? WHERE bot_id=?`, 1},
}

// modelKeyJSONTable 是模型取值嵌在一列 JSON 里的表。查询返回 pk…、machine、agent、json 原文。
type modelKeyJSONTable struct {
	name    string
	query   string
	update  string
	pkCount int
	convert func(modelKeyCatalog, *modelKeyTableReport, string, []byte) ([]byte, bool, error)
}

var modelKeyJSONTables = []modelKeyJSONTable{
	{"account_dispatch_policy.policy_json", `SELECT owner, '', '', policy_json FROM account_dispatch_policy`,
		`UPDATE account_dispatch_policy SET policy_json=? WHERE owner=?`, 1, modelKeyCatalog.downgradePolicyJSON},
	{"agent_task_lanes.contract_json", `SELECT task_id, lane_key, '', contract_json FROM agent_task_lanes WHERE contract_json IS NOT NULL`,
		`UPDATE agent_task_lanes SET contract_json=? WHERE task_id=? AND lane_key=?`, 2, modelKeyCatalog.downgradeContractJSON},
	{"agent_tasks.launch_json", `SELECT id, '', '', launch_json FROM agent_tasks WHERE launch_json IS NOT NULL AND launch_json<>''`,
		`UPDATE agent_tasks SET launch_json=? WHERE id=?`, 1, modelKeyCatalog.downgradeLaunchJSON},
	{"kite_group_members.start_json", `SELECT group_id, member_id, '', start_json FROM kite_group_members WHERE start_json IS NOT NULL`,
		`UPDATE kite_group_members SET start_json=? WHERE group_id=? AND member_id=?`, 2, modelKeyCatalog.downgradeMemberStartJSON},
}

// downgradeModelKeys 逐表统计并（apply 为真时）写回。写回按表在一个事务里做，任何一行写不进去整张表回滚。
func downgradeModelKeys(ctx context.Context, db *sql.DB, catalog modelKeyCatalog, apply bool) ([]*modelKeyTableReport, error) {
	var reports []*modelKeyTableReport
	for _, table := range modelKeyColumnTables {
		rep, err := downgradeColumnTable(ctx, db, catalog, table, apply)
		reports = append(reports, rep)
		if err != nil {
			return reports, fmt.Errorf("%s：%w", table.name, err)
		}
	}
	for _, table := range modelKeyJSONTables {
		rep, err := downgradeJSONTable(ctx, db, catalog, table, apply)
		reports = append(reports, rep)
		if err != nil {
			return reports, fmt.Errorf("%s：%w", table.name, err)
		}
	}
	return reports, nil
}

type modelKeyUpdate struct {
	args []any
}

// modelKeyContexts 给一张表的读、写各备一个带降级子命令标记的上下文。
// agent_tasks 是缓存表：读按缓存回填路径，写按缓存写路径（子命令跑在维护窗口，不经进程缓存）。
func modelKeyContexts(ctx context.Context, tableName string) (read, write context.Context) {
	ctx = dbpolicy.WithCrossCut(ctx, "model_keys_cli.go", dbpolicy.CrossMigration)
	if strings.HasPrefix(tableName, "agent_tasks.") {
		return dbpolicy.WithCacheFill(ctx, "agent_tasks"), dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite)
	}
	return ctx, ctx
}

func downgradeColumnTable(ctx context.Context, db *sql.DB, catalog modelKeyCatalog, table modelKeyColumnTable, apply bool) (*modelKeyTableReport, error) {
	rep := &modelKeyTableReport{Table: table.name}
	readCtx, writeCtx := modelKeyContexts(ctx, table.name)
	rows, err := db.QueryContext(readCtx, table.query)
	if err != nil {
		return rep, err
	}
	var updates []modelKeyUpdate
	for rows.Next() {
		var pk [4]string
		var machine, agent, value string
		if err := rows.Scan(&pk[0], &pk[1], &pk[2], &pk[3], &machine, &agent, &value); err != nil {
			rows.Close()
			return rep, err
		}
		native, status := catalog.legacyModelValue(machine, agent, value)
		if status == modelKeyConverted && len(native) > wire.ModelNativeMaxLen {
			status = modelKeyUnconvertible // 列放不下原值（VARCHAR(80)），写进去会整张表回滚
		}
		rep.note(status, strings.Join(pk[:table.pkCount], "/"), agent, value)
		if status == modelKeyConverted {
			args := []any{native}
			for _, key := range pk[:table.pkCount] {
				args = append(args, key)
			}
			updates = append(updates, modelKeyUpdate{args: args})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, err
	}
	rows.Close()
	return rep, applyModelKeyUpdates(writeCtx, db, table.update, updates, apply)
}

func downgradeJSONTable(ctx context.Context, db *sql.DB, catalog modelKeyCatalog, table modelKeyJSONTable, apply bool) (*modelKeyTableReport, error) {
	rep := &modelKeyTableReport{Table: table.name}
	readCtx, writeCtx := modelKeyContexts(ctx, table.name)
	rows, err := db.QueryContext(readCtx, table.query)
	if err != nil {
		return rep, err
	}
	var updates []modelKeyUpdate
	for rows.Next() {
		var pk [3]string
		var raw []byte
		if err := rows.Scan(&pk[0], &pk[1], &pk[2], &raw); err != nil {
			rows.Close()
			return rep, err
		}
		if len(raw) == 0 {
			continue
		}
		row := strings.Join(pk[:table.pkCount], "/")
		out, changed, err := table.convert(catalog, rep, row, raw)
		if err != nil {
			rows.Close()
			return rep, fmt.Errorf("row %s: unreadable JSON: %w", row, err)
		}
		if changed {
			args := []any{string(out)}
			for _, key := range pk[:table.pkCount] {
				args = append(args, key)
			}
			updates = append(updates, modelKeyUpdate{args: args})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, err
	}
	rows.Close()
	return rep, applyModelKeyUpdates(writeCtx, db, table.update, updates, apply)
}

func applyModelKeyUpdates(ctx context.Context, db *sql.DB, statement string, updates []modelKeyUpdate, apply bool) error {
	if !apply || len(updates) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, update := range updates {
		if _, err := tx.ExecContext(ctx, statement, update.args...); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

const modelKeyListMax = 200

func writeModelKeyReports(out io.Writer, reports []*modelKeyTableReport, dryRun bool) {
	mode := "applied"
	if dryRun {
		mode = "dry run, nothing written"
	}
	fmt.Fprintf(out, "model-keys --to-legacy: %s\n", mode)
	for _, rep := range reports {
		fmt.Fprintf(out, "%s: total %d, convertible %d, unchanged %d, unconvertible %d\n", rep.Table, rep.Total, rep.Converted, rep.Unchanged, rep.Unconvertible)
		for i, item := range rep.Items {
			if i == modelKeyListMax {
				fmt.Fprintf(out, "  ... %d more not listed\n", len(rep.Items)-modelKeyListMax)
				break
			}
			fmt.Fprintf(out, "  unconvertible: %s | %s | %s\n", item.Row, item.Agent, item.Value)
		}
	}
	fmt.Fprintln(out, "Unconvertible entries are left as they are; after the rollback they show as not selectable and the user picks again.")
}
