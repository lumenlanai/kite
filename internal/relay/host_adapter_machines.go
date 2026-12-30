package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (h hostMachines) ProjectCloudServer(previous, current, serverID string) {
	changed := false
	if previous != "" {
		changed = h.a.registry.setCloudServerProjection(previous, "", serverID) || changed
	}
	if current != "" {
		changed = h.a.registry.setCloudServerProjection(current, serverID, "") || changed
	}
	if changed {
		h.a.broadcastFleet()
	}
}

func (h hostMachines) MachineTokenSweepInterval() time.Duration {
	return h.a.machineTokenSweepInterval
}

func (h hostMachines) ActiveOwnedMachineIDsChecked(actor string) (map[string]struct{}, error) {
	return h.a.activeOwnedMachineIDsChecked(actor)
}

func (h hostMachines) DenyMachinePurpose(actor, machineID string) (code, message string) {
	return h.a.denyMachinePurpose(actor, machineID)
}

func (h hostMachines) MachineIDsOwnedByChecked(actor string) (set map[string]struct{}, ok bool, err error) {
	return h.a.machineIDsOwnedByChecked(actor)
}

func (h hostMachines) OwnedMachineName(owner, machineID string) string {
	return h.a.ownedMachineName(owner, machineID)
}

func (h hostMachines) MachineLabel(machineID string) string {
	return h.a.machineLabel(machineID)
}

func (h hostMachines) MachineNameOnly(machineID string) string {
	return h.a.machineNameOnly(machineID)
}

func (h hostMachines) MachineOwnerExempt(actor, machineID string) bool {
	return h.a.machineOwnerExempt(actor, machineID)
}

func (h hostMachines) SendHeadlessFrame(owner, machineID string, frame wire.Frame) error {
	_, err := h.a.sendHeadlessFrame(owner, machineID, frame)
	return err
}

func (h hostMachines) DisconnectDaemon(machineID string) bool {
	// 与 ws_daemon 在 identityMu 内的准入检查、publishDaemonAdmissionLocked 严格串行：
	// 停用落库后的断开一定能看到并关闭已通过的旧/新连接。取到连接后释放锁再做关闭 IO。
	h.a.identityMu.Lock()
	conn := h.a.hub.currentDaemon(machineID)
	h.a.identityMu.Unlock()
	if conn == nil {
		return false
	}
	conn.close()
	return true
}

func (h hostMachines) IsRestartTool(name string) bool {
	return isRestartTool(name)
}

func (h hostMachines) PurposeCtx() (context.Context, context.CancelFunc) {
	return purposeCtx()
}

func (h hostMachines) ChangedCA1Presence(a, b ext.Ca1Presence) bool {
	return changedCA1Presence(ca1Presence(a), ca1Presence(b))
}

func (h hostMachines) Daemons() map[string]ext.WebConn {
	hub := h.a.hub
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	connections := make(map[string]ext.WebConn, len(hub.daemons))
	for id, conn := range hub.daemons {
		if conn == nil {
			connections[id] = nil
		} else {
			connections[id] = conn
		}
	}
	return connections
}

func (h hostMachines) EnsureRestartReceiptAudit(ctx context.Context, row *ext.RestartReceipt) error {
	return h.a.ensureRestartReceiptAudit(ctx, (*restartReceipt)(row))
}

func (h hostMachines) RemoveOfflineMachine(ctx context.Context, request ext.MachineRemovalRequest) (ext.MachineRemovalOutcome, error) {
	return h.a.removeOfflineMachine(ctx, request)
}
