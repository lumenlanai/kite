package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/relaytest"
)

func TestBatchBoardMatchesRecordedGitHub(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile("testdata/lane-git-board-recorded/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var independent struct {
		Number                         int
		State, HeadRefName, HeadRefOID string
		StatusCheckRollup              []struct{ Name, Conclusion, DetailsURL string }
	}
	if err := json.Unmarshal(read("gh-pr"), &independent); err != nil {
		t.Fatal(err)
	}
	var runs []struct{ Conclusion, HeadSHA string }
	if err := json.Unmarshal(read("gh-runs"), &runs); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].HeadSHA != independent.HeadRefOID {
		t.Fatal("independent samples disagree on head")
	}
	var commit laneGitCommitPayload
	if err := json.Unmarshal(read("api-commit"), &commit); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/git/ref/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": independent.HeadRefOID}})
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			_, _ = w.Write(read("api-runs"))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/73284150560/jobs"):
			_, _ = w.Write(read("api-jobs"))
		case strings.HasSuffix(r.URL.Path, "/commits/"+independent.HeadRefOID):
			_, _ = w.Write(read("api-commit"))
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			_, _ = w.Write(read("api-pr"))
		case strings.Contains(r.URL.Path, "/compare/"):
			_, _ = w.Write(read("api-compare"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	a := newTestApp()
	id := seedCodenameTask(t, a, "独立看板样本")
	coord := ActionLane{Owner: "userA", TaskID: id, LaneKey: "CO", RoleUpdate: ptrStr("coordinator"), SessionID: "sLead", Status: laneStatusRunning, UpdatedAt: time.Now()}
	if _, err := a.dossier.UpsertLane(ctx, coord); err != nil {
		t.Fatal(err)
	}
	if err := a.laneGit.Upsert(ctx, laneGitRow{Owner: "userA", TaskID: id, LaneKey: "CO", Repo: "lumenlanai/kite", Branch: "captured-batch", HeadSHA: independent.HeadRefOID}); err != nil {
		t.Fatal(err)
	}
	lane, _, err := a.dossier.GetLane(ctx, "userA", id, "J")
	if err != nil {
		t.Fatal(err)
	}
	lane.Coordinator = "CO"
	lane.CoordinatorUpdate = ptrStr("CO")
	lane.Contract = &LaneContract{Git: &LaneGit{Repo: "lumenlanai/kite", Branch: independent.HeadRefName}}
	if _, err := a.dossier.UpsertLane(ctx, lane); err != nil {
		t.Fatal(err)
	}
	if err := a.laneGit.Upsert(ctx, laneGitRow{Owner: "userA", TaskID: id, LaneKey: "J", Repo: "lumenlanai/kite", Branch: independent.HeadRefName}); err != nil {
		t.Fatal(err)
	}
	row, _, _ := a.laneGit.Get(ctx, id, "J")
	task, _ := a.taskOf(id)
	row, _, err = a.pollLaneGitRow(ctx, newLaneGitHTTPClient(server.URL), task, lane, row, laneGitPollMaxHTTP)
	if err != nil {
		t.Fatal(err)
	}
	// A pending probe must still read CI for an older head, without falsifying its timestamp.
	row.CIState = laneGitCIStatePending
	row, _, err = a.pollLaneGitRow(ctx, newLaneGitHTTPClient(server.URL), task, lane, row, laneGitPollMaxHTTP)
	if err != nil {
		t.Fatal(err)
	}
	board, err := a.batchBoard(ctx, task, "sLead", "CO", false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range board.Lanes {
		if v.LaneKey != "J" {
			continue
		}
		found = true
		if v.Head != independent.HeadRefOID || v.PR == nil || v.PR.Number != independent.Number || v.PR.State != strings.ToLower(independent.State) || v.CI == nil || v.CI.State != runs[0].Conclusion || v.CI.Head != runs[0].HeadSHA || v.InBatch != "yes" || v.RevertCheck != strings.Contains(commit.Commit.Message, "Kite-Revert-Check:") {
			t.Fatalf("board disagrees with independent GitHub: %+v", v)
		}
		if len(v.CI.Checks) != len(independent.StatusCheckRollup) {
			t.Fatalf("check count %d != %d", len(v.CI.Checks), len(independent.StatusCheckRollup))
		}
		for _, expected := range independent.StatusCheckRollup {
			matched := false
			for _, check := range v.CI.Checks {
				if check.Name == expected.Name && check.URL == expected.DetailsURL && check.Conclusion == strings.ToLower(expected.Conclusion) {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("independent check missing: %+v", expected)
			}
		}
	}
	if !found {
		t.Fatal("member lane missing")
	}
}

func TestLaneGitActionsRunsNotModifiedAfterConclusion(t *testing.T) {
	ctx := t.Context()
	a := newTestApp()
	id := seedCodenameTask(t, a, "终态检查")
	lane := seedLaneGitCoordinator(t, a, id, "lumenlanai/kite", "main")
	sha, runs, jobs := relaytest.ReleaseRecording(t)
	const etag = `"rc-actions"`
	var runsRequests, conditionalRequests, jobRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/lumenlanai/kite/git/ref/heads/main":
			_, _ = fmt.Fprintf(w, `{"object":{"sha":%q}}`, sha)
		case "/repos/lumenlanai/kite/commits/" + sha:
			_, _ = fmt.Fprintf(w, `{"commit":{"committer":{"date":%q}}}`, time.Now().UTC().Format(time.RFC3339))
		case "/repos/lumenlanai/kite/pulls":
			_, _ = fmt.Fprint(w, `[{"number":1,"state":"closed"}]`)
		case "/repos/lumenlanai/kite/actions/runs":
			runsRequests.Add(1)
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				conditionalRequests.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = w.Write(runs)
		default:
			if data, ok := jobs[strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/lumenlanai/kite/actions/runs/"), "/jobs")]; ok {
				jobRequests.Add(1)
				_, _ = w.Write(data)
				return
			}
			t.Errorf("unexpected GitHub request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(server.URL)
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	before, _, err := a.laneGit.Get(ctx, id, lane.LaneKey)
	if err != nil || before.CIState != laneGitCIStateFailure || before.ETagCI != etag || len(before.Checks) != 37 || jobRequests.Load() != int32(len(jobs)) {
		t.Fatalf("want recorded terminal checks and runs ETag, got state=%s ETag=%q checks=%d requests=%d err=%v", before.CIState, before.ETagCI, len(before.Checks), jobRequests.Load(), err)
	}
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	after, _, err := a.laneGit.Get(ctx, id, lane.LaneKey)
	if err != nil || runsRequests.Load() != 2 || conditionalRequests.Load() != 1 || jobRequests.Load() != int32(len(jobs)) || after.CIState != before.CIState || string(after.CIJSON) != string(before.CIJSON) || after.LastError != "" {
		t.Fatalf("terminal runs 304 must preserve CI without reading jobs: runs=%d conditional=%d jobs=%d state=%s lastError=%q err=%v", runsRequests.Load(), conditionalRequests.Load(), jobRequests.Load(), after.CIState, after.LastError, err)
	}
}
