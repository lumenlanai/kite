package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) requestSSHHostKeyDecision(ctx context.Context, caller agentCredential, s sshServerRecord) (any, error) {
	if s.HostKey.PendingAlgorithm == "" || s.HostKey.PendingFingerprint == "" {
		return nil, errSSHHostUnverified
	}
	payload, err := json.Marshal(ext.ServerAccessPayload{
		Action: ext.ServerAccessActionTrustHostKey, ServerID: s.ServerID, ServerName: s.Name,
		Detail: s.HostKey.PendingAlgorithm + " " + s.HostKey.PendingFingerprint,
	})
	if err != nil {
		return nil, err
	}
	d, _, err := a.recordReviewDecision(ctx, caller.Owner, wire.ReviewRequest{
		ReqID: "sv_" + ids.RandomHex(16), SessionID: callerSessionOf(caller), Question: agenttext.T(agenttext.ZH, "sshsrv.trust.decision", nil),
		Context: string(payload), Persistent: true, ExpireAfterMs: (24 * time.Hour).Milliseconds(),
		Options: []string{agenttext.T(agenttext.ZH, "server.access.trust_host_key", nil),
			agenttext.T(agenttext.ZH, "server.access.reject", nil)},
	}, "ssh-host-key/"+caller.ID, caller.Name)
	if err != nil {
		return nil, err
	}
	a.emitDecisionNotice(d)
	return map[string]any{"decisionId": d.ID}, nil
}

func (a *App) settleSSHServerAccessDecision(ctx context.Context, d AgentDecision) bool {
	if !strings.HasPrefix(d.ID, "sv_") {
		return false
	}
	var p ext.ServerAccessPayload
	if json.Unmarshal([]byte(d.Context), &p) != nil || !sshServerID(p.ServerID) {
		return false
	}
	if p.Action == "command" {
		a.settleSSHCommandDecision(d, p)
		return true
	}
	if !a.sshServersOn || a.sshDB == nil || d.Status != decisionAnswered ||
		p.Action != ext.ServerAccessActionTrustHostKey || !strings.HasPrefix(d.AskerCredential, "ssh-host-key/") ||
		d.Answer != agenttext.T(agenttext.ZH, "server.access.trust_host_key", nil) {
		return true
	}
	algorithm, fp, ok := strings.Cut(p.Detail, " ")
	if !ok || algorithm == "" || !validSSHFingerprint(fp) {
		return true
	}
	s, err := findSSHServer(ctx, a.sshDB, p.ServerID, false)
	if err == nil {
		s, err = a.trustSSHHost(ctx, d.Owner, p.ServerID, wire.SSHServerHostKeyRequest{
			ExpectedVersion: s.Version, Algorithm: algorithm, Fingerprint: fp,
		})
	}
	if err != nil {
		a.audit.Log(AuditEntry{Kind: ext.AuditSSHHostKeyTrust, Actor: d.Owner, Target: p.ServerID, Result: "denied", Detail: errSSHHostUnverified.Error()})
		a.log.Warn(agenttext.T(agenttext.ZH, "sshsrv.trust.not_applied", nil), zap.String("server", p.ServerID), zap.String("decision", d.ID))
		return true
	}
	a.audit.Log(AuditEntry{Kind: ext.AuditSSHHostKeyTrust, Actor: d.Owner, Target: s.ServerID, Result: "ok"})
	return true
}

const sshCommandAsker = "ssh-command/"

// sshApproval is an answered command card that may run exactly once (3.7).
type sshApproval struct {
	owner, asker, server, sum string
}

func sshLedgerKey(asker, server, owner string) string {
	return asker + "\x00" + server + "\x00" + owner
}

// approveSSHCommand returns a non-nil reply when the command must wait for the member's card.
// A decisionId is consumed once and only for the same member, agent, server and command.
func (a *App) approveSSHCommand(ctx context.Context, caller agentCredential, s sshServerRecord, command, decisionID string) (any, error) {
	sum := digest.SHA256Hex(command)
	if decisionID != "" {
		d, found, err := a.decisions.GetDecision(ctx, caller.Owner, decisionID)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		var p ext.ServerAccessPayload
		if !found || !strings.HasPrefix(d.ID, "sv_") || json.Unmarshal([]byte(d.Context), &p) != nil || p.Action != "command" ||
			d.AskerCredential != sshCommandAsker+caller.ID || p.ServerID != s.ServerID || p.CommandDigest != sum {
			return nil, sshAPIError("approval_mismatch")
		}
		switch {
		case d.Status == decisionPending:
			return map[string]any{"error": "approval_required", "decisionId": d.ID}, nil
		case d.Status == decisionAnswered && d.Answer == agenttext.T(agenttext.ZH, "server.access.reject", nil):
			return nil, sshAPIError("approval_rejected")
		}
		a.hostedTerms.mu.Lock()
		approval, ok := a.hostedTerms.approved[d.ID]
		delete(a.hostedTerms.approved, d.ID)
		a.hostedTerms.mu.Unlock()
		if !ok || approval != (sshApproval{owner: caller.Owner, asker: caller.ID, server: s.ServerID, sum: sum}) {
			return nil, sshAPIError("approval_expired")
		}
		return nil, nil
	}
	key := sshLedgerKey(caller.ID, s.ServerID, caller.Owner)
	a.hostedTerms.mu.Lock()
	until, covered := a.hostedTerms.ledger[key]
	if covered && !time.Now().Before(until) {
		delete(a.hostedTerms.ledger, key)
		covered = false
	}
	a.hostedTerms.mu.Unlock()
	if covered {
		return nil, nil
	}
	payload, err := json.Marshal(ext.ServerAccessPayload{Action: "command", ServerID: s.ServerID, ServerName: s.Name,
		Command: command, CommandDigest: sum})
	if err != nil {
		return nil, errSSHInvalid
	}
	d, _, err := a.recordReviewDecision(ctx, caller.Owner, wire.ReviewRequest{
		ReqID: "sv_" + ids.RandomHex(16), SessionID: callerSessionOf(caller),
		Question: agenttext.T(agenttext.ZH, "sshsrv.command.decision", nil), Context: string(payload),
		Persistent: true, ExpireAfterMs: (24 * time.Hour).Milliseconds(),
		Options: []string{agenttext.T(agenttext.ZH, "server.access.allow_once", nil),
			agenttext.T(agenttext.ZH, "server.access.reject", nil), agenttext.T(agenttext.ZH, "server.access.allow30", nil)},
	}, sshCommandAsker+caller.ID, caller.Name)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	a.emitDecisionNotice(d)
	return map[string]any{"error": "approval_required", "decisionId": d.ID}, nil
}

// settleSSHCommandDecision records an allow answer in memory; nothing is written to the database.
func (a *App) settleSSHCommandDecision(d AgentDecision, p ext.ServerAccessPayload) {
	asker, ok := strings.CutPrefix(d.AskerCredential, sshCommandAsker)
	once := d.Answer == agenttext.T(agenttext.ZH, "server.access.allow_once", nil)
	window := d.Answer == agenttext.T(agenttext.ZH, "server.access.allow30", nil)
	if !ok || d.Status != decisionAnswered || !once && !window {
		return
	}
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	if a.hostedTerms.approved == nil {
		a.hostedTerms.approved = make(map[string]sshApproval)
		a.hostedTerms.ledger = make(map[string]time.Time)
	}
	a.hostedTerms.approved[d.ID] = sshApproval{owner: d.Owner, asker: asker, server: p.ServerID, sum: p.CommandDigest}
	if window {
		a.hostedTerms.ledger[sshLedgerKey(asker, p.ServerID, d.Owner)] = time.Now().Add(30 * time.Minute)
	}
}

// forgetSSHLedger drops 30-minute windows after a permission change for a member or a server.
func (a *App) forgetSSHLedger(owner, server string) {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	for key := range a.hostedTerms.ledger {
		parts := strings.SplitN(key, "\x00", 3)
		if len(parts) == 3 && (owner != "" && parts[2] == owner || server != "" && parts[1] == server) {
			delete(a.hostedTerms.ledger, key)
		}
	}
}
