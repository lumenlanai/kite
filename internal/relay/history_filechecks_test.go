package relay

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func fileCheckItems() []wire.ConvItem {
	return []wire.ConvItem{
		{ID: "t1", Kind: wire.ConvKindText, Text: "见 0 与 1", Embeds: []wire.ConvEmbed{
			{Kind: wire.ConvEmbedKindFile, Path: "/w/a.docx", Name: "a.docx"},
			{Kind: wire.ConvEmbedKindFollowup, Label: "再看看"},
		}},
		{ID: "u1", Kind: wire.ConvKindUser, Attachments: []wire.ConvAttachment{
			{Kind: "file", Path: "/w/.kite-uploads/b.zip"},
			{Kind: "image", Path: "/w/a.docx"},
		}},
	}
}

// waitFileStat 等假 daemon 收到 file.stat 请求。
func waitFileStat(t *testing.T, dc *wsConn) wire.FileStatRequest {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case m := <-dc.send:
			if m.json.Type != wire.TypeFileStatRequest {
				continue
			}
			var req wire.FileStatRequest
			if err := m.json.Decode(&req); err != nil {
				t.Fatal(err)
			}
			return req
		case <-deadline:
			t.Fatal("daemon 没收到 file.stat")
		}
	}
}

// read_conversation：正文占位转成 [[embed:N]]；fileChecks 在线 / 离线 / 超时三种。
func TestHistoryToolRead_Embeds(t *testing.T) {
	items := fileCheckItems()
	got := embedRefsForAgent(items)
	if got[0].Text != "见 [[embed:0]] 与 [[embed:1]]" {
		t.Fatalf("text = %q", got[0].Text)
	}
	if items[0].Text != "见 0 与 1" {
		t.Fatal("embedRefsForAgent 改了原切片")
	}
	if paths := conversationFilePaths(items); !reflect.DeepEqual(paths, []string{"/w/a.docx", "/w/.kite-uploads/b.zip"}) {
		t.Fatalf("paths = %v", paths)
	}

	t.Run("online", func(t *testing.T) {
		app := newTestApp()
		dc := seedOwnedMachine(app, "owner-1", "m-online", "")
		drain(dc)
		done := make(chan []wire.ConvFileCheck, 1)
		go func() {
			done <- app.conversationFileChecks(context.Background(), "owner-1", "m-online", "~/work", items)
		}()
		req := waitFileStat(t, dc)
		if !reflect.DeepEqual(req.Paths, []string{"/w/a.docx", "/w/.kite-uploads/b.zip"}) || req.Root != "~/work" {
			t.Fatalf("req = %#v", req)
		}
		app.onFileStatResponse("m-online", wire.FileStatResponse{ReqID: req.ReqID, Status: wire.FileStatusOK, Entries: []wire.FileStatEntry{
			{Path: req.Paths[0], Exists: true, Kind: wire.FileStatKindFile, RelPath: "a.docx"},
			{Path: req.Paths[1], Reason: wire.FileStatReasonMissing},
		}})
		want := []wire.ConvFileCheck{{Path: "/w/a.docx", Presence: wire.ConvFilePresent, ReadWith: "kite_read_conversation_file"}, {Path: "/w/.kite-uploads/b.zip", Presence: wire.ConvFileMissing}}
		if checks := <-done; !reflect.DeepEqual(checks, want) {
			t.Fatalf("checks = %#v", checks)
		}
	})

	t.Run("offline", func(t *testing.T) {
		app := newTestApp()
		app.authn.Issue("m-off", MachineScope{})
		app.authn.BindOwner("m-off", "owner-1")
		checks := app.conversationFileChecks(context.Background(), "owner-1", "m-off", "~/work", items)
		want := []wire.ConvFileCheck{{Path: "/w/a.docx", Presence: wire.ConvFileMachineOffline}, {Path: "/w/.kite-uploads/b.zip", Presence: wire.ConvFileMachineOffline}}
		if !reflect.DeepEqual(checks, want) {
			t.Fatalf("checks = %#v", checks)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		old := historyFileStatWait
		historyFileStatWait = 50 * time.Millisecond
		t.Cleanup(func() { historyFileStatWait = old })
		app := newTestApp()
		dc := seedOwnedMachine(app, "owner-1", "m-slow", "")
		drain(dc)
		checks := app.conversationFileChecks(context.Background(), "owner-1", "m-slow", "~/work", items)
		want := []wire.ConvFileCheck{{Path: "/w/a.docx", Presence: wire.ConvFileUnknown}, {Path: "/w/.kite-uploads/b.zip", Presence: wire.ConvFileUnknown}}
		if !reflect.DeepEqual(checks, want) {
			t.Fatalf("checks = %#v", checks)
		}
		if req := waitFileStat(t, dc); req.ReqID == "" {
			t.Fatal("超时用例也应当真发过 file.stat")
		}
	})

	if presenceOf(wire.FileStatEntry{Exists: true, Kind: wire.FileStatKindDir}) != wire.ConvFileOutside ||
		presenceOf(wire.FileStatEntry{Reason: wire.FileStatReasonDenied}) != wire.ConvFileOutside ||
		presenceOf(wire.FileStatEntry{}) != wire.ConvFileUnknown {
		t.Fatal("presenceOf 映射不对")
	}
}
