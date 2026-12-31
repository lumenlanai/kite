package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
)

const decisionKindAcceptancePlan = "acceptance_plan"

type acceptancePlanEntry struct {
	until time.Time
	items []ext.AcceptancePlanConfirmation
}

type acceptancePlanCache struct {
	mu      sync.Mutex
	entries map[string]acceptancePlanEntry
	flights singleflight.Group
}

func (a *App) listAcceptancePlans(ctx context.Context, owner string) ([]ext.AcceptancePlanConfirmation, error) {
	cache := &a.acceptancePlans
	read := func() ([]ext.AcceptancePlanConfirmation, bool) {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		entry, ok := cache.entries[owner]
		return entry.items, ok && time.Now().Before(entry.until)
	}
	if items, ok := read(); ok {
		return items, nil
	}
	value, err, _ := cache.flights.Do(owner, func() (any, error) {
		if items, ok := read(); ok {
			return items, nil
		}
		// One inbox read spans several project-scoped calls. Bound the entire
		// read so an unreachable product cannot hold the review deck per project.
		readCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		items, err := a.projectsSource().AcceptancePlans(readCtx, owner, "acceptance_inbox")
		if err != nil {
			return nil, err
		}
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.entries == nil {
			cache.entries = make(map[string]acceptancePlanEntry)
		}
		if len(cache.entries) >= 1024 {
			for key := range cache.entries {
				delete(cache.entries, key)
				break
			}
		}
		cache.entries[owner] = acceptancePlanEntry{until: time.Now().Add(time.Minute), items: items}
		return items, nil
	})
	if err != nil {
		return nil, err
	}
	return value.([]ext.AcceptancePlanConfirmation), nil
}

func (a *App) invalidateAcceptancePlans(owner string) {
	a.acceptancePlans.mu.Lock()
	delete(a.acceptancePlans.entries, owner)
	a.acceptancePlans.mu.Unlock()
}

func acceptancePlanViews(items []ext.AcceptancePlanConfirmation, asker string) []decisionView {
	out := make([]decisionView, 0, len(items))
	for _, item := range items {
		item := item
		out = append(out, decisionView{ID: "apc_" + item.ConfirmationID, Kind: decisionKindAcceptancePlan, Status: decisionPending, Asker: decisionAsker{Kind: "agent", Name: asker}, ExpiresAt: &item.ExpiresAt, AcceptancePlan: &item, WebEntry: webEntryOf("apc_" + item.ConfirmationID)})
	}
	return out
}

func (a *App) answerAcceptancePlanDecision(c *gin.Context, owner, id string) {
	if !a.isUserWebSession(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "answer_in_app"})
		return
	}
	var p struct {
		Action      string   `json:"action"`
		CardVersion int64    `json:"cardVersion"`
		Digest      string   `json:"digest"`
		Redlines    []string `json:"redlines"`
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 64<<10))
	if err != nil || jsonx.DecodeStrictMax(raw, &p, 64<<10) != nil || (p.Action != "confirm" && p.Action != "reject") || p.CardVersion < 1 || p.Digest == "" || p.Redlines == nil || len(p.Redlines) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	items, err := a.listAcceptancePlans(c.Request.Context(), owner)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "acceptance_plan_unavailable"})
		return
	}
	var plan *ext.AcceptancePlanConfirmation
	for i := range items {
		if "apc_"+items[i].ConfirmationID == id {
			plan = &items[i]
			break
		}
	}
	if plan == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "acceptance_plan_not_pending"})
		return
	}
	if p.CardVersion != plan.CardVersion || p.Digest != plan.Digest {
		c.JSON(http.StatusConflict, gin.H{"error": "acceptance_plan_changed"})
		return
	}
	allowed := map[string]bool{}
	for _, item := range plan.Items {
		allowed[item.ID] = true
	}
	seen := map[string]bool{}
	for _, item := range p.Redlines {
		if !allowed[item] || seen[item] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
		seen[item] = true
	}
	sort.Strings(p.Redlines)
	err = a.projectsSource().AnswerAcceptancePlan(c.Request.Context(), owner, webBearerToken(c), ext.AcceptancePlanAnswer{
		ConfirmationID: plan.ConfirmationID, Round: plan.Round, CardVersion: p.CardVersion,
		Action: p.Action, Digest: p.Digest, Redlines: p.Redlines,
	})
	switch {
	case err == nil:
		a.invalidateAcceptancePlans(owner)
		c.JSON(http.StatusOK, gin.H{"status": "answered"})
	case errors.Is(err, ext.ErrAcceptancePlanChanged):
		a.invalidateAcceptancePlans(owner)
		c.JSON(http.StatusConflict, gin.H{"error": "acceptance_plan_changed"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "acceptance_plan_unavailable"})
	}
}

func isAcceptancePlanRef(id string) bool { return strings.HasPrefix(id, "apc_") }
