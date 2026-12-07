package sessiontools

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/kit/agenttext"
)

func TestEcoUnitsStayNeutral(t *testing.T) {
	readJSON := func(path string, out any) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
	var guard struct{ Rules map[string]string }
	readJSON("../scripts/guards/oss-tidy.json", &guard)
	ecoName := regexp.MustCompile(guard.Rules["eco-name"])
	var catalog map[string]string
	readJSON("../kit/agenttext/catalog/zh.json", &catalog)
	banned := strings.Split(catalog["team.surface.neutral_products"], "|")
	banned = append(banned, strings.Split(agenttext.T(agenttext.EN, "team.surface.neutral_products", nil), "|")...)
	var names []string
	for _, group := range [][]Tool{Tools(true), DossierTools(), LoopTools(true), AgentKeyTools(),
		ProjectTools(), SecretTools(true), StorageTools(), AgentTools()} {
		for _, tool := range group {
			names = append(names, tool.Name)
		}
	}
	for key, unit := range catalog {
		if !strings.HasPrefix(key, "eco.") {
			continue
		}
		if ecoName.MatchString(unit) {
			t.Errorf("%s contains an ecosystem name: %q", key, unit)
		}
		static := !strings.HasPrefix(key, "eco.rt.")
		if static || strings.HasPrefix(key, "eco.rt.name.") || strings.HasPrefix(key, "eco.rt.skill.") {
			wantBanned := key != "eco.notify_user.account" && key != "eco.legacy_entry.ecosystem" &&
				!strings.HasPrefix(key, "eco.rt.skill.")
			if teamSurfaceBanned(unit, banned) != wantBanned {
				t.Errorf("%s has incorrect team filtering: %q", key, unit)
			}
		}
		if !static {
			continue
		}
		for other, otherUnit := range catalog {
			if other != key && strings.HasPrefix(other, "eco.") && !strings.HasPrefix(other, "eco.rt.") &&
				strings.Contains(unit, otherUnit) {
				t.Errorf("%s contains static unit %s", key, other)
			}
		}
		if QualifyText(unit, names...) != unit {
			t.Errorf("%s contains an unqualified tool name: %q", key, unit)
		}
		for _, name := range toolReferenceToken.FindAllString(unit, -1) {
			if strings.HasPrefix(name, "kite_") {
				t.Errorf("%s contains tool name %q", key, name)
			}
		}
	}
	for path, data := range map[string][]byte{
		"kite_skill.json": kiteSkillJSON, "dsr_rd_skill.json": dsrRDSkillJSON,
		"secret_request_text.json": secretRequestTextJSON, "action_contract_rules.json": actionContractRulesJSON,
	} {
		for _, match := range ecoToken.FindAllStringSubmatch(string(data), -1) {
			if _, ok := catalog[match[1]]; !ok {
				t.Errorf("%s has an unknown marker %q", path, match[0])
			}
		}
	}
	for _, section := range KiteSkill().Sections {
		for _, field := range []string{section.Title, section.Body, section.TeamBody, section.PersonalBody} {
			if match := ecoName.FindString(field); match != "" {
				t.Errorf("Skill section %s contains ecosystem name %q", section.ID, match)
			}
		}
	}
}

func TestTextOverlay(t *testing.T) {
	const static, runtime = "eco.dependency.robin_unavailable", "eco.rt.name.robin"
	neutral, neutralRuntime := agenttext.T(agenttext.ZH, static, nil), agenttext.T(agenttext.ZH, runtime, nil)
	original := "robin_unavailable: project information is not available"
	entries := map[string]string{static: original, runtime: "planner"}
	overlay, err := NewTextOverlay(entries)
	if err != nil {
		t.Fatal(err)
	}
	delete(entries, static)
	nested := map[string]any{"description": neutral, "default": neutral}
	tool := Tool{Description: neutral + " " + neutralRuntime, InputSchema: map[string]any{"anyOf": []any{nested}}}
	got := overlay.Tool(tool)
	item := got.InputSchema["anyOf"].([]any)[0].(map[string]any)
	if got.Description != original+" "+neutralRuntime || item["description"] != original || item["default"] != neutral ||
		tool.Description != neutral+" "+neutralRuntime || nested["description"] != neutral {
		t.Fatalf("overlay lost text or mutated its input: %#v", got)
	}
	if overlay.Unit(static, nil) != original || overlay.Unit("eco.agent_key.form", nil) != agenttext.T(agenttext.ZH, "eco.agent_key.form", nil) ||
		ExpandEcoTokens("{{"+runtime+"}} / {{"+static+"}}", overlay) != "planner / "+original {
		t.Fatal("incorrect unit lookup or token expansion")
	}
	missing := overlay.Missing()
	if len(missing) != len(agenttext.KeysWithPrefix("eco."))-2 || !slices.IsSorted(missing) || slices.Contains(missing, static) ||
		slices.Contains(missing, runtime) || !slices.Contains(missing, "eco.agent_key.form") || !slices.Contains(missing, "eco.rt.name.keytail") {
		t.Fatalf("incorrect missing keys: %v", missing)
	}
	for _, tc := range []struct{ name, key, value string }{
		{"non-eco", "tool.list_creator_computers.desc", original},
		{"unknown", "eco.unknown", original},
		{"empty", static, ""},
		{"placeholder", static, original + " {unknown}"},
		{"snake code", static, "no_matching_code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewTextOverlay(map[string]string{tc.key: tc.value}); err == nil {
				t.Fatal("invalid overlay was accepted")
			}
		})
	}
	defer func() {
		if recover() == nil {
			t.Error("expanding an unknown marker must panic")
		}
	}()
	ExpandEcoTokens("{{eco.unknown}}", overlay)
}
