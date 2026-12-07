package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"go.uber.org/zap"
)

// authz_crossmachine_mysql.go —— 跨机四粒度授权 store 的 MySQL 落库 backend。
//
// 设计：**内存索引 + 写穿持久层**（同 shareStore/registry 范式）。
//   - ②command_rule / ③delegation：写穿 MySQL（跨 relay 重启留存）+ 内存镜像供热路径 Decide 线性扫。
//     构造时 hydrate 从库回填内存镜像。
//   - ④fleet_unlock / ①pending / 「允许这次」一次性 grant：委托内嵌 memCrossMachineAuthz（纯内存，
//     重启丢＝重解锁 / 重撞门，可接受，符合 design SSOT）。
//   - Decide / ListPending / SettlePending(非 always) / *FleetUnlock* / AllowOnce / List* 全部委托内嵌 mem——
//     判定语义（命中顺序 / 过期口径 / 一次性 grant 单次消费）与内存版**逐字节一致**。
//   - SettlePending(always) 先在内存里原子结清并装规则，赢了才写库（[汇流 DC-5a · SR-1]）：输家一行不写。
//
// 接口签名不返 error（与 内存版对齐），DB 写失败落 warn 日志、内存镜像照常更新（读路径不 fail-close，
// 避免一次网络抖动就让预授权集体失效致跨机调用全撞门；持久化是「重启不丢」增益，非判定权威）。
type mysqlCrossMachineAuthz struct {
	*memCrossMachineAuthz // 内嵌：Decide / pending / fleetUnlock / onceGrant / List* / Get* 直接复用
	pg                    *MySQLStore
	log                   *zap.Logger
	// ruleMu 串行化 ②命令规则的「内存 + 落库」两步（[汇流 DC-5a · SR-1]）：始终允许的结清、手动设规则与撤销规则
	// 互不交错，库与内存镜像的先后一致，不会出现内存已撤、库里却被晚到的写入补回、重启后规则复活。
	ruleMu sync.Mutex
}

// 编译期断言：MySQL backend 同样满足接口（换 backend 的护栏）。
var _ CrossMachineAuthz = (*mysqlCrossMachineAuthz)(nil)

// newMysqlCrossMachineAuthz 构建 MySQL backend 并 hydrate 内存镜像（②③）。hydrate 失败不致命：
// 记 warn、以空镜像起步（相当于预授权全被撞门重设，不误放行——安全侧偏保守）。
func newMysqlCrossMachineAuthz(pg *MySQLStore, log *zap.Logger) *mysqlCrossMachineAuthz {
	s := &mysqlCrossMachineAuthz{memCrossMachineAuthz: newMemCrossMachineAuthz(), pg: pg, log: log}
	s.hydrate()
	return s
}

func (s *mysqlCrossMachineAuthz) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.pg.ctx, 10*time.Second)
}

// hydrate 从库回填 ②command_rule / ③delegation 到内存镜像（复用内嵌 mem 的 Add*，保判定语义一致）。
func (s *mysqlCrossMachineAuthz) hydrate() {
	ctx, cancel := s.queryCtx()
	defer cancel()

	rows, err := s.pg.db.QueryContext(ctx,
		`SELECT owner, origin_machine, target_machine, action, command, created_at FROM command_rule`)
	if err != nil {
		s.log.Warn("kite-relay: 跨机授权 command_rule 回填失败", zap.Error(err))
	} else {
		n := 0
		for rows.Next() {
			var r CommandRule
			if err := rows.Scan(&r.Owner, &r.OriginMachine, &r.TargetMachine, &r.Action, &r.Command, &r.CreatedAt); err != nil {
				s.log.Warn("kite-relay: 跨机授权 command_rule 扫描失败", zap.Error(err))
				continue
			}
			s.memCrossMachineAuthz.AddCommandRule(r)
			n++
		}
		_ = rows.Close()
		if n > 0 {
			s.log.Info("kite-relay: 跨机授权 command_rule 已回填", zap.Int("count", n))
		}
	}

	drows, err := s.pg.db.QueryContext(ctx,
		`SELECT owner, controller_machine, target_machine, expiry, created_at, provenance FROM delegation`)
	if err != nil {
		s.log.Warn("kite-relay: 跨机授权 delegation 回填失败", zap.Error(err))
		return
	}
	n := 0
	var strayAttachLinked []Delegation
	for drows.Next() {
		var d Delegation
		var expiry *time.Time
		if err := drows.Scan(&d.Owner, &d.ControllerMachine, &d.TargetMachine, &expiry, &d.CreatedAt, &d.Provenance); err != nil {
			s.log.Warn("kite-relay: 跨机授权 delegation 扫描失败", zap.Error(err))
			continue
		}
		if expiry != nil {
			d.Expiry = *expiry
		}
		// 库内若残留 attach-linked（旧版本落过库 / 异常）：**不回填内存**，且清库。
		// 重启后 attach 会话已消失、无从 reclaim，回填=孤儿隐形 grant。正常路径已不落库 attach-linked，此为防御网。
		if d.Provenance == DelegationAttachLinked {
			strayAttachLinked = append(strayAttachLinked, d)
			continue
		}
		s.memCrossMachineAuthz.AddDelegation(d)
		n++
	}
	_ = drows.Close()
	if len(strayAttachLinked) > 0 {
		for _, d := range strayAttachLinked {
			if _, err := s.pg.db.ExecContext(ctx,
				`DELETE FROM delegation WHERE owner=? AND controller_machine=? AND target_machine=? AND provenance='attach-linked'`,
				d.Owner, d.ControllerMachine, d.TargetMachine); err != nil {
				s.log.Warn("kite-relay: 清理库内残留 attach-linked 委派失败", zap.Error(err))
			}
		}
		s.log.Info("kite-relay: 清理库内残留临时(attach-linked)委派（重启孤儿防御）", zap.Int("count", len(strayAttachLinked)))
	}
	if n > 0 {
		s.log.Info("kite-relay: 跨机授权 delegation 已回填", zap.Int("count", n))
	}
}

// AddCommandRule 写穿 command_rule（幂等 upsert）+ 更新内存镜像。
func (s *mysqlCrossMachineAuthz) AddCommandRule(rule CommandRule) {
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = time.Now()
	}
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	s.insertCommandRule(rule)
	s.memCrossMachineAuthz.AddCommandRule(rule)
}

// SettlePending 结清单事件待授权（语义见接口注释）。always 的规则写库排在内存结清之后：只有赢家写，
// 输家（已被拒绝 / 已过期 / 已被另一端处理）一行不写。写库失败与 AddCommandRule 同口径——记 warn，内存规则照常生效。
func (s *mysqlCrossMachineAuthz) SettlePending(owner, id string, how PendingSettlement, onceTTL time.Duration) (PendingEvent, bool) {
	if how != PendingSettleAlways {
		return s.memCrossMachineAuthz.SettlePending(owner, id, how, onceTTL)
	}
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	ev, ok := s.memCrossMachineAuthz.SettlePending(owner, id, how, onceTTL)
	if !ok {
		return PendingEvent{}, false
	}
	r := ev.Req()
	s.insertCommandRule(CommandRule{
		Owner: r.Owner, OriginMachine: r.OriginMachine, TargetMachine: r.TargetMachine,
		Action: r.Action, Command: r.Command, CreatedAt: time.Now(),
	})
	return ev, true
}

// insertCommandRule 只写库（幂等 upsert），调用方持 ruleMu。
func (s *mysqlCrossMachineAuthz) insertCommandRule(rule CommandRule) {
	ctx, cancel := s.queryCtx()
	defer cancel()
	sum := commandSha256(rule.Command)
	if _, err := s.pg.db.ExecContext(ctx, `
		INSERT INTO command_rule (id, owner, origin_machine, target_machine, action, command, command_sha256, created_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE command=VALUES(command)
	`, newRandomToken(), rule.Owner, rule.OriginMachine, rule.TargetMachine, rule.Action, rule.Command, sum, rule.CreatedAt); err != nil {
		s.log.Warn("kite-relay: 跨机授权 command_rule 落库失败（内存镜像仍生效）", zap.Error(err))
	}
}

// AddDelegation 写穿 delegation（同 (owner,controller,target) upsert）+ 更新内存镜像。
// provenance + 降级保护：ON DUPLICATE KEY 里用 IF 保证「已有常设(authz-center) + 来的是接管
// 联动(attach-linked)」时保留原行不动（与内存 AddDelegation 同规则）——否则重启 hydrate 会把常设行读成
// attach-linked 而被后续会话终结误收。
func (s *mysqlCrossMachineAuthz) AddDelegation(d Delegation) {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	if d.Provenance == "" {
		d.Provenance = DelegationAuthzCenter
	}
	// 临时接管放行（attach-linked）**纯内存不落库**：它绑定活着的 attach 会话生命周期
	// （attach 注册表本就纯内存、重启不重建），随会话终结 reclaim 收回。若落库，relay 重启后 hydrate 会把它读回
	// 内存成「孤儿」——attach 会话已随重启消失、无从 reclaim，grant 却长活（尤其 ttl=forever），且被授权中心「常设」
	// 区块过滤器藏起、用户无从撤销 = 永久隐形跨机 RCE。故与 fleetUnlock/pending/onceGrant 同策：纯内存（重启丢=
	// 随 attach 一起消失，语义一致、安全）。只有持久形态（authz-center / attach-approved）落库。
	if d.Provenance != DelegationAttachLinked {
		ctx, cancel := s.queryCtx()
		defer cancel()
		var expiry any
		if !d.Expiry.IsZero() {
			expiry = d.Expiry
		}
		if _, err := s.pg.db.ExecContext(ctx, `
			INSERT INTO delegation (owner, controller_machine, target_machine, expiry, created_at, provenance)
			VALUES (?,?,?,?,?,?)
			ON DUPLICATE KEY UPDATE
			  expiry=IF(provenance<>'attach-linked' AND VALUES(provenance)='attach-linked', expiry, VALUES(expiry)),
			  provenance=IF(provenance<>'attach-linked' AND VALUES(provenance)='attach-linked', provenance, VALUES(provenance))
		`, d.Owner, d.ControllerMachine, d.TargetMachine, expiry, d.CreatedAt, d.Provenance); err != nil {
			s.log.Warn("kite-relay: 跨机授权 delegation 落库失败（内存镜像仍生效）", zap.Error(err))
		}
	}
	s.memCrossMachineAuthz.AddDelegation(d)
}

// RevokeCommandRule 删库 + 删内存镜像。返回内存镜像是否命中（撤销即断以内存为准）。
func (s *mysqlCrossMachineAuthz) RevokeCommandRule(owner, origin, target, action, command string) bool {
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	ctx, cancel := s.queryCtx()
	defer cancel()
	if _, err := s.pg.db.ExecContext(ctx,
		`DELETE FROM command_rule WHERE owner=? AND origin_machine=? AND target_machine=? AND action=? AND command_sha256=?`,
		owner, origin, target, action, commandSha256(command)); err != nil {
		s.log.Warn("kite-relay: 跨机授权 command_rule 删库失败（内存镜像仍撤销）", zap.Error(err))
	}
	return s.memCrossMachineAuthz.RevokeCommandRule(owner, origin, target, action, command)
}

// RevokeDelegation 删库 + 删内存镜像。
func (s *mysqlCrossMachineAuthz) RevokeDelegation(owner, controller, target string) bool {
	ctx, cancel := s.queryCtx()
	defer cancel()
	if _, err := s.pg.db.ExecContext(ctx,
		`DELETE FROM delegation WHERE owner=? AND controller_machine=? AND target_machine=?`,
		owner, controller, target); err != nil {
		s.log.Warn("kite-relay: 跨机授权 delegation 删库失败（内存镜像仍撤销）", zap.Error(err))
	}
	return s.memCrossMachineAuthz.RevokeDelegation(owner, controller, target)
}

// AddAttachDelegation 直接继承内嵌 mem 实现：attach-linked 临时委派 + 持有者集合
// **纯内存不落库**（缘由见上 AddDelegation 注释——重启孤儿 grant 防御），无需 MySQL 面覆写。

// RevokeAttachDelegation 只撤「接管联动」形态委派：以内存镜像判定为准（其在锁内
// 复核 provenance + 持有者集合，常设行不动、仍有其它持有者只解除持有）——真撤了才删库，保 DB 与镜像一致
// （常设委派绝不因会话终结落库删除；attach-linked 本就不落库，此删为防御性对齐）。
func (s *mysqlCrossMachineAuthz) RevokeAttachDelegation(owner, controller, target, attachID string) AttachDelegationReclaim {
	outcome := s.memCrossMachineAuthz.RevokeAttachDelegation(owner, controller, target, attachID)
	if outcome == AttachReclaimRevoked {
		ctx, cancel := s.queryCtx()
		defer cancel()
		if _, err := s.pg.db.ExecContext(ctx,
			`DELETE FROM delegation WHERE owner=? AND controller_machine=? AND target_machine=?`,
			owner, controller, target); err != nil {
			s.log.Warn("kite-relay: 跨机授权 delegation 联动删库失败（内存镜像仍撤销）", zap.Error(err))
		}
	}
	return outcome
}

// commandSha256 算命令原文的十六进制 sha256（唯一约束键 / 撤销匹配用；定长可入索引，避 TEXT 前缀长度坑）。
func commandSha256(cmd string) string {
	sum := sha256.Sum256([]byte(cmd))
	return hex.EncodeToString(sum[:])
}
