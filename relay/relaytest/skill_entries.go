package relaytest

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type SkillEntry string

// SkillSectionGaps records existing sections with tools unavailable on an entry.
var SkillSectionGaps = func() map[string][]SkillEntry {
	gaps := map[string][]SkillEntry{}
	for entry, sections := range map[SkillEntry]string{
		"conversation": "agents sessions machine-purposes request-secret deepseek-key machine-identity",
		"user": `criticalRules servers agents tool_calls host member decisions release remote sessions resume
			dependencies effort memory retro kite_end_action evidence mixed_criteria handoff_closure dispatch_grant
			action_defaults ui_mode session_mention action_scene session_switch machine-update machine-restart
			agent-install machine-enroll machine-purposes rules storage request-secret deepseek-key coordinator
			history from-another-app conversation_files`,
		"agent": "member decisions release sessions resume dispatch_grant action_scene machine-enroll request-secret deepseek-key from-another-app",
	} {
		for _, section := range strings.Fields(sections) {
			gaps[section] = append(gaps[section], entry)
		}
	}
	return gaps
}()
var SkillToolEntryExceptions = map[SkillEntry]map[string][]string{
	"user":  {"mcp-services": {"kite_get_mcp_binding_link", "kite_get_mcp_limits", "kite_preview_mcp_limits_change"}},
	"agent": {"mcp-services": {"kite_get_mcp_binding_link", "kite_get_mcp_limits", "kite_preview_mcp_limits_change"}},
}

// SkillSectionsAtV0433 is the frozen list of sections eligible for section-wide gaps.
var SkillSectionsAtV0433 = strings.Fields(`criticalRules mcp-services servers agents team-edition naming tool_calls
	host member decisions release remote sessions session_changes resume dependencies effort memory retro kite_end_action
	evidence mixed_criteria handoff_closure dispatch_grant action_defaults ui_mode session_delivery session_shell
	session_mention session_status action_scene session_staged session_switch session_command deepseek machine-update
	machine-restart agent-install machine-enroll machine-purposes rules storage request-secret deepseek-key coordinator
	machine-identity history from-another-app conversation_files team-edition-install`)
var skillToolName = regexp.MustCompile(`(?:\b|__)(kite_[a-z][a-z0-9_]*)\b`)

// CheckToolDescriptionsPerEntry checks tool references against each entry's catalog.
func CheckToolDescriptionsPerEntry(t testing.TB, entries map[SkillEntry][]sessiontools.Tool,
	available map[SkillEntry]map[string]bool, exceptions map[SkillEntry]map[string][]string) {
	t.Helper()
	for entry, tools := range entries {
		for _, tool := range tools {
			reported := map[string]bool{}
			for _, match := range skillToolName.FindAllStringSubmatch(tool.Description, -1) {
				name := match[1]
				if available[entry][name] || reported[name] || slices.Contains(exceptions[entry][tool.Name], name) {
					continue
				}
				t.Errorf("%s: %s description names unavailable tool %s", entry, tool.Name, name)
				reported[name] = true
			}
		}
	}
	for entry, tools := range exceptions {
		for tool, names := range tools {
			for _, name := range names {
				if available[entry][name] {
					t.Errorf("%s: %s description names available tool %s; remove its exception", entry, tool, name)
				}
			}
		}
	}
}

// CheckSkillToolsPerEntry checks every applicable section and detects obsolete or newly added gaps.
func CheckSkillToolsPerEntry(t testing.TB, sections map[string]string, entries map[SkillEntry]map[string]bool,
	gaps map[string][]SkillEntry, baseline []string, classExempt func(SkillEntry, string) bool) {
	t.Helper()
	for section := range gaps {
		if !slices.Contains(baseline, section) {
			t.Errorf("new Skill section %s cannot declare an entry gap", section)
		}
	}
	for section, body := range sections {
		for entry, available := range entries {
			var missing []string
			for _, match := range skillToolName.FindAllStringSubmatch(body, -1) {
				name := match[1]
				if available[name] || slices.Contains(SkillToolEntryExceptions[entry][section], name) ||
					(classExempt != nil && classExempt(entry, name)) {
					continue
				}
				missing = append(missing, name)
			}
			if slices.Contains(gaps[section], entry) {
				if len(missing) == 0 {
					t.Errorf("Skill section %s now passes on %s; remove its gap", section, entry)
				}
			} else if len(missing) != 0 {
				t.Errorf("Skill section %s on %s names unavailable tools: %v", section, entry, missing)
			}
		}
	}
}
