package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const dshAskAccepted = "问题已交给用户，回答会作为下一条消息发来"
const toolDSHAskUser = "kite_ask_user"

type dshAskInput struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
	Multi    bool     `json:"multi"`
}

func dshAskTool() mcpTool {
	return mcpTool{Name: toolDSHAskUser, Annotations: sessiontools.Mutating(),
		Description: "向用户提问并立即继续工作。回答会作为下一条消息发来；不等待用户。",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false,
			"required": []string{"question", "options", "multi"},
			"properties": map[string]any{
				"question": map[string]any{"type": "string", "minLength": 1, "maxLength": 8192},
				"options":  map[string]any{"type": "array", "minItems": 1, "maxItems": 16, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 1024}},
				"multi":    map[string]any{"type": "boolean"},
			}}}
}

// MCP request ids are not ACP toolCallIds. The ACP tool notification supplies this identity.
func dshAskView(toolCallID string, in dshAskInput) (dshWaitView, error) {
	waitID := "ask-" + toolCallID
	if toolCallID == "" {
		return dshWaitView{}, errors.New("dsh: tool call id required")
	}
	if _, err := wire.ReplyDeliveryID(waitID, 1); err != nil {
		return dshWaitView{}, err
	}
	if strings.TrimSpace(in.Question) == "" || len([]rune(in.Question)) > 8192 || len(in.Options) == 0 || len(in.Options) > 16 {
		return dshWaitView{}, errors.New("dsh: invalid question")
	}
	v := dshWaitView{WaitID: waitID, Kind: dshWaitAsk, Title: in.Question, Multi: in.Multi, Free: true, WaitQueued: true}
	for i, label := range in.Options {
		if strings.TrimSpace(label) == "" || len([]rune(label)) > 1024 {
			return dshWaitView{}, errors.New("dsh: invalid option")
		}
		v.Options = append(v.Options, dshWaitOption{ID: strconv.Itoa(i + 1), Label: label})
	}
	return v, nil
}

// SF9: original question followed by selected option text, in the offered order.
// Validate the entire selection before constructing the message; never send a partial answer.
func dshAskReply(v dshWaitView, selected []string) (string, error) {
	if len(selected) == 0 || (!v.Multi && len(selected) != 1) {
		return "", fmt.Errorf("%w: invalid answer", errDSHBadValue)
	}
	chosen := make(map[string]bool, len(selected))
	for _, id := range selected {
		if chosen[id] {
			return "", fmt.Errorf("%w: duplicate answer", errDSHBadValue)
		}
		chosen[id] = true
	}
	var labels []string
	for _, o := range v.Options {
		if chosen[o.ID] {
			labels = append(labels, o.Label)
			delete(chosen, o.ID)
		}
	}
	if len(chosen) != 0 {
		return "", fmt.Errorf("%w: option not offered", errDSHBadValue)
	}
	return v.Title + "\n" + strings.Join(labels, "、"), nil
}

func decodeDSHAskInput(raw json.RawMessage) (dshAskInput, error) {
	var in dshAskInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return in, errors.New("dsh: invalid arguments")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return in, err
	}
	var multi *bool
	if err := json.Unmarshal(fields["multi"], &multi); err != nil || multi == nil {
		return in, errors.New("dsh: multi required")
	}
	_, err := dshAskView("validate", in)
	return in, err
}

// Discovery uses the authenticated spawn identity: DSH caches tools during
// handshake, before its port is registered. Invocation additionally needs a live port.
// This does not add ask_user to the shared worker/headless allowlist.
type dshQuestionProvider interface{ dshQuestionSession(string) bool }

func (s *mcpServer) dshAskAvailable(ctx context.Context) bool {
	ident := mcpIdentityFrom(ctx)
	sid := mcpSessionIDFrom(ctx)
	return ident != nil && ident.sessionID == sid && s.identities.lookup(sid) == ident && ident.isDSHAskEligible()
}
func (l *RelayLink) dshQuestionSession(sid string) bool {
	if l.sup == nil || sid == "" {
		return false
	}
	l.sup.mu.Lock()
	defer l.sup.mu.Unlock()
	meta, ok := l.sup.sessMeta[sid]
	if !ok || meta.vendor != "deepseek-harness" || meta.transport != wire.SessionTransportACP {
		return false
	}
	_, ok = l.sup.sessions[sid].(*acpSession)
	return ok
}
func (s *mcpServer) callDSHAsk(ctx context.Context, raw json.RawMessage) toolResult {
	provider, ok := s.del.(dshQuestionProvider)
	if !s.dshAskAvailable(ctx) || !ok || !provider.dshQuestionSession(mcpSessionIDFrom(ctx)) {
		return textResult("dsh: question tool unavailable", true)
	}
	if _, err := decodeDSHAskInput(raw); err != nil {
		return textResult("dsh: invalid question", true)
	}
	// ACP tool_call supplies the actual toolCallId and opens P1a's persistent Queued wait.
	// Never use the MCP request id or wait synchronously for the user's answer.
	return textResult(dshAskAccepted, false)
}

func dshAskFromTool(toolCallID, title string, raw json.RawMessage) (dshWaitView, error) {
	if title != "mcp__"+mcpServerName+"__kite_ask_user" && title != "mcp__"+legacyKiteMCPServerName+"__ask_user" && title != "mcp__"+legacyMCPServerName+"__ask_user" {
		return dshWaitView{}, errors.New("dsh: not the Kite question tool")
	}
	in, err := decodeDSHAskInput(raw)
	if err != nil {
		return dshWaitView{}, err
	}
	return dshAskView(toolCallID, in)
}

// REPL answers enter the same relay handler as cards/MCP, so the durable INSERT owns
// the first-answer decision. Keep the daemon wait open until the reply is delivered.
func (l *RelayLink) answerDSHAskFromREPL(sessionID, waitID string, ids []string) error {
	s := l.sup.acpSessionFor(sessionID)
	if s == nil {
		return errDSHClosed
	}
	s.mu.Lock()
	w := s.waits[waitID]
	if w == nil {
		s.mu.Unlock()
		return errDSHAnswerTaken
	}
	var picks []int
	for _, id := range ids {
		found := false
		for i, o := range w.options {
			if o.OptionID == id {
				picks = append(picks, i)
				found = true
				break
			}
		}
		if !found {
			s.mu.Unlock()
			return errDSHBadValue
		}
	}
	s.mu.Unlock()
	raw, err := json.Marshal(map[string]any{"sessionId": sessionID, "menuId": waitID, "optionIndexes": picks})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
	defer cancel()
	response, err := l.ActionCall(ctx, sessionID, sessiontools.Menu, raw)
	if err != nil {
		return err
	}
	if response.Status != wire.ActionToolStatusOK {
		if response.ErrorCode == wire.ConvReasonAnswerTaken {
			return errDSHAnswerTaken
		}
		return errors.New(response.ErrorCode)
	}
	return nil
}
