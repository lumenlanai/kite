package ext

// ActionCriterionRef points to an acceptance criterion in a bound project.
type ActionCriterionRef struct {
	ProjectID   string `json:"projectId"`
	MilestoneID string `json:"milestoneId"`
	Code        string `json:"code"`
}

func (r ActionCriterionRef) ID() string {
	return "robin:" + r.ProjectID + ":" + r.MilestoneID + ":" + r.Code
}

// ActionGovernance is the action's persisted project binding and review policy.
type ActionGovernance struct {
	RepoLinkHints    []ActionRepoLinkHint `json:"repoLinkHints,omitempty"`
	CriterionRefs    []ActionCriterionRef `json:"criterionRefs"`
	Policy           ActionReviewPolicy   `json:"policy"`
	Mode             string               `json:"mode"`
	Binding          ActionBinding        `json:"binding"`
	UnlinkedProjects []string             `json:"unlinkedProjects,omitempty"`
}
