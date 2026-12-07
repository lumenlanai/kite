package relay

import (
	"encoding/json"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// covers: C2
func TestWaitingAnswerReceiptNamesQuestionCard(t *testing.T) {
	a, _, cmd := queuedAnswerRig(t, true)
	r := sessionDeliveryReceipt{sessionDelivery: sessionDelivery{SessionID: cmd.SessionID, Outcome: wire.DeliverWaiting, Reason: wire.WaitAnswer}, Receipt: "waiting"}
	out := a.withQuestionRef(r)
	if out.Question == nil || out.Question.WaitID != cmd.WaitID || !out.Question.Answerable || out.Question.UseInstead != "kite_answer_session_menu" {
		t.Fatalf("waiting receipt omitted current card: %+v", out)
	}
	a.sessionQuestions.Delete(cmd.SessionID)
	if out = a.withQuestionRef(r); out.Question != nil {
		t.Fatalf("receipt invented question: %+v", out.Question)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["question"]; ok {
		t.Fatal("absent question must be omitted")
	}
}
