package relay

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// Old flat inputs are accepted at the write boundary only. Stored and projected
// carriers have a single home in the contract; old SQL columns are not read.
func mergeOldCarrier(planned *LaneCarrier, agent, model, effort string) (*LaneCarrier, error) {
	if agent == "" && model == "" && effort == "" {
		return planned, nil
	}
	p := LaneCarrier{}
	if planned != nil {
		p = *planned
	}
	for _, field := range []struct {
		dst *string
		old string
	}{{&p.Agent, agent}, {&p.Model, model}, {&p.Effort, effort}} {
		if field.old != "" {
			if *field.dst != "" && *field.dst != field.old {
				return nil, errors.New("lane_carrier_conflict")
			}
			*field.dst = field.old
		}
	}
	return &p, nil
}

func normalizeLaneInputCarrier(l *dossierLaneIn) error {
	if l.Agent == "" && l.Model == "" && l.Effort == "" {
		return nil
	}
	if l.Contract == nil {
		l.Contract = &LaneContract{}
	}
	planned, err := mergeOldCarrier(l.Contract.Planned, l.Agent, l.Model, l.Effort)
	if err != nil {
		return err
	}
	l.Contract.Planned = planned
	l.Agent, l.Model, l.Effort = "", "", ""
	return nil
}

func normalizeLaneWriteCarrier(l ActionLane) (ActionLane, error) {
	l = cloneLane(l)
	if l.Agent == "" && l.Model == "" && l.Effort == "" {
		return l, nil
	}
	if l.Contract == nil {
		l.Contract = &LaneContract{}
	}
	planned, err := mergeOldCarrier(l.Contract.Planned, l.Agent, l.Model, l.Effort)
	if err != nil {
		return l, err
	}
	l.Contract.Planned = planned
	l.Agent, l.Model, l.Effort = "", "", ""
	return l, nil
}

func (a *App) normalizeDossierLane(t AgentTask, actor dossierActor, l *dossierLaneIn, now time.Time) (ActionLane, error) {
	if l != nil {
		if l.DeclaredStatus != "" {
			if l.Status != "" && l.Status != l.DeclaredStatus {
				return ActionLane{}, errInvalidArguments
			}
			l.Status = l.DeclaredStatus
		}
		if l.Brief != nil {
			if l.BriefDoc != "" && l.BriefDoc != l.Brief.Path {
				return ActionLane{}, errors.New("lane_brief_conflict")
			}
			l.BriefDoc = l.Brief.Path
		}
		if l.PreloadTools != nil || l.Kind != "" || l.Scenes != nil || l.Tags != nil || l.Covers != nil || l.DependsOn != nil || l.Carrier != nil || l.Git != nil {
			l.Contract = &LaneContract{PreloadTools: l.PreloadTools, Kind: l.Kind, Scenes: l.Scenes, Tags: l.Tags, Covers: l.Covers, DependsOn: l.DependsOn, Git: l.Git}
			if l.Carrier != nil {
				l.Contract.Planned = l.Carrier.Planned
			}
		}
		if err := normalizeLaneInputCarrier(l); err != nil {
			return ActionLane{}, err
		}
	}

	// 路编号与派发入口（validLaneKey）同口径：不含控制字符（换行会让它在续接文字里冒充章节）。
	if l == nil || strings.TrimSpace(l.LaneKey) == "" || len(l.LaneKey) > 64 || strings.ContainsFunc(strings.TrimSpace(l.LaneKey), unicode.IsControl) || (l.Status != "" && !validLaneStatus(l.Status)) ||
		len(l.BriefDoc) > actionDocPathMaxBytes || len(l.ReportDoc) > actionDocPathMaxBytes {
		return ActionLane{}, errors.New("invalid_arguments")
	}
	if err := scanDossierText(l.LaneKey, l.Title, l.Agent, l.Model, l.Effort, l.BriefDoc, l.ReportDoc); err != nil {
		return ActionLane{}, err
	}

	if l.Contract != nil {
		c := l.Contract
		if c.Kind != "" {
			kind, known := sessiontools.NormalizeLaneKind(c.Kind)
			if !known {
				old, found, err := a.dossier.GetLane(context.Background(), t.Owner, t.ID, strings.TrimSpace(l.LaneKey))
				if err != nil {
					return ActionLane{}, err
				}
				if !found || old.Contract == nil || old.Contract.Kind != c.Kind {
					return ActionLane{}, hintedError{code: "lane_kind_invalid", hint: agenttext.T(a.agentLocaleOf(t.MainSessionID), "lane.kind_invalid", nil)}
				}
			} else {
				c.Kind = kind
			}
		}
		if len(c.Scenes) > 3 {
			return ActionLane{}, errors.New("lane_scene_invalid")
		}
		for _, scene := range c.Scenes {
			switch scene {
			case "member", "design", "ui_copy", "merge_ci", "release":
			default:
				return ActionLane{}, errors.New("lane_scene_invalid")
			}
		}
		for _, cover := range c.Covers {
			if cover.EvidenceStage != "" && ((cover.Kind != "robin_plan_item" && cover.Kind != "robin_criterion") || cover.Code == "" || (cover.EvidenceStage != "merge" && cover.EvidenceStage != "production")) {
				return ActionLane{}, errInvalidArguments
			}
			if cover.Kind == "robin_plan_item" && cover.Code != "" && !regexp.MustCompile(`(?i)^AC-[1-9][0-9]*$`).MatchString(cover.Code) {
				return ActionLane{}, errInvalidArguments
			}
		}

		if c.Planned != nil && c.Planned.Source != "" {
			return ActionLane{}, errInvalidArguments
		}
		if c.DependencyOverrideReason != "" || c.Actual != nil || c.DispatchedAt != nil || c.DispatchKey != "" || c.BriefVersion != 0 || len(c.Deliverables) > 0 || len(c.Reviews) > 0 || len(c.Covers) > 50 || len(c.DependsOn) > 100 || len(c.Tags) > 20 {
			return ActionLane{}, errInvalidArguments
		}
		if err := a.authorizeDossierWrite(t, actor, ""); err != nil {
			return ActionLane{}, err
		}
		if c.Git != nil {
			// 登记分支会引出对 GitHub 的持续只读轮询，只让此刻的主持决定（与改 role / coordinator 同一权限口径）。
			if actor.Kind == dossierActorSession {
				s, ok := a.sessions.Get(actor.ID)
				if !ok || taskRoleOf(t, s) != taskRoleMain {
					return ActionLane{}, errActionNotWritable
				}
			}
			if err := a.validateLaneGit(t.Owner, *c.Git); err != nil {
				return ActionLane{}, err
			}
		}
		data, err := json.Marshal(c)
		if err != nil {
			return ActionLane{}, err
		}
		if err = scanDossierText(string(data)); err != nil {
			return ActionLane{}, err
		}

	}
	if l.Coordinator != nil {
		if err := a.hnCoordinatorRunning(t, *l.Coordinator); err != nil {
			return ActionLane{}, err
		}
	}
	return ActionLane{RoleUpdate: l.Role, CoordinatorUpdate: l.Coordinator, SyncActor: &actor, TaskID: t.ID, Owner: t.Owner, LaneKey: strings.TrimSpace(l.LaneKey), Title: textx.TruncRunes(l.Title, 100), DeclarationOnly: true, Contract: l.Contract, BriefDoc: l.BriefDoc, ReportDoc: l.ReportDoc, Status: l.Status, SortOrder: l.SortOrder, UpdatedAt: now}, nil
}

// validLaneBranch 是 git check-ref-format 的核心约束（不追求覆盖全部边角，够挡住会把请求拼坏的值）。
func validLaneBranch(branch string) bool {
	if branch == "" || len(branch) > 200 || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") || strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.Contains(branch, "//") {
		return false
	}
	for _, r := range branch {
		if r <= ' ' || strings.ContainsRune("~^:?*[\\", r) || r == 0x7f {
			return false
		}
	}
	return true
}

// validateLaneGit 只认 owner 发布档案里登记过的仓库，分支必须是合法 ref 名。
// 读不到发布档案时按「没登记」拒绝（不猜测），与 githubReadableRepos 同一口径。
func (a *App) validateLaneGit(owner string, git LaneGit) error {
	if git.Repo == "" && git.Branch == "" {
		return nil
	} // explicit git:{} withdrawal
	if git.Repo == "" || !ext.ValidGitRepository(git.Repo) {
		return errors.New("lane_repo_unreadable")
	}
	if !validLaneBranch(git.Branch) {
		return errInvalidArguments
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	allowed, err := a.githubReadableRepos(ctx, owner)
	if err != nil || !allowed[git.Repo] {
		return errors.New("lane_repo_unreadable")
	}
	return nil
}
