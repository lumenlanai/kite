package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// app_cards.go —— 换权限（ps_）、移除 / 合并电脑（mr_ mg_）、清理存储（sc_）、发布与退回（rlc_ rlr_）、
// 新电脑接入（en_）在应用里怎么办：逐类开关、同意门、卡上那份内容的摘要、按卡号读。
// 同意之后走的执行函数与网页是同一个。

const (
	codeDemoDenied      = "demo_denied"
	codePreviewRequired = "preview_required"
	codePreviewStale    = "preview_stale"
)

var appCardClasses = []string{"ps", "mr", "mg", "sc", "rlc", "rlr", "en"}

// appCardClass 回这张卡属于哪一类；不是这几类回空串。
func appCardClass(id string) string {
	for _, class := range appCardClasses {
		if strings.HasPrefix(id, class+"_") {
			return class
		}
	}
	return ""
}

// appCardOpen：这一类此刻能不能在应用里同意。给应用看按钮时和提交时都问它。
func (a *App) appCardOpen(class string) bool {
	return a.deviceConfirmReady() && slices.Contains(a.cfg.DeviceConfirmCards, class)
}

// appCardAnswering：这次答卡走应用那一支。
func (a *App) appCardAnswering(c *gin.Context) bool {
	return !a.isUserWebSession(c) && a.appOwner(c, scopeApprovalsWrite)
}

// denyDemoCard 回 true 表示演示账号已被拒。
func (a *App) denyDemoCard(c *gin.Context, actor, id string) bool {
	if !a.isDemoActor(actor) {
		return false
	}
	a.logAudit(c, AuditEntry{Kind: AuditDemoDenied, Actor: actor, Target: id, Result: "denied", Detail: "card_answer"})
	cardError(c, http.StatusForbidden, codeDemoDenied)
	return true
}

// appApproval 是应用里一次验过票的同意。
type appApproval struct {
	actor string
	op    ext.ConfirmOp
	proof ext.OwnerProof
}

// appCardApproval 过开关、验票。raw 是请求体原始字节。回 false 时已经写好响应。
func (a *App) appCardApproval(c *gin.Context, actor, id string, raw []byte) (*appApproval, bool) {
	op := ext.ConfirmOp{Action: ext.ConfirmCardAnswer, Resource: id, Digest: sha256.Sum256(raw)}
	if !a.appCardOpen(appCardClass(id)) {
		a.auditConfirm(c, actor, op, "", "denied", codeUnavailable)
		cardError(c, http.StatusServiceUnavailable, codeUnavailable)
		return nil, false
	}
	proof, ok := a.ownerForCard(c, op)
	if !ok {
		return nil, false
	}
	return &appApproval{actor: actor, op: op, proof: proof}, true
}

// replyPreview 拒掉没带摘要或摘要对不上的同意；card 是现状。
func (a *App) replyPreview(c *gin.Context, ap *appApproval, signed string, card decisionView) {
	status, code := http.StatusConflict, codePreviewStale
	if signed == "" {
		status, code = http.StatusBadRequest, codePreviewRequired
	}
	a.auditConfirm(c, ap.actor, ap.op, ap.proof.KeyID, "denied", code)
	a.attachAppAnswer(c.Request.Context(), ap.actor, &card)
	c.JSON(status, gin.H{"error": code, "code": code, "decision": card})
}

// auditAppResult 记这次执行的结局；code 空串表示办成了。
func (a *App) auditAppResult(c *gin.Context, ap *appApproval, code string) {
	result := "ok"
	if code != "" {
		result = "failed"
	}
	a.auditConfirm(c, ap.actor, ap.op, ap.proof.KeyID, result, code)
}

// ── 卡上那份内容的摘要 ──

func previewDigest(parts ...any) string {
	raw, err := json.Marshal(parts)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// storageAppRefsUnknown：建单时或此刻查不到引用，都算查不到。执行时认的是建单那一份，不能在卡上改写成查得到。
func storageAppRefsUnknown(t storageCleanup, now bool) bool { return t.ExternalRefsUnknown || now }

// storageAppDigest 绑清理单的项目指纹和引用是否查不到。
func storageAppDigest(itemsHash string, refsUnknown bool) string {
	return previewDigest(itemsHash, refsUnknown)
}

func enrollPreviewHash(r enrollRecord) string {
	return previewDigest(r.ID, r.Hostname, r.OS, r.Platform, r.NetworkAddr, r.Origin, r.ExpiresAt.Unix())
}

// appCardPreview 回这张待办卡此刻的摘要；内容认不全或已经办过回 false。
func (a *App) appCardPreview(ctx context.Context, owner, class string, v *decisionView) (string, bool) {
	switch class {
	case "ps":
		ask, ok := permissionAskFrom(AgentDecision{ID: v.ID, Context: v.Context})
		s, known := a.sessions.Get(v.SessionID)
		if !ok || !known || v.Status != decisionPending {
			return "", false
		}
		may, err := a.mayOwnPermissionSwitch(owner, s)
		return ask.Snapshot, err == nil && may && ask.Snapshot != ""
	case "mr", "mg":
		raw := v.MachineRemoval
		if class == "mg" {
			raw = v.MachineMerge
		}
		var frozen struct {
			PreviewHash string `json:"previewHash"`
		}
		ok := v.Status == decisionPending && (v.ExpiresAt == nil || time.Now().Before(*v.ExpiresAt)) &&
			json.Unmarshal(raw, &frozen) == nil && frozen.PreviewHash != ""
		return frozen.PreviewHash, ok
	case "sc":
		if v.Storage == nil || v.Storage.State != "awaiting_user" || a.storage == nil {
			return "", false
		}
		// 卡上写的与摘要绑的是同一份。
		selections := v.Storage.Selections
		if len(selections) == 0 { // 超过卡片上限时卡上不带选择项；按全量查，与答复时同一份。
			full, err := a.storage.getStorageCleanup(ctx, owner, v.ID)
			if err != nil {
				return "", false
			}
			selections = full.Selections
		}
		_, now := a.storage.references(ctx, owner, selections)
		unknown := storageAppRefsUnknown(*v.Storage, now)
		v.Storage.ExternalRefsUnknown = unknown
		return storageAppDigest(v.Storage.Hash, unknown), true
	case "en":
		if a.enrolls == nil {
			return "", false
		}
		r, ok := a.enrolls.view(owner, strings.TrimPrefix(v.ID, accessEnrollPrefix))
		if !ok || r.expired(a.enrollNow()) || r.State != enrollStatusWaitingUser && r.State != enrollStatusApproving {
			return "", false
		}
		return enrollPreviewHash(r), true
	case "rlc", "rlr":
		cards, ok := a.releaseCards()
		if !ok {
			return "", false
		}
		return cards.ReleaseCardPreview(ctx, owner, v.ID)
	}
	return "", false
}

// attachAppAnswer 给应用能直接办的卡带上 appAnswer；带不上的应用去网页办。
func (a *App) attachAppAnswer(ctx context.Context, owner string, v *decisionView) {
	class := appCardClass(v.ID)
	if class == "" || !a.appCardOpen(class) || a.isDemoActor(owner) {
		return
	}
	hash, ok := a.appCardPreview(ctx, owner, class, v)
	if !ok || hash == "" {
		return
	}
	answer := &ext.DecisionAppAnswer{PreviewHash: hash}
	// 插件出的卡整张是插件的投影，字段补进投影里。
	v.AppAnswer = answer
	setProjectionField(v, "appAnswer", answer)
}

// ── 按卡号读 ──

// getAppCard 给应用里的本人按卡号读这几类卡，应用查终态只用它。
func (a *App) getAppCard(c *gin.Context, owner, id string) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	v, found, err := a.readAppCard(ctx, owner, id)
	switch {
	case err != nil:
		cardError(c, http.StatusServiceUnavailable, "request_unavailable")
	case !found:
		cardError(c, http.StatusNotFound, "not_found")
	default:
		if a.wantsDeviceConfirm(c) {
			a.attachAppAnswer(ctx, owner, &v)
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"decision": v})
	}
}

func (a *App) readAppCard(ctx context.Context, owner, id string) (decisionView, bool, error) {
	none := decisionView{}
	switch class := appCardClass(id); class {
	case "ps", "mr", "mg":
		d, found, err := a.decisions.GetDecision(ctx, owner, id)
		if err != nil || !found {
			return none, false, err
		}
		// 移除、合并办完后电脑已经不在名下，这两类只按卡的归属认。
		if class == "ps" && d.MachineID != "" {
			owns, err := a.ownsMachineStrictChecked(owner, d.MachineID)
			if err != nil || !owns {
				return none, false, err
			}
		}
		return a.decisionViewOf(d), true, nil
	case "sc":
		if err := a.storageReady(); err != nil {
			return none, false, err
		}
		t, err := a.storage.getStorageCleanup(ctx, owner, id)
		if err != nil {
			if storageFileCode(err) == "storage_item_not_found" {
				err = nil
			}
			return none, false, err
		}
		return storageDecisionView(t), t.DecisionID != "", nil
	case "en":
		if a.enrolls == nil {
			return none, false, nil
		}
		r, ok := a.enrolls.view(owner, strings.TrimPrefix(id, accessEnrollPrefix))
		if !ok || !r.hasCard() {
			return none, false, nil
		}
		return a.accessEnrollView(owner, r, a.enrollNow()), true, nil
	case "rlc", "rlr":
		cards, ok := a.releaseCards()
		if !ok {
			return none, false, nil
		}
		p, found, err := cards.ReleaseCard(ctx, owner, id)
		if err != nil || !found {
			return none, false, err
		}
		return decisionView{ID: p.ID, CreatedAt: p.CreatedAt, ProjectionJSON: p.Payload}, true, nil
	}
	return none, false, nil
}

// ── 发布卡：核心只判定本人，核对与执行归带发布的插件 ──

func (a *App) releaseCards() (ext.ReleaseCards, bool) {
	cards, ok := a.decisionHooks().RelayDecisions.(ext.ReleaseCards)
	return cards, ok
}

func (a *App) answerAppReleaseCard(c *gin.Context, cards ext.ReleaseCards, id string) {
	actor := webActor(c)
	if a.denyDemoCard(c, actor, id) {
		return
	}
	raw, ok := readCardBody(c, cardBodyMax)
	if !ok {
		return
	}
	ap, ok := a.appCardApproval(c, actor, id, raw)
	if !ok {
		return
	}
	ext.SetOwnerProof(c, ap.proof)
	cards.AnswerReleaseCard(c, actor, id)
}

// ── 新电脑接入 ──

// answerAppEnrollCard 是 POST /v1/decisions/en_…/answer 的应用那一支。
func (a *App) answerAppEnrollCard(c *gin.Context) {
	actor, id := webActor(c), c.Param("id")
	if a.denyDemoCard(c, actor, id) {
		return
	}
	raw, ok := readCardBody(c, cardBodyMax)
	if !ok {
		return
	}
	var req struct {
		Answer      string `json:"answer"`
		PreviewHash string `json:"previewHash"`
	}
	if json.Unmarshal(raw, &req) != nil || req.Answer != "approve" && req.Answer != "reject" {
		cardError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	rid := strings.TrimPrefix(id, accessEnrollPrefix)
	if req.Answer == "reject" {
		a.rejectEnrollRequest(c, actor, rid)
		return
	}
	ap, ok := a.appCardApproval(c, actor, id, raw)
	if !ok {
		return
	}
	r, found := enrollRecord{}, false
	if a.enrolls != nil {
		r, found = a.enrolls.view(actor, rid)
	}
	if !found || !r.hasCard() {
		cardError(c, http.StatusNotFound, "not_found")
		return
	}
	if r.expired(a.enrollNow()) || r.State != enrollStatusWaitingUser && r.State != enrollStatusApproving && r.State != enrollStatusApproved {
		cardError(c, http.StatusConflict, errEnrollDecisionSettled.Error())
		return
	}
	if req.PreviewHash != enrollPreviewHash(r) {
		a.replyPreview(c, ap, req.PreviewHash, a.accessEnrollView(actor, r, a.enrollNow()))
		return
	}
	if !a.consumeConfirm(c, ap.proof) {
		return
	}
	a.auditAppResult(c, ap, a.approveEnrollRequest(c, actor, rid))
}
