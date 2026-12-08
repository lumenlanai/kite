package relay

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestListActionTodosCountsWhatTheFilterHides(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "待办筛选")
	now := time.Now()
	for _, state := range []string{"open", "open", "open", "done"} {
		if _, _, err := upsertTodoForTest(t.Context(), a.dossier, ActionTodo{
			Owner: "userA", TaskID: id, Who: "host", State: state, Body: "检查回执", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	call := func(args map[string]string) map[string]any {
		t.Helper()
		args["actionId"] = id
		raw, _ := json.Marshal(args)
		got, err := a.agentToolCall(t.Context(), localSessionAgent("userA", "sLead"), sessiontools.ListActionTodos, raw)
		if err != nil {
			t.Fatal(err)
		}
		return got.(map[string]any)
	}
	got := call(map[string]string{})
	want := map[string]map[string]int{
		"host": {"open": 3, "done": 1, "dropped": 0},
		"user": {"open": 0, "done": 0, "dropped": 0},
	}
	if len(got["todos"].([]actionTodoView)) != 0 || !reflect.DeepEqual(got["filter"], map[string]string{"who": "user", "state": "open"}) ||
		!reflect.DeepEqual(got["counts"], want) {
		t.Fatalf("filtered result: %#v", got)
	}
	if hint, _ := got["hint"].(string); !strings.Contains(hint, `who="host"`) {
		t.Fatalf("hint: %q", hint)
	}
	if all := call(map[string]string{"who": "all"}); len(all["todos"].([]actionTodoView)) != 3 {
		t.Fatalf("all open todos: %#v", all)
	}
}
