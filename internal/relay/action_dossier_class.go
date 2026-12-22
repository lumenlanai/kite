package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
)

var dossierBaseBytes int64 = 128 << 20

const (
	actionEssentialDocMaxBytes = 512 << 10
	dossierEssential           = "essential"
	dossierBulk                = "bulk"
	dossierExpandPrefix        = "av_dexp_"
	dossierExpandPattern       = `av\_dexp\_%`
)

type dossierLimitSet struct {
	Base, Step, Max, Ceiling int64
}

func dossierLimits() dossierLimitSet {
	b := dossierBaseBytes
	return dossierLimitSet{Base: b, Step: b, Max: 4 * b, Ceiling: 8 * b}
}

type dossierWritePolicy struct {
	Limit             int64
	MaterializedBrief bool
	NewVersion        bool
}

type dossierBytes struct {
	Active, Trash, Essential int64
}

func (b *dossierBytes) add(path string, size int, state string, lanePaths map[string]bool) {
	switch state {
	case "", "active":
		b.Active += int64(size)
		if dossierEssentialCandidate(path, size, lanePaths) {
			b.Essential += int64(size)
		}
	case "trashed":
		b.Trash += int64(size)
	}
}

func dossierEssentialCandidate(path string, size int, lanePaths map[string]bool) bool {
	if size > actionEssentialDocMaxBytes {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "证据" {
			return false
		}
	}
	if lanePaths[path] {
		return true
	}
	if !strings.HasSuffix(path, ".md") {
		return false
	}
	return docKindOf(path) != docKindOther || strings.HasPrefix(path, "标准/") || strings.HasPrefix(path, "交接单/")
}

func dossierDocClass(path string, size int, content []byte, lanePaths map[string]bool, materializedBrief bool) string {
	if materializedBrief || (dossierEssentialCandidate(path, size, lanePaths) && content != nil && !dossierIsBinary(content)) {
		return dossierEssential
	}
	return dossierBulk
}

func lanePathsOf(lanes []ActionLane) map[string]bool {
	paths := make(map[string]bool, 2*len(lanes))
	for _, lane := range lanes {
		paths[lane.BriefDoc] = true
		paths[lane.ReportDoc] = true
	}
	return paths
}

type dossierExpandState struct {
	Limit, Next int64
	Pending     *AgentDecision
	Round       int
}

func dossierExpandStateOf(cards []AgentDecision, set dossierLimitSet) dossierExpandState {
	approved := map[int64]bool{}
	rounds := map[int64]int{}
	st := dossierExpandState{}
	for i := range cards {
		card := &cards[i]
		ask := dossierExpandAsk(*card)
		if ask == nil {
			continue
		}
		switch {
		case card.pending():
			st.Pending = card
		case card.Status == decisionAnswered && card.ResolvedBy == decisionByUser && relayChoiceIs(*card, "dossier_expand.approve"):
			approved[ask.NextLimitBytes] = true
		default:
			rounds[ask.NextLimitBytes]++
		}
	}
	st.Limit = min(set.Base+int64(len(approved))*set.Step, set.Max)
	if st.Limit < set.Max {
		st.Next = st.Limit + set.Step
		st.Round = rounds[st.Next]
	}
	return st
}

func dossierExpandDecisionID(owner, taskID string, next int64, round int) string {
	return dossierExpandPrefix + digest.JSON([]string{owner, taskID, strconv.FormatInt(next, 10), strconv.Itoa(round)})[:32]
}

func dossierExpandAsk(card AgentDecision) *ext.DossierExpandAsk {
	var ask ext.DossierExpandAsk
	if json.Unmarshal([]byte(card.Context), &ask) != nil || ask.ActionID != card.TaskID || ask.NextLimitBytes <= 0 {
		return nil
	}
	return &ask
}

func (a *App) dossierLimit(ctx context.Context, owner, taskID string) (int64, error) {
	cards, err := a.decisions.DossierExpandDecisions(ctx, owner, taskID)
	if err != nil {
		return 0, err
	}
	return dossierExpandStateOf(cards, dossierLimits()).Limit, nil
}

func (a *App) dossierUsage(ctx context.Context, owner, taskID string) (ext.DossierUsage, error) {
	cards, err := a.decisions.DossierExpandDecisions(ctx, owner, taskID)
	if err != nil {
		return ext.DossierUsage{}, err
	}
	bytes, err := a.dossier.DossierBytes(ctx, owner, taskID)
	if err != nil {
		return ext.DossierUsage{}, err
	}
	set := dossierLimits()
	return dossierUsageOf(bytes, dossierExpandStateOf(cards, set), set), nil
}

func dossierUsageOf(bytes dossierBytes, st dossierExpandState, set dossierLimitSet) ext.DossierUsage {
	usage := ext.DossierUsage{
		UsedBytes: bytes.Active, TrashBytes: bytes.Trash, EssentialBytes: bytes.Essential,
		LimitBytes: st.Limit, MaxLimitBytes: set.Max, State: dossierUsageState(bytes.Active, st.Limit),
	}
	if bytes.Active*5 >= st.Limit*4 {
		usage.NextLimitBytes = st.Next
	}
	if st.Pending != nil {
		usage.ExpandDecisionID = st.Pending.ID
	}
	return usage
}

func dossierUsageState(used, limit int64) string {
	switch {
	case used >= limit:
		return "full"
	case used*10 >= limit*9:
		return "near"
	default:
		return "ok"
	}
}

type dossierFullError struct {
	Reason                                           string
	UsedBytes, LimitBytes, NeedBytes, NextLimitBytes int64
}

func (e dossierFullError) Error() string { return "dossier_full" }

func (e dossierFullError) Is(target error) bool { return target == errDossierFull }

func (e dossierFullError) fields() map[string]any {
	out := map[string]any{"reason": e.Reason}
	if e.Reason == "bytes" || e.Reason == "ceiling" {
		out["usedBytes"], out["limitBytes"], out["needBytes"] = e.UsedBytes, e.LimitBytes, e.NeedBytes
	}
	if e.NextLimitBytes > 0 {
		out["nextLimitBytes"] = e.NextLimitBytes
	}
	return out
}

func (w dossierWritePolicy) check(class string, used, need int64) error {
	set := dossierLimits()
	limit := w.Limit
	if limit == 0 {
		limit = set.Base
	}
	if class == dossierEssential {
		if used+need > set.Ceiling {
			return dossierFullError{Reason: "ceiling", UsedBytes: used, LimitBytes: set.Ceiling, NeedBytes: need}
		}
		return nil
	}
	if used+need <= limit {
		return nil
	}
	out := dossierFullError{Reason: "bytes", UsedBytes: used, LimitBytes: limit, NeedBytes: need}
	if used*5 >= limit*4 && limit < set.Max {
		out.NextLimitBytes = limit + set.Step
	}
	return out
}

func dossierByteLabel(bytes int64) string {
	return fmt.Sprintf("%.2f MiB (%d B)", float64(bytes)/(1<<20), bytes)
}

func dossierFullMCPHint(e dossierFullError) error {
	var hint string
	switch e.Reason {
	case "bytes":
		hint = agenttext.T(agenttext.ZH, "runtime.dossier.full_bytes", agenttext.P{
			"used": dossierByteLabel(e.UsedBytes), "limit": dossierByteLabel(e.LimitBytes),
			"need": dossierByteLabel(e.NeedBytes), "max": dossierByteLabel(dossierLimits().Max),
		})
	case "ceiling":
		hint = agenttext.T(agenttext.ZH, "runtime.dossier.full_ceiling", nil)
	case "lanes":
		hint = agenttext.T(agenttext.ZH, "runtime.dossier.full_lanes", nil)
	case "refs":
		hint = agenttext.T(agenttext.ZH, "runtime.dossier.full_refs", nil)
	case "todos":
		hint = agenttext.T(agenttext.ZH, "runtime.dossier.full_todos", nil)
	}
	return hintedError{code: "dossier_full", hint: "reason=" + e.Reason + ". " + hint}
}
