package daemon

// 模型清单按 CLI 实际输出解析。OpenCode 按首个斜杠分隔，Codex 从自己的模型目录取值。

import (
	"context"
	"os"
	"reflect"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestAgentModelListParsing(t *testing.T) {
	t.Run("opencode 模型名本身带斜杠", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/opencode-2.2.6-models.txt")
		if err != nil {
			t.Fatal(err)
		}
		got := parseOpencodeModelList(string(raw))
		if len(got) != 20 || !reflect.DeepEqual(got[:2], []string{"huggingface/deepseek-ai/DeepSeek-R1", "huggingface/deepseek-ai/DeepSeek-R1-0528"}) || got[19] != "opencode/nemotron-3.5-lightning-free" {
			t.Fatalf("2.2.6 的 20 行应全部保留、取值是完整原文：%q", got)
		}
	})

	catalog, err := os.ReadFile("testdata/codex-models-cache.json")
	picker, err2 := os.ReadFile("testdata/codex-0.164.0-model-picker.raw")
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	restore := readCodexCatalog
	readCodexCatalog = func() ([]byte, error) { return catalog, nil }
	defer func() { readCodexCatalog = restore }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ps := newPTYSession(NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {}, nil, zap.NewNop()), "s-codex-picker", ttySpecFor("codex"), "", &promptWriteRecorder{}, 140, 46)
	defer closeFixtureEmulator(ps)
	ps.emuMu.Lock()
	_, _ = ps.emu.Write(picker)
	ps.emuMu.Unlock()
	screen := ps.screenRaw()

	t.Run("codex 可选项取自模型目录", func(t *testing.T) {
		want := []string{"gpt-6.1-sol", "gpt-6-astra", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"}
		if got := parseCodexModelPicker(string(screen)); !reflect.DeepEqual(got, want) {
			t.Fatalf("应是目录里 visibility=list 的 slug、按目录顺序：%q", got)
		}
		if got := parseCodexModelPicker("OpenAI Codex\n› "); got != nil {
			t.Fatalf("选择器没打开时不该给可选项：%q", got)
		}
	})

	t.Run("codex 版本匹配时读取目录", func(t *testing.T) {
		probes := 0
		link := &RelayLink{agents: []wire.AgentInfo{{Name: "codex", Version: "codex-cli 0.166.0"}}, ttyProbe: func(context.Context, string, string, quotaPTYFactory) ([]string, string, string) {
			probes++
			return nil, wire.AgentRunOptionsUnavailable, "picker_unrecognized"
		}}
		got, status, _, _ := link.readAgentModels(ctx, "codex", "")
		want := []string{"gpt-6.1-sol", "gpt-6-astra", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"}
		if status != wire.AgentRunOptionsOK || probes != 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("catalog read: models=%v status=%s probes=%d", got, status, probes)
		}
		link.agents[0].Version = "codex-cli 0.167.0"
		_, status, code, _ := link.readAgentModels(ctx, "codex", "")
		if status != wire.AgentRunOptionsUnavailable || code != "picker_unrecognized" || probes != 1 {
			t.Fatalf("mismatched catalog must use probe: %s %s probes=%d", status, code, probes)
		}
	})
}
