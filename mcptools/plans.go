package sessiontools

const (
	ListProjectPlans = "kite_list_project_plans"
	ReadProjectPlan  = "kite_read_project_plan"
	SaveProjectPlan  = "kite_save_project_plan"
	GetObjectStorage = "kite_get_object_storage"
)

func PlanTools() []Tool {
	return []Tool{
		groupToolDefinition(ListProjectPlans, "List the most recent version of each project plan, optionally filtered by project.", ReadOnly(), `{"type":"object","properties":{"after":{"type":"string","maxLength":300},"limit":{"type":"integer","minimum":0,"maximum":50},"project":{"type":"string","maxLength":80}},"additionalProperties":false}`),
		groupToolDefinition(ReadProjectPlan, "Read one version of a project plan by character offset and limit.", ReadOnly(), `{"type":"object","properties":{"planId":{"type":"string","maxLength":40},"version":{"type":"integer","minimum":0},"offset":{"type":"integer","minimum":0},"limit":{"type":"integer","minimum":0,"maximum":100000}},"additionalProperties":false,"required":["planId"]}`),
		groupToolDefinition(SaveProjectPlan, "Save a project plan. Supply planId and expectedVersion when updating it.", Mutating(), `{"type":"object","properties":{"planId":{"type":"string","maxLength":40},"project":{"type":"string","maxLength":80},"title":{"type":"string","maxLength":120},"markdown":{"type":"string","maxLength":2097152},"expectedVersion":{"type":"integer","minimum":0},"idempotencyKey":{"type":"string","maxLength":160}},"additionalProperties":false,"required":["project","title","markdown"]}`),
		groupToolDefinition(GetObjectStorage, "Read object storage backend, health and total bytes used by group files and project plans.", ReadOnly(), `{"type":"object","properties":{},"additionalProperties":false}`),
	}
}
