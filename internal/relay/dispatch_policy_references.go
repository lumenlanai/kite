package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// dispatchTierReference 保留供 MCP 定位的结构化编号，不拼进用户文案。
type dispatchTierReference struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	TierKey string `json:"tierKey"`
	Role    string `json:"role,omitempty"`
	TaskID  string `json:"taskId,omitempty"`
}

type dispatchTierInUseError struct {
	hintedError
	References []dispatchTierReference
}

func (e dispatchTierInUseError) Unwrap() error { return e.hintedError }

// checkDispatchTierDeletion 阻止删除被启动设定或有效授权票引用的档位。
func (a *App) checkDispatchTierDeletion(ctx context.Context, owner string, before, next dispatchPolicy) error {
	removed := map[string]bool{}
	for _, t := range before.Tiers {
		if _, found := findDispatchTier(next, t.Key); !found {
			removed[t.Key] = true
		}
	}
	if len(removed) == 0 {
		return nil
	}
	refs := []dispatchTierReference{}
	if a.tasks != nil {
		tasks, err := a.tasks.ListTaskLaunches(ctx, owner)
		if err != nil {
			return errors.New("request_unavailable")
		}
		for _, task := range tasks {
			l := decodeLaunch(task.LaunchJSON)
			if tier, found := selectDispatchTier(before, l.Tier); l.Tier != "" && found && removed[tier.Key] {
				refs = append(refs, dispatchTierReference{Kind: "action", ID: task.ID, Name: task.Title, TierKey: tier.Key})
			}
		}
	}
	if a.actionGrants != nil {
		grants, err := a.actionGrants.listTierGrants(ctx, owner)
		if err != nil {
			return errors.New("request_unavailable")
		}
		for _, grant := range grants {
			for _, selector := range grant.Tiers {
				if tier, found := selectDispatchTier(before, selector); found && removed[tier.Key] {
					refs = append(refs, dispatchTierReference{Kind: "action_grant", ID: grant.ID, TaskID: grant.TaskID, TierKey: tier.Key})
				}
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	sort.Slice(refs, func(i, j int) bool {
		left, right := refs[i], refs[j]
		return left.Kind+left.ID+left.Role+left.TierKey < right.Kind+right.ID+right.Role+right.TierKey
	})
	parts, seen, counts := []string{}, map[string]bool{}, map[string]int{}
	for _, ref := range refs {
		key := ref.Kind + ref.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		if ref.Kind == "action" {
			name := ref.Name
			if name == "" {
				name = "未命名会话"
			}
			parts = append(parts, "会话「"+name+"」")
		} else {
			counts[ref.Kind]++
		}
	}
	if counts["action_grant"] > 0 {
		parts = append(parts, fmt.Sprintf("%d 张会话授权票", counts["action_grant"]))
	}
	return dispatchTierInUseError{hintedError: hintedError{code: errTierInUse, hint: "这个档位还被" + strings.Join(parts, "和") + "使用，先改掉那里再删。"}, References: refs}
}

func (a *App) canonicalDispatchTier(ctx context.Context, owner, selector string) (string, error) {
	if strings.TrimSpace(selector) == "" {
		return "", nil
	}
	rec, err := a.dispatchPolicies.get(ctx, owner)
	if err != nil {
		return "", errors.New("request_unavailable")
	}
	tier, found := selectDispatchTier(rec.Policy, selector)
	if !found {
		return "", hintedError{code: errTierNotFound, hint: "先读派活分档表，再选择其中的 key 或名称。"}
	}
	return tier.Key, nil
}

func (a *App) canonicalLaunchTier(ctx context.Context, owner string, in *actionLaunchSpec) (*actionLaunchSpec, error) {
	if in == nil {
		return nil, nil
	}
	out := *in
	key, err := a.canonicalDispatchTier(ctx, owner, out.Tier)
	out.Tier = key
	return &out, err
}

// MCP 错误文案可直接给用户看，内部定位信息只放 structuredContent。
func mcpToolErrorResult(err error) map[string]any {
	out := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": mcpErrorText(err)}}}
	if detail := actionToolErrorDetail(err); len(detail) > 0 {
		out["structuredContent"] = json.RawMessage(detail)
	}
	var renamed *sessiontools.RenamedToolError
	if errors.As(err, &renamed) {
		fields := map[string]any{"error": sessiontools.ErrToolRenamed, "use": renamed.Use}
		if renamed.Retire != "" {
			fields["code"], fields["retryable"] = sessiontools.ErrToolRenamed, false
			if len(renamed.Hint) != 0 {
				fields["hint"] = renamed.Hint
			}
		}
		out["structuredContent"] = fields
	}
	var retired *sessiontools.RetiredToolError
	if errors.As(err, &retired) {
		out["structuredContent"] = retired.Detail()
	}
	var refs dispatchTierInUseError
	if errors.As(err, &refs) {
		out["structuredContent"] = map[string]any{"error": errTierInUse, "message": refs.hint, "references": refs.References}
	}
	switch err.Error() {
	case ext.ContainerChannelUnavailable:
		out["structuredContent"] = map[string]any{"error": ext.ContainerChannelUnavailable, "next": "retry_later"}
	case ext.ContainerKeyMissing:
		out["structuredContent"] = map[string]any{"error": ext.ContainerKeyMissing, "next": "kite_request_agent_key"}
	}
	var gate *endGateError
	var conflict *endConflictError
	var unreachable *endMainUnreachableError
	var memErr *memoryError
	switch {
	case errors.As(err, &memErr):
		out["structuredContent"] = memErr.detail()
	case errors.As(err, &gate):
		out["structuredContent"] = map[string]any{"error": gate.Error(), "blockers": withHints(gate.Gate.Blockers, agenttext.ZH), "mainReach": gate.Gate.Reach}
	case errors.As(err, &conflict):
		out["structuredContent"] = map[string]any{"error": conflict.Error(), "blockers": withHints(conflict.Gate.Blockers, agenttext.ZH), "mainReach": conflict.Gate.Reach}
	case errors.As(err, &unreachable):
		out["structuredContent"] = map[string]any{"error": unreachable.Error(), "reason": unreachable.Reach.Reason, "mainReach": unreachable.Reach}
	}

	return out
}
