package relay

import (
	"context"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
)

type actionProjectFixture struct {
	ext.DisconnectedProjects
	projects   []ext.ExternalProject
	milestones map[string][]ext.ProjectMilestone
}

func (f actionProjectFixture) Projects(context.Context, string, string) ([]ext.ExternalProject, error) {
	return f.projects, nil
}

func (f actionProjectFixture) MilestoneSummaries(_ context.Context, _, _, project string) ([]ext.ProjectMilestone, error) {
	return f.milestones[project], nil
}

func (f actionProjectFixture) Milestone(_ context.Context, _, _, project, id string) (ext.ProjectMilestone, error) {
	for _, m := range f.milestones[project] {
		if m.ID == id {
			return m, nil
		}
	}
	return ext.ProjectMilestone{}, ext.ErrProjectNotConnected
}

func TestLaneWorkspaceLinkSkipsAmbiguousRepo(t *testing.T) {
	{
		for _, tc := range []struct{ name, want string }{
			{"v0.27.2 云鸢", "v0.27.2"}, {"v0.27 验收", "v0.27"}, {"  v3.4.5  ", "v3.4.5"},
			{"修复 v0.27.2", ""}, {"v0", ""}, {"", ""},
		} {
			if got := flickerVersionOf(tc.name); got != tc.want {
				t.Fatalf("version of %q = %q, want %q", tc.name, got, tc.want)
			}
		}
		checked := time.Now().UTC()
		before := ActionGovernance{Binding: ActionBinding{Projects: []ActionProjectBinding{{RobinProjectID: "p", MilestoneIDs: []string{"old", "keep"}, FlickerLinks: []ActionFlickerLink{{MilestoneID: "old", State: "linked"}, {MilestoneID: "keep", State: "linked", Version: "v1.2.3", CheckedAt: checked}}}}}}
		in := ActionBinding{Projects: []ActionProjectBinding{{RobinProjectID: "p", MilestoneIDs: []string{"keep", "new"}, FlickerLinks: []ActionFlickerLink{{MilestoneID: "new", State: "linked"}}}}}
		got, _ := normalizeBindingBasis(before, in)
		links := got.Projects[0].FlickerLinks
		if len(links) != 1 || links[0].MilestoneID != "keep" || links[0].Version != "v1.2.3" || !links[0].CheckedAt.Equal(checked) {
			t.Fatalf("binding links after change: %+v", links)
		}
	}

	for _, tc := range []struct {
		name                string
		count               int
		covered, bound      bool
		wantLinks, wantHint int
	}{
		{"covered", 2, true, false, 1, 0}, {"already bound", 2, false, true, 0, 0}, {"ambiguous", 2, false, false, 0, 1}, {"single", 1, false, false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			a := newTestApp()
			taskID := seedCodenameTask(t, a, "仓库关联")
			projects := []ext.ExternalProject{{ID: "p1", Name: "知更", Repo: "example/planner"}}
			if tc.count > 1 {
				projects = append(projects, ext.ExternalProject{ID: "p2", Name: "M0.6.3 验收专用（勿用于真实推进）", Repo: "example/planner"})
			}
			a.projectDocuments = actionProjectFixture{projects: projects, milestones: map[string][]ext.ProjectMilestone{
				"p1": {{ProjectID: "p1", ID: "m3", Name: "v0.22.0", Status: "active", Seq: 30}},
			}}
			repo := newMemCodeProjectRepo()
			a.codeProjects = repo
			project, err := repo.UpsertByFingerprint(ctx, "userA", "github.com/example/planner", "robin")
			if err != nil {
				t.Fatal(err)
			}
			if err = repo.RememberWorkspace(ctx, CodeProjectWorkspace{Owner: "userA", ProjectID: project.ID, MachineID: "m1", Path: "/work/robin"}); err != nil {
				t.Fatal(err)
			}
			task, err := a.loadCodenameTask(ctx, "userA", taskID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.bound {
				_, _, err = a.changeActionGovernance(ctx, "userA", dossierActor{Kind: dossierActorRelay}, taskID, task.DossierRev, func(_ AgentTask, g ActionGovernance) (ActionGovernance, error) {
					g.Binding.Projects = append(g.Binding.Projects, ActionProjectBinding{RobinProjectID: "p1", MilestoneIDs: []string{"m3"}})
					return g, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			contract := &LaneContract{}
			if tc.covered {
				contract.Covers = []LaneCover{{Kind: "robin_criterion", ProjectID: "p1", MilestoneID: "m3", Code: "C1"}}
			}
			if _, err = a.dossier.UpsertLane(ctx, ActionLane{Owner: "userA", TaskID: taskID, LaneKey: "ZX", Status: laneStatusQueued, Contract: contract, UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			task, err = a.loadCodenameTask(ctx, "userA", taskID)
			if err != nil {
				t.Fatal(err)
			}
			result := map[string]any{}
			a.noteLaneProjectLinks(ctx, task, sessionToolArgs{Lane: "ZX", MachineID: "m1", Workspace: "/work/robin"}, result)
			if e := result["projectLinkError"]; e != nil {
				t.Fatalf("link error %v", e)
			}
			ids, _ := result["projectLinks"].([]string)
			if len(ids) != tc.wantLinks {
				t.Fatalf("links %v", result)
			}
			task, err = a.loadCodenameTask(ctx, "userA", taskID)
			if err != nil {
				t.Fatal(err)
			}
			g, err := governanceOf(task)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantHint == 0 && result["projectLinkSkipped"] != nil {
				t.Fatalf("unexpected skip receipt %v", result)
			}
			if len(g.RepoLinkHints) != tc.wantHint {
				t.Fatalf("hints %+v result %v", g.RepoLinkHints, result)
			}
			if tc.wantHint == 1 {
				h := g.RepoLinkHints[0]
				if h.Repo != "example/planner" || len(h.Candidates) != 2 || result["projectLinkSkipped"] == nil {
					t.Fatalf("hint %+v result %v", h, result)
				}
			}
			if tc.wantLinks == 1 {
				if len(g.Binding.Projects) != 1 || g.Binding.Projects[0].RobinProjectID != "p1" {
					t.Fatalf("binding %+v", g.Binding)
				}
				kind := projectBasisWorkspace
				if tc.covered {
					kind = projectBasisMilestone
				}
				if g.Binding.Projects[0].Basis.Kind != kind {
					t.Fatalf("basis %+v", g.Binding.Projects[0].Basis)
				}
			}
		})
	}
}
