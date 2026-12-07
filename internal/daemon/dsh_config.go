package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

func (s *acpSession) setConfigEchoLocked(options []dshConfigOption) {
	options = normalizeDSHOptions(options)
	if s.config == nil {
		s.config = map[string]string{}
	}
	for _, o := range options {
		replaced := false
		for i := range s.configOptions {
			if s.configOptions[i].ID == o.ID {
				s.configOptions[i] = o
				replaced = true
				break
			}
		}
		if !replaced {
			s.configOptions = append(s.configOptions, o)
		}
		value := o.CurrentValue
		if o.ID == dshOptModel {
			value = dshReadinessModelID(value)
		}
		s.config[o.ID] = value
	}
}

// dropEffortIfAbsentLocked：切换模型的回显是完整的当前选项。新模型没有 reasoning_effort（不能调深度）时，
// 上一个模型留下的深度选项与取值必须一起去掉，否则会把旧模型的档位当成新模型的。
func (s *acpSession) dropEffortIfAbsentLocked(echoed []dshConfigOption) {
	echoed = normalizeDSHOptions(echoed)
	for _, o := range echoed {
		if o.ID == dshOptEffort {
			return
		}
	}
	kept := make([]dshConfigOption, 0, len(s.configOptions))
	for _, o := range s.configOptions {
		if o.ID != dshOptEffort {
			kept = append(kept, o)
		}
	}
	s.configOptions = kept
	delete(s.config, dshOptEffort)
}
func (s *acpSession) configValues() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.config[dshOptModel], s.config[dshOptEffort]
}

// Configuration is one operation between turns. The existing FIFO waits until the echoed
// configuration is known; neither a model+depth pair nor a single option can race a prompt.
func (s *acpSession) configure(model, effort string) error {
	return s.configureContext(context.Background(), model, effort)
}

func (s *acpSession) configureContext(parent context.Context, model, effort string) (err error) {
	if model == "" && effort == "" {
		return nil
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.Lock()
	switch {
	case s.state == dshClosed:
		s.mu.Unlock()
		return errDSHClosed
	case s.turnRunningLocked():
		s.mu.Unlock()
		return errDSHTurnRunning
	case s.state != dshIdle:
		s.mu.Unlock()
		return errors.New("dsh: session not ready")
	}
	s.configuring = true
	agentID := s.agentID
	s.mu.Unlock()
	defer s.finishConfig()
	ctx, cancel := context.WithTimeout(parent, wire.SwitchTxMax)
	defer cancel()
	for _, choice := range []struct{ id, value string }{{dshOptModel, model}, {dshOptEffort, effort}} {
		if choice.value == "" {
			continue
		}
		s.mu.Lock()
		raw, ok := dshRawConfigValue(s.configOptions, choice.id, choice.value)
		s.mu.Unlock()
		if !ok {
			if choice.id == dshOptModel {
				return errors.New(wire.SwitchReasonModelNotListed)
			}
			return errors.New(wire.SwitchReasonEffortNotListed)
		}
		options, callErr := setDSHConfigOption(ctx, s.peer, agentID, s.readinessWireConfigID(choice.id), raw, s.isDSH())
		if callErr != nil {
			return callErr
		}
		s.mu.Lock()
		if s.state == dshClosed {
			s.mu.Unlock()
			return errDSHClosed
		}
		s.setConfigEchoLocked(options)
		if choice.id == dshOptModel {
			s.dropEffortIfAbsentLocked(options)
		}
		s.mu.Unlock()
	}
	return nil
}

func (s *acpSession) finishConfig() {
	s.mu.Lock()
	s.configuring = false
	if s.isDSH() && s.modelRawLocked() != s.lastSavedModel {
		s.saveStateLocked()
	}
	cfg := map[string]string{}
	for k, v := range s.config {
		cfg[k] = v
	}
	cb := s.onConfig
	if s.state != dshClosed {
		s.pumpLocked()
	}
	s.mu.Unlock()
	if cb != nil {
		cb(cfg[dshOptModel], cfg[dshOptEffort])
	}
}

func (p *ProcSupervisor) runDSHSwitch(cmd wire.SessionSwitchModel, s *acpSession) (res wire.SessionSwitchResult) {
	res = wire.SessionSwitchResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Outcome: wire.SwitchOutcomeNotApplied}
	if cmd.RequestID == "" || cmd.Model == "" && cmd.Effort == "" || cmd.Model != "" && !wire.DSRModelValueValid("deepseek", cmd.Model) || cmd.Effort != "" && !wire.EffortValueValid(cmd.Effort) {
		return res
	}
	p.switchMu.Lock()
	if done, ok := p.switchDone[cmd.SessionID]; ok && done.RequestID == cmd.RequestID {
		p.switchMu.Unlock()
		return done
	}
	if active, ok := p.switchActive[cmd.SessionID]; ok {
		p.switchMu.Unlock()
		if active == cmd.RequestID {
			res.Outcome = ""
		}
		return res
	}
	if p.switchActive == nil {
		p.switchActive = map[string]string{}
	}
	p.switchActive[cmd.SessionID] = cmd.RequestID
	p.switchMu.Unlock()
	cacheResult := true
	defer func() {
		p.switchMu.Lock()
		delete(p.switchActive, cmd.SessionID)
		if p.switchDone == nil {
			p.switchDone = map[string]wire.SessionSwitchResult{}
		}
		if cacheResult {
			p.switchDone[cmd.SessionID] = res
		}
		p.switchMu.Unlock()
	}()
	err := s.configure(cmd.Model, cmd.Effort)
	res.Model, res.Effort = s.configValues()
	if err == nil {
		res.Outcome = wire.SwitchOutcomeApplied
		return res
	}
	if errors.Is(err, errDSHConfigUnconfirmed) {
		res.Outcome = wire.SwitchOutcomeUnconfirmed
		return res
	}
	if errors.Is(err, errDSHClosed) {
		res.Reason = wire.SwitchReasonSessionEnded
		return res
	}
	if errors.Is(err, errDSHTurnRunning) {
		// No choice was applied. Return the turn-running cause in the existing Reason
		// field and let the same request retry instead of caching a transient refusal.
		res.Reason = "turn_running"
		cacheResult = false
		return res
	}
	if cmd.Model != "" && res.Model == cmd.Model && cmd.Effort != "" {
		res.Outcome = wire.SwitchOutcomePartial
		return res
	}
	if err.Error() == wire.SwitchReasonModelNotListed || err.Error() == wire.SwitchReasonEffortNotListed {
		res.Reason = err.Error()
	}
	return res
}

func (s *acpSession) submitInitial(text, class string) (string, error) {
	sender := &wire.ConvSender{Kind: wire.ConvSenderUser}
	switch class {
	case wire.ConvClassDispatch, wire.ConvClassResume, wire.ConvClassHandoff:
		sender = &wire.ConvSender{Kind: wire.ConvSenderSystem, Class: class}
	}
	return s.submitLocal(text, nil, sender)
}

var dshPermissionModes = map[string]permissionMode{
	"default": {}, "attended": {},
	"readOnly":   {env: []string{"DSH_PERMISSION_MODE=read-only"}},
	"auto":       {env: []string{"DSH_PERMISSION_MODE=workspace-write"}},
	"fullAccess": {env: []string{"DSH_PERMISSION_MODE=danger-full-access"}},
}

// Only permission mapping is shared with the common preflight. DSH has no ttySpec launcher.
func permissionSpecFor(vendor string) ttySpec {
	if row, ok := rowFor(vendor); ok && row.acpPermissions != nil {
		return ttySpec{permissionModes: row.acpPermissions}
	}
	return ttySpecFor(vendor)
}

// configureTeamContext switches a team session to its catalogue selection
// through the same ACP configuration as any other session; the launch patch
// alone does not change the ACP session's current model or depth. A model DSH
// does not list, or a depth the selected model does not offer, is left as is:
// the session still starts and its readback carries the values DSH echoed.
func (s *acpSession) configureTeamContext(ctx context.Context, team daemonext.DSHSelection, selected, effort string) error {
	s.mu.Lock()
	listed := dshConfigValues(s.configOptions, dshOptModel)
	current := s.config[dshOptModel]
	s.mu.Unlock()
	value, ok := dshACPModelValue(team, selected, append(listed, current))
	switch {
	case !ok:
		s.log.Warn("DSH 未列出团队所选模型，按实际模型运行", zap.String("session", s.id), zap.String("model", selected))
	case value != current:
		if err := s.configureContext(ctx, value, ""); err != nil {
			return err
		}
	}
	if effort == "" {
		return nil
	}
	err := s.configureContext(ctx, "", effort)
	if err != nil && err.Error() == wire.SwitchReasonEffortNotListed {
		s.log.Warn("DSH 当前模型没有所选深度，按实际深度运行", zap.String("session", s.id), zap.String("effort", effort))
		return nil
	}
	return err
}

// dshACPModelValue returns the ACP model value DSH listed for a team catalogue
// selection (route/id). DSH lists each model as a JSON pair [provider, id]
// (recorded session/new: ["deepseek-official","deepseek-v4-pro"]); only a value
// DSH actually listed is used.
func dshACPModelValue(team daemonext.DSHSelection, selected string, listed []string) (string, bool) {
	provider, model, ok := team.Model(selected)
	if !ok {
		return "", false
	}
	pair, err := json.Marshal([]string{provider, model.ID})
	if err != nil || !slices.Contains(listed, string(pair)) {
		return "", false
	}
	return string(pair), true
}
