package relay

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// Only a version at the beginning of the milestone name identifies a release.
var flickerMilestoneVersion = regexp.MustCompile(`^v\d+\.\d+(\.\d+)?`)

func flickerVersionOf(name string) string {
	return flickerMilestoneVersion.FindString(strings.TrimSpace(name))
}

type flickerLinkWriteKey struct{}
type flickerLinkKey struct{ project, milestone, deerlight string }

func newBindingPairs(before, after ActionBinding) bool {
	for _, p := range after.Projects {
		old, found := before.project(p.RobinProjectID)
		for _, id := range p.MilestoneIDs {
			if !found || !slices.Contains(old.MilestoneIDs, id) {
				return true
			}
		}
	}
	return false
}

// ensureFlickerLinks is best effort after the authoritative binding write.
// A stale binding is re-read before retrying; the remote open operation is idempotent.
func (a *App) ensureFlickerLinks(ctx context.Context, owner, taskID string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range projectLinkAttempts {
		task, err := a.loadCodenameTask(ctx, owner, taskID)
		if err != nil {
			return err
		}
		g, err := governanceOf(task)
		if err != nil {
			return err
		}
		pending := false
		for _, p := range g.Binding.Projects {
			for _, id := range p.MilestoneIDs {
				if !slices.ContainsFunc(p.FlickerLinks, func(link ActionFlickerLink) bool { return link.MilestoneID == id && link.State == "linked" }) {
					pending = true
					break
				}
			}
		}
		if !pending {
			return nil
		}
		source := a.projectsSource()
		projects, projectErr := source.AcceptanceProjects(ctx, owner, projectLinkPurpose)
		var robinProjects []ext.ExternalProject
		var robinProjectsErr error
		if slices.ContainsFunc(g.Binding.Projects, func(p ActionProjectBinding) bool { return p.DeerlightProjectID == "" }) {
			robinProjects, robinProjectsErr = source.Projects(ctx, owner, projectLinkPurpose)
		}
		updates := map[flickerLinkKey]ActionFlickerLink{}
		for _, p := range g.Binding.Projects {
			deerlightID := p.DeerlightProjectID
			if deerlightID == "" && robinProjectsErr == nil {
				for _, candidate := range robinProjects {
					if candidate.ID == p.RobinProjectID {
						deerlightID = candidate.LinkedProjectID
						break
					}
				}
			}
			for _, milestoneID := range p.MilestoneIDs {
				if slices.ContainsFunc(p.FlickerLinks, func(link ActionFlickerLink) bool { return link.MilestoneID == milestoneID && link.State == "linked" }) {
					continue
				}
				link := ActionFlickerLink{MilestoneID: milestoneID, State: "unavailable", CheckedAt: time.Now().UTC()}
				milestone, readErr := source.Milestone(ctx, owner, projectLinkPurpose, p.RobinProjectID, milestoneID)
				if readErr == nil {
					link.Version = flickerVersionOf(milestone.Name)
					if link.Version == "" {
						link.State = "version_unnamed"
					} else if errors.Is(projectErr, ext.ErrProjectNotConnected) {
						link.State = "not_connected"
					} else if projectErr == nil && (p.DeerlightProjectID != "" || robinProjectsErr == nil) {
						link.State = "project_missing"
						for _, candidate := range projects {
							if deerlightID == "" || candidate.LinkedProjectID != deerlightID {
								continue
							}
							link.FlickerProject = candidate.Code
							summary := ""
							if a.cfg != nil && a.cfg.WebAppBaseURL != "" {
								summary = strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/actions?task=" + url.QueryEscape(task.ID)
							}
							opened, openErr := source.OpenAcceptanceVersion(ctx, owner, projectLinkPurpose, candidate.Code, link.Version, summary)
							if openErr != nil || opened.MilestoneID == "" || opened.Version != link.Version {
								link.State = "unavailable"
							} else {
								link.State, link.FlickerMilestoneID = "linked", opened.MilestoneID
							}
							break
						}
					}
				}
				updates[flickerLinkKey{p.RobinProjectID, milestoneID, p.DeerlightProjectID}] = link
			}
		}
		if len(updates) == 0 {
			return nil
		}
		writeCtx := context.WithValue(ctx, flickerLinkWriteKey{}, true)
		_, _, err = a.changeActionGovernance(writeCtx, owner, dossierActor{Kind: dossierActorRelay, Confirmed: true}, taskID, task.DossierRev, func(_ AgentTask, current ActionGovernance) (ActionGovernance, error) {
			for i := range current.Binding.Projects {
				p := &current.Binding.Projects[i]
				for _, id := range p.MilestoneIDs {
					link, ok := updates[flickerLinkKey{p.RobinProjectID, id, p.DeerlightProjectID}]
					if !ok {
						continue
					}
					at := slices.IndexFunc(p.FlickerLinks, func(old ActionFlickerLink) bool { return old.MilestoneID == id })
					if at < 0 {
						p.FlickerLinks = append(p.FlickerLinks, link)
					} else if p.FlickerLinks[at].State != "linked" {
						p.FlickerLinks[at] = link
					}
				}
			}
			return current, nil
		})
		if errors.Is(err, errDossierConflict) {
			continue
		}
		return err
	}
	return errDossierConflict
}
