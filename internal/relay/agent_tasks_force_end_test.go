package relay

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// 强制结束：只留一条「强制结束」，一次跳过所有没过的门，不再一道一道放行。
// 生产现场：项目管理应用判据没收齐 + 复盘没写，用户点「跳过复盘」后条件那道照样拦着，界面看起来点了没反应。

func forceEndFixture(t *testing.T) (*App, AgentTask) {
	t.Helper()
	app := newTestApp()
	task := AgentTask{ID: "tk_force_end", Owner: "u_force", Codename: "强制结束"}
	store, ok := app.dossier.(*memActionDossierStore)
	if !ok {
		t.Fatalf("test app dossier is %T", app.dossier)
	}
	store.ov().criteria[task.ID] = []ActionCriterion{{ID: "c1", TaskID: task.ID, Owner: task.Owner, Title: "还没做完", State: criterionPending, Version: 1}}
	return app, task
}

func forceGateCodes(g taskEndGateResult) []string {
	var out []string
	for _, b := range g.Blockers {
		out = append(out, b.Code)
		if slices.Contains(b.Actions, "skip_retro") {
			out = append(out, "has:skip_retro")
		}
	}
	return out
}

func TestTaskEndGateForceSkipsEveryBlockerAtOnce(t *testing.T) {
	app, task := forceEndFixture(t)
	ctx := context.Background()

	normal, err := app.taskEndGate(ctx, task, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := forceGateCodes(normal); !slices.Equal(got, []string{endBlockCriteriaOpen, "retro_missing"}) {
		t.Fatalf("normal blockers = %v, want criteria + retro and no per-gate skip", got)
	}

	forced, err := app.taskEndGate(ctx, task, true)
	if err != nil {
		t.Fatal(err)
	}
	if !forced.CanEnd() {
		t.Fatalf("force end still blocked: %v", forceGateCodes(forced))
	}
	f := forced.Retro.Forced
	if f == nil || f.By != decisionByUser || f.Via != "web" || f.At.IsZero() {
		t.Fatalf("forced fact = %+v", f)
	}
	for _, code := range []string{endBlockCriteriaOpen, "retro_missing"} {
		if !slices.Contains(f.Skipped, code) {
			t.Fatalf("skipped = %v, missing %s", f.Skipped, code)
		}
	}

	// 预览到确认之间条件变了：强制结束不因此要用户再核对一遍。
	store := app.dossier.(*memActionDossierStore)
	store.ov().criteria[task.ID] = append(store.ov().criteria[task.ID], ActionCriterion{ID: "c2", TaskID: task.ID, Owner: task.Owner, Title: "又加一条", State: criterionPending, Version: 1})
	again, err := app.taskEndGate(ctx, task, true)
	if err != nil {
		t.Fatal(err)
	}
	if again.Digest != forced.Digest {
		t.Fatal("forced digest changed with criteria; confirm would bounce with action_end_conflict")
	}
}

func TestTaskEndGateForceByUserDecisionCard(t *testing.T) {
	for _, choice := range []string{relayChoiceLabel("force_end.force"), "不复盘直接结束"} {
		t.Run(choice, func(t *testing.T) {
			app, task := forceEndFixture(t)
			ctx := context.Background()
			id := forceEndDecisionID(task)
			if _, _, err := app.decisions.CreateDecision(ctx, AgentDecision{ID: id, Owner: task.Owner, TaskID: task.ID, Question: "q", Options: []string{relayChoiceLabel("force_end.keep_open"), choice}, Persistent: true, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := app.decisions.ResolveDecision(ctx, task.Owner, id, decisionAnswered, choice, decisionByUser, "web", time.Now()); err != nil {
				t.Fatal(err)
			}
			g, err := app.taskEndGate(ctx, task, false)
			if err != nil {
				t.Fatal(err)
			}
			if !g.CanEnd() || g.Retro.Forced == nil || g.Retro.Forced.DecisionID != id {
				t.Fatalf("card choice %q did not force end: blockers=%v forced=%+v", choice, forceGateCodes(g), g.Retro.Forced)
			}
		})
	}
}

func TestTaskEndGateDecisionCardNotChosenStillBlocks(t *testing.T) {
	app, task := forceEndFixture(t)
	ctx := context.Background()
	id := forceEndDecisionID(task)
	if _, _, err := app.decisions.CreateDecision(ctx, AgentDecision{ID: id, Owner: task.Owner, TaskID: task.ID, Question: "q", Options: relayChoiceLabels("force_end"), Persistent: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.decisions.ResolveDecision(ctx, task.Owner, id, decisionAnswered, "先不结束", decisionByUser, "web", time.Now()); err != nil {
		t.Fatal(err)
	}
	g, err := app.taskEndGate(ctx, task, false)
	if err != nil {
		t.Fatal(err)
	}
	if g.CanEnd() || g.Retro.Forced != nil {
		t.Fatal("declined card must not force end")
	}
}

const englishRetroPartial = `## Goals vs outcome

Shipped.
## Cost

Two hours.
## Failure modes

None.
## What went well and what didn't

Mostly fine.
## Dispatch review

One lane.
`

const englishRetroFull = englishRetroPartial + `## Improvements

| Improvement | Target |
| --- | --- |
| Add the migration test | mls-abc123 |
`

// TestEndGateAcceptsEnglishRetroSections 覆盖 DI-5：英文六节复盘能被结束门认可；
// 少一节时，英文提示列出英文节名。
func TestEndGateAcceptsEnglishRetroSections(t *testing.T) {
	app := newTestApp()
	ctx := context.Background()
	task := decisionChoiceTask(t, app, "tk_di_en_retro")
	store, ok := app.dossier.(*memActionDossierStore)
	if !ok {
		t.Fatalf("dossier = %T", app.dossier)
	}
	putRetro := func(body string) {
		if _, err := store.PutDoc(ctx, ActionDocPut{Owner: task.Owner, TaskID: task.ID, Path: actionRetroPath, Kind: docKindReport,
			Content: []byte(body), WriterKind: "agent", WriterID: "di", Now: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	retroBlocked := func(g taskEndGateResult) bool {
		for _, b := range g.Blockers {
			if b.Code == endBlockRetroMissing || b.Code == endBlockRetroRequired {
				return true
			}
		}
		return false
	}
	putRetro(englishRetroFull)
	gate, err := app.taskEndGate(ctx, task, false)
	if err != nil {
		t.Fatal(err)
	}
	if gate.Retro.Code != "" || retroBlocked(gate) {
		t.Fatalf("英文六节复盘该被认可，retro=%+v blockers=%v", gate.Retro, forceGateCodes(gate))
	}
	putRetro(englishRetroPartial)
	gate, err = app.taskEndGate(ctx, task, false)
	if err != nil || gate.Retro.Code != "retro_required" {
		t.Fatalf("少一节该报 retro_required，拿到 %q/%v", gate.Retro.Code, err)
	}
	if hint := gate.Retro.Hint(agenttext.EN); !strings.Contains(hint, "Improvements") || strings.Contains(hint, "改进项") {
		t.Fatalf("en 提示要列出英文节名：%q", hint)
	}
	if zh := gate.Retro.Hint(agenttext.ZH); !strings.Contains(zh, "改进项") {
		t.Fatalf("zh 提示要与改动前一致：%q", zh)
	}
}
