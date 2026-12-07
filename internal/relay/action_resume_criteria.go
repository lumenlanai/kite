package relay

import (
	"fmt"

	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 文字里「达成条件」一节的收紧档位：标题字数、备注字数（0 = 不带备注）。条目本身一条不少，
// 编号、版本、状态、进度在每一档都在，改状态要用的 expectedVersion 因此永远读得到。
// title = 0 表示这一行不写标题（最小档：只写编号、版本、状态、进度）。
var resumeCriteriaTiers = [...]struct{ title, note int }{
	{title: criterionTitleMaxRunes, note: criterionNoteMaxRunes},
	{title: 60, note: 40},
	{title: 24, note: 0},
	{title: 0, note: 0},
}

const resumeCriteriaTightTier, resumeCriteriaMinimalTier = 2, 3

func resumeCriteriaSection(p actionResumePack, o sessiontools.TextOverlay) *packSection {
	at := func(i int) *packSection {
		return resumeCriteriaSectionAt(p, resumeCriteriaTiers[i].title, resumeCriteriaTiers[i].note, o)
	}
	switch {
	case p.textLevel >= 2:
		return at(resumeCriteriaMinimalTier)
	case p.textLevel == 1:
		return at(resumeCriteriaTightTier)
	}
	for i := 0; i < resumeCriteriaTightTier; i++ {
		if sec := at(i); sec.size() <= resumePackCriteriaBytes {
			return sec
		}
	}
	return at(resumeCriteriaTightTier)
}

// criterionLabel 把标题压成一行并截短；titleRunes 为 0 时不写标题。
func criterionLabel(s string, titleRunes int) string {
	if titleRunes <= 0 {
		return ""
	}
	return " " + textx.TruncRunes(oneLine(s), titleRunes)
}

func resumeCriteriaSectionAt(p actionResumePack, titleRunes, noteRunes int, o sessiontools.TextOverlay) *packSection {
	crit := &packSection{lines: []string{"\n## 达成条件（状态与进度由你更新：update_action_criteria_status，带 expectedVersion；条件本身的改动请用 propose_action_criteria_change 申请，用户确认后才生效）\n"}, keep: true}
	if len(p.BindingView.Governance.CriterionRefs) > 0 {
		crit.lines = append(crit.lines, "\n### "+o.Unit("eco.rt.resume.criteria_refs", nil)+"\n")
		if p.BindingView.CriteriaStatus == "unavailable" {
			crit.lines = append(crit.lines, "- 判据暂不可读："+oneLine(p.BindingView.CriteriaMessage)+"；当前条件进度未知，不视为已达成。\n")
		} else {
			for _, c := range p.BindingView.Criteria {
				state := "未达成"
				if c.Status == "missing" {
					state = "引用失效（" + oneLine(c.ErrorCode) + "）"
				} else if c.Met {
					state = "已达成"
				} else if criterionHandedOff(c.Handoff) {
					state = "已转交"
				}
				ref := fmt.Sprintf("%s/%s/%s", oneLine(c.ProjectID), oneLine(c.MilestoneID), oneLine(c.Code))
				if p.textLevel >= 2 { // 最小档：写别名（对照见 JSON 的 milestoneAliases），不重复写长坐标
					if alias, ok := aliasLookup(p.MilestoneAliases)[[2]string{c.ProjectID, c.MilestoneID}]; ok {
						ref = alias + "/" + oneLine(c.Code)
					}
				}
				crit.lines = append(crit.lines, fmt.Sprintf("- [%s]%s · %s\n", ref, criterionLabel(c.Text, titleRunes), state))
			}
		}
	}
	if len(p.Criteria) == 0 && len(p.BindingView.Criteria) == 0 && p.BindingView.CriteriaStatus != "unavailable" {
		crit.lines = append(crit.lines, "- （还没有达成条件）\n")
	}
	for _, c := range p.Criteria {
		line := fmt.Sprintf("- [%s v%d]%s · %s", oneLine(c.ID), c.Version, criterionLabel(c.Title, titleRunes), stateLabel(c.State))
		if c.Progress != nil {
			line += fmt.Sprintf(" %d%%", *c.Progress)
		}
		if c.Handoff != nil {
			line += " · 转交 " + oneLine(c.Handoff.ProjectID+"/"+c.Handoff.MilestoneID+c.Handoff.ActionID) + "（" + textx.TruncRunes(oneLine(c.Handoff.Reason), resumeCriterionReasonRunes) + "）"
		}
		if note := oneLine(c.Note); note != "" && noteRunes > 0 {
			line += " · " + textx.TruncRunes(note, noteRunes)
		}
		if c.UpdatedByKind == dossierActorUser {
			line += "（用户改过）"
		}
		crit.lines = append(crit.lines, line+"\n")
	}
	for _, pr := range p.PendingProposals {
		crit.lines = append(crit.lines, fmt.Sprintf("- 在等用户确认的申请 %s（%d 处改动）：%s\n", pr.ID, pr.Changes, textx.TruncRunes(oneLine(pr.Reason), 80)))
	}
	return crit
}
