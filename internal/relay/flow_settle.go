package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// A flow call is an ops_calls row with via='flow'. Its result is recorded here
// only, whether it came back from the call itself or from reconciliation.

const flowOutputMaxBytes = 8 << 10

// flowOutputTooLarge is the code of a call that was carried out but whose values
// for later steps do not fit. The step has failed; the call has not.
const flowOutputTooLarge = "flow_output_too_large"

// flowCostRunOpenSQL matches a spending call of a run that has not ended. Its
// outcome is still looked for, and its arguments kept, however long ago it was.
const flowCostRunOpenSQL = `(via='flow' AND risk='cost' AND EXISTS(SELECT 1 FROM app_flow_runs r
	WHERE r.id=ops_calls.flow_run_id AND r.active_key IS NOT NULL))`

// flowUnsentError marks a failure from before anything left the relay. Only such
// a failure, or a plugin's notCreated, proves that a spending call made nothing.
type flowUnsentError struct{ err error }

func (e flowUnsentError) Error() string { return e.err.Error() }
func (e flowUnsentError) Unwrap() error { return e.err }

// flowUnsent marks err for a flow call and leaves it alone for any other.
func flowUnsent(call opsCall, err error) error {
	if call.Via != "flow" || err == nil {
		return err
	}
	return flowUnsentError{err}
}

type flowCreated struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type flowReply struct {
	isError, notCreated, truncated bool
	content                        map[string]any // nil without a structuredContent object
	created                        []flowCreated
}

func readFlowReply(raw json.RawMessage) flowReply {
	var reply flowReply
	var body struct {
		IsError bool            `json:"isError"`
		Content json.RawMessage `json:"structuredContent"`
		Meta    struct {
			Truncated bool `json:"kite/truncated"`
		} `json:"_meta"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return reply
	}
	reply.isError, reply.truncated = body.IsError, body.Meta.Truncated
	decoder := json.NewDecoder(strings.NewReader(string(body.Content)))
	decoder.UseNumber()
	_ = decoder.Decode(&reply.content)
	reply.notCreated = reply.content["notCreated"] == true
	items, _ := reply.content["created"].([]any)
	for _, item := range items {
		fields, _ := item.(map[string]any)
		kind, _ := fields["kind"].(string)
		id, _ := fields["id"].(string)
		if kind != "" && id != "" {
			reply.created = append(reply.created, flowCreated{Kind: kind, ID: id})
		}
	}
	return reply
}

// flowCallStatus is opsResultStatus with the two rules of a flow call: what was
// never sent has failed, and a spending call has otherwise failed only when the
// plugin says it created nothing.
func flowCallStatus(risk string, raw json.RawMessage, reply flowReply, callErr error) (string, string) {
	var unsent flowUnsentError
	if errors.As(callErr, &unsent) {
		return "failed", opsFailureCode(callErr)
	}
	status, code := opsResultStatus(risk, raw, callErr)
	if risk != "cost" {
		return status, code
	}
	switch {
	case reply.isError && reply.notCreated && len(reply.created) == 0:
		if status != "failed" {
			status, code = "failed", "ops_upstream_rejected"
		}
	case status == "failed" || status == "succeeded" &&
		(reply.content == nil || reply.truncated || reply.notCreated && len(reply.created) > 0):
		status, code = "unknown", "ops_outcome_unknown"
	}
	return status, code
}

// settleFlowCall records a result of a flow call. It takes the whole result and
// needs no lease: an old process holds what really happened. The first settled
// outcome stands, and a later one only adds what it created. It locks the call
// row only; the run, its steps and its budget belong to the executor.
func (a *App) settleFlowCall(ctx context.Context, callID string, raw json.RawMessage, callErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	store := a.opsCalls()
	call, err := store.get(ctx, callID)
	if err != nil {
		return err
	}
	if call.Via != "flow" {
		return mcpFailure("mcp_input_invalid", "")
	}
	reply := readFlowReply(raw)
	status, code := flowCallStatus(call.Risk, raw, reply, callErr)
	retain := a.opsRetainsArgs(ctx, call, status)
	en := a.accountAgentLocale(call.Member) == agenttext.EN
	var settled bool
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		settled = false
		locked, err := lockOpsCallTx(ctx, tx, callID)
		if err != nil {
			return err
		}
		if err := addFlowCreatedTx(ctx, tx, callID, reply.created); err != nil {
			return err
		}
		if locked.Status != "running" && (locked.Status != "unknown" || status == "unknown") {
			call = locked
			return nil
		}
		call, settled = locked, true
		call.Status, call.Code, call.FinishedAt, call.retainArgs = status, code, mcpNow(), retain
		call.Result = boundOpsResult(raw, en, opsResultMaxBytes)
		output, err := flowOutputTx(ctx, tx, call, reply.content)
		if err != nil {
			return err
		}
		if len(output) > flowOutputMaxBytes {
			call.Code, output = flowOutputTooLarge, nil
		}
		if err := setFlowOutputTx(ctx, tx, callID, output); err != nil {
			return err
		}
		return settleOpsCall(ctx, tx, call, locked.Status)
	})
	if err == nil && settled {
		a.logOpsCallToAction(ctx, call)
		a.emitOpsSettlement(ctx, call.ID)
	}
	return err
}

// settleFlowReconcile hands a reconciliation answer to settleFlowCall in the
// shape of a tool result. "Still unknown" proves nothing but may name what was
// created. It reports whether the answer was written down.
func (a *App) settleFlowReconcile(ctx context.Context, callID, status string, result json.RawMessage, notCreated bool) bool {
	content := map[string]json.RawMessage{}
	_ = json.Unmarshal(result, &content)
	if content == nil {
		content = map[string]json.RawMessage{}
	}
	if notCreated {
		content["notCreated"] = json.RawMessage("true")
	}
	var callErr error
	switch status {
	case "succeeded":
	case "failed":
		callErr = addonProblem{Code: "ops_upstream_rejected"}
	case "unknown":
		callErr = addonProblem{Code: "ops_outcome_unknown"}
	default:
		return false
	}
	raw, err := json.Marshal(map[string]any{"content": []any{}, "structuredContent": content, "isError": status == "failed"})
	if err == nil {
		err = a.settleFlowCall(ctx, callID, raw, callErr)
	}
	if err != nil {
		a.log.Warn("unable to record a reconciled flow call", zap.String("callId", callID), zap.Error(err))
	}
	return err == nil
}

// flowOutputTx picks from a successful result the paths that later steps read
// with $from, keyed by path. A spending call also keeps releaseAt when the
// plugin returned one; a missing value stays missing.
func flowOutputTx(ctx context.Context, tx *sql.Tx, call opsCall, content map[string]any) ([]byte, error) {
	if call.Status != "succeeded" {
		return nil, nil
	}
	var stepID, definition string
	err := tx.QueryRowContext(ctx, `SELECT s.step_id,v.definition FROM app_flow_run_steps s
		JOIN app_flow_runs r ON r.id=s.run_id JOIN app_flow_versions v ON v.flow_id=r.flow_id AND v.version=r.version
		WHERE s.run_id=? AND s.call_id=?`, call.FlowRunID, call.ID).Scan(&stepID, &definition)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	paths := flowFromPaths(definition, stepID)
	if call.Risk == "cost" {
		paths = append(paths, "releaseAt")
	}
	output := map[string]any{}
	for _, path := range paths {
		if value, ok := flowValue(content, path); ok {
			output[path] = value
		}
	}
	if len(output) == 0 {
		return nil, nil
	}
	return json.Marshal(output)
}

// flowFromPaths lists the paths of one step that a definition refers to. A
// definition that cannot be read yields none: the result is recorded anyway.
func flowFromPaths(definition, stepID string) []string {
	var tree any
	if stepID == "" || json.Unmarshal([]byte(definition), &tree) != nil {
		return nil
	}
	var paths []string
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			if from, ok := value["$from"].(string); ok {
				if path, found := strings.CutPrefix(from, stepID+"."); found && !slices.Contains(paths, path) {
					paths = append(paths, path)
				}
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(tree)
	return paths
}

func flowValue(node any, path string) (any, bool) {
	for part := range strings.SplitSeq(path, ".") {
		switch value := node.(type) {
		case map[string]any:
			child, ok := value[part]
			if !ok {
				return nil, false
			}
			node = child
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(value) {
				return nil, false
			}
			node = value[i]
		default:
			return nil, false
		}
	}
	return node, true
}
