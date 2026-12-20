package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

func historyTestRouter(a *App, owner string) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("identity", Identity{Actor: owner}); c.Set("actor", owner); c.Next() })
	r.POST("/v1/tasks/:id/opened", a.postTaskOpened)
	r.GET("/v1/tasks", a.getTasks)
	r.GET("/v1/archives/:id/locate", a.getArchiveLocate)
	return r
}
func historyHTTP(t *testing.T, r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}
func historyEndedTasks(t *testing.T, a *App, owner string, n int) []AgentTask {
	t.Helper()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var tasks []AgentTask
	for i := 0; i < n; i++ {
		ended := base.Add(time.Duration(i) * time.Hour)
		task := AgentTask{ID: fmt.Sprintf("tk_xkg_http_%d", i), Owner: owner, Title: "历史会话", State: actionStateEnded, CreatedAt: base.Add(-time.Hour), UpdatedAt: ended, EndedAt: &ended, HistoryAt: &ended}
		if err := a.tasks.CreateTask(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	return tasks
}
func historyWebPage(t *testing.T, r *gin.Engine, after string, limit int) CursorPage[taskListItem] {
	t.Helper()
	w := historyHTTP(t, r, http.MethodGet, fmt.Sprintf("/v1/tasks?state=ended&kind=all&limit=%d&after=%s", limit, after))
	if w.Code != 200 {
		t.Fatalf("list %d %s", w.Code, w.Body.String())
	}
	var page CursorPage[taskListItem]
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}
func TestTaskOpenedIgnoresActive(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	store := newMysqlAgentTaskStoreCA2(pg)
	task := AgentTask{ID: "tk_xkg_open_active", Owner: "u-xkg-open", State: actionStateActive, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := store.TouchTaskHistory(ctx, task.Owner, task.ID, time.Now().UTC()); err != nil || changed {
		t.Fatalf("active history write=%v %v", changed, err)
	}
	got, _, err := store.GetTask(ctx, task.ID)
	if err != nil || got.HistoryAt != nil || got.EndedAt != nil {
		t.Fatalf("active dates changed: %+v %v", got, err)
	}
}
func TestPostTaskOpenedEndToEnd(t *testing.T) {
	a := newTestApp()
	const owner = "u-xkg-http"
	tasks := historyEndedTasks(t, a, owner, 3)
	router := historyTestRouter(a, owner)
	before := historyWebPage(t, router, "", 20)
	if len(before.Items) != 3 || before.Items[0].ID != tasks[2].ID {
		t.Fatalf("before=%+v", before)
	}
	w := historyHTTP(t, router, http.MethodPost, "/v1/tasks/"+tasks[0].ID+"/opened")
	if w.Code != 200 {
		t.Fatalf("opened %d %s", w.Code, w.Body.String())
	}
	after := historyWebPage(t, router, "", 20)
	first := after.Items[0]
	if first.ID != tasks[0].ID || first.HistoryAt == nil || !first.HistoryAt.After(*tasks[2].EndedAt) || !first.CreatedAt.Equal(tasks[0].CreatedAt) || first.EndedAt == nil || !first.EndedAt.Equal(*tasks[0].EndedAt) {
		t.Fatalf("opened reordered dates incorrectly: %+v", first)
	}
}
func TestHistoryToolsMatchWeb(t *testing.T) {
	a := newTestApp()
	const owner = "u-xkg-match"
	tasks := historyEndedTasks(t, a, owner, 7)
	router := historyTestRouter(a, owner)
	if w := historyHTTP(t, router, http.MethodPost, "/v1/tasks/"+tasks[0].ID+"/opened"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	webAfter, toolAfter := "", ""
	count := 0
	for pageNo := 0; pageNo < 5; pageNo++ {
		web := historyWebPage(t, router, webAfter, 3)
		value, err := a.historyToolList(context.Background(), owner, sessionToolArgs{Limit: 3, After: toolAfter})
		if err != nil {
			t.Fatal(err)
		}
		tool, ok := value.(wire.HistorySessionPage)
		if !ok || len(tool.Items) != len(web.Items) {
			t.Fatalf("page size: tool=%+v web=%+v", value, web)
		}
		for i, item := range tool.Items {
			if item.ActionID != web.Items[i].ID || item.EndedAt != web.Items[i].EndedAt.UnixMilli() || item.HistoryAt != web.Items[i].HistoryAt.UnixMilli() {
				t.Fatalf("page %d item %d differs: %+v %+v", pageNo, i, item, web.Items[i])
			}
			count++
		}
		if (web.Next == "") != (tool.Next == "") {
			t.Fatalf("cursor completeness differs: web=%q tool=%q", web.Next, tool.Next)
		}
		webAfter, toolAfter = web.Next, tool.Next
		if web.Next == "" {
			break
		}
	}
	if count != len(tasks) {
		t.Fatalf("pagination lost/repeated tasks: %d want %d", count, len(tasks))
	}
}
func TestArchiveLocate(t *testing.T) {
	for _, scenario := range []string{"session", "no_session", "foreign", "deleted"} {
		t.Run(scenario, func(t *testing.T) {
			a := newTestApp()
			ctx := context.Background()
			row := SessionArchive{ID: "arch_xkg_locate", SessionID: "s-xkg-locate", AccountID: "u-xkg-locate", MachineID: "m1", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
			if scenario == "deleted" {
				row.Status = archiveStatusDeleted
			}
			if err := a.archiveRepo.Save(ctx, row); err != nil {
				t.Fatal(err)
			}
			if scenario == "session" {
				seedOwnedMachine(a, row.AccountID, row.MachineID, row.SessionID)
				sessionMutationOK(a.sessions.SetTask(row.SessionID, "tk_xkg_locate", taskRoleMain))
			}
			owner := row.AccountID
			if scenario == "foreign" {
				owner = "u-other"
			}
			w := historyHTTP(t, historyTestRouter(a, owner), http.MethodGet, "/v1/archives/"+row.ID+"/locate")
			if scenario == "foreign" || scenario == "deleted" {
				if w.Code != 404 {
					t.Fatalf("private/deleted locate=%d %s", w.Code, w.Body.String())
				}
				return
			}
			var locate wire.ArchiveLocate
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &locate) != nil || locate.ArchiveID != row.ID || locate.SessionID != row.SessionID {
				t.Fatalf("locate=%d %s", w.Code, w.Body.String())
			}
			if scenario == "session" && locate.TaskID != "tk_xkg_locate" {
				t.Fatalf("session action missing: %+v", locate)
			}
			if scenario == "no_session" && locate.TaskID != "" {
				t.Fatalf("old archive invented action: %+v", locate)
			}
		})
	}
}

func TestEndedTaskListIncludesComputerTerminalOutsideFleetWindow(t *testing.T) {
	a := newTestApp()
	a.fleetCoalescer = nil
	const actor, machine, sid = "terminal-owner", "computer-1", "term-1"
	seedOwnedMachine(a, actor, machine, "")
	a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: sid, MachineID: machine, Agent: "shell", Vendor: "shell",
		Kind: "shell", StartedBy: actor, Workspace: "/home/u/work", TUI: true,
	}))
	if s, ok := a.sessions.Get(sid); !ok || s.TaskID == "" {
		t.Fatalf("computer terminal failed to acquire a light action: %+v", s)
	}
	waitUpgradeExecutorIdle(t, a, machine)
	web := fakeWebConn(actor, false)
	a.hub.addWeb(web)
	command := mustFrame(t, "session.last_command", wire.SessionLastCommand{
		SessionID: sid, LastCommand: wire.LastCommand{Text: "pwd", Running: true, At: 1777636801050},
	})
	a.handleDaemonFrame("other-machine", command)
	if len(web.send) != 0 {
		t.Fatal("another machine published a terminal command")
	}
	a.handleDaemonFrame(machine, command)
	var live fleetSnapshot
	sshFixtureFrame(t, web, wire.TypeFleetSnapshot, &live)
	if len(live.Sessions) != 1 || live.Sessions[0].LastCommand == nil ||
		live.Sessions[0].LastCommand.Text != "pwd" || !live.Sessions[0].LastCommand.Running {
		t.Fatalf("daemon command missing from the owner's fleet: %+v", live.Sessions)
	}

	a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid, Code: "exited"}))

	if snapshot := a.buildFleetSnapshotForKeeping(nil, actor, 0, false); len(snapshot.Sessions) != 0 {
		t.Fatalf("fleet history window is not empty: %+v", snapshot.Sessions)
	}
	page := historyWebPage(t, historyTestRouter(a, actor), "", 20)
	if len(page.Items) != 1 || page.Items[0].Kind != "shell" || page.Items[0].MachineID != "computer-1" || page.Items[0].ServerID != "" {
		t.Fatalf("ended action omitted the computer terminal identity: %+v", page.Items)
	}
}
