package relay

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

// machinePurposesMigration 是用途表的迁移文件名；存量 machine_kind 的转入由 migrateMachinePurposes 完成。
const machinePurposesMigration = "0200_machine_purposes.sql"

// mysqlPurposeRepo 是 PurposeRepo 的 MySQL 实现（表见 migrations/0200_machine_purposes.sql）。
type mysqlPurposeRepo struct {
	ca2PurposeBinding
	pg *MySQLStore
}

// NewMysqlPurposeRepo 构建 MySQL 用途仓。
func NewMysqlPurposeRepo(pg *MySQLStore) *mysqlPurposeRepo {
	r := &mysqlPurposeRepo{pg: pg}
	r.bindPurposeCA2(cache.NewRegistry(nil, nil), r.purposeRowsCA2, r.purposeRefsCA2, 30*time.Second)
	return r
}

func (r *mysqlPurposeRepo) queryCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, purposeStoreTimeout)
}

func (r *mysqlPurposeRepo) EnsurePresets(ctx context.Context, owner string) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawEnsurePresetsCA2(ctx, owner) })
}

// sqlExecer 是 *sql.DB 与 *sql.Tx 共有的写入口。
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ensureOwnerPresets 用确定性 id 插入三条预置；已存在的原样保留（用户可能已改过「不派活」）。

func (r *mysqlPurposeRepo) Load(ctx context.Context, owner string) (purposeData, error) {
	return r.loadPurposeCA2(ctx, owner)
}

func (r *mysqlPurposeRepo) Create(ctx context.Context, owner string, p MachinePurpose) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawCreateCA2(ctx, owner, p) })
}

func (r *mysqlPurposeRepo) Update(ctx context.Context, owner, id string, name *string, noDispatch *bool) (row MachinePurpose, err error) {
	err = r.writePurposeCA2(ctx, owner, func(ctx context.Context) error {
		row, err = r.rawUpdateCA2(ctx, owner, id, name, noDispatch)
		return err
	})
	return
}

func (r *mysqlPurposeRepo) Delete(ctx context.Context, owner, id string, check func(MachinePurpose, []string) error) (gone bool, machines []string, err error) {
	err = r.writePurposeCA2(ctx, owner, func(ctx context.Context) error {
		gone, machines, err = r.rawDeleteCA2(ctx, owner, id, check)
		return err
	})
	return
}

func (r *mysqlPurposeRepo) SetMachine(ctx context.Context, owner, machineID string, purposeIDs []string) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawSetMachineCA2(ctx, owner, machineID, purposeIDs) })
}

func (r *mysqlPurposeRepo) ForgetMachine(ctx context.Context, machineID string) error {
	r.purposeGeneration.Add(1)
	defer r.purposeGeneration.Add(1)
	return r.writePurposeCA2(ctx, "", func(ctx context.Context) error { return r.rawForgetMachineCA2(ctx, machineID) })
}

func (r *mysqlPurposeRepo) ForgetOwner(ctx context.Context, owner string) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawForgetOwnerCA2(ctx, owner) })
}

// migrateMachinePurposes 是 0200 的迁移函数（唯一一处把旧 machines.machine_kind 的现值转成用途引用）：
// 先建表（幂等 DDL），再在一个事务里为有旧类型的电脑所属账号补齐预置、写引用，最后记账。
// 旧列不动：回退到上一版的 relay 仍读它。账本里已有这条就什么也不做——重复启动不会把用户之后的改动覆盖回去。
func (p *MySQLStore) migrateMachinePurposes(ctx context.Context, applied bool) error {
	const name = machinePurposesMigration
	if applied {
		return nil
	}
	body, err := migrationFS.ReadFile("migrations/" + name)
	if err != nil {
		return err
	}
	for _, stmt := range splitSQLStatements(string(body)) {
		if _, err := p.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	legacies, err := legacyMachinePurposesCA1(ctx, tx)
	if err != nil {
		return err
	}
	ensured := map[string]bool{}
	for _, l := range legacies {
		preset := strings.ToLower(strings.TrimSpace(l.kind))
		if preset != purposePresetDev && preset != purposePresetEnv && preset != purposePresetProd {
			continue // 不认识的旧值按没设处理，与迁移前的读法一致
		}
		if l.owner == "" {
			continue // 查不到归属的电脑没有账号可挂用途（也没有人能在界面里看到它），旧值留在旧列里
		}
		if !ensured[l.owner] {
			if err := ensureOwnerPresets(ctx, tx, l.owner); err != nil {
				return err
			}
			ensured[l.owner] = true
		}
		if err := insertLegacyPurposeRefCA2(ctx, tx, l.owner, l.machine, presetPurposeID(l.owner, preset)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO schema_migrations(version) VALUES(?)`, name); err != nil {
		return err
	}
	return tx.Commit()
}
