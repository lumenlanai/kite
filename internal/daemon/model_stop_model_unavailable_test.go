package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 样本取自真实会话（见 testdata 文件头）：codex v0.166.0 对这个账号的回话。
// 去掉 codexModelNotAvailable 的前缀判定（直接 return "", false）→ 用例红。
func TestCodexModelNotAvailableForAccountFromRealSample(t *testing.T) {
	raw, err := os.ReadFile("testdata/model_stop/codex-model-not-available.json")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("样本里没有记录行")
	}
	var sample struct {
		Code      string          `json:"code"`
		ModelStop *wire.ModelStop `json:"modelStop"`
	}
	if err := json.Unmarshal([]byte(line), &sample); err != nil {
		t.Fatal(err)
	}
	if sample.ModelStop == nil || sample.ModelStop.Vendor != "codex" {
		t.Fatalf("样本应带 codex 的 modelStop：%+v", sample)
	}

	record := tuiCompletionRecord{Code: sample.Code, ModelStop: sample.ModelStop}
	applyModelUnavailableCode(&record)
	if record.Code != wire.DSRErrorModelNotAvailableForAccount {
		t.Fatalf("结束码应为 %s，得 %q", wire.DSRErrorModelNotAvailableForAccount, record.Code)
	}
	if record.Model != "gpt-6.1-sol" {
		t.Fatalf("模型应为 gpt-6.1-sol，得 %q", record.Model)
	}
	if record.Detail != "The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account." {
		t.Fatalf("详情应为原生那一行，得 %q", record.Detail)
	}

	// 认不出的报错不得被误判：短语相近但语义不同。
	other := tuiCompletionRecord{Code: "completed", ModelStop: &wire.ModelStop{Vendor: "codex", Excerpt: "The 'gpt-6.1-sol' model is not available on your current plan."}}
	applyModelUnavailableCode(&other)
	if other.Code != "completed" || other.Model != "" || other.Detail != "" {
		t.Fatalf("前缀不匹配时不应改写：%+v", other)
	}
}
