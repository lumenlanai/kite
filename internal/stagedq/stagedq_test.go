package stagedq

import (
	"slices"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 忙时暂存的迁移表（一行一组）。下面「平移」的 26 条来自评审稿 chatStagedList.test.ts，用例名照旧；
// 一轮一条、从队首送、只送一次；编辑中的队首不送也不越过；插话只取那一条；删除 / 插话 / 编辑遇到已送出的一律拒；
// 两个页面同改一份，后到的被拒；合并保序、附件不丢不重、换新编号、旧条作废。

const t0 = int64(1_000_000)

func att(name string) wire.DeliverAttachment {
	return wire.DeliverAttachment{Path: "~/uploads/" + name, Name: name}
}

func msg(id, text string, at int64, atts ...wire.DeliverAttachment) Message {
	return Message{ID: id, Text: text, At: at, Attachments: atts}
}

// ok 取成功结果的列表；send 回这次要写进终端的那一条（没有就是空串）。
func ok(t *testing.T, r Result) List {
	t.Helper()
	if !r.OK {
		t.Fatalf("被拒了：%s", r.Reason)
	}
	return r.List
}

func sent(r Result) string {
	if r.Send == nil {
		return ""
	}
	return r.Send.ID
}

func three(t *testing.T) List {
	t.Helper()
	l := Empty()
	for i, x := range [][2]string{{"m1", "一"}, {"m2", "二"}, {"m3", "三"}} {
		l = ok(t, Stage(l, l.Rev, msg(x[0], x[1], int64(i+1))))
	}
	return l
}

func ids(l List) []string {
	out := make([]string, 0, len(l.Items))
	for _, m := range l.Items {
		out = append(out, m.ID)
	}
	return out
}

func wantReject(t *testing.T, r Result, reason string) {
	t.Helper()
	if r.OK || r.Reason != reason {
		t.Fatalf("应当被拒（%s），实际 ok=%v reason=%q", reason, r.OK, r.Reason)
	}
}

func wantIDs(t *testing.T, l List, want ...string) {
	t.Helper()
	if got := ids(l); !slices.Equal(got, append([]string{}, want...)) && !(len(got) == 0 && len(want) == 0) {
		t.Fatalf("列表 = %v，要 %v", got, want)
	}
}

type tcase struct {
	name string
	run  func(t *testing.T)
}

func runAll(t *testing.T, cases []tcase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, c.run)
	}
}

func TestStagedOrderAndOnePerTurn(t *testing.T) {
	runAll(t, []tcase{
		{"按暂存先后排，轮结束只送队首一条，下一轮再送下一条", func(t *testing.T) {
			r1 := TurnEnded(three(t), "t1")
			if sent(r1) != "m1" {
				t.Fatalf("第一轮送 %q", sent(r1))
			}
			l := ok(t, r1)
			wantIDs(t, l, "m2", "m3")
			if got := sent(TurnEnded(l, "t2")); got != "m2" {
				t.Fatalf("第二轮送 %q", got)
			}
		}},
		{"同一个结束信号来两次只算一次，不多送", func(t *testing.T) {
			l := ok(t, TurnEnded(three(t), "t1"))
			again := TurnEnded(l, "t1")
			if again.Send != nil {
				t.Fatalf("重复信号送了 %q", sent(again))
			}
			wantIDs(t, ok(t, again), "m2", "m3")
		}},
		{"连续几轮都很短：每轮各送一条，不重不漏", func(t *testing.T) {
			l := three(t)
			var got []string
			for _, k := range []string{"t1", "t1", "t2", "t3", "t3", "t4"} {
				r := TurnEnded(l, k)
				if r.Send != nil {
					got = append(got, r.Send.ID)
				}
				l = ok(t, r)
			}
			if !slices.Equal(got, []string{"m1", "m2", "m3"}) || len(l.Items) != 0 {
				t.Fatalf("送了 %v，剩 %v", got, ids(l))
			}
		}},
		{"更新接回恢复自动模式，队首编辑完补送一次", func(t *testing.T) {
			list := three(t)
			list.UpdateHold = "window"
			ended := ok(t, SessionEnded(list))
			resumed := ok(t, UpgradeResumed(ended))
			if ended.EndedFrom != wire.StagedModeAuto || resumed.Mode != wire.StagedModeAuto || resumed.EndedFrom != "" {
				t.Fatalf("upgrade modes: ended=%+v resumed=%+v", ended, resumed)
			}
			editing := ok(t, StartEdit(resumed, resumed.Rev, "m1", 1))
			kicked := Kick(editing, "window:one")
			pending := ok(t, kicked)
			if kicked.Send != nil || !pending.Owed || !Kick(pending, "window:one").Unchanged {
				t.Fatalf("kick must save one release while editing: %+v", kicked)
			}
			saved := SaveEdit(pending, pending.Rev, "m1", "edited", nil)
			if sent(saved) != "m1" || !Kick(saved.List, "window:one").Unchanged {
				t.Fatalf("the same kick must not deliver a second head: %+v", saved)
			}
		}},
		{"同一条暂存两次（重试）只留一份", func(t *testing.T) {
			l := three(t)
			wantIDs(t, ok(t, Stage(l, l.Rev, msg("m2", "二", 9))), "m1", "m2", "m3")
		}},
	})
}

func TestStagedInsertNow(t *testing.T) {
	runAll(t, []tcase{
		{"只送这一条，其余原序继续等；之后轮结束不会再送它", func(t *testing.T) {
			l0 := three(t)
			r := InsertNow(l0, l0.Rev, "m2")
			if sent(r) != "m2" {
				t.Fatalf("送 %q", sent(r))
			}
			l := ok(t, r)
			wantIDs(t, l, "m1", "m3")
			tr := TurnEnded(l, "t1")
			if sent(tr) != "m1" {
				t.Fatalf("轮结束送 %q", sent(tr))
			}
			wantIDs(t, ok(t, tr), "m3")
		}},
		{"写进终端之后：编辑、删除、再插话一律拒", func(t *testing.T) {
			l0 := three(t)
			l := ok(t, InsertNow(l0, l0.Rev, "m2"))
			wantReject(t, StartEdit(l, l.Rev, "m2", t0), wire.StagedSent)
			wantReject(t, Remove(l, l.Rev, "m2"), wire.StagedSent)
			wantReject(t, InsertNow(l, l.Rev, "m2"), wire.StagedSent)
		}},
		{"正在编辑的那条不能插话（先保存）", func(t *testing.T) {
			l := three(t)
			l = ok(t, StartEdit(l, l.Rev, "m2", t0))
			wantReject(t, InsertNow(l, l.Rev, "m2"), wire.StagedEditing)
		}},
	})
}

func TestStagedRemove(t *testing.T) {
	runAll(t, []tcase{
		{"删中间一条、删全部", func(t *testing.T) {
			l0 := three(t)
			l := ok(t, Remove(l0, l0.Rev, "m2"))
			wantIDs(t, l, "m1", "m3")
			if got := ok(t, RemoveAll(l, l.Rev)).Items; len(got) != 0 {
				t.Fatalf("全部删除后剩 %v", got)
			}
		}},
		{"轮结束先到：队首已送出，再来的删除被拒；删除先到：送的是下一条，删掉的不会送", func(t *testing.T) {
			a := ok(t, TurnEnded(three(t), "t1"))
			wantReject(t, Remove(a, a.Rev, "m1"), wire.StagedSent)
			l0 := three(t)
			b := ok(t, Remove(l0, l0.Rev, "m1"))
			if got := sent(TurnEnded(b, "t1")); got != "m2" {
				t.Fatalf("送 %q", got)
			}
		}},
	})
}

func TestStagedMerge(t *testing.T) {
	withAtts := func(t *testing.T) List {
		l := Empty()
		for _, m := range []Message{
			msg("m1", "先看日志", 1, att("log.zip")),
			msg("m2", "不急", 2),
			msg("m3", "截图在这", 3, att("a.png"), att("log.zip")),
			msg("m4", "最后再跑测试", 4, att("b.png")),
		} {
			l = ok(t, Stage(l, l.Rev, m))
		}
		return l
	}
	runAll(t, []tcase{
		{"按原顺序拼正文、空一行；附件按先后并、同一文件一份；落在最靠前那条的位置；换新编号", func(t *testing.T) {
			l0 := withAtts(t)
			l := ok(t, Merge(l0, l0.Rev, []string{"m3", "m1", "m4"}, "mx"))
			wantIDs(t, l, "mx", "m2")
			m := l.Items[0]
			if m.Text != "先看日志\n\n截图在这\n\n最后再跑测试" {
				t.Fatalf("正文 %q", m.Text)
			}
			var names []string
			for _, a := range m.Attachments {
				names = append(names, a.Name)
			}
			if !slices.Equal(names, []string{"log.zip", "a.png", "b.png"}) || m.At != 1 {
				t.Fatalf("附件 %v at=%d", names, m.At)
			}
			v := slices.Clone(l.Void)
			slices.Sort(v)
			if !slices.Equal(v, []string{"m1", "m3", "m4"}) {
				t.Fatalf("作废 %v", v)
			}
		}},
		{"预览与真合并一样，且不改列表", func(t *testing.T) {
			l := withAtts(t)
			p, okp := MergePreview(l, []string{"m1", "m2"})
			if !okp || p.Text != "先看日志\n\n不急" {
				t.Fatalf("预览 %+v", p)
			}
			wantIDs(t, l, "m1", "m2", "m3", "m4")
		}},
		{"原样写入的条目没有占位时可与展开提及的条目合并", func(t *testing.T) {
			l := Empty()
			l = ok(t, Stage(l, l.Rev, msg("m1", "【设备接入主持】请核对日志", 1)))
			m := msg("m2", "【测试主持】请 {{kite:machine:m_a|lab}} 查看结果", 2)
			m.ExpandMentions = true
			l = ok(t, Stage(l, l.Rev, m))
			merged := ok(t, Merge(l, l.Rev, []string{"m1", "m2"}, "mx"))
			wantIDs(t, merged, "mx")
			if !merged.Items[0].ExpandMentions {
				t.Fatal("合并后的条目应展开提及占位")
			}
		}},
		{"原样写入的条目带占位时拒绝合并", func(t *testing.T) {
			l := Empty()
			l = ok(t, Stage(l, l.Rev, msg("m1", "【设备接入主持】检查 {{kite:machine:m_a|lab}}", 1)))
			m := msg("m2", "【测试主持】结果已整理", 2)
			m.ExpandMentions = true
			l = ok(t, Stage(l, l.Rev, m))
			wantReject(t, Merge(l, l.Rev, []string{"m1", "m2"}, "mx"), wire.StagedMixedMentions)
		}},
		{"旧条作废：轮结束送的是合出来的那条；对旧条的操作一律拒", func(t *testing.T) {
			l0 := withAtts(t)
			l := ok(t, Merge(l0, l0.Rev, []string{"m1", "m2"}, "mx"))
			wantReject(t, Remove(l, l.Rev, "m1"), wire.StagedVoid)
			wantReject(t, InsertNow(l, l.Rev, "m2"), wire.StagedVoid)
			r := TurnEnded(l, "t1")
			if sent(r) != "mx" || r.Send.Text != "先看日志\n\n不急" {
				t.Fatalf("送 %+v", r.Send)
			}
		}},
		{"少于两条、含正在编辑的、含已送出的：都不合", func(t *testing.T) {
			l := withAtts(t)
			wantReject(t, Merge(l, l.Rev, []string{"m1"}, "mx"), wire.StagedTooFew)
			e := ok(t, StartEdit(l, l.Rev, "m2", t0))
			wantReject(t, Merge(e, e.Rev, []string{"m1", "m2"}, "mx"), wire.StagedEditing)
			s := ok(t, TurnEnded(l, "t1"))
			wantReject(t, Merge(s, s.Rev, []string{"m1", "m2"}, "mx"), wire.StagedSent)
		}},
		{"撤销一步：原样放回、旧条恢复可送、合出来的那条作废；再有别的改动就撤不了", func(t *testing.T) {
			l0 := withAtts(t)
			l := ok(t, Merge(l0, l0.Rev, []string{"m1", "m3"}, "mx"))
			u := ok(t, UndoMerge(l, l.Rev))
			wantIDs(t, u, "m1", "m2", "m3", "m4")
			if !slices.Equal(u.Void, []string{"mx"}) {
				t.Fatalf("作废 %v", u.Void)
			}
			if got := sent(TurnEnded(u, "t1")); got != "m1" {
				t.Fatalf("撤销后轮结束送 %q", got)
			}
			later := ok(t, Remove(l, l.Rev, "m2"))
			wantReject(t, UndoMerge(later, later.Rev), wire.StagedMissing)
		}},
		{"合出来的那条已经送出：撤不了", func(t *testing.T) {
			l0 := withAtts(t)
			l := ok(t, TurnEnded(ok(t, Merge(l0, l0.Rev, []string{"m1", "m2"}, "mx")), "t1"))
			wantReject(t, UndoMerge(l, l.Rev), wire.StagedMissing)
		}},
	})
}
