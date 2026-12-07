package relay

import (
	"context"
	"encoding/json"

	"github.com/lumenlanai/kite/kit/jsonx"
)

// action_project_link_mcp.go —— list_action_projects：行动关联的项目与依据。
// 读的是和网页「项目」页签同一份治理里的绑定；手动关联 / 取消关联仍走 bind_action_project / unbind_action_project。

// projectLinkView 是关联项目的对外形状：basis 恒有值，旧数据（没有依据）按手动关联说。
type projectLinkView struct {
	RobinProjectID     string             `json:"robinProjectId"`
	MilestoneIDs       []string           `json:"milestoneIds"`
	DeerlightProjectID string             `json:"deerlightProjectId,omitempty"`
	FlickerProject     string             `json:"flickerProject,omitempty"`
	Basis              ActionProjectBasis `json:"basis"`
}

func projectLinkViews(b ActionBinding) []projectLinkView {
	out := make([]projectLinkView, 0, len(b.Projects))
	for _, p := range b.Projects {
		v := projectLinkView{RobinProjectID: p.RobinProjectID, MilestoneIDs: p.MilestoneIDs, DeerlightProjectID: p.DeerlightProjectID, FlickerProject: p.FlickerProject, Basis: ActionProjectBasis{Kind: projectBasisManual}}
		if p.Basis != nil {
			v.Basis = *p.Basis
		}
		out = append(out, v)
	}
	return out
}

func (a *App) agentListActionProjects(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p dossierTarget
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p)
	if err != nil {
		return nil, err
	}
	g, err := governanceOf(t)
	if err != nil {
		return nil, err
	}
	unlinked := g.UnlinkedProjects
	if unlinked == nil {
		unlinked = []string{}
	}
	return map[string]any{"actionId": t.ID, "dossierRevision": t.DossierRev, "projects": projectLinkViews(g.Binding), "unlinkedProjects": unlinked}, nil
}
