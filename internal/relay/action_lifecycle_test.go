package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// ── N2：交接 / 主持没了时，还没送出的成员提醒怎么办 ──────────────────────────────

func TestResumePackStaysWithinLimit(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	ctx := context.Background()
	taskID := seedCodenameTask(t, a, "巨量")
	head, _ := a.loadCodenameTask(ctx, "userA", taskID)
	huge := strings.Repeat("很长的目标。", 5000)
	if _, err := a.updateActionDossier(ctx, "userA", userActor, taskID, head.DossierRev, []dossierOp{{Op: dossierOpSetGoal, Text: huge}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		_, _ = a.appendActionLog(ctx, "userA", userActor, taskID, logKindNote, strings.Repeat("记录", 300), nil)
		_, _, _ = a.putActionDoc(ctx, "userA", userActor, taskID, "报告/"+strings.Repeat("长", 20)+string(rune('A'+i%26))+string(rune('a'+i/26))+".md", "", []byte("x"), nil, nil)
	}
	pack, err := a.buildResumePack(ctx, "userA", taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.Text) > resumePackMaxBytes {
		t.Fatalf("续接包超过 24KB: %d", len(pack.Text))
	}
	if !pack.GoalTruncated || !strings.Contains(pack.Text, "接手第一步") || !strings.Contains(pack.Text, "kite_read_action_doc") {
		t.Fatal("过长的目标应截断并指向 read_action_doc，且「接手第一步」不能被截掉")
	}
	if len(pack.Log)+pack.Truncated["log"] != resumePackLogTail {
		t.Fatalf("最近 %d 条记录应保留或明确计入省略数，got %d + %d", resumePackLogTail, len(pack.Log), pack.Truncated["log"])
	}
}

type resumeUnreadableTodos struct{ ActionDossierStore }

func (s resumeUnreadableTodos) ListTodos(context.Context, string, string, bool) ([]ActionTodo, error) {
	return nil, errors.New("fixture: todos could not be read")
}

func TestResumePackNamesUnreadablePart(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "待办读取失败")
	a.dossier = resumeUnreadableTodos{a.dossier}
	raw, _ := json.Marshal(map[string]string{"actionId": id})
	_, err := a.agentToolCall(t.Context(), localSessionAgent("userA", "sLead"), sessiontools.GetActionResumePack, raw)
	if err == nil || err.Error() != "request_unavailable" || !strings.Contains(mcpErrorText(err), "待办") {
		t.Fatalf("resume error: %v", err)
	}
	var detail struct {
		Part  string `json:"part"`
		Retry int    `json:"retryAfterSec"`
	}
	if json.Unmarshal(toolArgumentDetail(err), &detail) != nil || detail.Part != "todos" || detail.Retry != 5 {
		t.Fatalf("read error detail: %s", toolArgumentDetail(err))
	}
}

// ── 收编 ────────────────────────────────────────────────────────────────────
