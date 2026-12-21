package relay

import (
	"strings"
	"testing"
)

// 领队提示词里的模型：每项写作「回填用的键（显示名）」，键留着给领队回填，显示名给它转述用户。
func TestHarnessOptionListKeepsRefillValueWithLabel(t *testing.T) {
	const pro = "deepseek-official/deepseek-v4-pro"
	dsh := harnessTargetLine(ActionResourceTargetSnapshot{
		MachineID: "m1", Agent: "deepseek", Model: pro,
		ModelLabels: map[string]string{pro: "DeepSeek V4 Pro"},
	})
	if want := "（默认按 " + pro + "（DeepSeek V4 Pro） 跑）"; !strings.Contains(dsh, want) {
		t.Fatalf("dsh default must keep the refill value and add the label, want %q in %q", want, dsh)
	}
	claude := harnessTargetLine(ActionResourceTargetSnapshot{
		MachineID: "m1", Agent: "claude", Model: "anthropic/claude-sonnet-5-5",
		AvailableModels: []string{"anthropic/claude-sonnet-5-5", "anthropic/claude-opus-5-5"},
		ModelLabels:     map[string]string{"anthropic/claude-opus-5-5": "Opus 5.5"},
	})
	if want := "（可换模型：anthropic/claude-opus-5-5（Opus 5.5））"; !strings.Contains(claude, want) {
		t.Fatalf("option list must read value + label, want %q in %q", want, claude)
	}
	if !strings.Contains(harnessTargetRequirementLines(), "model 只填括号前面的取值，向用户转述时说括号里的名字") {
		t.Fatal("the requirement lines must tell the lead which part to refill and which to say")
	}
}
