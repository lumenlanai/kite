package sessiontools

import (
	"maps"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
)

const (
	GetTeamBundle        = "kite_get_team_bundle"
	ListTeamPOVRequests  = "kite_list_team_pov_requests"
	UpdateTeamPOVRequest = "kite_update_team_pov_request"
)

var teamHiddenToolNames = loadTeamHiddenTools()

func loadTeamHiddenTools() map[string]struct{} {
	hidden := make(map[string]struct{})
	for _, group := range [][]Tool{ContainerTools(), StorageTools(), AgentKeyTools(), ReleaseTools()} {
		for _, tool := range group {
			hidden[tool.Name] = struct{}{}
		}
	}
	for _, name := range []string{
		ListTeamPOVRequests, UpdateTeamPOVRequest,
		"kite_list_account_deletion_failures", "kite_redeliver_account_deletion",
		"kite_request_secret", "kite_get_secret_request", "kite_cancel_secret_request", "kite_list_secret_requests",
		"kite_list_secrets", "kite_list_secret_deliveries", "kite_stop_secret_delivery",
		"kite_bind_action_project", "kite_unbind_action_project", "kite_list_action_projects", "kite_list_projects",
		"kite_get_project", "kite_add_action_criteria_refs", "kite_remove_action_criterion_ref",
		"kite_add_server", "kite_get_server", "kite_list_servers", "kite_remove_server", "kite_convert_server",
		"kite_preview_server_convert", "kite_rescue_server_host", "kite_run_server_command", "kite_set_server_access",
		"kite_list_creator_computers", "kite_get_release_status", GetTeamBundle,
		"kite_list_devices", "kite_pair_device", "kite_update_device", "kite_revoke_device", "kite_ping_device",
		"kite_set_device_volume", "kite_get_device_usage", "kite_list_app_connections", "kite_disconnect_app_connection",
		"kite_reconnect_app_connection", "kite_list_action_sync", "kite_retry_action_sync",
		"kite_start_machine_enrollment", "kite_get_machine_enrollment",
	} {
		hidden[name] = struct{}{}
	}
	return hidden
}

func TeamHiddenTools() map[string]struct{} {
	return maps.Clone(teamHiddenToolNames)
}

func IsTeamHiddenTool(name string) bool {
	_, hidden := teamHiddenToolNames[Canonical(name)]
	return hidden
}

var hiddenTeamSkillSections = []string{
	"containers", "cloud-servers", "storage", "request-secret", "deepseek-key", "team-edition-install",
	"release", "connections", "creator-own-computers", "machine-enroll",
}

func TeamSkillSections() []SkillSection {
	var sections []SkillSection
	for _, section := range KiteSkill().Sections {
		if slices.Contains(hiddenTeamSkillSections, section.ID) {
			continue
		}
		if section.TeamBody != "" {
			section.Body = section.TeamBody
		}
		section.TeamBody = ""
		section.Body = teamSurfaceDescription(section.Body)
		sections = append(sections, section)
	}
	return sections
}

func TeamToolDescription(name string) (string, bool) {
	switch name {
	case "kite_add_action_dependency":
		return agenttext.T(agenttext.ZH, "team.surface.dependency_add", nil), true
	case "kite_list_action_dependencies":
		return agenttext.T(agenttext.ZH, "team.surface.dependency_list", nil), true
	case "kite_get_action_resume_pack":
		return agenttext.T(agenttext.ZH, "team.surface.resume_pack", nil), true
	case "kite_get_action_digest":
		return agenttext.T(agenttext.ZH, "team.surface.digest", nil), true
	case "kite_update_action_dossier":
		return agenttext.T(agenttext.ZH, "team.surface.dossier_update", nil), true
	case TriageIntake:
		return agenttext.T(agenttext.ZH, "team.surface.triage_intake", nil), true
	case RetriageIntake:
		return agenttext.T(agenttext.ZH, "team.surface.intake", nil), true
	case Start:
		return agenttext.T(agenttext.ZH, "team.surface.start", nil), true
	}
	return "", false
}

func TeamSurfaceTool(tool Tool) Tool {
	if description, ok := TeamToolDescription(tool.Name); ok {
		tool.Description = description
	}
	if tool.Name == "kite_add_action_dependency" {
		schema := maps.Clone(tool.InputSchema)
		props := maps.Clone(schema["properties"].(map[string]any))
		dependency := maps.Clone(props["dependsOn"].(map[string]any))
		fields := maps.Clone(dependency["properties"].(map[string]any))
		fields["kind"] = map[string]any{"type": "string", "enum": []string{"action"}}
		delete(fields, "robinProjectId")
		delete(fields, "milestoneId")
		delete(fields, "criterionCode")
		dependency["properties"] = fields
		props["dependsOn"] = dependency
		schema["properties"] = props
		tool.InputSchema = schema
	}
	if tool.Name == GetSkill {
		schema := maps.Clone(tool.InputSchema)
		props := maps.Clone(schema["properties"].(map[string]any))
		sections := TeamSkillSections()
		names := make([]string, 0, len(sections)+10)
		for _, section := range sections {
			names = append(names, section.ID)
		}
		names = append(names, "team-licenses", "team-member-onboarding", "team-model-keys", "team-git-services", "team-audit",
			"team-notification-channels", "team-workspaces", "team-agent-access", "team-model-catalog", "team-devices")
		props["section"] = map[string]any{"type": "string", "enum": names}
		schema["properties"] = props
		tool.InputSchema = schema
	}
	tool.Description = teamSurfaceDescription(tool.Description)
	if tool.InputSchema != nil {
		tool.InputSchema = teamSurfaceSchema(tool.InputSchema).(map[string]any)
	}
	return tool
}

func teamSurfaceSchema(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			if description, ok := item.(string); key == "description" && ok {
				out[key] = teamSurfaceDescription(description)
			} else {
				out[key] = teamSurfaceSchema(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = teamSurfaceSchema(item)
		}
		return out
	default:
		return value
	}
}

func teamSurfaceDescription(description string) string {
	banned := strings.Fields(agenttext.T(agenttext.ZH, "team.surface.excluded_products", nil) + " " +
		agenttext.T(agenttext.EN, "team.surface.excluded_products", nil))
	banned = append(banned, strings.Split(agenttext.T(agenttext.ZH, "team.surface.neutral_products", nil), "|")...)
	banned = append(banned, strings.Split(agenttext.T(agenttext.EN, "team.surface.neutral_products", nil), "|")...)
	var kept []string
	start := 0
	for i, r := range description {
		if !strings.ContainsRune("。！？\n", r) {
			continue
		}
		end := i + len(string(r))
		if !teamSurfaceBanned(description[start:end], banned) {
			kept = append(kept, description[start:end])
		}
		start = end
	}
	if !teamSurfaceBanned(description[start:], banned) {
		kept = append(kept, description[start:])
	}
	result := strings.TrimSpace(strings.Join(kept, ""))
	if result == "" && description != "" {
		return "Use this tool within the permissions returned by the team deployment."
	}
	return result
}

func teamSurfaceBanned(text string, banned []string) bool {
	lower := strings.ToLower(text)
	for _, word := range banned {
		if strings.Contains(lower, word) {
			return true
		}
	}
	for name := range teamHiddenToolNames {
		if strings.Contains(lower, name) {
			return true
		}
	}
	return false
}
