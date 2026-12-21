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
		// 规范目录：厂商是第一个斜杠之前（保留大小写），模型取其后（可再含斜杠）；原生值原样回得去。
		entries := modelEntriesOf(append(got, "openrouter/anthropic/x", "Acme/Model@1"), nil, nil)
		options := buildModelOptions("opencode", entries)
		for i, want := range []struct{ key, provider, model string }{
			{"huggingface/deepseek-ai/DeepSeek-R1", "huggingface", "deepseek-ai/DeepSeek-R1"},
			{"opencode/nemotron-3.5-lightning-free", "opencode", "nemotron-3.5-lightning-free"},
			{"openrouter/anthropic/x", "openrouter", "anthropic/x"},
			{"Acme/Model@1", "Acme", "Model@1"},
		} {
			o := options[[]int{0, 19, 20, 21}[i]]
			if o.Key != want.key || o.Native != want.key || o.Provider != want.provider || o.Model != want.model || o.Group != nil || o.Planner != "" {
				t.Fatalf("OpenCode 目录第 %d 项错：%+v", i, o)
			}
		}
	})

	t.Run("claude 选择器的别名与具体型号进规范目录", func(t *testing.T) {
		screen := "Select model\n 1. Default (recommended) — Opus 5\n 2. Opus (1M context) — Opus 5 with 1M context\n 3. Opus 5.5 — x\n 4. Sonnet 5.5 — y\n"
		models, labels := parseClaudeModelPickerWithLabels(screen)
		if !reflect.DeepEqual(models, []string{"opus[1m]", "claude-opus-5-5", "claude-sonnet-5-5"}) {
			t.Fatalf("选择器应解析出别名与具体型号：%q", models)
		}
		options := buildModelOptions("claude-code", modelEntriesOf(append(models, "claude-opus-4-20250514"), labels, nil))
		for i, want := range []struct{ key, label string }{
			{"anthropic/opus[1m]", "Opus (1M context)"}, {"anthropic/claude-opus-5-5", "Opus 5.5"}, {"anthropic/claude-sonnet-5-5", "Sonnet 5.5"},
		} {
			if o := options[i]; o.Key != want.key || o.Provider != "anthropic" || o.Label != want.label || o.Group != nil {
				t.Fatalf("claude 目录第 %d 项错：%+v", i, o)
			}
		}
		for key, want := range map[string]string{"anthropic/opus[1m]": "opus[1m]", "anthropic/claude-opus-4-20250514": "claude-opus-4-20250514"} {
			if native, ok := wire.NativeOfKey(options, key); !ok || native != want || options[3].Provider != "anthropic" {
				t.Fatalf("别名与日期型号应能按键回到原生值：%q %q %v", key, native, ok)
			}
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
		options := buildModelOptions("codex", modelEntriesOf(got, nil, nil))
		if len(options) != 8 || options[0].Key != "openai/gpt-6.1-sol" || options[0].Native != "gpt-6.1-sol" || options[7].Key != "openai/gpt-5.6-luna" || options[7].Provider != "openai" || options[7].Model != "gpt-5.6-luna" || options[3].Group != nil || options[3].Planner != "" {
			t.Fatalf("codex 目录错：%+v", options)
		}
		link.agents[0].Version = "codex-cli 0.167.0"
		_, status, code, _ := link.readAgentModels(ctx, "codex", "")
		if status != wire.AgentRunOptionsUnavailable || code != "picker_unrecognized" || probes != 1 {
			t.Fatalf("mismatched catalog must use probe: %s %s probes=%d", status, code, probes)
		}
	})
}
