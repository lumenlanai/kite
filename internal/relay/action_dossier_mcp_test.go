package relay

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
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

func TestActionDocToolPathAttributionAndReadRecovery(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("mysql=%v", durable), func(t *testing.T) {
			a := newTestApp()
			if durable {
				pg, err := OpenMySQL(t.Context(), requireMySQLDSN(t), zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				defer pg.Close()
				a.tasks, a.dossier = NewMysqlAgentTaskStore(pg), NewMysqlActionDossierStore(pg)
			}
			checkActionDocPathsAndReadRecovery(t, a)
		})
	}
}

func checkActionDocPathsAndReadRecovery(t *testing.T, a *App) {
	t.Helper()
	seedOwnedMachine(a, "userA", "m1", "")
	seedOwnedMachine(a, "userA", "m2", "")
	seedOwnedMachine(a, "userB", "foreign", "")
	id := seedCodenameTask(t, a, "档案恢复")
	ctx := t.Context()
	host := localSessionAgent("userA", "sLead")
	user := agentCredential{ID: "remote-doc", Owner: "userA", Scopes: agentScopes}
	call := func(c agentCredential, tool string, args map[string]any) (any, error) {
		t.Helper()
		raw, _ := json.Marshal(args)
		local := callerSessionOf(c)
		ctx, checked, _, err := a.prepareToolArguments(ctx, sessiontools.DossierTools(), tool, c.Owner, c.ID, local, raw, false)
		if err != nil {
			return nil, err
		}
		return a.agentToolCall(ctx, c, tool, checked)
	}
	must := func(c agentCredential, tool string, args map[string]any) any {
		t.Helper()
		out, err := call(c, tool, args)
		if err != nil {
			t.Fatalf("%s: %s", tool, mcpErrorText(err))
		}
		return out
	}
	checkErr := func(c agentCredential, tool string, args map[string]any, want string) error {
		t.Helper()
		_, err := call(c, tool, args)
		if err == nil || err.Error() != want {
			t.Fatalf("%s: got %v, want %s", tool, err, want)
		}
		return err
	}
	const path = "标准/T.md"
	const body = "先读 @host-m1:/home/test/ref.md，然后执行 cd /home/test/work"
	write := map[string]any{"actionId": id, "path": path, "content": body}
	first := must(host, sessiontools.PutActionDoc, write).(map[string]any)
	if first["pathMachine"].(*docPathMachine).ID != "m1" {
		t.Fatalf("first receipt: %+v", first)
	}
	for _, c := range []agentCredential{host, {ID: "scoped-doc", Owner: "userA", Scopes: agentScopes, Machines: []string{"m1"}}} {
		for _, machine := range []string{"foreign", "m2"} {
			if c.ID == host.ID && machine == "m2" {
				continue
			}
			bad := map[string]any{"actionId": id, "path": path, "content": body, "machineId": machine}
			raw, _ := json.Marshal(bad)
			_, err := a.agentToolCall(ctx, c, sessiontools.PutActionDoc, raw)
			if err == nil || (err.Error() != "machine_denied" && err.Error() != "scope_denied" && err.Error() != "machine_scope_denied") {
				t.Fatalf("machine %s accepted: %v", machine, err)
			}
		}
	}
	chunk, _ := json.Marshal(map[string]any{"uploadId": "u1", "index": 0, "total": 1, "size": len(body), "sha256": digest.SHA256Hex(body), "data": base64.StdEncoding.EncodeToString([]byte(body))})
	if _, err := a.dossierUploadChunk("userA", "sLead", chunk); err != nil {
		t.Fatal(err)
	}
	upload, _ := json.Marshal(map[string]any{"actionId": id, "path": path, "uploadId": "u1", "machineId": "foreign"})
	if _, err := a.agentToolCall(ctx, host, sessiontools.PutActionDoc, upload); err == nil || err.Error() != errMachineDenied.Error() || len(a.docUploads) != 0 {
		t.Fatalf("rejected upload kept its slot: %v, %d held", err, len(a.docUploads))
	}
	_ = checkErr(host, sessiontools.PutActionDoc, map[string]any{"actionId": id, "path": path, "content": "/home/test/work Secret: -----BEGIN PRIVATE KEY-----"}, "secret_like_content")
	secondWrite := map[string]any{"actionId": id, "path": path, "content": body, "machineId": "m2"}
	must(host, sessiontools.PutActionDoc, secondWrite)
	must(host, sessiontools.PutActionDoc, secondWrite)
	for version, machine := range map[int]string{1: "m1", 2: "m2", 0: "m2"} {
		raw, _ := json.Marshal(must(host, sessiontools.ReadActionDoc, map[string]any{"actionId": id, "path": path, "version": version}))
		var receipt struct {
			Text        string
			Version     int
			PathMachine docPathMachine
		}
		if json.Unmarshal(raw, &receipt) != nil || receipt.PathMachine.ID != machine || receipt.PathMachine.Name != "host-"+machine || receipt.Text != body || version == 0 && receipt.Version != 2 {
			t.Fatalf("read v%d: %s", version, raw)
		}
	}
	err := checkErr(user, sessiontools.PutActionDoc, map[string]any{"actionId": id, "path": "任务单/T.md", "content": "cd /home/test/work"}, "local_path_reference")
	example := err.(*argcheck.ArgError).Example.(map[string]any)
	if example["machineId"] == "m1" {
		written := must(user, sessiontools.PutActionDoc, example).(map[string]any)
		if machine, _ := written["pathMachine"].(*docPathMachine); machine == nil || machine.ID != "m1" {
			t.Fatalf("copied example lost its computer: %+v", written)
		}
	} else {
		t.Fatalf("receipt must offer the first owned computer: %+v", example)
	}

	for _, field := range []string{"sessionId", "session_id"} {
		err := checkErr(host, sessiontools.ReadActionDoc, map[string]any{field: id, "path": path}, "invalid_arguments")
		must(host, sessiontools.ReadActionDoc, err.(*argcheck.ArgError).Example.(map[string]any))
	}
	err = checkErr(host, sessiontools.ReadActionDoc, map[string]any{"actionId": id, "path": "报告/T.md"}, "doc_not_found")
	var missing actionDocMissing
	if json.Unmarshal(toolArgumentDetail(err), &missing) != nil || len(missing.Suggestions) != 2 || missing.NextTool != sessiontools.ListActionFiles {
		t.Fatalf("missing doc detail: %s", toolArgumentDetail(err))
	}
	must(host, sessiontools.ReadActionDoc, map[string]any{"actionId": id, "path": missing.Suggestions[0]})
}
