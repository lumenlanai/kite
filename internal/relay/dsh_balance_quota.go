package relay

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type dshBalanceEntry struct {
	resp      wire.AgentQuotaResponse
	lastGood  wire.AgentQuotaResponse
	at        time.Time
	lastForce time.Time
	inFlight  chan struct{}
}

type dshBalanceKey struct {
	owner   string
	machine string
	source  wire.AgentKeySource
	version wire.AgentKeyVersion
}

type readinessBalanceScope struct {
	dshBalanceKey
	checkID string
}

func (a *App) deepSeekQuota(ctx context.Context, owner, machine string, force bool) wire.AgentQuotaResponse {
	response := wire.AgentQuotaResponse{
		MachineID: machine, Agent: "deepseek", Vendor: "deepseek-harness",
		Status: wire.AgentQuotaStatusUnavailable, ErrorCode: "probe_failed", Message: "DeepSeek balance could not be read",
	}
	actual, owned, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !owned || actual != owner {
		response.ErrorCode, response.Message = "not_machine_owner", "Only the machine owner can read its quota"
		return response
	}
	if a.teamPolicy().TeamWorkspaceMachine(machine) {
		response.Status, response.ErrorCode, response.Message = wire.AgentQuotaStatusUnsupported, "team_billing", "Team billing applies"
		return response
	}
	coord := a.agentReadiness
	if coord == nil {
		return response
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	plan, code := a.dshKeyPlan(ctx, owner, machine, "readinessProbe")
	if code != "" {
		_, item, _ := readinessKeyGap(code)
		if item.ID == wire.ReadinessKeyBound && item.State == wire.ReadinessFailed {
			response.ErrorCode, response.Message = "key_missing", "DeepSeek key is missing"
		}
		return response
	}
	key := dshBalanceKey{owner: owner, machine: machine, source: plan.Source}
	if plan.Version != nil {
		key.version = *plan.Version
	}
	now := time.Now()
	coord.mu.Lock()
	entry := coord.dshBalance[key]
	if entry.inFlight != nil {
		coord.mu.Unlock()
		select {
		case <-entry.inFlight:
			coord.mu.Lock()
			current := coord.dshBalance[key]
			coord.mu.Unlock()
			if !current.at.IsZero() {
				current.resp.Cached = true
				return current.resp
			}
		case <-ctx.Done():
		}
		return response
	}
	if !force && now.Sub(entry.at) < sessionQuotaRefreshAfter ||
		force && now.Sub(entry.lastForce) < 30*time.Second {
		coord.mu.Unlock()
		entry.resp.Cached = true
		if entry.resp.Stale && now.Sub(time.UnixMilli(entry.resp.FetchedAtMs)) >= 30*time.Minute {
			entry.resp.Balances, entry.resp.FetchedAtMs, entry.resp.Stale = nil, 0, false
		}
		return entry.resp
	}
	if coord.dshBalance == nil {
		coord.dshBalance = make(map[dshBalanceKey]dshBalanceEntry)
	}
	entry.inFlight = make(chan struct{})
	if force {
		entry.lastForce = now
	}
	// Retire readings for old owners or bindings once the current scope is known.
	for known, previous := range coord.dshBalance {
		if known.machine == machine && known != key && previous.inFlight == nil {
			delete(coord.dshBalance, known)
		}
	}
	coord.dshBalance[key] = entry
	scope := coord.balanceScope[machine]
	coord.mu.Unlock()

	result, found, err := coord.store.Get(ctx, machine, "deepseek")
	hasFreshBalance := err == nil && found && result.CheckID == scope.checkID && scope.dshBalanceKey == key && result.CheckedAt > 0 &&
		now.Sub(time.UnixMilli(result.CheckedAt)) < sessionQuotaRefreshAfter &&
		slices.ContainsFunc(result.Items, func(item wire.ReadinessItem) bool {
			return item.ID == wire.ReadinessBalance && item.Detail != nil
		})
	if !hasFreshBalance {
		result, err = a.checkAgentReadinessMode(ctx, owner, machine, "deepseek", readinessBalanceView)
	}
	if err == nil {
		for _, item := range result.Items {
			switch {
			case item.ID == wire.ReadinessKeyBound && item.State == wire.ReadinessFailed:
				response.ErrorCode, response.Message = "key_missing", "DeepSeek key is missing"
			case item.ID == wire.ReadinessKeyValid && item.State == wire.ReadinessFailed && item.Code == wire.DSRErrorKeyInvalid:
				response.ErrorCode, response.Message = "key_invalid", "DeepSeek key is invalid"
			case item.ID == wire.ReadinessBalance && item.Detail != nil &&
				(item.State == wire.ReadinessOK || item.State == wire.ReadinessFailed && item.Code == wire.DSRErrorQuotaExhausted):
				currency, amount := item.Detail.Currency, item.Detail.Amount
				if !agentQuotaCurrency.MatchString(currency) || !agentQuotaAmount.MatchString(amount) {
					continue
				}
				number, _ := strconv.ParseFloat(amount, 64)
				response.Balances = []wire.AgentQuotaBalance{{Currency: currency, Amount: amount, Exhausted: item.State == wire.ReadinessFailed || number <= 0}}
				response.FetchedAtMs = result.CheckedAt
				response.Status, response.ErrorCode, response.Message = wire.AgentQuotaStatusOK, "", ""
			}
		}
	}
	if response.Status == wire.AgentQuotaStatusOK {
		entry.lastGood = response
	} else if len(entry.lastGood.Balances) > 0 && time.Since(time.UnixMilli(entry.lastGood.FetchedAtMs)) < 30*time.Minute {
		response.Balances, response.FetchedAtMs, response.Stale = entry.lastGood.Balances, entry.lastGood.FetchedAtMs, true
	}
	coord.mu.Lock()
	done := entry.inFlight
	entry.resp, entry.at, entry.inFlight = response, time.Now(), nil
	coord.dshBalance[key] = entry
	close(done)
	coord.mu.Unlock()
	return response
}
