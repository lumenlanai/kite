package relay

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
)

type retroCIFacts struct {
	Repo     string `json:"repo"`
	Scope    string `json:"scope"`
	Status   string `json:"status"`
	Runs     *int64 `json:"runs"`
	Failures *int64 `json:"failures"`
}

var retroGitHubRepo = regexp.MustCompile(`https://github\.com/([A-Za-z0-9-]+/[A-Za-z0-9._-]+)(?:/|$)`)

func (a *App) actionRetroCI(ctx context.Context, t AgentTask, lanes []ActionLane) ([]retroCIFacts, error) {
	refs, err := a.dossier.ListRefs(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	linked := map[string]bool{}
	add := func(ref string) {
		if match := retroGitHubRepo.FindStringSubmatch(ref); match != nil {
			linked[strings.TrimSuffix(match[1], ".git")] = true
		}
	}
	for _, r := range refs {
		add(r.Ref)
	}
	for _, l := range lanes {
		if l.Contract != nil {
			for _, d := range l.Contract.Deliverables {
				add(d.Value)
			}
		}
	}
	// Only the owner's configured release repositories may use the service's
	// read-only GitHub credential. An arbitrary tool-supplied URL cannot widen it.
	allowed, err := a.githubReadableRepos(ctx, t.Owner)
	if err != nil {
		return nil, err
	}
	repos := []string{}
	for repo := range linked {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	out := []retroCIFacts{}
	end := time.Now().UTC()
	if t.EndedAt != nil {
		end = *t.EndedAt
	}
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, repo := range repos {
		f := retroCIFacts{Repo: repo, Scope: "repository_action_time_window", Status: agenttext.T(agenttext.ZH, "retro.ci.not_connected", nil)}
		if allowed[repo] && a.readRepositoryRuns != nil {
			f.Status = agenttext.T(agenttext.ZH, "retro.ci.unreadable", nil)
			f.Runs, f.Failures = a.readRepositoryRuns(readCtx, repo, t.CreatedAt, end)
			if f.Runs != nil {
				f.Status = agenttext.T(agenttext.ZH, "retro.ci.reported", nil)
			}
		}
		out = append(out, f)
	}
	return out, nil
}
