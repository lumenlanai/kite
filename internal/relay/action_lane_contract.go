package relay

import (
	"slices"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
)

// LaneContract is persisted with the roster. It records dispatch-time facts;
// readers never reconstruct them from terminal text or the latest brief.
type LaneContract struct {
	PreloadTools             []string          `json:"preloadTools,omitempty"`
	DependencyOverrideReason string            `json:"dependencyOverrideReason,omitempty"`
	Kind                     string            `json:"kind,omitempty"`
	Scenes                   []string          `json:"scenes,omitempty"`
	Tags                     []string          `json:"tags,omitempty"`
	BriefVersion             int               `json:"briefVersion,omitempty"`
	Covers                   []LaneCover       `json:"covers,omitempty"`
	DependsOn                []string          `json:"dependsOn,omitempty"`
	Planned                  *LaneCarrier      `json:"planned,omitempty"`
	Actual                   *LaneCarrier      `json:"actual,omitempty"`
	DispatchedAt             *time.Time        `json:"dispatchedAt,omitempty"`
	DispatchKey              string            `json:"dispatchKey,omitempty"`
	Deliverables             []LaneDeliverable `json:"deliverables,omitempty"`
	Reviews                  []LaneReview      `json:"reviews,omitempty"`
	// Git 是这一路登记的分支：只有协理路与非协理成员路可选填，
	// relay 按它轮询 GitHub 生成 lane.pushed / lane.ci；仓库须为公开仓，或已在该账号的发布档案里登记。
	Git *LaneGit `json:"git,omitempty"`
}

// LaneGit 是路登记的仓库与分支；repo 形如 owner/name，branch 是本批的批次分支。
type LaneGit struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
}

type LaneCover struct {
	EvidenceStage string `json:"evidenceStage,omitempty"`
	ProjectID     string `json:"projectId,omitempty"`
	Kind          string `json:"kind"`
	MilestoneID   string `json:"milestoneId,omitempty"`
	Code          string `json:"code,omitempty"`
	PlanItemID    string `json:"planItemId,omitempty"`
	LaneKey       string `json:"laneKey,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

type LaneCarrier struct {
	Tier  string `json:"tier,omitempty"`
	Agent string `json:"agent,omitempty"`
	Model string `json:"model,omitempty"`
	// Provider / ModelLabel 是写入时随键存下的快照；目录里查不到这个键时，显示用它兜底。
	Provider   string `json:"provider,omitempty"`
	ModelLabel string `json:"modelLabel,omitempty"`
	Effort     string `json:"effort,omitempty"`
	MachineID  string `json:"machineId,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Source     string `json:"source,omitempty"`
}

type LaneDeliverable struct {
	Type          string    `json:"type"`
	Value         string    `json:"value"`
	ReportVersion int       `json:"reportVersion"`
	SessionID     string    `json:"sessionId"`
	At            time.Time `json:"at"`
}

type LaneReview struct {
	SubmissionID string `json:"submissionId,omitempty"`
	Verdict      string `json:"verdict"`
	// Choice 是裁定选定的 optionId（verdict=ruled 时）。
	Choice    string    `json:"choice,omitempty"`
	ReportDoc string    `json:"reportDoc"`
	SessionID string    `json:"sessionId"`
	Agent     string    `json:"agent"`
	At        time.Time `json:"at"`
}

func cloneLane(l ActionLane) ActionLane {
	l.History = append([]string(nil), l.History...)
	if l.Contract != nil {
		c := *l.Contract
		c.Scenes = slices.Clone(c.Scenes)
		c.Tags = slices.Clone(c.Tags)
		c.PreloadTools = slices.Clone(c.PreloadTools)
		c.Covers = slices.Clone(c.Covers)
		c.DependsOn = slices.Clone(c.DependsOn)
		c.Deliverables = slices.Clone(c.Deliverables)
		c.Reviews = slices.Clone(c.Reviews)
		if c.Planned != nil {
			p := *c.Planned
			c.Planned = &p
		}
		if c.Git != nil {
			g := *c.Git
			c.Git = &g
		}
		if c.Actual != nil {
			p := *c.Actual
			c.Actual = &p
		}
		if c.DispatchedAt != nil {
			at := *c.DispatchedAt
			c.DispatchedAt = &at
		}
		l.Contract = &c
	}
	return l
}

// laneStartSnapshot is authored by the relay at preview time and travels through
// the existing approval journal. It freezes the brief version the user approved.
type laneStartSnapshot struct {
	BriefPath      string    `json:"briefPath"`
	BriefVersion   int       `json:"briefVersion"`
	DeclarationSHA string    `json:"declarationSHA"`
	TeamNorms      []ruleRef `json:"teamNorms,omitempty"`
}

func (v *laneStartSnapshot) sameBrief(other *laneStartSnapshot) bool {
	return v != nil && other != nil && v.BriefPath == other.BriefPath && v.BriefVersion == other.BriefVersion &&
		v.DeclarationSHA == other.DeclarationSHA && slices.Equal(v.TeamNorms, other.TeamNorms)
}

func laneDeclarationSHA(l ActionLane) string {
	c := l.Contract
	if c == nil {
		c = &LaneContract{}
	}
	declaration := []any{c.Kind, c.Tags, c.Covers, c.DependsOn, c.Planned, c.Git}
	if len(c.PreloadTools) > 0 {
		declaration = append(declaration, c.PreloadTools)
	}
	if len(c.Scenes) > 0 {
		declaration = append(declaration, c.Scenes)
	}
	if l.ReportDoc == "" {
		l.ReportDoc = "报告/" + l.LaneKey + "/报告.md"
	}
	return digest.JSON([]any{l.LaneKey, l.Title, l.BriefDoc, l.ReportDoc, declaration})
}
