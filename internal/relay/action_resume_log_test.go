package relay

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// 续接包里的运行记录：超限时先压成紧凑尾部，仍装不下则提供分节续读。
// 生产里撞上的是 2026-10-18「接力」读回：20 条条件、24 路都在，30 条运行记录一条不剩（truncated.log=30）。

const resumeLogEntries = 30

// seedLongLog 往行动里追加 n 条中文长运行记录，返回写入后这条行动的全部运行记录（旧的在前）：
// 夹具建行动、改条件时系统自己写的记录排在前面，新写的 n 条在最后——和生产里的行动一样，运行记录不只有我们写的。
func seedLongLog(t *testing.T, a *App, taskID string, n int) []ActionLogEntry {
	t.Helper()
	kinds := []string{"decision", "dispatch", "review", "merge", "state", "note"}
	base := time.Now().UTC().Add(-time.Duration(n) * time.Hour)
	for i := 1; i <= n; i++ {
		_, err := a.dossier.AppendLog(context.Background(), ActionLogEntry{
			TaskID: taskID, Owner: "userA", Kind: kinds[i%len(kinds)], Body: scaleSentence(fmt.Sprintf("运行记录·%02d", i), i, 360),
			Writer: "session:sLead", Refs: []string{fmt.Sprintf("https://example.com/pull/%d", i)}, At: base.Add(time.Duration(i) * time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return storedLog(t, a, taskID)
}

// storedLog 是存储里这条行动的全部运行记录（旧的在前）。
func storedLog(t *testing.T, a *App, taskID string) []ActionLogEntry {
	t.Helper()
	all, err := a.dossier.ListLogTail(context.Background(), "userA", taskID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func logIDsOf(es []ActionLogEntry) []int64 {
	ids := make([]int64, 0, len(es))
	for _, e := range es {
		ids = append(ids, e.ID)
	}
	return ids
}

// assertLogTail：包里的运行记录是紧凑尾部——就是最近的那几条，编号、时刻、类别、截短正文俱全，计数如实。
func assertLogTail(t *testing.T, name string, pack actionResumePack, seeded []ActionLogEntry) {
	t.Helper()
	n := len(pack.Log)
	floor, ceil := resumeLogTiers[len(resumeLogTiers)-1].keep, resumeLogTiers[0].keep
	if n < floor || n > ceil {
		t.Fatalf("%s：运行记录紧凑尾部应有 %d～%d 条，got %d（truncated=%v）", name, floor, ceil, n, pack.Truncated)
	}
	if want := logIDsOf(seeded[len(seeded)-n:]); !slices.Equal(logIDsOf(pack.Log), want) {
		t.Fatalf("%s：尾部应是最近 %d 条 %v，got %v", name, n, want, logIDsOf(pack.Log))
	}
	byID := map[int64]ActionLogEntry{}
	for _, e := range seeded {
		byID[e.ID] = e
	}
	for _, e := range pack.Log {
		orig := byID[e.ID]
		if e.ID <= 0 || e.At.IsZero() || e.Kind != orig.Kind || e.Body == "" || utf8.RuneCountInString(e.Body) > resumeLogTiers[0].runes {
			t.Fatalf("%s：尾部里的记录必备字段不全或正文超长：%+v", name, e)
		}
		if !strings.HasPrefix(orig.Body, strings.TrimSuffix(e.Body, "…")) {
			t.Fatalf("%s：截短的正文必须是原文的开头：%q", name, e.Body)
		}
	}
	// 续接包默认读最近 resumePackLogTail 条；其中没带上的那些计入 truncated.log。
	read := min(len(seeded), resumePackLogTail)
	if got, want := pack.Truncated["log"], read-n; got != want {
		t.Fatalf("%s：truncated.log 应如实记被省掉的 %d 条，got %d", name, want, got)
	}
	// logBody 是最终保留的记录里正文被截短的条数（对照原文，跨档位同一条只计一次），不是截短的次数。
	shortened := 0
	for _, e := range pack.Log {
		if e.Body != strings.Join(strings.Fields(byID[e.ID].Body), " ") {
			shortened++
		}
	}
	if shortened == 0 || pack.Truncated["logBody"] != shortened {
		t.Fatalf("%s：truncated.logBody 应是保留的 %d 条里正文被截短的条数 %d，got %d", name, n, shortened, pack.Truncated["logBody"])
	}
}

// 运行记录先以紧凑尾部保留，装箱最后一档可按节续读。
func TestResumePackLogTailIsRequiredContent(t *testing.T) {
	for lanes := 30; lanes <= 70; lanes += 4 {
		a, id, _, _ := fullScaleApp(t, lanes, prodProjectID, prodMilestoneID)
		seeded := seedLongLog(t, a, id, resumeLogEntries)
		pack, err := buildResumePackWithin(t, a, id)
		if err != nil {
			t.Fatalf("%d 路：续接包应分页：%v", lanes+1, err)
		}
		if size := marshaledSize(t, pack); size > resumePackMaxBytes {
			t.Fatalf("%d 路：成功返回却超限 %d", lanes+1, size)
		}
		if len(pack.Log) < resumeLogTiers[len(resumeLogTiers)-1].keep {
			if !slices.ContainsFunc(pack.Continuations, func(c resumeContinuation) bool {
				return c.Section == "log" && c.Shown == len(pack.Log) && c.Total == len(seeded)
			}) {
				t.Fatalf("%d 路：运行记录缺少续读指引（truncated=%v）", lanes+1, pack.Truncated)
			}
			return
		}
		assertLogTail(t, fmt.Sprintf("%d 路", lanes+1), pack, seeded)
	}
	t.Fatal("夹具没有走到运行记录需要分节续读的规模")
}
