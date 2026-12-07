package relay

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
)

// ============================================================================
// WS-B 收口 WS-A MEDIUM：/v1/blobs/:ref owner 绑定（纯单测，不需 DB）。
// A 上传 blob → B 机器 token 取回被拒（非 A owner）；A 自机取回通；dev 逃生放行回归。
// ============================================================================

// openTestMySQL 连测试库并清空 WS-B 相关表（每用例独立）。
func openTestMySQL(t *testing.T, dsn string) (*MySQLStore, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	pg, err := OpenMySQL(ctx, dsn, zap.NewNop())
	if err != nil {
		cancel()
		t.Fatalf("连 mysql 失败: %v", err)
	}
	// 清表（顺序无外键，逐个 truncate）。
	for _, tbl := range []string{"machine_tokens", "machines", "sessions", "session_events", "audit_log",
		"approvals_pending", "approvals_resolved"} {
		if _, err := pg.db.ExecContext(dbpolicytest.FixtureContext(ctx), "TRUNCATE TABLE "+tbl); err != nil {
			t.Fatalf("清表 %s 失败: %v", tbl, err)
		}
	}
	return pg, func() { pg.Close(); cancel() }
}
