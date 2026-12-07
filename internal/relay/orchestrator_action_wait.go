package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

const (
	actionInboxWaitDefault = 5 * time.Minute
	actionInboxWaitMax     = 10 * time.Minute
	actionInboxWaitRecheck = 2 * time.Second
	maxActionInboxWaiters  = 1024
	maxInboxWaitsPerOwner  = 64
	actionInboxWaitPage    = 33
)

type actionInboxWaiter struct {
	owner, projectID string
	wake             chan struct{}
}

type actionInboxWaitKey struct{ owner, projectID string }

type actionInboxWaitRegistry struct {
	notifier  *schedule.Notifier[actionInboxWaitKey]
	mu        sync.Mutex
	bySession map[string]*actionInboxWaiter
}

func newActionInboxWaitRegistry() *actionInboxWaitRegistry {
	return &actionInboxWaitRegistry{bySession: make(map[string]*actionInboxWaiter), notifier: schedule.NewNotifier[actionInboxWaitKey]("action.inbox.wait")}
}

func (r *actionInboxWaitRegistry) notify(owner, projectID string) {
	if r == nil || owner == "" || projectID == "" {
		return
	}
	r.notifier.Notify(actionInboxWaitKey{owner, projectID})
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sub := range r.bySession {
		if sub.owner != owner || sub.projectID != projectID {
			continue
		}
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

type actionInboxReadResult struct {
	Items              []actionInboxItem `json:"items"`
	CurrentWorkReports []WorkReport      `json:"currentWorkReports"`
	NextSeq            uint64            `json:"nextSeq"`
}

func (a *App) notifyActionInbox(event DecisionInboxEvent) {
	if event.Seq == 0 {
		return
	}
	a.actionInboxWaits.notify(event.Owner, event.ProjectID)
	// 收件箱动了就是「这个行动动了」：界面该把它拉一遍。
	// 不带正文，正文以读接口为准（见 pushActionProgress）。
	if a.actionRuntime == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if project, found, err := a.actionRuntime.GetProject(
		ctx, event.Owner, event.ProjectID,
	); err == nil && found {
		a.pushActionProgress(ctx, event.Owner, project)
	}
	// 提问出现与被答复都走这里：把权威的红点数一并推出去。
	if event.Type == InboxDecisionRequested {
		a.pushActionAttention(ctx, event.Owner)
	}
}

func (a *App) loadActionInbox(
	ctx context.Context,
	owner, projectID string,
	afterSeq uint64,
	includeAcked bool,
	limit int,
) (actionInboxReadResult, error) {
	events, err := a.actionRuntime.ListDecisionInbox(
		ctx, owner, projectID, afterSeq, includeAcked, limit,
	)
	if err != nil {
		return actionInboxReadResult{}, err
	}
	items := make([]actionInboxItem, 0, len(events))
	reportsByAttempt := make(map[string]struct{})
	reports := make([]WorkReport, 0)
	for _, event := range events {
		// 🔴 撤回的插话对用户来说没有发生过，对领队同样没有发生过——过滤在这里做一次，
		// 两条读路（工具面的 read_action_inbox、等待扫描）就都盖得住。
		//
		// 只在某一条读路上做必然漏：等待扫描那条走「未读」筛选、天然排除；而报告面那条
		// 允许 includeAcked=true，于是会把用户已经撤掉的原文原样交给领队——
		// 用户看到的是「撤回成功」，领队读到的还是那句话。
		//
		// 水位（NextSeq）仍取**过滤之前**那一条：撤回的行还占着 seq（去重锚要它），
		// 把它从水位里抹掉会让下一次增量拉取从更早的位置重来，同一批事件反复送。
		if actionUserMessageWithdrawn(event) {
			continue
		}
		items = append(items, actionInboxItem{Event: event})
		if event.WorkOrderID == "" || event.Attempt == 0 ||
			event.Type != InboxWorkReportSubmitted {
			continue
		}
		key := actionReportIndex(event.WorkOrderID, event.Attempt)
		if _, loaded := reportsByAttempt[key]; loaded {
			continue
		}
		report, found, reportErr := a.actionRuntime.GetLatestWorkReport(
			ctx, owner, event.WorkOrderID, event.Attempt,
		)
		if reportErr != nil {
			return actionInboxReadResult{}, reportErr
		}
		if found {
			reports = append(reports, report)
		}
		reportsByAttempt[key] = struct{}{}
	}
	nextSeq := afterSeq
	if len(events) > 0 {
		nextSeq = events[len(events)-1].Seq
	}
	return actionInboxReadResult{
		Items: items, CurrentWorkReports: reports, NextSeq: nextSeq,
	}, nil
}
