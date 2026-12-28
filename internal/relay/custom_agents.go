package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const (
	decisionKindCustomAgent   = "custom_agent"
	customAgentDecisionPrefix = "ca_"
)

type customAgentChange struct {
	MachineID   string   `json:"machineId"`
	Op          string   `json:"op"`
	ID          string   `json:"id,omitempty"`
	Name        string   `json:"name,omitempty"`
	Command     []string `json:"command,omitempty"`
	ExpectedRev *int64   `json:"expectedRev,omitempty"`
	Key         string   `json:"idempotencyKey,omitempty"`
}

type customAgentDecisionPayload struct {
	MachineID   string   `json:"machineId"`
	MachineName string   `json:"machineName"`
	Op          string   `json:"op"`
	ID          string   `json:"id,omitempty"`
	Name        string   `json:"name"`
	Command     []string `json:"command"`
}

type customAgentDecisionContext struct {
	Change  customAgentChange          `json:"change"`
	Payload customAgentDecisionPayload `json:"payload"`
}

type customAgentWait struct {
	machine string
	result  chan wire.CustomAgentResult
}

// customAgentWaitStore correlates only active requests. The waiting caller removes its slot.
type customAgentWaitStore struct {
	mu    sync.Mutex
	waits map[string]customAgentWait
}

func (s *customAgentWaitStore) register(id string, wait customAgentWait) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waits == nil {
		s.waits = make(map[string]customAgentWait)
	}
	if _, exists := s.waits[id]; exists {
		return false
	}
	s.waits[id] = wait
	return true
}

func (s *customAgentWaitStore) remove(id string) {
	s.mu.Lock()
	delete(s.waits, id)
	s.mu.Unlock()
}

func (s *customAgentWaitStore) reply(machine string, result wire.CustomAgentResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wait, ok := s.waits[result.RequestID]; ok && wait.machine == machine {
		select {
		case wait.result <- result:
		default:
		}
	}
}

func (a *App) customAgentMachine(actor, machineID string, origin auditOrigin) (Machine, error) {
	owner, err := a.ownsMachineStrictChecked(actor, machineID)
	if err != nil {
		return Machine{}, errors.New("request_unavailable")
	}
	check := AuditEntry{Kind: AuditShellOpen, Actor: actor, MachineID: machineID, Target: "custom_agent"}
	if !owner || isDevEscapeActor(actor) {
		check.Result = "denied"
		a.audit.Log(origin.entry(check))
		return Machine{}, errors.New("shell_owner_only")
	}
	if _, active, err := lookupMachineScope(a.authn, machineID); err != nil || !active {
		return Machine{}, errors.New("request_unavailable")
	}
	machine, found := a.registry.Get(machineID)
	if !found || !a.hub.DaemonOnline(machineID) {
		return Machine{}, errors.New("machine_offline")
	}
	if machine.ShellEnabled != nil && !*machine.ShellEnabled {
		check.Result = "denied"
		a.audit.Log(origin.entry(check))
		return Machine{}, errors.New("shell_disabled")
	}
	if machine.CustomAgentsRev == nil {
		return Machine{}, errors.New("daemon_upgrade")
	}
	return machine, nil
}

func (a *App) applyCustomAgentChange(ctx context.Context, actor string, change customAgentChange, origin auditOrigin) (any, error) {
	if strings.TrimSpace(change.Key) == "" || (change.Op != "upsert" && change.Op != "remove") ||
		(change.Op == "remove" && change.ID == "") {
		return nil, errors.New("custom_agent_invalid")
	}
	data, err := json.Marshal(change)
	if err != nil {
		return nil, errors.New("custom_agent_invalid")
	}
	return a.sessionCommands.run(ctx, actor, "custom_agent", sessionToolArgs{Key: change.Key, Text: string(data)}, func() (any, error) {
		unlock := a.lockMachineLifecycle(change.MachineID)
		defer unlock()
		machine, err := a.customAgentMachine(actor, change.MachineID, origin)
		if err != nil {
			return nil, err
		}
		rev := *machine.CustomAgentsRev
		if change.ExpectedRev != nil {
			rev = *change.ExpectedRev
		}
		digest := sha256.Sum256([]byte(actor + "\x00" + change.MachineID + "\x00" + change.Key))
		requestID := hex.EncodeToString(digest[:])
		result, err := a.requestCustomAgentChange(ctx, change, requestID, rev, false)
		if err != nil {
			return nil, err
		}
		a.audit.Log(origin.entry(AuditEntry{
			Kind: AuditShellOpen, MachineID: change.MachineID, Actor: actor,
			Target: "custom_agent:" + result.ID, Result: "ok", Detail: change.Op,
		}))
		return gin.H{"ok": true, "id": result.ID, "rev": result.Rev}, nil
	})
}

func (a *App) requestCustomAgentChange(ctx context.Context, change customAgentChange, requestID string, rev int64, validateOnly bool) (wire.CustomAgentResult, error) {
	wait := customAgentWait{machine: change.MachineID, result: make(chan wire.CustomAgentResult, 1)}
	if !a.customAgentWaits.register(requestID, wait) {
		return wire.CustomAgentResult{}, errors.New("command_in_progress")
	}
	defer a.customAgentWaits.remove(requestID)

	request := wire.CustomAgentSet{
		RequestID: requestID, Op: change.Op, ExpectedRev: rev, ValidateOnly: validateOnly,
		Agent: wire.CustomAgent{ID: change.ID, Display: change.Name, Argv: change.Command},
	}
	frame, err := wire.NewFrame(wire.TypeCustomAgentSet, request)
	if err != nil {
		return wire.CustomAgentResult{}, errors.New("custom_agent_invalid")
	}
	if !a.hub.SendToDaemon(change.MachineID, frame) {
		return wire.CustomAgentResult{}, errors.New("machine_offline")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case result := <-wait.result:
		if !result.OK {
			if result.Code == "" {
				return wire.CustomAgentResult{}, errors.New("request_unavailable")
			}
			return wire.CustomAgentResult{}, errors.New(result.Code)
		}
		return result, nil
	case <-waitCtx.Done():
		return wire.CustomAgentResult{}, errors.New("request_unavailable")
	}
}

func (a *App) onCustomAgentResult(machineID string, frame wire.Frame) {
	var result wire.CustomAgentResult
	if frame.Decode(&result) != nil {
		return
	}
	a.customAgentWaits.reply(machineID, result)
}

func (a *App) postCustomAgent(c *gin.Context) {
	var request struct {
		ID      string   `json:"id,omitempty"`
		Name    string   `json:"name"`
		Command []string `json:"command"`
		Key     string   `json:"idempotencyKey"`
	}
	if c.ShouldBindJSON(&request) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "custom_agent_invalid"})
		return
	}
	a.writeCustomAgentChange(c, customAgentChange{
		MachineID: c.Param("id"), Op: "upsert", ID: request.ID, Name: request.Name, Command: request.Command, Key: request.Key,
	})
}

func (a *App) deleteCustomAgent(c *gin.Context) {
	a.writeCustomAgentChange(c, customAgentChange{
		MachineID: c.Param("id"), Op: "remove", ID: c.Param("agentId"), Key: c.Query("idempotencyKey"),
	})
}

func (a *App) writeCustomAgentChange(c *gin.Context, change customAgentChange) {
	actor, origin := webActor(c), originFromGin(c)
	_, err := a.customAgentMachine(actor, change.MachineID, origin)
	var result any
	if err == nil {
		result, err = a.applyCustomAgentChange(c.Request.Context(), actor, change, origin)
	}
	if err == nil {
		c.JSON(http.StatusOK, result)
		return
	}
	code := err.Error()
	status := http.StatusBadRequest
	switch code {
	case "shell_owner_only", "shell_disabled":
		status = http.StatusForbidden
	case "daemon_upgrade", "machine_offline", "rev_conflict", "idempotency_conflict", "command_in_progress":
		status = http.StatusConflict
	case "request_unavailable":
		status = http.StatusServiceUnavailable
	}
	c.JSON(status, gin.H{"code": code})
}

func (a *App) proposeCustomAgentChange(ctx context.Context, caller agentCredential, tool string, raw json.RawMessage) (any, error) {
	var change customAgentChange
	op := "upsert"
	if tool == sessiontools.RemoveCustomAgent {
		op = "remove"
	}
	if jsonx.DecodeStrict(raw, &change) != nil || change.Op != "" || change.MachineID == "" ||
		change.ExpectedRev == nil || *change.ExpectedRev < 0 || strings.TrimSpace(change.Key) == "" || len(change.Key) > 160 ||
		(op == "remove" && (change.ID == "" || change.Name != "" || change.Command != nil)) {
		return nil, errors.New("custom_agent_invalid")
	}
	change.Op = op
	origin := workbenchOrigin(ctx, caller.ID)
	if !a.agentMachineAllowed(caller, change.MachineID) {
		a.audit.Log(origin.entry(AuditEntry{Kind: AuditShellOpen, Actor: caller.Owner,
			MachineID: change.MachineID, Result: "denied", Target: "custom_agent"}))
		return nil, errors.New("permission_denied")
	}
	if a.decisions == nil {
		return nil, errors.New("request_unavailable")
	}
	sum := sha256.Sum256([]byte(caller.Owner + "\x00" + change.Key))
	decisionID := customAgentDecisionPrefix + hex.EncodeToString(sum[:24])
	change.Key = ""
	if existing, found, err := a.decisions.GetDecision(ctx, caller.Owner, decisionID); err != nil {
		return nil, errors.New("request_unavailable")
	} else if found {
		return a.customAgentDecisionResult(ctx, existing, change)
	}
	machine, err := a.customAgentMachine(caller.Owner, change.MachineID, origin)
	if err != nil {
		return nil, err
	}
	if _, err := a.requestCustomAgentChange(ctx, change, "validate-"+rand.Text(), *change.ExpectedRev, true); err != nil {
		return nil, err
	}
	payload := customAgentDecisionPayload{
		MachineID: change.MachineID, MachineName: machineLabel(machine), Op: op,
		ID: change.ID, Name: change.Name, Command: change.Command,
	}
	if op == "remove" {
		payload.Command = []string{}
		for _, item := range machine.ReportedAgents {
			if item.Custom != nil && item.Custom.ID == change.ID {
				payload.Name, payload.Command = item.Custom.Display, item.Custom.Argv
				break
			}
		}
	}
	encoded, err := json.Marshal(customAgentDecisionContext{Change: change, Payload: payload})
	if err != nil {
		return nil, errors.New("custom_agent_invalid")
	}
	review := wire.ReviewRequest{
		ReqID: decisionID, MachineID: change.MachineID, Question: agenttext.T(agenttext.ZH, "custom_agent.confirm", nil),
		Context: string(encoded), Persistent: true,
		Options: relayChoiceLabels(decisionKindCustomAgent),
	}
	decision, created, err := a.recordReviewDecision(ctx, caller.Owner, review, caller.ID, caller.Name)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if created {
		a.emitDecisionNotice(decision)
	}
	return a.customAgentDecisionResult(ctx, decision, change)
}

func (a *App) customAgentDecisionResult(ctx context.Context, decision AgentDecision, requested customAgentChange) (any, error) {
	var frozen customAgentDecisionContext
	if json.Unmarshal([]byte(decision.Context), &frozen) != nil {
		return nil, errors.New("request_unavailable")
	}
	before, _ := json.Marshal(frozen.Change)
	after, _ := json.Marshal(requested)
	if string(before) != string(after) {
		return nil, errors.New("idempotency_conflict")
	}
	switch {
	case decision.Status == decisionPending:
		return gin.H{"status": "confirmation_required", "code": "confirmation_required", "decisionId": decision.ID}, nil
	case decision.Status == decisionAnswered && !relayChoiceIs(decision, "approve"):
		return nil, errors.New("user_declined")
	case decision.Status == decisionAnswered:
		receipt, found, err := a.sessionCommands.lookup(ctx, sessionCommandID(decision.Owner, decision.ID))
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if found && receipt.Error == "" {
			return receipt.Result, nil
		}
		if found && receipt.Error != codeCommandInProgress {
			return nil, receipt.toolError()
		}
		return nil, commandInProgressError()
	default:
		return gin.H{"status": decision.Status, "decisionId": decision.ID}, nil
	}
}

func (a *App) settleCustomAgentDecision(ctx context.Context, decision AgentDecision) {
	if !strings.HasPrefix(decision.ID, customAgentDecisionPrefix) ||
		decision.Status != decisionAnswered || decision.ResolvedBy != decisionByUser ||
		!relayChoiceIs(decision, "approve") {
		return
	}
	var frozen customAgentDecisionContext
	if json.Unmarshal([]byte(decision.Context), &frozen) != nil || frozen.Change.ExpectedRev == nil {
		return
	}
	frozen.Change.Key = decision.ID
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_, _ = a.applyCustomAgentChange(runCtx, decision.Owner, frozen.Change, auditOrigin{Via: "source=custom_agent_decision"})
}
