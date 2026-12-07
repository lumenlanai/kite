//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Enabling this test requires the documented prerequisites.
// gate fail explicitly. The installed launcher/daemon is never executed here.
func TestRealCLIOpenCodeConversation(t *testing.T) {
	requireRealCLI(t)
	model := strings.TrimSpace(os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL"))
	if model == "" {
		t.Fatal("set KITE_REAL_CLI_OPENCODE_MODEL to the approved native model")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// C8：不选模型新建，插件一认出根会话就读回实际模型与深度。2.x 的根会话在首条消息时才建，所以带一句短首句。
	plain, _, plainID := startRealOpenCode(t, ctx, wire.SessionStart{InitialPrompt: "Reply exactly KZC8_OK. Do not use tools."})
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if o := realOpenCodeOptions(plain, plainID); o.Source == wire.RuntimeSourceReadback && o.Model != "" && o.ModelUnknown == "" {
			break
		} else if time.Now().After(end) {
			t.Fatalf("不选模型新建、首条消息后 30 s 内没有读回：%+v", o)
		}
	}
	ws := t.TempDir()
	file := filepath.Join(ws, "history-read.txt")
	if err := os.WriteFile(file, []byte("XKG_OPENCODE_READ_OK\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, ps, _ := startRealOpenCode(t, ctx, wire.SessionStart{Workspace: ws, Model: model, InitialPrompt: "Read history-read.txt with the read tool, then reply XKG_OPENCODE_READ_OK. No other tools."})
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	approved := map[string]bool{}
	for {
		snap := ps.conversationSnapshot(wire.ConvSnapshotRequest{Limit: 1000})
		user, text, read := false, false, false
		for _, it := range snap.Items {
			switch it.Kind {
			case wire.ConvKindUser:
				user = true
			case wire.ConvKindText:
				text = text || strings.Contains(it.Text, "XKG_OPENCODE_READ_OK")
			case wire.ConvKindAction:
				read = read || (it.ActionKind == wire.ConvActionRead && it.State == wire.ConvActionDone)
			case wire.ConvKindWaiting:
				if it.WaitKind == wire.ConvWaitApproval && it.State == wire.ConvWaitOpen && !approved[it.ID] {
					if err := ps.WriteInput([]byte("\r")); err != nil {
						t.Fatal(err)
					}
					approved[it.ID] = true
				}
			}
		}
		if user && text && read && snap.Support.Supported {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("native projection incomplete: user=%v text=%v read=%v support=%+v", user, text, read, snap.Support)
		}
	}
}
