package relay

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
)

type laneRuleDispatchInfo struct {
	Snapshot *laneStartSnapshot
	Block    ruleBlock
	Warnings []string
}

func stripRulesBlock(body string) string {
	const start, end = "<!-- kite:rules -->", "<!-- /kite:rules -->"
	if !strings.HasPrefix(body, start) {
		return body
	}
	pos := strings.Index(body, end)
	if pos < 0 {
		return body
	}
	rest := body[pos+len(end):]
	if strings.HasPrefix(rest, "\n\n") {
		return rest[2:]
	}
	if rest == "" {
		return ""
	}
	return body
}

func (a *App) materializeLaneBrief(ctx context.Context, task AgentTask, lane *ActionLane) (laneRuleDispatchInfo, error) {
	info := laneRuleDispatchInfo{Warnings: []string{}}
	if lane.Contract == nil || lane.BriefDoc == "" || lane.Contract.BriefVersion <= 0 {
		info.Warnings = append(info.Warnings, "rules_not_attached")
		return info, nil
	}
	version := lane.Contract.BriefVersion
	latest, found, err := a.dossier.GetDoc(ctx, task.Owner, task.ID, lane.BriefDoc, 0)
	if err != nil {
		return info, err
	}
	if !found || latest.Version != version {
		return info, errors.New("preview_stale")
	}
	if a.rules == nil {
		info.Warnings = append(info.Warnings, "rules_unavailable")
		return info, nil
	}
	snap, err := a.rules.Snapshot(ctx, task.Owner)
	if err != nil {
		info.Warnings = append(info.Warnings, "rules_unavailable")
		return info, nil
	}
	_, target := laneRuleTarget(*lane)
	info.Block = renderRulesBlock(snap, target, rulesBlockTokenBudget)
	body := stripRulesBlock(string(latest.Content))
	var norms teamNormsBlock
	if a.hasTeamPolicy() {
		body = stripTeamNormsBlock(body)
		normSnapshot, normErr := a.teamPolicy().TeamNormsSnapshot(ctx, task.Owner)
		var repo string
		var repoErr error
		if lane.Contract != nil {
			carrier := lane.Contract.Actual
			if carrier == nil {
				carrier = lane.Contract.Planned
			}
			if carrier != nil {
				repo, repoErr = a.teamPolicy().TeamNormsLaneRepo(ctx, task.Owner, carrier.MachineID, carrier.Workspace)
			}
		}
		if normErr == nil && repoErr == nil {
			norms = renderTeamNormsBlock(normSnapshot, target, repo, teamNormsTokenBudget)
			if norms.Text != "" {
				body = norms.Text + "\n\n" + body
			}
		}
	}
	if info.Block.Text != "" {
		body = info.Block.Text + "\n\n" + body
	}
	now := time.Now().UTC()
	batch := dossierBatch{ExpectedVersion: &version, Writer: "relay", Now: now, Guard: TaskGuard{Writable: true}, Docs: []ActionDocPut{{Owner: task.Owner, TaskID: task.ID, Path: lane.BriefDoc, Kind: latest.Kind, Content: []byte(body), WriterKind: "relay", AllowFinalized: true, KeepFinalized: true, Now: now}}}
	if localActionPath.Match(latest.Content) {
		record := docPathMachineRecord(latest)
		row, _, err := a.dossier.GetActionRecord(ctx, task.Owner, task.ID, record.Kind, record.ID)
		if err != nil {
			return info, err
		}
		machine := readDocPathMachineRecord(row)
		batch.docPathMachine = &machine
		batch.Docs[0].WriterKind, batch.Docs[0].WriterID = latest.WriterKind, latest.WriterID
	}
	batch.materializedBrief = true
	result, err := a.commitDossierBatch(ctx, task.Owner, task.ID, batch)
	if errors.Is(err, errDossierConflict) {
		return info, errors.New("preview_stale")
	}
	if err != nil {
		return info, err
	}
	if len(result.Docs) != 1 {
		return info, errors.New("request_unavailable")
	}
	lane.Contract.BriefVersion = result.Docs[0].Version
	info.Snapshot = &laneStartSnapshot{BriefPath: lane.BriefDoc, BriefVersion: result.Docs[0].Version, DeclarationSHA: laneDeclarationSHA(*lane), TeamNorms: norms.Items}
	return info, nil
}

func (a *App) recordRuleInjections(ctx context.Context, task AgentTask, target, sessionID string, block ruleBlock, snapshot *laneStartSnapshot) error {
	if len(block.Items) == 0 {
		return nil
	}
	events := make([]ruleEvent, 0, len(block.Items))
	now := time.Now().UTC()
	for _, item := range block.Items {
		dedupe := digest.SHA256Hex(task.Owner + "\x00" + ruleEventInjected + "\x00" + item.ID + "\x00" + task.ID + "\x00" + target)
		event := ruleEvent{RuleID: item.ID, RuleVersion: item.Version, Kind: ruleEventInjected, ActionID: task.ID, LaneKey: strings.TrimPrefix(target, "lane:"), SessionID: sessionID, Dedupe: dedupe, At: now}
		if snapshot != nil {
			event.BriefPath, event.BriefVer = snapshot.BriefPath, snapshot.BriefVersion
		}
		events = append(events, event)
	}
	return a.rules.AppendEvents(ctx, task.Owner, events)
}
