package relay

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/textx"
)

// machine_purpose_api.go —— 设备用途标签的操作（网页 HTTP 与智能体 MCP 共用）。
//
// 一份服务端状态、一套权限：HTTP 处理函数与 MCP 工具都调这里的 App 方法，owner 校验、锁、审计、广播只有一份。
// 凡会改变「这台电脑能不能派活」的写入，都先取受影响电脑的 machine lifecycle 锁（与起会话的最终准入同一把锁），
// 所以过闸之后、下发之前用途被收紧的交错不可能发生。

// purposeMachineRef 是预览里一台受影响的电脑。
type purposeMachineRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// purposeListItem 是 GET /v1/machine-purposes 的一行：用途 + 在用它的电脑。
type purposeListItem struct {
	MachinePurpose
	MachineIDs []string `json:"machineIds"`
}

// purposeDeletePreview 是删除用途前的预览：会受影响的电脑、删掉后会变成可派活的电脑、确认票。
type purposeDeletePreview struct {
	Purpose             MachinePurpose      `json:"purpose"`
	AffectedMachines    []purposeMachineRef `json:"affectedMachines"`
	BecomesDispatchable []purposeMachineRef `json:"becomesDispatchable"`
	Ticket              string              `json:"ticket"`
}

func (a *App) purposeMachineRefs(ids []string) []purposeMachineRef {
	out := make([]purposeMachineRef, 0, len(ids))
	for _, id := range ids {
		name := id
		if m, ok := a.registry.Get(id); ok {
			name = machineName(m)
		}
		out = append(out, purposeMachineRef{ID: id, Name: name})
	}
	return out
}

func (a *App) listMachinePurposes(owner string) ([]purposeListItem, error) {
	snap, err := a.purposes.snapshot(owner)
	if err != nil {
		return nil, err
	}
	out := make([]purposeListItem, 0, len(snap.list))
	for _, p := range snap.list {
		ids := snap.machinesOf(p.ID)
		if ids == nil {
			ids = []string{}
		}
		out = append(out, purposeListItem{MachinePurpose: p, MachineIDs: ids})
	}
	return out, nil
}

func (a *App) createMachinePurpose(owner, actor, rawName string, noDispatch bool, origin auditOrigin) (MachinePurpose, error) {
	name, _, err := normalizePurposeName(rawName)
	if err != nil {
		return MachinePurpose{}, err
	}
	if _, err := a.purposes.snapshot(owner); err != nil { // 先补齐预置，名字判重才完整
		return MachinePurpose{}, err
	}
	p := MachinePurpose{ID: newPurposeID(), Name: name, NoDispatch: noDispatch}
	ctx, cancel := purposeCtx()
	defer cancel()
	if err := a.purposes.repo.Create(ctx, owner, p); err != nil {
		return MachinePurpose{}, err
	}
	a.purposes.invalidate(owner)
	a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineScope, Actor: actor, Detail: "purpose create " + textx.TruncForAudit(name)}))
	a.broadcastFleet()
	return p, nil
}

// withPurposeMachinesLocked 在受影响电脑的 lifecycle 锁内跑 fn。受影响集合在取锁前读、取锁后复核：
// 取锁期间集合变了（有人同时改了引用）就换成新集合重来，最多几轮，仍对不上回 preview_stale。
func (a *App) withPurposeMachinesLocked(owner, purposeID string, fn func(machines []string) error) error {
	for attempt := 0; attempt < 4; attempt++ {
		snap, err := a.purposes.snapshot(owner)
		if err != nil {
			return err
		}
		machines := snap.machinesOf(purposeID)
		unlock := a.lockMachineLifecycles(machines)
		now, err := a.purposes.snapshot(owner)
		if err != nil {
			unlock()
			return err
		}
		if equalStrings(now.machinesOf(purposeID), machines) {
			err := fn(machines)
			unlock()
			return err
		}
		unlock()
	}
	return errPurposePreviewStale
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (a *App) updateMachinePurpose(owner, actor, id string, name *string, noDispatch *bool, origin auditOrigin) (MachinePurpose, error) {
	if name != nil {
		n, _, err := normalizePurposeName(*name)
		if err != nil {
			return MachinePurpose{}, err
		}
		name = &n
	}
	var updated MachinePurpose
	err := a.withPurposeMachinesLocked(owner, id, func([]string) error {
		ctx, cancel := purposeCtx()
		defer cancel()
		p, err := a.purposes.repo.Update(ctx, owner, id, name, noDispatch)
		updated = p
		return err
	})
	if err != nil {
		return MachinePurpose{}, err
	}
	a.purposes.invalidate(owner)
	a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineScope, Actor: actor, Detail: "purpose update " + textx.TruncForAudit(updated.Name) + " noDispatch=" + boolWord(updated.NoDispatch)}))
	a.broadcastFleet()
	return updated, nil
}

// previewDeleteMachinePurpose 只读：算出删除会影响哪些电脑，并冻结成确认票。预置用途不出预览。
func (a *App) previewDeleteMachinePurpose(owner, id string) (purposeDeletePreview, error) {
	snap, err := a.purposes.snapshot(owner)
	if err != nil {
		return purposeDeletePreview{}, err
	}
	p, ok := snap.byID[id]
	if !ok {
		return purposeDeletePreview{}, errPurposeNotFound
	}
	if p.Preset != "" {
		return purposeDeletePreview{}, errPurposePresetLocked
	}
	machines := snap.machinesOf(id)
	var freed []string
	if p.NoDispatch {
		for _, m := range machines {
			others := false
			for _, q := range snap.forMachine(m) {
				if q.ID != id && q.NoDispatch {
					others = true
				}
			}
			if !others {
				freed = append(freed, m)
			}
		}
	}
	return purposeDeletePreview{
		Purpose: p, AffectedMachines: a.purposeMachineRefs(machines), BecomesDispatchable: a.purposeMachineRefs(freed),
		Ticket: purposeDeleteTicket(p, machines),
	}, nil
}

// deleteMachinePurpose 凭预览的确认票删除一条用途，并在同一事务里清掉所有电脑对它的引用。
// 确认是幂等的：用途已经不在了就回 alreadyDeleted，不报错、不多删别的。
func (a *App) deleteMachinePurpose(owner, actor, id, ticket string, origin auditOrigin) (alreadyDeleted bool, err error) {
	if !strings.HasPrefix(ticket, id+".") {
		return false, errPurposePreviewStale
	}
	var deleted []string
	var name string
	err = a.withPurposeMachinesLocked(owner, id, func(locked []string) error {
		ctx, cancel := purposeCtx()
		defer cancel()
		gone, machines, derr := a.purposes.repo.Delete(ctx, owner, id, func(p MachinePurpose, machines []string) error {
			if !subsetOf(machines, locked) || purposeDeleteTicket(p, machines) != ticket {
				return errPurposePreviewStale
			}
			name = p.Name
			return nil
		})
		alreadyDeleted, deleted = gone, machines
		return derr
	})
	if err != nil {
		return false, err
	}
	a.purposes.invalidate(owner)
	if !alreadyDeleted {
		a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineScope, Actor: actor, Detail: "purpose delete " + textx.TruncForAudit(name) + " machines=" + strings.Join(deleted, ",")}))
		a.broadcastFleet()
	}
	return alreadyDeleted, nil
}

func subsetOf(sub, of []string) bool {
	set := map[string]bool{}
	for _, s := range of {
		set[s] = true
	}
	for _, s := range sub {
		if !set[s] {
			return false
		}
	}
	return true
}

// setMachinePurposes 整组替换一台电脑的用途（幂等）。电脑必须归 owner 所有。
func (a *App) setMachinePurposes(owner, actor, machineID string, purposeIDs []string, origin auditOrigin) ([]MachinePurpose, error) {
	if code, _ := a.checkMachineOwner(machineID, owner); code != 0 {
		if code == http.StatusServiceUnavailable {
			return nil, errPurposeUnavailable
		}
		return nil, errMachineNotOwned
	}
	if _, ok := a.registry.Get(machineID); !ok {
		return nil, errMachineNotFound
	}
	if _, err := a.purposes.snapshot(owner); err != nil {
		return nil, err
	}
	unlock := a.lockMachineLifecycle(machineID)
	ctx, cancel := purposeCtx()
	err := a.purposes.repo.SetMachine(ctx, owner, machineID, purposeIDs)
	cancel()
	a.purposes.invalidate(owner)
	unlock()
	if err != nil {
		return nil, err
	}
	ps, err := a.purposes.machinePurposes(owner, machineID)
	if err != nil {
		return nil, err
	}
	a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineScope, MachineID: machineID, Actor: actor, Detail: "purposes=" + purposeNames(ps)}))
	a.broadcastFleet()
	return ps, nil
}

// forgetMachinePurposes 在一台电脑被永久移除后清掉它的用途引用。
func (a *App) forgetMachinePurposes(machineID string) {
	ctx, cancel := purposeCtx()
	defer cancel()
	if err := a.purposes.repo.ForgetMachine(ctx, machineID); err != nil {
		a.log.Warn("kite-relay: 清除被移除电脑的用途引用失败", zap.Error(err), zap.String("machine", machineID))
	}
	a.purposes.invalidateAll()
}

var (
	errPurposeUnavailable = errors.New("purpose_unavailable")
	errMachineNotFound    = errors.New("machine_not_found")
	errMachineNotOwned    = errors.New("not_owner")
)

// ── HTTP ──

// purposeHTTPError 把用途操作的错误翻成状态码与错误码（只回码，前端按码查文案）。
func purposeHTTPError(c *gin.Context, err error) {
	code, status := "purpose_unavailable", http.StatusServiceUnavailable
	switch {
	case errors.Is(err, errPurposeNotFound):
		code, status = "purpose_not_found", http.StatusNotFound
	case errors.Is(err, errPurposePresetLocked):
		code, status = "purpose_preset_locked", http.StatusConflict
	case errors.Is(err, errPurposeNameTaken):
		code, status = "purpose_name_taken", http.StatusConflict
	case errors.Is(err, errPurposeInvalidName):
		code, status = "invalid_name", http.StatusBadRequest
	case errors.Is(err, errPurposePreviewStale):
		code, status = "preview_stale", http.StatusConflict
	case errors.Is(err, errMachineNotFound):
		code, status = "machine_not_found", http.StatusNotFound
	case errors.Is(err, errMachineNotOwned):
		code, status = "not_owner", http.StatusForbidden
	case errors.Is(err, errInvalidArguments):
		code, status = "invalid_request", http.StatusBadRequest
	}
	c.JSON(status, gin.H{"code": code})
}

func (a *App) getMachinePurposes(c *gin.Context) {
	items, err := a.listMachinePurposes(webActor(c))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"purposes": items})
}

func (a *App) postMachinePurpose(c *gin.Context) {
	var req struct {
		Name       string `json:"name"`
		NoDispatch bool   `json:"noDispatch"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
		return
	}
	actor := webActor(c)
	p, err := a.createMachinePurpose(actor, actor, req.Name, req.NoDispatch, originFromGin(c))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"purpose": p})
}

func (a *App) patchMachinePurpose(c *gin.Context) {
	var req struct {
		Name       *string `json:"name"`
		NoDispatch *bool   `json:"noDispatch"`
	}
	if c.ShouldBindJSON(&req) != nil || (req.Name == nil && req.NoDispatch == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
		return
	}
	actor := webActor(c)
	p, err := a.updateMachinePurpose(actor, actor, c.Param("id"), req.Name, req.NoDispatch, originFromGin(c))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"purpose": p})
}

func (a *App) getMachinePurposeDeletePreview(c *gin.Context) {
	preview, err := a.previewDeleteMachinePurpose(webActor(c), c.Param("id"))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, preview)
}

func (a *App) deleteMachinePurposeHTTP(c *gin.Context) {
	actor := webActor(c)
	already, err := a.deleteMachinePurpose(actor, actor, c.Param("id"), c.Query("ticket"), originFromGin(c))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	out := gin.H{"deleted": true}
	if already {
		out["alreadyDeleted"] = true
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) putMachinePurposes(c *gin.Context) {
	var req struct {
		PurposeIDs []string `json:"purposeIds"`
	}
	if c.ShouldBindJSON(&req) != nil || req.PurposeIDs == nil || len(req.PurposeIDs) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
		return
	}
	actor := webActor(c)
	id := c.Param("id")
	ps, err := a.setMachinePurposes(actor, actor, id, req.PurposeIDs, originFromGin(c))
	if err != nil {
		purposeHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"machineId": id, "purposes": ps, "dispatchable": purposesDispatchable(ps)})
}
