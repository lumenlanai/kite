package relay

import (
	"sort"

	"github.com/lumenlanai/kite/lib/audithash"
)

// audit_store_contract_test.go —— [任务8] 在**无 MySQL**环境下，用内存 AuditStore 双跑
// audithash.ChainWriter，覆盖迁移后 mysqlAudit 依赖的全部链行为（append 续号 / 篡改检测 / 裁剪重锚 /
// 从锚点续验），与 dengbao_mysql_test.go::TestAuditChainMySQL（需 KITE_TEST_DB_DSN）同场景。
// 这不替代真库集成测，但证明「ChainWriter + AuditStore 契约」的控制流与迁移前 mysqlAudit 一致。
//
// memAuditStore 精确复刻 mysqlAuditStore 的语义（anchor 单行、仅更大才覆盖、TailBefore/DeleteOlderThan
// 按 timeMicro 过滤、ScanFrom 按 seq 升序），故本测通过 = mysqlAuditStore 的等价内存实现契约通过。

type memAuditStore struct {
	rows       []audithash.Row
	anchorSeq  int64
	anchorHash string
	anchorSet  bool
}

func (m *memAuditStore) AppendRow(r audithash.Row) error {
	m.rows = append(m.rows, r)
	return nil
}

func (m *memAuditStore) LoadTail() (int64, string, error) {
	if len(m.rows) == 0 {
		return 0, "", nil
	}
	var max audithash.Row
	for _, r := range m.rows {
		if r.Seq >= max.Seq {
			max = r
		}
	}
	return max.Seq, max.EntryHash, nil
}

func (m *memAuditStore) ScanFrom(afterSeq int64, fn func(audithash.Row) error) error {
	rows := append([]audithash.Row(nil), m.rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	for _, r := range rows {
		if r.Seq <= afterSeq {
			continue
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memAuditStore) LoadAnchor() (int64, string, error) {
	if !m.anchorSet {
		return 0, "", nil
	}
	return m.anchorSeq, m.anchorHash, nil
}

func (m *memAuditStore) UpsertAnchor(seq int64, hash string) error {
	if !m.anchorSet || seq > m.anchorSeq { // 仅更大才覆盖（与 mysqlAuditStore IF greater 一致）
		m.anchorSeq, m.anchorHash, m.anchorSet = seq, hash, true
	}
	return nil
}

func (m *memAuditStore) TailBefore(cutoffMicro int64) (int64, string, bool, error) {
	var best audithash.Row
	found := false
	for _, r := range m.rows {
		if r.TimeMicro < cutoffMicro && (!found || r.Seq > best.Seq) {
			best, found = r, true
		}
	}
	if !found {
		return 0, "", false, nil
	}
	return best.Seq, best.EntryHash, true, nil
}

func (m *memAuditStore) DeleteOlderThan(cutoffMicro int64) (int64, error) {
	kept := m.rows[:0:0]
	var deleted int64
	for _, r := range m.rows {
		if r.TimeMicro < cutoffMicro {
			deleted++
			continue
		}
		kept = append(kept, r)
	}
	m.rows = kept
	return deleted, nil
}

var _ audithash.AuditStore = (*memAuditStore)(nil)
