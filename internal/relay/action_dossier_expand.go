package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
)

func (a *App) requestDossierExpansion(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var in struct {
		dossierTarget
		Reason string `json:"reason"`
	}
	if jsonx.DecodeStrict(raw, &in) != nil {
		return nil, errInvalidArguments
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" || utf8.RuneCountInString(in.Reason) > 200 {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, in.dossierTarget)
	if err != nil {
		return nil, err
	}
	if !(c.App != nil && t.Owner == c.Owner) && (callerSessionOf(c) != t.MainSessionID || t.MainSessionID == "") {
		return nil, errNotActionHost
	}
	card, usage, err := a.createDossierExpandCard(ctx, t, c.ID, in.Reason, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "actionId": t.ID, "dossier": usage}, nil
}

var errDossierExpandStale = errors.New("dossier_expand_stale")

func (a *App) postDossierExpand(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireDecisionUser(c) {
		return
	}
	var in struct {
		NextLimitBytes int64 `json:"nextLimitBytes"`
	}
	if c.ShouldBindJSON(&in) != nil || in.NextLimitBytes <= 0 {
		a.writeDossierError(c, errInvalidArguments)
		return
	}
	ctx := c.Request.Context()
	t, err := a.loadCodenameTask(ctx, owner, c.Param("id"))
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	card, usage, err := a.createDossierExpandCard(ctx, t, "", "", &in.NextLimitBytes)
	if errors.Is(err, errDossierExpandStale) {
		c.JSON(http.StatusConflict, gin.H{"error": "dossier_expand_stale", "dossier": usage})
		return
	}
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	if _, _, err = a.finishDecision(ctx, owner, card.ID, decisionAnswered, "dossier_expand.approve", decisionByUser, "web"); err != nil {
		a.writeDossierError(c, err)
		return
	}
	usage, err = a.dossierUsage(ctx, owner, t.ID)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"dossier": usage})
}

func (a *App) createDossierExpandCard(ctx context.Context, t AgentTask, credential, reason string, expectedNext *int64) (AgentDecision, ext.DossierUsage, error) {
	if t.EndedAt != nil {
		return AgentDecision{}, ext.DossierUsage{}, errors.New("action_not_writable")
	}
	var usage ext.DossierUsage
	cards, err := a.decisions.DossierExpandDecisions(ctx, t.Owner, t.ID)
	if err != nil {
		return AgentDecision{}, usage, err
	}
	bytes, err := a.dossier.DossierBytes(ctx, t.Owner, t.ID)
	if err != nil {
		return AgentDecision{}, usage, err
	}
	set := dossierLimits()
	state := dossierExpandStateOf(cards, set)
	usage = dossierUsageOf(bytes, state, set)
	if expectedNext != nil && *expectedNext != state.Next {
		return AgentDecision{}, usage, errDossierExpandStale
	}
	if state.Pending != nil {
		return *state.Pending, usage, nil
	}
	if state.Next == 0 {
		return AgentDecision{}, usage, errors.New("dossier_expand_at_ceiling")
	}
	if usage.NextLimitBytes == 0 {
		return AgentDecision{}, usage, errors.New("dossier_expand_not_needed")
	}
	largest, more, err := a.dossier.LargestDossierFiles(ctx, t.Owner, t.ID)
	if err != nil {
		return AgentDecision{}, usage, err
	}
	body, err := json.Marshal(ext.DossierExpandAsk{
		ActionID: t.ID, Codename: t.Codename, UsedBytes: bytes.Active, LimitBytes: state.Limit,
		NextLimitBytes: state.Next, Round: state.Round, Largest: largest, MoreFiles: more, Reason: reason,
	})
	if err != nil {
		return AgentDecision{}, usage, err
	}
	now := time.Now().UTC()
	expires := now.Add(7 * 24 * time.Hour)
	d := AgentDecision{
		ID: dossierExpandDecisionID(t.Owner, t.ID, state.Next, state.Round), Owner: t.Owner, TaskID: t.ID,
		SessionID: t.MainSessionID, AskerCredential: credential, Question: agenttext.T(agenttext.ZH, "runtime.dossier.expand_question", nil),
		Context: string(body), Options: relayChoiceLabels(decisionKindDossierExpand), Persistent: true,
		CreatedAt: now, ExpiresAt: &expires,
	}
	if sess, ok := a.sessions.Get(t.MainSessionID); ok {
		d.MachineID = sess.MachineID
	}
	card, created, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return AgentDecision{}, usage, err
	}
	if created {
		a.publishDecisionCard(t, card)
	}
	if card.pending() {
		usage.ExpandDecisionID = card.ID
	}
	return card, usage, nil
}

const dossierLargestCount = 5

func (s *memActionDossierStore) LargestDossierFiles(_ context.Context, owner, taskID string) ([]ext.DossierLargeFile, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files := []ext.DossierLargeFile{}
	for key, versions := range s.docs {
		if !strings.HasPrefix(key, taskID+"\x00") || len(versions) == 0 || versions[0].Owner != owner {
			continue
		}
		file := ext.DossierLargeFile{Path: versions[0].Path}
		for _, doc := range versions {
			if doc.State == "" || doc.State == "active" {
				file.Bytes += int64(doc.Size)
				file.Versions++
			}
		}
		if file.Versions > 0 {
			files = append(files, file)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Bytes != files[j].Bytes {
			return files[i].Bytes > files[j].Bytes
		}
		return files[i].Path < files[j].Path
	})
	count := min(len(files), dossierLargestCount)
	return files[:count], len(files) - count, nil
}
