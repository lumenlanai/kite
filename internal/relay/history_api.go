package relay

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// 「回看」的网页接口。返回结构与 wire 里的类型逐字段对齐：
//   - POST /v1/sessions/record      机器令牌：daemon 交一份结构化会话记录（wire.ConvRecord）→ history_record.go
//   - GET  /v1/sessions/:id/continue 网页：这段已结束的对话现在能不能接上（continueCheck）
//   - POST /v1/tasks/:id/opened      网页：打开一条历史会话（只写 history_at）
//   - GET  /v1/history/search        网页：按标题 / 结局 / 对话全文检索历史会话
//   - GET  /v1/archives/:id/locate   网页：旧归档链接跳到对应会话（没有会话的旧归档回记录视图）
//
// 网页按码查文案；这里只回码。

func (a *App) getSessionContinue(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.continueCheck(c.Request.Context(), actor, c.Param("id")))
}

func (a *App) postTaskOpened(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	id := c.Param("id")
	task, found, err := a.tasks.GetTask(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	if !found || task.Owner != actor || task.DeletedAt != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": wire.HistoryErrNotFound})
		return
	}
	if task.EndedAt == nil {
		// 进行中的会话不在历史分组里，打开它不该动 history_at。
		c.JSON(http.StatusOK, gin.H{"historyAt": historyAtOf(task)})
		return
	}
	at, _, err := a.tasks.TouchTaskHistory(c.Request.Context(), actor, id, time.Now().UTC())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"historyAt": at.UnixMilli()})
}

// historyAtOf 取历史排序键的毫秒值（旧行回落结束时间）。
func historyAtOf(t AgentTask) int64 {
	if t.HistoryAt != nil {
		return t.HistoryAt.UnixMilli()
	}
	if t.EndedAt != nil {
		return t.EndedAt.UnixMilli()
	}
	return 0
}

func (a *App) getArchiveLocate(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	row, err := a.archiveVisibleTo(c.Request.Context(), actor, c.Param("id"))
	if err != nil {
		// 无权与不存在一律 404，不泄漏别人有没有这条归档。
		c.JSON(http.StatusNotFound, gin.H{"error": wire.HistoryErrNotFound})
		return
	}
	out := wire.ArchiveLocate{SessionID: row.SessionID, ArchiveID: row.ID}
	if sess, ok := a.sessions.Get(row.SessionID); ok && sess.TaskID != "" {
		out.TaskID = sess.TaskID
	}
	if _, st, found := a.currentRecord(c.Request.Context(), row.AccountID, row.SessionID); found {
		out.Record = st.State
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, out)
}
