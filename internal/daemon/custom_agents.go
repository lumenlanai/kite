package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

type customAgentReceipt struct {
	RequestHash [sha256.Size]byte      `json:"requestHash"`
	Result      wire.CustomAgentResult `json:"result"`
}

type customAgentsState struct {
	Rev      int64                         `json:"rev"`
	Agents   []wire.CustomAgent            `json:"agents"`
	Receipts map[string]customAgentReceipt `json:"receipts,omitempty"`
}

type customAgentStore struct {
	mu   sync.Mutex
	path string
}

func customAgentsPath() string {
	statePath := tuiSessionsPath()
	if statePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(statePath), "custom-agents.json")
}

func loadCustomAgents(path string) (customAgentsState, error) {
	var state customAgentsState
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(data, &state)
	return state, err
}

func saveCustomAgents(path string, state customAgentsState) error {
	return runtimeAtomicJSON(path, state)
}

func validateCustomAgent(agent wire.CustomAgent) string {
	if agent.Display == "" || !utf8.ValidString(agent.Display) || utf8.RuneCountInString(agent.Display) > 40 ||
		strings.ContainsFunc(agent.Display, unicode.IsControl) || len(agent.Argv) == 0 || agent.Argv[0] == "" {
		return "custom_agent_invalid"
	}
	for _, arg := range agent.Argv {
		if strings.ContainsRune(arg, '\x00') {
			return "custom_agent_invalid"
		}
	}
	bin := agent.Argv[0]
	if !filepath.IsAbs(bin) && filepath.Base(bin) != bin {
		return "custom_agent_invalid"
	}
	for _, vendor := range wire.SupportedVendors {
		if strings.EqualFold(vendor.Display, agent.Display) {
			return "custom_agent_name_taken"
		}
	}
	if _, registered := wire.VendorSpecByName(agent.Display); registered {
		return "custom_agent_name_taken"
	}
	return ""
}

func (s *customAgentStore) handleCustomAgentSet(request wire.CustomAgentSet) wire.CustomAgentResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := wire.CustomAgentResult{RequestID: request.RequestID}
	state, err := loadCustomAgents(s.path)
	if err != nil {
		result.Code = "request_unavailable"
		return result
	}
	result.Rev = state.Rev
	if request.RequestID == "" {
		result.Code = "custom_agent_invalid"
		return result
	}
	content := request
	content.ExpectedRev = 0
	data, err := json.Marshal(content)
	if err != nil {
		result.Code = "custom_agent_invalid"
		return result
	}
	hash := sha256.Sum256(data)
	if receipt, ok := state.Receipts[request.RequestID]; ok && !request.ValidateOnly {
		if receipt.RequestHash == hash {
			return receipt.Result
		}
		result.Code = "idempotency_conflict"
		return result
	}
	if state.Rev != request.ExpectedRev {
		result.Code = "rev_conflict"
		return result
	}
	agent := request.Agent
	index := -1
	if agent.ID != "" {
		if !wire.ValidCustomAgentID(agent.ID) {
			result.Code = "custom_agent_invalid"
			return result
		}
		for i, current := range state.Agents {
			if current.ID == agent.ID {
				index = i
				break
			}
		}
		if index < 0 {
			result.Code = "custom_agent_invalid"
			return result
		}
	}
	switch request.Op {
	case "upsert":
		agent.Display = strings.TrimSpace(agent.Display)
		if code := validateCustomAgent(agent); code != "" {
			result.Code = code
			return result
		}
		for i, existing := range state.Agents {
			if i != index && strings.EqualFold(existing.Display, agent.Display) {
				result.Code = "custom_agent_name_taken"
				return result
			}
		}
		if index < 0 && len(state.Agents) >= wire.CustomAgentLimit {
			result.Code = "custom_agent_limit"
			return result
		}
		if _, found := resolveAgentBin(agent.Argv[0]); !found {
			result.Code = "custom_agent_bin_not_found"
			return result
		}
		if request.ValidateOnly {
			result.OK, result.ID = true, agent.ID
			return result
		}
		if index < 0 {
			agent.ID = newCustomAgentID(state.Agents)
			state.Agents = append(state.Agents, agent)
		} else {
			state.Agents[index] = agent
		}
	case "remove":
		if index < 0 {
			result.Code = "custom_agent_invalid"
			return result
		}
		if request.ValidateOnly {
			result.OK, result.ID = true, agent.ID
			return result
		}
		state.Agents = append(state.Agents[:index], state.Agents[index+1:]...)
	default:
		result.Code = "custom_agent_invalid"
		return result
	}
	previousRev := state.Rev
	state.Rev++
	result.OK, result.ID, result.Rev = true, agent.ID, state.Rev
	if state.Receipts == nil {
		state.Receipts = map[string]customAgentReceipt{}
	}
	state.Receipts[request.RequestID] = customAgentReceipt{RequestHash: hash, Result: result}
	if err := saveCustomAgents(s.path, state); err != nil {
		return wire.CustomAgentResult{RequestID: request.RequestID, Code: "request_unavailable", Rev: previousRev}
	}
	return result
}

func newCustomAgentID(agents []wire.CustomAgent) string {
	for {
		id := "c" + strings.ToLower(rand.Text()[:8])
		available := true
		for _, agent := range agents {
			if agent.ID == id {
				available = false
				break
			}
		}
		if available {
			return id
		}
	}
}

func customAgentRow() agentRow {
	tty := defaultTTYSpec()
	tty.permissionModes = map[string]permissionMode{"default": {}}
	return agentRow{carrier: carrierPTY, tty: tty}
}

func customAgentInfos(state customAgentsState) []wire.AgentInfo {
	agents := make([]wire.AgentInfo, 0, len(state.Agents))
	for _, agent := range state.Agents {
		if !wire.ValidCustomAgentID(agent.ID) || len(agent.Argv) == 0 {
			continue
		}
		path, installed := resolveAgentBin(agent.Argv[0])
		terminal := true
		agents = append(agents, wire.AgentInfo{
			Name: "custom:" + agent.ID, Vendor: "custom", Tier: "custom", Custom: &agent,
			Path: path, Installed: installed, Terminal: &terminal,
			ReportChannel: wire.ReportChannelUnavailable, LeadCapable: wire.LeadCapableNo,
			Caps: &wire.AgentCaps{Status: "quiet", PermissionModes: []string{}},
		})
	}
	return agents
}

func (l *RelayLink) reportedCustomAgents(registered []wire.AgentInfo) wire.AgentsUpdated {
	// 模型取值的写法（键或原生值）在这一处统一定；见 model_key.go。
	registered = l.publishAgents(registered)
	update := wire.AgentsUpdated{Agents: registered}
	if l.customAgents.path == "" || !l.cfg.AllowShell {
		return update
	}
	state, err := loadCustomAgents(l.customAgents.path)
	if err != nil {
		l.log.Warn("读取自定义智能体清单失败")
		return update
	}
	update.CustomAgentsRev = &state.Rev
	update.Agents = append(append([]wire.AgentInfo(nil), registered...), customAgentInfos(state)...)
	return update
}

func (l *RelayLink) handleCustomAgentSet(request wire.CustomAgentSet) {
	result := wire.CustomAgentResult{RequestID: request.RequestID, Code: "scope_denied"}
	if l.customAgents.path != "" && l.cfg.AllowShell {
		result = l.customAgents.handleCustomAgentSet(request)
	}
	if result.OK && !request.ValidateOnly {
		if f, err := wire.NewFrame(wire.TypeAgentsUpdated, l.reportedCustomAgents(l.currentAgents())); err == nil {
			l.emit(f)
		}
	}
	if f, err := wire.NewFrame(wire.TypeCustomAgentResult, result); err == nil {
		l.emit(f)
	}
}

func (p *ProcSupervisor) startCustomAgent(cmd wire.SessionStart, id string) (string, error) {
	fail := func(code string) (string, error) {
		p.emitSessionErrorForRequest(cmd.RequestID, "", code, "", "")
		return "", errors.New(code)
	}
	if !p.cfg.AllowShell || p.cfg.ContainerMode {
		return fail("scope_denied")
	}
	if cmd.ActionProjectID != "" || cmd.ActionWorkOrderID != "" || cmd.ActionRole != "" {
		return fail("agent_not_dispatchable")
	}
	if !wire.ValidCustomAgentID(id) || (cmd.Transport != "" && cmd.Transport != wire.SessionTransportPTY) ||
		cmd.Model != "" || cmd.Effort != "" || (cmd.PermissionMode != "" && cmd.PermissionMode != "default") {
		return fail("custom_agent_invalid")
	}
	state, err := loadCustomAgents(customAgentsPath())
	if err != nil {
		return fail("request_unavailable")
	}
	for _, agent := range state.Agents {
		if agent.ID != id || len(agent.Argv) == 0 {
			continue
		}
		bin, ok := resolveAgentBin(agent.Argv[0])
		if !ok {
			return fail("custom_agent_bin_not_found")
		}
		workspace := cmd.Workspace
		if workspace == "" {
			workspace = p.cfg.Workspace
		}
		workspace, err = canonicalWorkspaceForCommand(workspace, cmd.WorkspacePolicy)
		if err != nil {
			return fail("workspace_invalid")
		}
		sessionID := cmd.RequestedSessionID
		if sessionID == "" {
			sessionID = "s_" + uuid.NewString()
		} else if !validRequestedSessionID(sessionID) {
			return fail("session_id_invalid")
		}
		const vendor = "custom"
		meta := sessionMeta{
			requestID: cmd.RequestID, lifecycleRunID: cmd.RunID, agent: "custom:" + id, vendor: vendor,
			workspace: workspace, startedBy: cmd.StartedBy, transport: wire.SessionTransportPTY,
			cols: clampDim(cmd.Cols), rows: clampDim(cmd.Rows), initialPrompt: cmd.InitialPrompt,
			initialPromptClass: cmd.InitialPromptClass, initialDeliveryID: cmd.InitialDeliveryID,
			appMCPLoaded: true,
		}
		if err := p.bindArbiterStart(sessionID, vendor, cmd); err != nil {
			return "", err
		}
		spec := AgentSpec{Bin: bin, ExtraArgs: agent.Argv[1:]}
		if err := p.spawnPTYSession(sessionID, spec, meta, true, "", meta.cols, meta.rows); err != nil {
			return "", err
		}
		return sessionID, nil
	}
	return fail("custom_agent_invalid")
}
