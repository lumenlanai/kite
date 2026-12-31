package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// owner_card.go —— 卡片上「这是账号本人」的唯一判定。网页本人照旧；应用里的本人要待决写权限，
// 高信任动作另带逐笔确认票。智能体凭据与其他委托方走不到这里的放行分支。

const (
	cardBodyMax     = 16 << 10
	codeWebEntry    = "web_entry_restricted"
	codeUnavailable = "feature_unavailable"
)

// cardError 回一个稳定码；卡片接口与连接服务接口读的键不同，两个都带。
func cardError(c *gin.Context, status int, code string) {
	c.JSON(status, gin.H{"error": code, "code": code})
}

// appOwner：应用里的账号本人，且持有 scope。
func (a *App) appOwner(c *gin.Context, scope string) bool {
	if _, agent := c.Get("agentCredential"); agent {
		return false
	}
	id, ok := webIdentityOf(c)
	return ok && id.IsDelegated() && a.appDecisionIdentity(id, scope)
}

func (a *App) deviceConfirmReady() bool {
	return a.deviceConfirm != nil && a.deviceConfirm.DeviceConfirmReady()
}

// wantsDeviceConfirm：应用里的本人，且声明认得逐笔确认。
func (a *App) wantsDeviceConfirm(c *gin.Context) bool {
	return webWantsCap(c, wire.CapDeviceConfirmV1) && a.appOwner(c, scopeApprovalsRead)
}

// readCardBody 把请求体限长读出一次并放回：确认摘要与后面的解析用同一份字节。
func readCardBody(c *gin.Context, max int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, max))
	if err != nil {
		writeStrictBodyError(c, err)
		return nil, false
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	return raw, true
}

func webOwnerProof() ext.OwnerProof {
	return ext.OwnerProof{Via: ext.OwnerViaWeb, Consume: func(context.Context) error { return nil }}
}

func appWriteProof() ext.OwnerProof {
	return ext.OwnerProof{Via: ext.OwnerViaApp, Consume: func(context.Context) error { return nil }}
}

// ownerForCard 判定这次高信任动作是不是本人办的。回 false 时已经写好响应。
func (a *App) ownerForCard(c *gin.Context, op ext.ConfirmOp) (ext.OwnerProof, bool) {
	if a.isUserWebSession(c) {
		return webOwnerProof(), true
	}
	actor, err := a.resolveWebActor(c)
	if err != nil {
		cardError(c, http.StatusUnauthorized, "unauthorized")
		return ext.OwnerProof{}, false
	}
	refuse := func(status int, code string) (ext.OwnerProof, bool) {
		a.auditConfirm(c, actor, op, "", "denied", code)
		cardError(c, status, code)
		return ext.OwnerProof{}, false
	}
	if !a.appOwner(c, scopeApprovalsWrite) {
		return refuse(http.StatusForbidden, "answer_in_app")
	}
	switch {
	case a.deviceConfirm == nil:
		return refuse(http.StatusForbidden, wire.MenuReasonConfirmRequired)
	case !a.deviceConfirm.DeviceConfirmReady():
		return refuse(http.StatusServiceUnavailable, codeUnavailable)
	}
	ticket, code := a.verifyConfirm(c.Request.Context(), c.GetHeader(ext.ConfirmHeader), actor, op)
	switch code {
	case "":
	case wire.MenuReasonConfirmUnavailable:
		return refuse(http.StatusServiceUnavailable, code)
	default:
		return refuse(http.StatusForbidden, code)
	}
	return ext.OwnerProof{Via: ext.OwnerViaApp, KeyID: ticket.KeyID, Consume: func(ctx context.Context) error {
		err := a.sessionCommands.consumeConfirm(ctx, actor, ticket.JTI)
		result, reason := "ok", ""
		if err != nil {
			result, reason = "denied", wire.MenuReasonConfirmUnavailable
			if errors.Is(err, ext.ErrConfirmUsed) {
				reason = ext.ErrConfirmUsed.Error()
			} else {
				a.log.Warn("记录确认票失败，这次不执行", zap.Error(err))
			}
		}
		if err == nil {
			// 这条只说明票用掉了；办完另有结局记录，合并视图据此只算一次。
			a.auditConfirm(c, actor, op, ticket.KeyID, result, reason, confirmStepAccepted)
		} else {
			a.auditConfirm(c, actor, op, ticket.KeyID, result, reason)
		}
		return err
	}}, true
}

// consumeConfirm 在执行前把票记为已用。回 false 时已经写好响应，调用方不得执行。
func (a *App) consumeConfirm(c *gin.Context, proof ext.OwnerProof) bool {
	switch err := proof.Consume(c.Request.Context()); {
	case err == nil:
		return true
	case errors.Is(err, ext.ErrConfirmUsed):
		cardError(c, http.StatusConflict, ext.ErrConfirmUsed.Error())
	default:
		cardError(c, http.StatusServiceUnavailable, wire.MenuReasonConfirmUnavailable)
	}
	return false
}

// verifyConfirm 回原因码，空串表示票有效。
func (a *App) verifyConfirm(ctx context.Context, token, actor string, op ext.ConfirmOp) (ext.ConfirmTicket, string) {
	if token == "" {
		return ext.ConfirmTicket{}, wire.MenuReasonConfirmRequired
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticket, err := a.deviceConfirm.VerifyConfirm(ctx, token, actor, op)
	switch {
	case errors.Is(err, ext.ErrConfirmUnavailable):
		return ext.ConfirmTicket{}, wire.MenuReasonConfirmUnavailable
	case err != nil:
		return ext.ConfirmTicket{}, wire.MenuReasonConfirmInvalid
	}
	return ticket, ""
}

// auditConfirm：c 为 nil 表示没有 HTTP 请求（长连接上的点选）。
func (a *App) auditConfirm(c *gin.Context, actor string, op ext.ConfirmOp, keyID, result, reason string, notes ...string) {
	detail := "action=" + op.Action + " via=app digest=" + hex.EncodeToString(op.Digest[:])
	if keyID != "" {
		detail += " key=" + keyID
	}
	if reason != "" {
		detail += " reason=" + reason
	}
	for _, note := range notes {
		detail += " " + note
	}
	ctx := context.Background()
	if c != nil {
		ctx = context.WithoutCancel(c.Request.Context())
	}
	machineID, sessionID := a.confirmScope(ctx, actor, op)
	entry := AuditEntry{Kind: AuditDecisionConfirm, Actor: actor, Target: op.Resource, Result: result, Detail: detail,
		MachineID: machineID, SessionID: sessionID}
	if c == nil {
		a.audit.Log(entry)
		return
	}
	a.logAudit(c, entry)
}

const confirmStepAccepted = "step=accepted"

// foldConfirmAttempts：同一次确认（本人、对象、摘要、密钥相同）后面有结局记录时，去掉核销那条。
// 没有结局的照常留着；更早的记录没有标记，原样返回。
func foldConfirmAttempts(rows []AuditEntry) []AuditEntry {
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(x, y int) int { return rows[x].At.Compare(rows[y].At) })
	open, folded := map[string][]int{}, map[int]bool{}
	for _, i := range order {
		row := rows[i]
		if row.Kind != AuditDecisionConfirm {
			continue
		}
		fields := map[string]string{}
		for _, field := range strings.Fields(row.Detail) {
			name, value, _ := strings.Cut(field, "=")
			fields[name] = value
		}
		// 拿用过的票再点一次，不是前一次核销的结局。
		if reason := fields["reason"]; fields["key"] == "" || reason == ext.ErrConfirmUsed.Error() || reason == wire.MenuReasonConfirmUnavailable {
			continue
		}
		attempt := strings.Join([]string{row.Actor, row.Target, fields["digest"], fields["key"]}, "\x00")
		if strings.HasSuffix(row.Detail, confirmStepAccepted) {
			open[attempt] = append(open[attempt], i)
		} else if waiting := open[attempt]; len(waiting) > 0 {
			folded[waiting[len(waiting)-1]] = true
			open[attempt] = waiting[:len(waiting)-1]
		}
	}
	out := make([]AuditEntry, 0, len(rows)-len(folded))
	for i, row := range rows {
		if !folded[i] {
			out = append(out, row)
		}
	}
	return out
}

// confirmScope 回这次确认落在哪台电脑、哪个对话；账号级的事认不出就留空，不猜。
func (a *App) confirmScope(ctx context.Context, actor string, op ext.ConfirmOp) (machineID, sessionID string) {
	switch {
	case op.Action == ext.ConfirmMenuAnswer:
		sessionID, _, _ = strings.Cut(op.Resource, "/")
	case op.Action == ext.ConfirmCardAnswer && a.decisions != nil:
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// 按本人读卡：别人的卡号带不出它的归属。
		if d, found, err := a.decisions.GetDecision(ctx, actor, op.Resource); err == nil && found {
			machineID, sessionID = d.MachineID, d.SessionID
		}
	}
	if machineID == "" && sessionID != "" {
		if s, ok := a.sessions.Get(sessionID); ok {
			machineID = s.MachineID
		}
	}
	return machineID, sessionID
}

// menuAnswerDigest 是命令作答的内容摘要：各段前置 4 字节大端长度。
func menuAnswerDigest(sessionID, menuID string, optionIndex int) [sha256.Size]byte {
	var out []byte
	for _, part := range []string{"lumenlan/menu-answer/v1", sessionID, menuID, strconv.Itoa(optionIndex)} {
		out = binary.BigEndian.AppendUint32(out, uint32(len(part)))
		out = append(out, part...)
	}
	return sha256.Sum256(out)
}

// confirmMenuAnswer 在菜单门要求确认时核对随点选带来的票。回原因码，空串表示放行。
// 一个等待实例只答一次由编号与电脑端先记后写保证，这里不记票号。
func (a *App) confirmMenuAnswer(actor string, cmd wire.TermMenuSelect, token string) string {
	// 摘要只含选项编号：带文字或多选的作答没有被签进去，不能凭票放行。
	if a.deviceConfirm == nil || token == "" || cmd.Text != "" || len(cmd.Picks) > 0 {
		return wire.MenuReasonConfirmRequired
	}
	op := ext.ConfirmOp{Action: ext.ConfirmMenuAnswer, Resource: cmd.SessionID + "/" + cmd.MenuID,
		Digest: menuAnswerDigest(cmd.SessionID, cmd.MenuID, cmd.OptionIndex)}
	if !a.deviceConfirm.DeviceConfirmReady() {
		return wire.MenuReasonConfirmUnavailable
	}
	ticket, code := a.verifyConfirm(context.Background(), token, actor, op)
	result := "ok"
	if code != "" {
		result = "denied"
	}
	a.auditConfirm(nil, actor, op, ticket.KeyID, result, code)
	return code
}

// ── 打开即已登录的网页会话 ──

// webEntryRefused：这几类事在那种会话里办不了（要换票、要下单、要批准机器码）。
func (a *App) webEntryRefused(id string) bool {
	if isAcceptancePlanRef(id) || strings.HasPrefix(id, machineQuotaPrefix) || strings.HasPrefix(id, accessEnrollPrefix) {
		return true
	}
	route := a.decisionHooks().DecisionRoute(id)
	return route == decisionKindCreateConfirm || route == decisionKindMediaQuote
}

// markWebEntry 给投影标 webEntry:false：核心判为办不了才标，其余保留投影里插件已经填的值。
// 只管投影；要不要拒由 webEntryRefused 决定。
func (a *App) markWebEntry(v *decisionView) {
	// 「去连接」卡在装了密钥保管应用时，要在它的输入框里选凭据才办得完，受限网页会话换不到它的票。
	// 只看卡的内容，不进拒绝名单：「不用了」照样能点。
	vaultConnect := v.OpsCall != nil && v.OpsCall.Kind == "connect" && a.mcpCredentialVault() != nil
	if !vaultConnect && !a.webEntryRefused(v.ID) {
		return
	}
	v.WebEntry = new(false)
	setProjectionField(v, "webEntry", false)
}

// setProjectionField 往整张由插件投影的卡里补一个字段；不是这种卡什么都不做。
func setProjectionField(v *decisionView, key string, value any) {
	if len(v.ProjectionJSON) == 0 {
		return
	}
	var fields map[string]json.RawMessage
	raw, err := json.Marshal(value)
	if err != nil || json.Unmarshal(v.ProjectionJSON, &fields) != nil || fields == nil {
		return
	}
	fields[key] = raw
	if raw, err = json.Marshal(fields); err == nil {
		v.ProjectionJSON = raw
	}
}

// rejectWebEntry 挡住带标记的身份：先拒，不读卡、不改状态、不调外部。
func rejectWebEntry(c *gin.Context) bool {
	id, ok := webIdentityOf(c)
	if !ok || !id.WebEntry {
		return false
	}
	cardError(c, http.StatusForbidden, codeWebEntry)
	return true
}

func (a *App) denyWebEntry() gin.HandlerFunc {
	return func(c *gin.Context) {
		if rejectWebEntry(c) {
			c.Abort()
			return
		}
		c.Next()
	}
}

// ── 插件卡 ──

// pluginCardProof 按插件给的规则判定一张插件卡上的本人。回 false 时已经写好响应。
func (a *App) pluginCardProof(c *gin.Context, id, answer string, raw []byte) (ext.OwnerProof, bool) {
	if a.isUserWebSession(c) {
		return webOwnerProof(), true
	}
	rule := ext.AppCardDeny
	// 服务器访问卡只给网页本人，不问插件。
	if a.appCardRuler != nil && !strings.HasPrefix(id, "sa_") && a.appOwner(c, scopeApprovalsWrite) {
		rule = a.appCardRuler.AppCardRule(id, answer)
	}
	switch rule {
	case ext.AppCardWrite:
		return appWriteProof(), true
	case ext.AppCardConfirm:
		return a.ownerForCard(c, ext.ConfirmOp{Action: ext.ConfirmCardAnswer, Resource: id, Digest: sha256.Sum256(raw)})
	}
	cardError(c, http.StatusForbidden, "decision_requires_owner_web")
	return ext.OwnerProof{}, false
}

func (a *App) answerPluginCard(c *gin.Context, actor, id string) {
	// 网页本人沿用原来的解析与上限；应用的请求体限长读一次，摘要与解析同一份。
	var raw []byte
	if !a.isUserWebSession(c) {
		var ok bool
		if raw, ok = readCardBody(c, cardBodyMax); !ok {
			return
		}
	}
	// 服务器访问卡由插件自己读请求体。
	if strings.HasPrefix(id, "sa_") {
		if proof, ok := a.pluginCardProof(c, id, "", raw); ok {
			ext.SetOwnerProof(c, proof)
			a.decisionHooks().AnswerPluginDecision(c, actor, id, "")
		}
		return
	}
	var req struct {
		Answer string `json:"answer"`
	}
	var err error
	if raw != nil {
		err = json.Unmarshal(raw, &req)
	} else {
		var body []byte
		if body, err = io.ReadAll(c.Request.Body); err == nil {
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
			err = json.Unmarshal(body, &req)
		}
	}
	if err != nil || strings.TrimSpace(req.Answer) == "" || len(req.Answer) > 16000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "answer_required"})
		return
	}
	proof, ok := a.pluginCardProof(c, id, req.Answer, raw)
	if !ok {
		return
	}
	ext.SetOwnerProof(c, proof)
	a.decisionHooks().AnswerPluginDecision(c, actor, id, req.Answer)
}

func (a *App) dismissPluginCard(c *gin.Context, actor, id string) {
	proof, ok := a.pluginCardProof(c, id, "", nil)
	if !ok {
		return
	}
	ext.SetOwnerProof(c, proof)
	a.decisionHooks().DismissPluginDecision(c, actor, id)
}

// ── 按卡号读 ──

func isAppReadableCard(id string) bool {
	return strings.HasPrefix(id, "sm_") || isMCPChangeRef(id)
}

// getAppDecision 给应用里的本人按卡号读交付方式、改技能、连接服务卡；应用查终态只用它。
func (a *App) getAppDecision(c *gin.Context, owner, id string) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	d, found, err := a.decisions.GetDecision(ctx, owner, id)
	if err == nil && found && isMCPChangeRef(id) {
		d, err = a.refreshMCPClaim(ctx, owner, d)
	}
	switch {
	case err != nil:
		cardError(c, http.StatusServiceUnavailable, "request_unavailable")
	case !found || d.MachineID != "" && !a.ownsMachine(owner, d.MachineID):
		cardError(c, http.StatusNotFound, "not_found")
	default:
		view := a.decisionViewOf(d)
		if err := a.enrichMCPChangeView(ctx, d, &view); err != nil {
			cardError(c, http.StatusServiceUnavailable, "request_unavailable")
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"decision": view})
	}
}
