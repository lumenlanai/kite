package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

func TestRecordSnapshotWebSocketAfterSessionEnd(t *testing.T) {
	for _, scenario := range []string{"ended", "removed", "foreign", "endedBeforeArchive", "removedBeforeArchive", "removedForeign", "neverArrived", "suspended"} {
		t.Run(scenario, func(t *testing.T) {
			a, token := historyRecordApp(t)
			a.cfg.DevAllowNoWebAuth = true
			useTestWebAuthn(a, disabledWebAuthn{})
			if scenario == "ended" || scenario == "removed" || scenario == "foreign" {
				if response := historyUpload(t, a, token, "s-record", "", "saved conversation"); response.Code != http.StatusOK {

					t.Fatal(response.Body.String())
				}
				if _, _, err := a.sessions.DoneDurable("s-record", "", true); err != nil {
					t.Fatal(err)
				}
				if scenario == "removed" && !a.sessions.Delete("s-record") {
					t.Fatal("failed to remove session")
				}
			}
			router := gin.New()
			router.GET("/v1/web/connect", a.handleWebConnect)
			server := httptest.NewServer(router)
			defer server.Close()
			actor := "u-record"
			if scenario == "foreign" || scenario == "removedForeign" {
				actor = "u-other"
			}
			header := http.Header{"X-Kite-User": []string{actor}}
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect", header)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if scenario != "ended" && scenario != "removed" && scenario != "foreign" {
				if scenario == "suspended" {
					if !a.sessions.Suspend("s-record", "offline") {
						t.Fatal("suspend failed")
					}
				} else {
					done, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: "s-record", Code: "ok", Resumable: true})
					if err != nil {
						t.Fatal(err)
					}
					a.handleDaemonFrame("m-record", done)
				}
				if scenario == "neverArrived" {
					sess, ok := a.sessions.Get("s-record")
					if !ok || sess.EndedAt == nil {
						t.Fatal("not ended")
					}
					at := sess.EndedAt.Add(recordArrivalWindow() + time.Second)
					waitUpgradeExecutorIdle(t, a, "m-record")
					a.sessions.now = func() time.Time { return at }
				}
				read := func(want string) {
					t.Helper()
					conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect", header)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					f, err := wire.NewFrame(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: "s-record", RequestID: "new-record", Record: true})
					if err != nil {
						t.Fatal(err)
					}
					if err := conn.WriteJSON(f); err != nil {
						t.Fatal(err)
					}
					if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
						t.Fatal(err)
					}
					for {
						var frame wire.Frame
						if err := conn.ReadJSON(&frame); err != nil {
							t.Fatal(err)
						}
						if frame.Type == wire.TypeConvSnapshotDenied {
							var denial wire.ConvSnapshotDenied
							if err := frame.Decode(&denial); err != nil || denial.Reason != want {
								t.Fatalf("denial=%+v want=%s err=%v", denial, want, err)
							}
							return
						}
						if frame.Type == wire.TypeConvSnapshot {
							var snap wire.ConvSnapshot
							if err := frame.Decode(&snap); err != nil || want != "snapshot" || len(snap.Items) != 1 || snap.Items[0].Text != "saved conversation" {
								t.Fatalf("snapshot=%+v want=%s err=%v", snap, want, err)
							}
							return
						}
					}
				}
				if scenario == "suspended" {
					read(wire.ConvSnapshotDeniedRecordFailed)
					return
				}
				if scenario == "neverArrived" {
					read(wire.ConvSnapshotDeniedRecordFailed)
					if code := a.archiveSessionAs(context.Background(), "u-record", "s-record", "source=task_end task=t1"); code != "" {
						t.Fatal(code)
					}
					read(wire.ConvSnapshotDeniedRecordMissing)
					return
				}
				if scenario != "removedForeign" {
					read(wire.ConvSnapshotDeniedRecordPending)
				}
				if scenario == "removedBeforeArchive" || scenario == "removedForeign" {
					if code := a.archiveSessionAs(context.Background(), "u-record", "s-record", "source=task_end task=t1"); code != "" {
						t.Fatal(code)
					}
				}
				if scenario == "removedForeign" {
					read(wire.ConvSnapshotDeniedSessionGone)
					return
				}
				read(wire.ConvSnapshotDeniedRecordPending)
				var gz bytes.Buffer
				zw := gzip.NewWriter(&gz)
				_, _ = zw.Write([]byte(`{"type":"user","message":{"role":"user","content":"saved conversation"},"sessionId":"s-record"}` + "\n"))
				_ = zw.Close()
				archiveRouter := gin.New()
				archiveRouter.POST("/v1/sessions/archive", a.postSessionArchive)
				req := httptest.NewRequest(http.MethodPost, "/v1/sessions/archive?sessionId=s-record", &gz)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-Kite-Archive-Vendor", "claude-code")
				resp := httptest.NewRecorder()
				archiveRouter.ServeHTTP(resp, req)
				if resp.Code != http.StatusOK {
					t.Fatal(resp.Body.String())
				}
				read(wire.ConvSnapshotDeniedRecordPending)
				if resp := historyUpload(t, a, token, "s-record", "", "saved conversation"); resp.Code != http.StatusOK {
					t.Fatal(resp.Body.String())
				}
				read("snapshot")
				return
			}
			request, err := wire.NewFrame(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: "s-record", RequestID: "record-ws", Record: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			for {
				var frame wire.Frame
				if err := conn.ReadJSON(&frame); err != nil {
					t.Fatal(err)
				}
				switch frame.Type {
				case wire.TypeConvSnapshotDenied:
					var denied wire.ConvSnapshotDenied
					if frame.Decode(&denied) != nil || scenario != "foreign" || denied.RequestID != "record-ws" || denied.Reason != wire.ConvSnapshotDeniedSessionGone {
						t.Fatalf("unexpected denial: %+v", denied)
					}
					return
				case wire.TypeConvSnapshot:
					var snapshot wire.ConvSnapshot
					if frame.Decode(&snapshot) != nil || scenario == "foreign" || snapshot.RequestID != "record-ws" || len(snapshot.Items) != 1 || snapshot.Items[0].Text != "saved conversation" {
						t.Fatalf("unexpected snapshot: %+v", snapshot)
					}
					return
				}
			}
		})
	}
}

func TestRecordSnapshotAccessDenied(t *testing.T) {
	for _, scenario := range []struct{ name, want string }{{"foreign", wire.ConvSnapshotDeniedSessionGone}, {"deleted", wire.ConvSnapshotDeniedRecordMissing}, {"pending", wire.ConvSnapshotDeniedRecordPending}, {"objectLost", wire.ConvSnapshotDeniedRecordFailed}} {
		t.Run(scenario.name, func(t *testing.T) {
			a, token := historyRecordApp(t)
			ctx := context.Background()
			body := "private body"
			if scenario.name == "objectLost" {
				body = "object lost unique body"
			}
			if response := historyUpload(t, a, token, "s-record", "", body); response.Code != 200 {
				t.Fatal(response.Body.String())
			}
			row, _, ok := a.currentRecord(ctx, "u-record", "s-record")
			if !ok {
				t.Fatal("fixture missing")
			}
			actor := "u-record"
			switch scenario.name {
			case "foreign":
				actor = "u-other"
			case "deleted":
				row.Status = archiveStatusDeleted
				if err := a.archiveRepo.Save(ctx, row); err != nil {
					t.Fatal(err)
				}
			case "objectLost":
				if err := a.archiveStore.Delete(ctx, recordKeyOf(row)); err != nil {
					t.Fatal(err)
				}
			case "pending":
				if err := a.archiveRepo.(archiveRecordStore).SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStatePending, At: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			waiter := newMCPConvWaiter(actor)
			a.serveRecordSnapshot(t.Context(), waiter, wire.ConvSnapshotRequest{SessionID: "s-record", RequestID: "access-test", Record: true})
			select {
			case frame := <-waiter.ch:
				var denied wire.ConvSnapshotDenied
				if frame.Type != wire.TypeConvSnapshotDenied || frame.Decode(&denied) != nil || denied.Reason != scenario.want {
					t.Fatalf("snapshot denial=%+v want=%q", frame, scenario.want)
				}
			default:
				t.Fatal("snapshot request received no denial")
			}
		})
	}
}

func TestContinueEntryUsesSessionEndedState(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "u-entry", "m-entry", "s-entry")
	ctx := context.Background()
	if got := a.continueCheck(ctx, "u-entry", "s-entry"); got.Available || got.Reason != wire.ContinueReasonSessionActive {
		t.Fatalf("active entry=%+v", got)
	}
	if _, _, err := a.sessions.DoneDurable("s-entry", "", true); err != nil {
		t.Fatal(err)
	}
	if got := a.continueCheck(ctx, "u-entry", "s-entry"); !got.Available {
		t.Fatalf("ended entry=%+v", got)
	}
	if code := a.reopenSessionAs(ctx, "u-entry", "s-entry", "", ""); code != "" {
		t.Fatal(code)
	}
	if got := a.continueCheck(ctx, "u-entry", "s-entry"); got.Available || got.Reason != wire.ContinueReasonResuming {
		t.Fatalf("resuming entry=%+v", got)
	}
}
