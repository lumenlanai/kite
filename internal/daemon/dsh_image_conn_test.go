package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func recordedDSHInitialize(t *testing.T, variant string) json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "dsh_acp", "0.2.2-alpha.2-initialize-"+variant+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	request, response, ok := strings.Cut(string(data), "\n")
	var sent struct {
		Method string `json:"method"`
	}
	var received struct {
		Result json.RawMessage `json:"result"`
	}
	if !ok || json.Unmarshal([]byte(request), &sent) != nil || sent.Method != "initialize" ||
		json.Unmarshal([]byte(response), &received) != nil || len(received.Result) == 0 {
		t.Fatalf("invalid %s ACP recording", variant)
	}
	return received.Result
}

// 防：DSH 握手声明 promptCapabilities.image=false 时，发图片块会被整条拒绝（-32602），文字也送不到。
// 7694cfaab 把这一处写死成「一律发图」并删掉了连接级上报，DeepSeek 对话贴图即整条失败、网页也不提示。
func TestDSHImageBlocksFollowHandshakeAdvertisement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "red.png")
	if err := os.WriteFile(path, []byte("\x89PNG\r\n\x1a\nstub"), 0o600); err != nil {
		t.Fatal(err)
	}
	it := &deliveryItem{cmd: wire.TermDeliver{Text: "看这张图", Attachments: []wire.DeliverAttachment{{Path: path, Name: "red.png", Mime: "image/png", Size: 12}}}}
	kinds := func(s *acpSession) []string {
		var out []string
		for _, b := range s.writePromptBlocks(it) {
			out = append(out, b["type"].(string))
		}
		return out
	}

	var imageAdvertised bool
	for _, fixture := range []struct {
		variant string
		image   bool
	}{{"default", false}, {"flash", true}, {"team", false}} {
		var init struct {
			ProtocolVersion   int `json:"protocolVersion"`
			AgentCapabilities struct {
				PromptCapabilities struct {
					Image *bool `json:"image"`
				} `json:"promptCapabilities"`
			} `json:"agentCapabilities"`
		}
		err := json.Unmarshal(recordedDSHInitialize(t, fixture.variant), &init)
		image := init.AgentCapabilities.PromptCapabilities.Image
		if err != nil || init.ProtocolVersion != 1 || image == nil || *image != fixture.image {
			t.Fatalf("unexpected ACP initialize result for %s: %+v, %v", fixture.variant, init, err)
		}
		if fixture.variant == "flash" {
			imageAdvertised = *image
		}
	}

	no := &acpSession{imageAdvertised: false}
	if got := kinds(no); len(got) != 2 || got[0] != "text" || got[1] != "resource_link" {
		t.Fatalf("连接未声明图片时必须退回文件链接、文字照发：%v", got)
	}
	if conn := no.imageConn(); conn == nil || *conn {
		t.Fatal("连接未声明图片时必须报告 imageConn=false，网页才会在发送前说明")
	}

	const flash = `["deepseek-official","deepseek-flash"]`
	yes := newACPSession(dshOptions{SessionID: "image-fixture", LedgerDir: t.TempDir()})
	yes.imageAdvertised, yes.imageModel = imageAdvertised, flash
	yes.setConfigEchoLocked([]dshConfigOption{{ID: dshOptModel, CurrentValue: flash}})
	yes.saveStateLocked()
	var observed wire.SessionRuntimeOptions
	p := &ProcSupervisor{emit: func(f wire.Frame) {
		if err := f.Decode(&observed); err != nil {
			t.Error(err)
		}
	}}
	p.prepareRuntimeOptions(yes.id, sessionMeta{vendor: yes.vendor, model: flash}, false, false)
	p.recordImageConn(yes.id, yes.imageConn())
	yes.onConfig = func(model, effort string, _ *wire.RuntimeChoices) {
		p.recordImageConn(yes.id, yes.imageConn())
		p.changeSessionOptions(yes.id, model, effort, "user_switch", time.Now())
	}
	check := func(session *acpSession, wantImage bool) {
		t.Helper()
		kind := "resource_link"
		if wantImage {
			kind = "image"
		}
		got, conn := kinds(session), session.imageConn()
		if len(got) != 2 || got[1] != kind || conn == nil || *conn != wantImage {
			t.Fatalf("blocks=%v imageConn=%v, want %s and %t", got, conn, kind, wantImage)
		}
	}
	switchModel := func(model string) {
		t.Helper()
		update := map[string]any{"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": []dshConfigOption{{ID: dshOptModel, CurrentValue: model}},
		}}
		raw, err := json.Marshal(update)
		if err != nil {
			t.Fatal(err)
		}
		yes.handleNotification("session/update", raw)
	}
	check(yes, true)
	it.cmd.Text = ""
	if got := kinds(yes); len(got) != 1 || got[0] != "image" {
		t.Fatalf("image-only prompt = %v", got)
	}
	it.cmd.Text = "看这张图"
	const pro = `["deepseek-official","deepseek-v4-pro"]`
	switchModel(pro)
	check(yes, false)
	if observed.Options.ImageConn == nil || *observed.Options.ImageConn {
		t.Fatalf("changed model did not publish false: %+v", observed)
	}
	saved, err := loadDSHState(yes.ledgerDir)
	if err != nil || saved.Model != pro {
		t.Fatalf("saved model = %q, %v", saved.Model, err)
	}
	switchModel(flash)
	check(yes, true)
	yes.imageModel = "invalid/[a]"
	switchModel("invalid/[b]")
	check(yes, false)

	other := &acpSession{vendor: "antigravity", imageAdvertised: true, imageModel: flash,
		configOptions: []dshConfigOption{{ID: dshOptModel, CurrentValue: pro}}}
	check(other, true)
}
