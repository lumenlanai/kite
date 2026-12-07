package convproj

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 一轮结束时还没答的提问卡：保持 open 并标 answerBy=message，不再是 ended。
// 若轮次结束时无条件关闭提问，卡会被错误标为 ended。
func TestQuestionKeepsOpenWithAnswerByMessageAtTurnEnd(t *testing.T) {
	p := New(Options{SessionID: "s1", Vendor: VendorClaude, Version: "test", Epoch: "e1", Pairing: NewPairing(), Now: func() int64 { return 1000 }})
	if !p.beginTurn("t1", 1) {
		t.Fatal("应能开一轮")
	}
	if !p.OpenQuestion(QuestionSpec{ToolUseID: "call_1", Questions: []wire.ConvQuestion{{Text: "Which color?", Options: []wire.ConvQuestionOption{{Label: "Red"}, {Label: "Green"}}}}}) {
		t.Fatal("应能开卡")
	}
	p.endTurnLocked(wire.ConvTurnDone, "t1", 2, 0)
	it, ok := p.QuestionItem("q:call_1")
	if !ok {
		t.Fatal("卡应还在")
	}
	if it.State != wire.ConvWaitOpen || it.AnswerBy != wire.ConvAnswerByMessage {
		t.Fatalf("回合结束应保持 open + answerBy=message，得 state=%s answerBy=%s", it.State, it.AnswerBy)
	}
}

// 会话/进程都没了：原生作答永远不会再来，卡按已结束收掉。
func TestQuestionEndsWhenSessionEnded(t *testing.T) {
	p := New(Options{SessionID: "s2", Vendor: VendorClaude, Version: "test", Epoch: "e1", Pairing: NewPairing(), Now: func() int64 { return 1000 }})
	p.beginTurn("t1", 1)
	p.OpenQuestion(QuestionSpec{ToolUseID: "call_2", Questions: []wire.ConvQuestion{{Text: "Which size?"}}})
	p.endTurnLocked(wire.ConvTurnEnded, "t1", 2, 0)
	it, ok := p.QuestionItem("q:call_2")
	if !ok || it.State != wire.ConvWaitEnded {
		t.Fatalf("会话结束应记为 ended，得 %+v", it)
	}
}
