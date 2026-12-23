package relay

import (
	"context"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
)

// When a connection ends, and the job that renews what can be renewed and
// announces what cannot.

const (
	connectExpiryNotice = 7 * 24 * time.Hour

	connectSweepJob = "connect.renew.sweep"
	// One round: its time limit, how many connections it renews, how many at
	// once, and how many of them one authorization server may take.
	renewSweepTime      = 120 * time.Second
	renewSweepLimit     = 20
	renewSweepParallel  = 4
	renewSweepPerIssuer = 5
	// Only sign-ins ending this soon are renewed ahead of any call, and one
	// that was just written is left alone: a renewal need not move the end.
	renewSweepWindow  = 14 * 24 * time.Hour
	renewSweepRest    = 6 * time.Hour
	renewBackoffFirst = 5 * time.Minute
	renewBackoffMax   = 6 * time.Hour
)

// connectionDeadline is when the connection ends unless the member acts, 0 when
// there is no such time: a secret's expiry date; a sign-in's refresh token end,
// or without a refresh token its access token's. A short access token that
// renews by itself is not a deadline.
func connectionDeadline(service mcpService, b mcpBinding) int64 {
	switch {
	case b.ItemExpiresAt.Valid:
		return b.ItemExpiresAt.Int64
	case b.ItemID == "" && signedIn(service, b):
		// compat: T-27 — the old column only records the access token's end.
		return 0
	}
	return b.ExpiresAt.Int64
}

// connectExpiring reports whether a connection is inside its notice period: a
// week, or a quarter of its lifetime when that is shorter.
func connectExpiring(deadline, connectedAt, now int64) bool {
	if deadline == 0 {
		return false
	}
	notice := connectExpiryNotice.Milliseconds()
	if connectedAt > 0 {
		notice = min(notice, max(0, deadline-connectedAt)/4)
	}
	return deadline-now <= notice
}

func (a *App) runConnectionSweeper(ctx context.Context) {
	if a.mcp == nil || a.mcp.store.db == nil {
		return
	}
	a.startSAJobs(ctx, connectSweepJob)
}

// sweepConnections is one round as of now. Renewal comes first, so a deadline
// it moves is not announced.
func (a *App) sweepConnections(ctx context.Context, now int64) {
	if !a.mcpEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, renewSweepTime)
	defer cancel()
	a.renewDueConnections(ctx, now)
	a.announceExpiring(ctx, now)
}

func (a *App) renewDueConnections(ctx context.Context, now int64) {
	due, err := a.mcp.store.renewalsDue(ctx, now)
	if err != nil {
		a.log.Warn("unable to list accounts due for renewal", zap.Error(err))
		return
	}
	slots := make(chan struct{}, renewSweepParallel)
	var group sync.WaitGroup
	defer group.Wait()
	for _, next := range due {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			return
		}
		group.Go(func() {
			defer func() { <-slots }()
			a.renewDue(ctx, next, now)
		})
	}
}

// renewDue renews one connection. One that could not be renewed waits longer
// each time, so it does not keep taking a place in the round.
func (a *App) renewDue(ctx context.Context, due appConnection, now int64) {
	service, err := a.mcp.store.getService(ctx, due.ServiceID)
	if err != nil {
		return
	}
	before, err := a.mcpReadBinding(ctx, service.ID, due.Member)
	if err != nil {
		return
	}
	renewErr := a.renewBinding(ctx, service, due.Member)
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewWriteTimeout)
	defer cancel()
	after, err := a.mcpReadBinding(write, service.ID, due.Member)
	if err != nil {
		return
	}
	key := service.ID + "|" + due.Member
	if after.Stored != "authorized" || after.UpdatedAt != before.UpdatedAt {
		a.mcp.clearRenewFailures(key)
		return
	}
	next := now + a.mcp.renewBackoff(key).Milliseconds()
	// Calls renew once the access token ends; do not hold them off before that.
	if grant, err := a.readGrant(write, after); err == nil {
		if grant.accessExpires > now {
			next = min(next, grant.accessExpires)
		}
		grant.clear()
	}
	if err := a.mcp.store.deferRenewal(write, after, after.RefreshAttempts, next); err != nil {
		a.log.Warn("unable to postpone an account renewal", zap.String("serviceId", service.ID), zap.Error(err))
	}
	if renewErr != nil {
		a.log.Info("unable to renew an account", zap.String("serviceId", service.ID), zap.String("code", mcpFailureCode(renewErr)))
	}
}

// renewBackoff is how long to leave a connection after another failure: five
// minutes, doubling to six hours.
func (m *mcpRuntime) renewBackoff(key string) time.Duration {
	m.sweepMu.Lock()
	defer m.sweepMu.Unlock()
	if m.renewFailures == nil {
		m.renewFailures = make(map[string]int)
	}
	failed := m.renewFailures[key]
	m.renewFailures[key] = min(failed+1, 16)
	return min(renewBackoffFirst<<failed, renewBackoffMax)
}

func (m *mcpRuntime) clearRenewFailures(key string) {
	m.sweepMu.Lock()
	defer m.sweepMu.Unlock()
	delete(m.renewFailures, key)
}

// announceExpiring refreshes the member's views once for each deadline that
// entered its notice period.
func (a *App) announceExpiring(ctx context.Context, now int64) {
	bindings, err := a.mcp.store.deadlinesToAnnounce(ctx, now+connectExpiryNotice.Milliseconds())
	if err != nil {
		a.log.Warn("unable to list expiring connections", zap.Error(err))
		return
	}
	var members []string
	for _, b := range bindings {
		service, err := a.mcp.store.getService(ctx, b.ServiceID)
		if err != nil {
			continue
		}
		deadline := connectionDeadline(service, b)
		if !connectExpiring(deadline, b.ConnectedAt, now) {
			continue
		}
		first, err := a.mcp.store.markExpiryNotified(ctx, b, deadline)
		if err != nil {
			a.log.Warn("unable to record an expiry notice", zap.String("serviceId", service.ID), zap.Error(err))
			continue
		}
		if first {
			members = append(members, b.Member)
		}
	}
	if len(members) > 0 {
		slices.Sort(members)
		a.notifyMCPChanged(ctx, slices.Compact(members))
	}
}
