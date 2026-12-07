package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (c *Config) desktopPairBaseURL() string {
	if c.DevicePairBaseURL != "" {
		return c.DevicePairBaseURL
	}
	return c.WebAppBaseURL
}

func (a *App) DesktopOperations() ext.DesktopOperations {
	return ext.DesktopOperations{
		ListAttention: func(owner string, visible func(machineID, sessionID string) bool) []ext.DesktopSession {
			idx := a.sessionPendingIndexFor(owner)
			sessions := a.sessions.List()
			result := make([]ext.DesktopSession, 0, len(sessions))
			for _, s := range sessions {
				if !visible(s.MachineID, s.ID) {
					continue
				}
				view := publicSessionToolView(a.sessionToolViewOf(s, idx))
				waiting := view.Waiting
				// 行动有主持时，成员等待交给主持，审批与评审仍由用户本人处理。
				if waiting == nil || waiting.Reason != "approval" && waiting.Reason != "review" && a.memberQuietUnderHost(s) {
					continue
				}
				item := ext.DesktopSession{ID: s.ID, Title: a.sessionDisplayTitle(s), MachineName: view.MachineName, UpdatedAt: s.UpdatedAt,
					WaitingReason: waiting.Reason, BatchID: waiting.BatchID, MenuID: waiting.MenuID}
				result = append(result, item)
			}
			return result
		},
		SessionNames: func(owner string) func(id string) (machine, title string, ok bool) {
			idx := a.sessionPendingIndexFor(owner)
			return func(id string) (string, string, bool) {
				s, ok := a.sessions.Get(id)
				if !ok {
					return "", "", false
				}
				view := a.sessionToolViewOf(s, idx)
				return view.MachineName, a.sessionDisplayTitle(s), true
			}
		},
		PendingApprovals: func() []wire.PermissionRequest {
			pending := a.approvals.Pending()
			requests := make([]wire.PermissionRequest, 0, len(pending))
			for _, p := range pending {
				requests = append(requests, p.Req)
			}
			return requests
		},
		PendingReviews: func() []wire.ReviewRequest {
			pending := a.reviews.Pending()
			requests := make([]wire.ReviewRequest, 0, len(pending))
			for _, p := range pending {
				requests = append(requests, p.Req)
			}
			return requests
		},
		Approval: func(id string) (wire.PermissionRequest, bool) {
			pending, ok := a.approvals.Peek(id)
			return pending.Req, ok
		},
		Review: func(id string) (wire.ReviewRequest, bool) {
			pending, ok := a.reviews.Peek(id)
			return pending.Req, ok
		},
		RunCommand: func(ctx context.Context, owner, name, key, text string, run func() (any, error)) (any, error) {
			return a.sessionCommands.run(ctx, owner, name, sessionToolArgs{Key: key, Text: text}, run)
		},
		StorePreview: func(ctx context.Context, key string, preview ext.DesktopPreview) error {
			return a.storeAgentPreview(ctx, key, agentStartPreview{
				Credential: preview.Credential, Tool: preview.Tool, Expires: preview.Expires, Desktop: preview.Data,
			})
		},
		Identity: func() ext.Identity { return a.webAuthn },
		PairURL:  a.cfg.desktopPairBaseURL,
	}
}
