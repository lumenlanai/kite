package relay

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/wire"
)

// 忙时暂存的网页接口。每个改动都带列表版本 rev，对不上就拒（stale）；
// 被拒时回 409 {error: 原因码, list: 最新列表}，页面据此刷新再来。MCP 的同名能力在 session_staged_mcp.go，
// 两边都只经 stagedDo。
//
//	GET    /v1/sessions/:id/staged                      读列表
//	POST   /v1/sessions/:id/staged                      网页发送：会话阶段在跑一轮就进排队条，否则直接送
//	POST   /v1/sessions/:id/staged/:mid/edit            进入编辑（拿 60 秒租约）
//	POST   /v1/sessions/:id/staged/:mid/lease           续租约（每 20 秒一次，不加版本）
//	PUT    /v1/sessions/:id/staged/:mid                 保存编辑
//	POST   /v1/sessions/:id/staged/:mid/cancel          取消编辑
//	POST   /v1/sessions/:id/staged/:mid/send            立即插话
//	DELETE /v1/sessions/:id/staged/:mid?rev=            删一条
//	DELETE /v1/sessions/:id/staged?rev=                 全部删除
//	POST   /v1/sessions/:id/staged/merge                合并（preview=true 只回合并后的样子）
//	POST   /v1/sessions/:id/staged/undo-merge           撤销紧挨着的那一步合并
//	POST   /v1/sessions/:id/staged/resume               恢复逐条送出

type stagedBody struct {
	ID          string                    `json:"id"`
	Text        string                    `json:"text"`
	Attachments *[]wire.DeliverAttachment `json:"attachments"`
	Rev         *uint64                   `json:"rev"`
	IDs         []string                  `json:"ids"`
	NewID       string                    `json:"newId"`
	Preview     bool                      `json:"preview"`
	PageID      string                    `json:"pageId"`
	RequestID   string                    `json:"requestId"`
}

func (a *App) registerStagedRoutes(web *gin.RouterGroup) {
	g := web.Group("/sessions/:id/staged")
	g.GET("", a.getStaged)
	g.POST("", a.denyDemo("session.message"), a.postStaged)
	g.POST("/merge", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, _ string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpMerge, Rev: b.Rev, IDs: b.IDs, NewID: b.NewID}, b.Rev != nil && b.NewID != "" && len(b.NewID) <= 160
	}))
	g.POST("/undo-merge", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, _ string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpUndoMerge, Rev: b.Rev}, b.Rev != nil
	}))
	g.POST("/resume", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, _ string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpResumeAuto, Rev: b.Rev}, b.Rev != nil
	}))
	g.DELETE("", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, _ string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpRemoveAll, Rev: b.Rev}, b.Rev != nil
	}))
	g.POST("/:mid/edit", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, mid string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpStartEdit, Rev: b.Rev, ID: mid}, b.Rev != nil
	}))
	g.POST("/:mid/lease", a.denyDemo("session.message"), a.stagedWrite(func(_ stagedBody, mid string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpRenewLease, ID: mid}, true
	}))
	g.PUT("/:mid", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, mid string) (stagedq.Op, bool) {
		op := stagedq.Op{Kind: stagedq.OpSaveEdit, Rev: b.Rev, ID: mid, Text: b.Text}
		if b.Attachments != nil {
			op.Attachments = *b.Attachments
			if op.Attachments == nil {
				op.Attachments = []wire.DeliverAttachment{}
			}
		}
		return op, b.Rev != nil && stagedTextOK(b.Text, op.Attachments) && attachmentsOK(op.Attachments)
	}))
	g.POST("/:mid/cancel", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, mid string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpCancelEdit, Rev: b.Rev, ID: mid}, b.Rev != nil
	}))
	g.POST("/:mid/send", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, mid string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpInsertNow, Rev: b.Rev, ID: mid}, b.Rev != nil
	}))
	g.DELETE("/:mid", a.denyDemo("session.message"), a.stagedWrite(func(b stagedBody, mid string) (stagedq.Op, bool) {
		return stagedq.Op{Kind: stagedq.OpRemove, Rev: b.Rev, ID: mid}, b.Rev != nil
	}))
}

// stagedTextOK：编辑后的正文要能送得出去（和直接发送同一条规则）；只有附件没有正文也行。
func stagedTextOK(text string, atts []wire.DeliverAttachment) bool {
	if strings.TrimSpace(text) == "" {
		return len(atts) > 0 || text == "" // 空正文交给迁移函数按 empty 拒，不在这里挡成 400
	}
	return sessionMessageValid(strings.ReplaceAll(text, "\r\n", "\n"))
}

func (a *App) getStaged(c *gin.Context) {
	sid := c.Param("id")
	if _, code := a.deliverySession(webActor(c), sid, false); code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	// 读之前先把到期的租约收掉：页面看到的「正在编辑」都是真的还有人拿着。
	out, err := a.stagedDo(c.Request.Context(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
	if err != nil {
		deliveryAPIError(c, errDeliveryUnavailable)
		return
	}
	c.JSON(http.StatusOK, a.stagedView(sid, out.List))
}

func (a *App) postStaged(c *gin.Context) {
	actor, sid := webActor(c), c.Param("id")
	var b stagedBody
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 400<<10)
	if c.ShouldBindJSON(&b) != nil || utf8.RuneCountInString(b.PageID) > 160 || utf8.RuneCountInString(b.RequestID) > 160 {
		deliveryAPIError(c, errors.New("invalid_input"))
		return
	}
	var atts []wire.DeliverAttachment
	if b.Attachments != nil {
		atts = *b.Attachments
	}
	text := strings.ReplaceAll(b.Text, "\r\n", "\n")
	if b.ID == "" || utf8.RuneCountInString(b.ID) > 160 || strings.ContainsAny(b.ID, "\x00\r\n") || !(sessionMessageValid(text) || text == "" && len(atts) > 0) || !attachmentsOK(atts) {
		deliveryAPIError(c, errors.New("invalid_input"))
		return
	}
	if _, code := a.deliverySession(actor, sid, true); code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	// 暂存存的是含占位的送出形态：占位指向的电脑不是本账号的，写入前拒绝。
	if a.checkMentionTokens(actor, text) != nil {
		deliveryAPIError(c, errors.New("invalid_input"))
		return
	}
	page := &wire.DeliveryOrigin{Kind: wire.OriginPage, PageID: b.PageID, RequestID: b.RequestID}
	// 智能体正停在一个等你回答的面板上：照旧直接送，消息上说「等你先回答上面的问题」。
	if _, waiting := a.currentSessionMenu(sid); waiting {
		a.stagedSendNow(c, actor, sid, b.ID, text, atts, page)
		return
	}
	m := stagedq.Message{ID: b.ID, Text: text, Attachments: atts, At: a.staged.nowMs(), Owner: actor, Source: "web", ExpandMentions: true}
	// 网页发送的唯一入口（I1）：会话阶段在跑一轮就进排队条，否则直接送。
	out, staged, err := a.admitQueuedSend(c.Request.Context(), sid, b.Rev, m, true, page)
	if err != nil {
		deliveryAPIError(c, errDeliveryUnavailable)
		return
	}
	switch {
	case !staged:
		a.stagedSendNow(c, actor, sid, b.ID, text, atts, page)
	case !out.OK:
		c.JSON(http.StatusConflict, gin.H{"error": out.Reason, "message": stagedReasonMessage(out.Reason), "list": a.stagedView(sid, out.List)})
	default:
		c.JSON(http.StatusAccepted, gin.H{"result": "staged", "list": a.stagedView(sid, out.List)})
	}
}

// stagedSendNow：不忙（或停在面板上）的话不进列表，直接走送达入口。回包同样带上列表（含 busy / sendNow），
// 网页按它决定排队条上的按钮怎么说。
func (a *App) stagedSendNow(c *gin.Context, actor, sid, id, text string, atts []wire.DeliverAttachment, page *wire.DeliveryOrigin) {
	d, err := a.queueSessionDelivery(c.Request.Context(), actor, sid, id, text, "web", nil, deliveryOpts{Origin: page, Attachments: atts, ExpandMentions: true})
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	res := gin.H{"result": "sent", "delivery": a.withSender(d)}
	if cur, err := a.stagedDo(c.Request.Context(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil); err == nil {
		res["list"] = a.stagedView(sid, cur.List)
	}
	c.JSON(http.StatusAccepted, res)
}

// stagedWrite 是其余改动共用的外壳：认人、读请求、交给迁移函数、回结果。
func (a *App) stagedWrite(build func(b stagedBody, mid string) (stagedq.Op, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		actor, sid := webActor(c), c.Param("id")
		var b stagedBody
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 400<<10)
		if c.Request.Method != http.MethodDelete && c.Request.ContentLength != 0 {
			if c.ShouldBindJSON(&b) != nil {
				deliveryAPIError(c, errors.New("invalid_input"))
				return
			}
		}
		if b.Rev == nil {
			if v := c.Query("rev"); v != "" {
				n, err := strconv.ParseUint(v, 10, 64)
				if err != nil {
					deliveryAPIError(c, errors.New("invalid_input"))
					return
				}
				b.Rev = &n
			}
		}
		op, ok := build(b, c.Param("mid"))
		if !ok || utf8.RuneCountInString(b.PageID) > 160 || utf8.RuneCountInString(b.RequestID) > 160 {
			deliveryAPIError(c, errors.New("invalid_input"))
			return
		}
		if _, code := a.deliverySession(actor, sid, true); code != "" {
			deliveryAPIError(c, errors.New(code))
			return
		}
		if op.Kind == stagedq.OpSaveEdit && a.checkMentionTokens(actor, op.Text) != nil {
			deliveryAPIError(c, errors.New("invalid_input"))
			return
		}
		if op.Kind == stagedq.OpMerge && !a.stagedMergeGate(c, sid, b) {
			return
		}
		page := &wire.DeliveryOrigin{Kind: wire.OriginPage, PageID: b.PageID, RequestID: b.RequestID}
		out, err := a.stagedDo(c.Request.Context(), sid, op, page)
		if err != nil {
			deliveryAPIError(c, errDeliveryUnavailable)
			return
		}
		if !out.OK {
			c.JSON(http.StatusConflict, gin.H{"error": out.Reason, "message": stagedReasonMessage(out.Reason), "list": a.stagedView(sid, out.List)})
			return
		}
		res := gin.H{"result": "ok", "list": a.stagedView(sid, out.List)}
		if len(out.Sends) > 0 {
			res["sent"] = out.Sends[len(out.Sends)-1].ID
		}
		c.JSON(http.StatusOK, res)
	}
}

// stagedMergeGate 是合并前的两道看：预览只回合并后的样子（不改列表）；真合并要先确认合出来的正文仍送得出去（单条上限），
// 超了回 400、列表不动。返回 false 表示已经回过话了。
func (a *App) stagedMergeGate(c *gin.Context, sid string, b stagedBody) bool {
	cur, err := a.stagedDo(c.Request.Context(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
	if err != nil {
		deliveryAPIError(c, errDeliveryUnavailable)
		return false
	}
	m, ok := stagedq.MergePreview(cur.List, b.IDs)
	if b.Preview {
		switch {
		case b.Rev != nil && *b.Rev != cur.List.Rev:
			c.JSON(http.StatusConflict, gin.H{"error": wire.StagedStale, "list": a.stagedView(sid, cur.List)})
		case !ok:
			r := stagedq.Merge(cur.List, cur.List.Rev, b.IDs, "\x00preview")
			c.JSON(http.StatusConflict, gin.H{"error": r.Reason, "message": stagedReasonMessage(r.Reason), "list": a.stagedView(sid, cur.List)})
		default:
			v := a.stagedView(sid, stagedq.List{Items: []stagedq.Message{m}})
			c.JSON(http.StatusOK, gin.H{"result": "preview", "preview": v.Items[0], "list": a.stagedView(sid, cur.List)})
		}
		return false
	}
	if ok && !(sessionMessageValid(m.Text) || m.Text == "" && len(m.Attachments) > 0) {
		deliveryAPIError(c, errors.New("invalid_input"))
		return false
	}
	return true
}
