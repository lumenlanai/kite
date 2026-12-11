package relay

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// get_session 的 includeQuota：这个会话所用智能体账号的订阅额度——与网页行动页
// 主对话标题行那枚额度同一个口径（AI Native：界面看得到的，智能体也能读到）。
//
// 归属：daemon 起会话不覆盖 HOME、不注入凭据，所以「会话所在机器 + 它的智能体」在那台机器上登录的
// 账号就是这个会话在用的账号；额度按这一组读，权限与网页一致——只有机器主人读得到。
// 读法沿用行动的额度池（queryActionQuotaWithRefresh）：缓存够新直接回，旧了才真去问一次那台机器。

const (
	// 与网页额度轮询同一个节奏：5 分钟内的真值直接用，不为一个数字反复敲智能体。
	sessionQuotaStaleAfter   = 5 * time.Minute
	sessionQuotaRefreshAfter = 5 * time.Minute

	quotaLowPercent      = 80.0
	quotaCriticalPercent = 90.0

	quotaProjectionMinElapsed      = 10 * time.Minute
	quotaProjectionMinElapsedRatio = 0.05
)

type sessionQuotaWindow struct {
	Bucket           string     `json:"bucket,omitempty"`
	Window           string     `json:"window"`
	WindowMinutes    int64      `json:"windowMinutes,omitempty"`
	UsedPercent      float64    `json:"usedPercent"`
	RemainingPercent float64    `json:"remainingPercent"`
	Unlimited        bool       `json:"unlimited,omitempty"`
	Level            string     `json:"level"`
	ResetsAt         *time.Time `json:"resetsAt,omitempty"`
	ProjectedOutAt   *time.Time `json:"projectedOutAt,omitempty"`
}

type sessionQuotaView struct {
	// Status：fresh 新鲜 / stale 较早读到、可能不是最新 / unsupported 这个智能体不提供额度 /
	// unavailable 暂时读不到（看 reason）。
	Status    string               `json:"status"`
	Reason    string               `json:"reason,omitempty"`
	Scope     string               `json:"scope"`
	MachineID string               `json:"machineId"`
	Agent     string               `json:"agent"`
	Account   string               `json:"account,omitempty"`
	FetchedAt *time.Time           `json:"fetchedAt,omitempty"`
	Primary   *sessionQuotaWindow  `json:"primary,omitempty"`
	Windows   []sessionQuotaWindow `json:"windows"`
	Balance   *sessionQuotaBalance `json:"balance,omitempty"`
}

type sessionQuotaBalance struct {
	Currency  string `json:"currency"`
	Amount    string `json:"amount"`
	Exhausted bool   `json:"exhausted"`
}

func (a *App) sessionToolQuota(ctx context.Context, owner string, s Session, refresh bool) sessionQuotaView {
	out := sessionQuotaView{
		Scope:     "machine_agent_login",
		MachineID: s.MachineID,
		Agent:     s.Agent,
		Windows:   []sessionQuotaWindow{},
	}
	if s.Kind == wire.SessionKindShell || strings.TrimSpace(s.Vendor) == "shell" {
		out.Status, out.Reason = ActionQuotaUnsupported, "not_an_agent_session"
		return out
	}
	// 额度属于机器主人的订阅；分享来的会话看得见，但读不到主人账号的额度（与网页同一条规则）。
	machineOwner, owned, err := lookupMachineOwner(a.authn, s.MachineID)
	if err != nil {
		out.Status, out.Reason = ActionQuotaUnavailable, "owner_check_unavailable"
		return out
	}
	if !owned || strings.TrimSpace(machineOwner) != strings.TrimSpace(owner) {
		out.Status, out.Reason = ActionQuotaUnavailable, "not_machine_owner"
		return out
	}
	vendor := wire.VendorOf(strings.TrimSpace(s.Vendor))
	if vendor == "" {
		vendor = wire.VendorOf(strings.TrimSpace(s.Agent))
	}
	target := ActionResourceTargetSnapshot{
		MachineID: s.MachineID, Agent: s.Agent, Vendor: vendor,
		Online: a.hub.DaemonOnline(s.MachineID),
	}
	if sessionOnlyQuotaVendor(vendor, s.Agent) {
		if !target.Online {
			out.Status, out.Reason = ActionQuotaUnavailable, "machine_offline"
			return out
		}
		if !isDSHVendor(vendor) && !a.hub.DaemonSupportsAgentQuota(s.MachineID) {
			out.Status, out.Reason = ActionQuotaUnsupported, "agent_does_not_report_quota"
			return out
		}
		var response wire.AgentQuotaResponse
		if isDSHVendor(vendor) {
			response = a.deepSeekQuota(ctx, owner, s.MachineID, refresh)
			currentOwner, owned, err := lookupMachineOwner(a.authn, s.MachineID)
			if err != nil || !owned || currentOwner != owner {
				out.Status, out.Reason = ActionQuotaUnavailable, "not_machine_owner"
				return out
			}
		} else {
			response = a.querySessionAgentQuota(ctx, owner, s, target, refresh)
		}
		staleAfter := sessionQuotaStaleAfter
		if !isDSHVendor(vendor) {
			staleAfter = 2 * sessionQuotaStaleAfter
		}
		return sessionQuotaViewFromResponse(out, response, staleAfter)
	}
	refreshAfter := sessionQuotaRefreshAfter
	if refresh {
		// Bypass the relay cache even when the daemon timestamp is ahead of this clock.
		refreshAfter = -actionQuotaMaxFutureSkew - time.Nanosecond
	}
	target = a.queryActionQuotaWithRefresh(ctx, owner, s.ID, target, sessionQuotaStaleAfter, refreshAfter)
	out.Status = target.QuotaStatus
	switch {
	case !target.Online:
		out.Reason = "machine_offline"
	case target.AccountDiscoveryStatus == ActionAccountNotLoggedIn:
		out.Reason = "agent_not_logged_in"
	case target.QuotaStatus == ActionQuotaUnsupported:
		out.Reason = "agent_does_not_report_quota"
	case target.QuotaStatus == ActionQuotaUnavailable:
		out.Reason = "quota_unreadable"
	}
	if target.AccountDiscoveryStatus == ActionAccountDetected {
		out.Account = target.AccountLabel
	}
	if !target.QuotaFetchedAt.IsZero() {
		at := target.QuotaFetchedAt
		out.FetchedAt = &at
	}
	out.setWindows(target.QuotaBuckets)
	return out
}

func sessionQuotaViewFromResponse(out sessionQuotaView, response wire.AgentQuotaResponse, staleAfter time.Duration) sessionQuotaView {
	switch {
	case response.Stale:
		out.Status = ActionQuotaStale
	case response.Status == wire.AgentQuotaStatusOK:
		out.Status = ActionQuotaFresh
		if response.FetchedAtMs > 0 && time.Since(time.UnixMilli(response.FetchedAtMs)) > staleAfter {
			out.Status = ActionQuotaStale
		}
	case response.Status == wire.AgentQuotaStatusUnsupported:
		out.Status, out.Reason = ActionQuotaUnsupported, "agent_does_not_report_quota"
	case response.Status == wire.AgentQuotaStatusNotLoggedIn:
		out.Status, out.Reason = ActionQuotaUnavailable, "agent_not_logged_in"
	default:
		out.Status, out.Reason = ActionQuotaUnavailable, "quota_unreadable"
	}
	switch response.ErrorCode {
	case "team_billing", "key_missing", "key_invalid", "refresh_on_request", "usage_parse_failed", "probe_failed", "not_logged_in", "not_machine_owner", "grok_login_required":
		out.Reason = response.ErrorCode
	}
	if len(response.Balances) > 0 {
		balance := response.Balances[0]
		out.Balance = &sessionQuotaBalance{Currency: balance.Currency, Amount: balance.Amount, Exhausted: balance.Exhausted}
	}
	if response.FetchedAtMs > 0 {
		at := time.UnixMilli(response.FetchedAtMs).UTC()
		out.FetchedAt = &at
	}
	out.setWindows(response.Buckets)
	return out
}

func (out *sessionQuotaView) setWindows(buckets []wire.AgentQuotaBucket) {
	out.Windows = sessionQuotaWindows(buckets, time.Now().UTC())
	sortQuotaWindowsByUrgency(out.Windows)
	if len(out.Windows) > 0 {
		primary := out.Windows[0]
		out.Primary = &primary
	}
}

func sessionQuotaWindowName(w wire.AgentQuotaWindow) string {
	switch {
	case w.WindowDurationMins == 300:
		return "5h"
	case w.WindowDurationMins == 10080:
		return "7d"
	case w.Source != "":
		return w.Source
	case w.WindowDurationMins > 0:
		return (time.Duration(w.WindowDurationMins) * time.Minute).String()
	}
	return "window"
}

func quotaLevelOf(used float64) string {
	switch {
	case used >= quotaCriticalPercent:
		return "critical"
	case used >= quotaLowPercent:
		return "low"
	}
	return "ok"
}

// quotaProjectedOutAt：照当前窗口内的用量速度，会在重置前用完就给出预计时刻；窗口刚开头
// （不足 10 分钟或 5%）不外推。与网页 @/util/agentQuotaWindows 的 projectedOutAt 同一算法。
func quotaProjectedOutAt(used float64, windowMins int64, resetsAt, now time.Time) *time.Time {
	if windowMins <= 0 || resetsAt.IsZero() || !resetsAt.After(now) || used <= 0 || used >= 100 {
		return nil
	}
	duration := time.Duration(windowMins) * time.Minute
	elapsed := duration - resetsAt.Sub(now)
	minElapsed := time.Duration(float64(duration) * quotaProjectionMinElapsedRatio)
	if minElapsed < quotaProjectionMinElapsed {
		minElapsed = quotaProjectionMinElapsed
	}
	if elapsed < minElapsed {
		return nil
	}
	left := time.Duration(float64(elapsed) * (100 - used) / used)
	out := now.Add(left)
	if !out.Before(resetsAt) {
		return nil
	}
	return &out
}

func sessionQuotaWindows(buckets []wire.AgentQuotaBucket, now time.Time) []sessionQuotaWindow {
	out := []sessionQuotaWindow{}
	for _, bucket := range buckets {
		for _, w := range bucket.Windows {
			used := w.UsedPercent
			if !w.Unlimited && (used != used) { // NaN
				continue
			}
			if used < 0 {
				used = 0
			}
			if used > 100 {
				used = 100
			}
			view := sessionQuotaWindow{
				Bucket: strings.TrimSpace(bucket.Name), Window: sessionQuotaWindowName(w),
				WindowMinutes: w.WindowDurationMins, Unlimited: w.Unlimited,
			}
			if w.Unlimited {
				view.RemainingPercent, view.Level = 100, "ok"
			} else {
				view.UsedPercent, view.RemainingPercent, view.Level = used, 100-used, quotaLevelOf(used)
			}
			if w.ResetsAt > 0 {
				reset := time.Unix(w.ResetsAt, 0).UTC()
				view.ResetsAt = &reset
				if !w.Unlimited {
					view.ProjectedOutAt = quotaProjectedOutAt(used, w.WindowDurationMins, reset, now)
				}
			}
			out = append(out, view)
		}
	}
	return out
}

var quotaLevelRank = map[string]int{"critical": 2, "low": 1, "ok": 0}

func unixOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

// sortQuotaWindowsByUrgency：第一项就是「最快用完」的那一项。规则与网页 compareQuotaUrgency 一致：
// 不限量最后 → 已用完最先（都用完时恢复最晚的先）→ 水位档高的先 → 预计在重置前用完的先、越早越先
// → 剩余比例少的先 → 重置更晚的先。
func sortQuotaWindowsByUrgency(ws []sessionQuotaWindow) {
	sort.SliceStable(ws, func(i, j int) bool {
		a, b := ws[i], ws[j]
		if a.Unlimited != b.Unlimited {
			return !a.Unlimited
		}
		aOut, bOut := a.RemainingPercent <= 0, b.RemainingPercent <= 0
		if aOut != bOut {
			return aOut
		}
		if aOut && bOut {
			return unixOrZero(a.ResetsAt) > unixOrZero(b.ResetsAt)
		}
		if a.Level != b.Level {
			return quotaLevelRank[a.Level] > quotaLevelRank[b.Level]
		}
		if (a.ProjectedOutAt == nil) != (b.ProjectedOutAt == nil) {
			return a.ProjectedOutAt != nil
		}
		if a.ProjectedOutAt != nil && !a.ProjectedOutAt.Equal(*b.ProjectedOutAt) {
			return a.ProjectedOutAt.Before(*b.ProjectedOutAt)
		}
		if a.RemainingPercent != b.RemainingPercent {
			return a.RemainingPercent < b.RemainingPercent
		}
		return unixOrZero(a.ResetsAt) > unixOrZero(b.ResetsAt)
	})
}
