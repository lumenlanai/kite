package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type singleUserPolicy struct{}

func (singleUserPolicy) TeamWorkspaceError(c *gin.Context, err error) {
	teamAuthError(c, http.StatusServiceUnavailable, "request_unavailable")
}

func (singleUserPolicy) TeamManagementError(c *gin.Context, err error) {
	teamAuthError(c, http.StatusServiceUnavailable, "request_unavailable")
}

func (singleUserPolicy) ShareGrantAllowed(ctx context.Context, machine, sharer, grantee string) (bool, error) {
	return true, nil
}

func (singleUserPolicy) TeamDispatchPolicyView(ctx context.Context, teamID string) (ext.DispatchPolicyView, error) {
	return ext.DispatchPolicyView{}, nil
}

func (singleUserPolicy) TeamMemoryAccess(ctx context.Context, actor string, ref ext.TeamMemoryLayerRef) (ext.TeamMemoryScope, error) {
	return ext.TeamMemoryScope{}, nil
}

func (singleUserPolicy) TeamMemoryOverviewIndex(ctx context.Context, scope ext.TeamMemoryScope) (ext.TeamMemoryOverviewLayer, error) {
	return ext.TeamMemoryOverviewLayer{}, nil
}

func (singleUserPolicy) TeamNormsLaneRepo(ctx context.Context, owner, machineID, workspace string) (string, error) {
	return "", nil
}

func (singleUserPolicy) TeamNormsSnapshot(ctx context.Context, actor string) ([]ext.MemoryEntry, error) {
	return nil, nil
}

func (singleUserPolicy) ValidateTeamDispatchPolicy(ctx context.Context, teamID string, policy ext.DispatchPolicy) error {
	return nil
}

func (singleUserPolicy) EditionJobHidden(name string) bool { return false }

func (singleUserPolicy) TeamToolHidden(name string) bool { return false }

func (singleUserPolicy) TeamTunnelDisabled() bool { return false }

func (singleUserPolicy) TeamComputerEnrollEnabled(ctx context.Context, owner string) (bool, error) {
	return false, nil
}

func (singleUserPolicy) TeamMemberComputerMachine(ctx context.Context, machine string) (bool, error) {
	return false, nil
}

func (singleUserPolicy) ListGroupedTeamAudit(c *gin.Context, q ext.AuditQuery) {}

func (singleUserPolicy) AuditExportGate() gin.HandlerFunc { return nil }

func (singleUserPolicy) TeamWorkspaceMachine(machine string) bool { return false }

func (singleUserPolicy) TeamReadinessItems(ctx context.Context, owner string, result *wire.AgentReadiness) {
}

func (singleUserPolicy) TeamDigestWorkspace(ctx context.Context, member string) (ext.TeamDigestWorkspace, error) {
	return ext.TeamDigestWorkspace{}, nil
}

func (singleUserPolicy) TeamModelOptions(ctx context.Context, actor string) ext.TeamModelOptions {
	return ext.TeamModelOptions{}
}

func (singleUserPolicy) TeamWorkspaceDisk(ctx context.Context, id string) *wire.ContainerDisk {
	return nil
}

func (singleUserPolicy) CheckTeamWorkspaceModel(ctx context.Context, machineID, agent, model, effort, scene string) error {
	return nil
}

func (singleUserPolicy) ResolveTeamDispatch(ctx context.Context, owner string, req ext.DispatchRequest) (ext.DispatchEffective, error) {
	return ext.DispatchEffective{}, errors.New("team_member_disabled")
}

func (singleUserPolicy) SearchTeamMemory(ctx context.Context, actor string, args ext.MemorySearchArgs) (any, error) {
	return nil, nil
}

func (singleUserPolicy) TeamAuditOwnerQuery(owner string) (ext.AuditQuery, error) {
	return ext.AuditQuery{}, nil
}

func (singleUserPolicy) TeamDispatchScope(ctx context.Context, actor, requested string, write bool) (string, error) {
	return "", nil
}

func (singleUserPolicy) TeamStorageReadiness(context.Context, context.Context) (string, string) {
	return "unreachable", "unreachable"
}

func (singleUserPolicy) TeamFileXferAvailable() bool { return false }

func (singleUserPolicy) LockMemberDeviceEnrollment(context.Context) (func(), error) {
	return func() {}, nil
}

func (singleUserPolicy) TeamFileXferURL(method, key, contentType string, audience ext.TeamFileAudience) (string, error) {
	return "", errors.New("file_transfer_unavailable")
}

func (singleUserPolicy) TeamMemberActive(context.Context, string) bool { return true }

func (singleUserPolicy) TeamTokenAuditDetail(error) string { return "" }

func (singleUserPolicy) TeamRole(actor string, role ext.Role) bool { return false }

func (singleUserPolicy) TeamShareReason(ctx context.Context, owner, grantee string) (ext.TeamShareSuspendedReason, error) {
	return "", nil
}

func (singleUserPolicy) TeamIntakeTool(raw json.RawMessage, call func(json.RawMessage) (any, error)) (any, error) {
	return call(raw)
}

func (singleUserPolicy) TeamMemoryReadCall(ctx context.Context, owner, name string, raw json.RawMessage) (any, error) {
	return nil, errors.New("unknown_tool")
}

func (singleUserPolicy) OnTeamModelUsage(machineID, memberID string, frame wire.Frame) {}

func (singleUserPolicy) TeamAttentionMail(owner string) {}

func (singleUserPolicy) PersistTeamDigestDrafts(ctx context.Context, owner string, pending []ext.SessionArchive, proposals []ext.DigestTeamProposal) {
}
