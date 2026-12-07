package relay

import (
	"encoding/json"
	"slices"
	"strings"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

func dossierArgError(tool string, problems ...argcheck.Problem) error {
	for _, candidate := range sessiontools.DossierTools() {
		if sessiontools.Canonical(candidate.Name) == sessiontools.Canonical(tool) {
			return argcheck.NewError(candidate.Arguments(), problems...)
		}
	}
	return errInvalidArguments
}

func includeRequested(include []string, key string) bool {
	for _, value := range include {
		if value == key {
			return true
		}
	}
	return false
}

func criterionRefsDelta(before, after []ActionCriterionRef) (added, removed []ActionCriterionRef) {
	added, removed = []ActionCriterionRef{}, []ActionCriterionRef{}
	inBefore, inAfter := map[ActionCriterionRef]bool{}, map[ActionCriterionRef]bool{}
	for _, ref := range before {
		inBefore[ref] = true
	}
	for _, ref := range after {
		inAfter[ref] = true
	}
	for _, ref := range after {
		if !inBefore[ref] {
			added = append(added, ref)
		}
	}
	for _, ref := range before {
		if !inAfter[ref] {
			removed = append(removed, ref)
		}
	}
	return added, removed
}

type criterionRefGroup struct {
	ProjectID   string   `json:"projectId"`
	MilestoneID string   `json:"milestoneId"`
	Codes       []string `json:"codes"`
}

func groupCriterionRefs(refs []ActionCriterionRef) []criterionRefGroup {
	groups := []criterionRefGroup{}
	at := map[[2]string]int{}
	for _, ref := range refs {
		key := [2]string{ref.ProjectID, ref.MilestoneID}
		index, ok := at[key]
		if !ok {
			groups = append(groups, criterionRefGroup{ProjectID: ref.ProjectID, MilestoneID: ref.MilestoneID, Codes: []string{}})
			index = len(groups) - 1
			at[key] = index
		}
		groups[index].Codes = append(groups[index].Codes, ref.Code)
	}
	return groups
}

func criterionRefsReceipt(taskID string, revision uint64, before, after []ActionCriterionRef, objects []dossierObjectRevision) map[string]any {
	added, removed := criterionRefsDelta(before, after)
	return map[string]any{
		"actionId":          taskID,
		"dossierRevision":   revision,
		"changed":           map[string]any{"added": groupCriterionRefs(added), "removed": groupCriterionRefs(removed)},
		"criterionRefCount": len(after),
		"objects":           objects,
	}
}

type bindingProjectDelta struct {
	ProjectID         string   `json:"projectId"`
	MilestoneIDs      []string `json:"milestoneIds,omitempty"`
	AddedMilestones   []string `json:"addedMilestones,omitempty"`
	RemovedMilestones []string `json:"removedMilestones,omitempty"`
}

func bindingDelta(before, after ActionBinding) map[string]any {
	added := []ActionProjectBinding{}
	removed := []ActionProjectBinding{}
	changed := []bindingProjectDelta{}
	for _, next := range after.Projects {
		prev, ok := before.project(next.RobinProjectID)
		if !ok {
			added = append(added, next)
			continue
		}
		delta := bindingProjectDelta{ProjectID: next.RobinProjectID}
		for _, id := range next.MilestoneIDs {
			if !slices.Contains(prev.MilestoneIDs, id) {
				delta.AddedMilestones = append(delta.AddedMilestones, id)
			}
		}
		for _, id := range prev.MilestoneIDs {
			if !slices.Contains(next.MilestoneIDs, id) {
				delta.RemovedMilestones = append(delta.RemovedMilestones, id)
			}
		}
		if len(delta.AddedMilestones) > 0 || len(delta.RemovedMilestones) > 0 {
			changed = append(changed, delta)
		}
	}
	for _, prev := range before.Projects {
		if _, ok := after.project(prev.RobinProjectID); !ok {
			removed = append(removed, prev)
		}
	}
	return map[string]any{"addedProjects": added, "removedProjects": removed, "changedProjects": changed}
}

func bindingReceipt(taskID string, revision uint64, before, after ActionBinding, refs []ActionCriterionRef, objects []dossierObjectRevision) map[string]any {
	return map[string]any{
		"actionId":          taskID,
		"dossierRevision":   revision,
		"changed":           bindingDelta(before, after),
		"projectCount":      len(after.Projects),
		"criterionRefCount": len(refs),
		"objects":           objects,
	}
}

type criterionRefMissingError struct {
	lead             string
	ActionID         string
	ExpectedRevision uint64
	Missing          []ActionCriterionRef
	Remaining        []ActionCriterionRef
}

func (e criterionRefMissingError) Error() string { return "criterion_ref_missing" }

func (e criterionRefMissingError) detail() map[string]any {
	return map[string]any{
		"error":             e.Error(),
		"actionId":          e.ActionID,
		"dossierRevision":   e.ExpectedRevision,
		"missingRefs":       e.Missing,
		"criterionRefCount": len(e.Remaining),
		"example":           e.cleanupExample(),
	}
}

func (e criterionRefMissingError) cleanupExample() map[string]any {
	refs := e.Remaining
	if refs == nil {
		refs = []ActionCriterionRef{}
	}
	return map[string]any{
		"actionId":         e.ActionID,
		"expectedRevision": e.ExpectedRevision,
		"ops": []any{map[string]any{
			"op":            "set_criteria_refs",
			"criterionRefs": refs,
		}},
	}
}

func (e criterionRefMissingError) hint() string {
	var b strings.Builder
	b.WriteString(e.lead)
	for i, ref := range e.Missing {
		if i > 0 {
			b.WriteString("；")
		}
		b.WriteString("项目 ")
		b.WriteString(ref.ProjectID)
		b.WriteString(" / 里程碑 ")
		b.WriteString(ref.MilestoneID)
		b.WriteString(" / 判据 ")
		b.WriteString(ref.Code)
	}
	example, _ := json.Marshal(e.cleanupExample())
	b.WriteString("。用 update_action_dossier 的 set_criteria_refs 一次清理（criterionRefs 只列仍有效的引用，全部清空就传空数组），最小示例：")
	b.Write(example)
	return b.String()
}
