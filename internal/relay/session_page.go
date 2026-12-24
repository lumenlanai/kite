package relay

import (
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// ── 会话按页取（侧栏「更早的已结束会话」滚动加载、按编号补取）──
//
// GET /v1/sessions 不带分页参数时继续返回完整的 {"sessions":[…]}，供手机应用和外部委托应用使用。
// GET /v1/sessions?state=live|ended|all&limit=&after=
//   响应 {"items":[Session…],"next":"<游标>","total":N}：游标分页约定见 cursor_page.go 与，
//   total 是该 state 下可见会话的全量准数（约定里的可选字段）。排序：更新时间从新到旧，同一时刻按编号升序。
//   游标记的是「位置」不是快照：已经翻过的行不会重复出现（更新时间只增不减）；但某个会话的更新时间变新了——改名、
//   重新恢复、新结束——它会移到已翻过的位置之前，**本轮翻页不会再出现它**，要下一次从头取才在最前面。网页靠机群快照
//   里最近的那批会话接住这种变化（见 fleet store 的合并），不是靠翻页补回来。
// GET /v1/sessions?ids=a,b,c      按编号补取（≤50 个，查不到或无权看的静默略过，不分页）。
// GET /v1/sessions/:id            取单个；无权 / 不存在 → 404（不暴露存在性）。
//
// 守门与机群快照同一口径：机器可见 + 会话级 scope（sessionsForActor），不串租。

const (
	sessionPageDefault = 30
	sessionPageMax     = 100
	sessionIDsMax      = 50
)

// sessionPageLess：更新时间从新到旧，同一时刻按编号升序（与游标定义一致）。
func sessionPageLess(a, b Session) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.ID < b.ID
}

func sessionStateMatches(state string, s Session) bool {
	switch state {
	case "ended":
		return s.EndedAt != nil
	case "live":
		return s.EndedAt == nil
	}
	return true
}

// sessionPage 是一页会话：约定的 {items,next}（见 cursor_page.go）加上可选的全量准数 total。
type sessionPage struct {
	CursorPage[Session]
	Total int `json:"total"`
}

// sessionPageKey 是会话在游标里的排序键：更新时间（纳秒）+ 编号。
func sessionPageKey(s Session) (int64, string) { return s.UpdatedAt.UnixNano(), s.ID }

// sessionPageFor 取 actor 可见的一页会话（已装饰成网页看到的样子）。
func (a *App) sessionPageFor(actor, state string, limit int, after *cursorPos, includeAutomation ...bool) sessionPage {
	visible := a.webSessionsForActor(actor)
	visible = botVisibleSessions(visible, len(includeAutomation) != 0 && includeAutomation[0])
	matched := make([]Session, 0, len(visible))
	for _, s := range visible {
		if sessionStateMatches(state, s) {
			matched = append(matched, s)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return sessionPageLess(matched[i], matched[j]) })
	page := sessionPage{CursorPage: ext.PageDescByKey(matched, after, limit, sessionPageKey), Total: len(matched)}
	a.decorateSessionsForWeb(nil, page.Items)
	markForeignTasks(page.Items, actor)
	return page
}

// sessionPageParams：带了其中任何一个就走分页形态。
var sessionPageParams = []string{"state", "limit", "after", "ids"}

func (a *App) getSessions(c *gin.Context) {
	actor := webActor(c)
	paged := false
	for _, k := range sessionPageParams {
		if _, ok := c.GetQuery(k); ok {
			paged = true
			break
		}
	}
	if !paged {
		c.JSON(http.StatusOK, gin.H{"sessions": botVisibleSessions(a.webSessionsForActor(actor), c.Query("includeAutomation") == "true")})
		return
	}
	if raw := strings.TrimSpace(c.Query("ids")); raw != "" {
		ids := strings.Split(raw, ",")
		if len(ids) > sessionIDsMax {
			c.JSON(http.StatusBadRequest, gin.H{"error": "ids 过多"})
			return
		}
		items := []Session{}
		seen := map[string]struct{}{}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if _, dup := seen[id]; dup || id == "" {
				continue
			}
			seen[id] = struct{}{}
			if !a.webSessionVisible(actor, id) {
				continue
			}
			if s, ok := a.sessions.Get(id); ok {
				items = append(items, s)
			}
		}
		a.decorateSessionsForWeb(nil, items)
		markForeignTasks(items, actor)
		c.JSON(http.StatusOK, sessionPage{CursorPage: CursorPage[Session]{Items: items}, Total: len(items)})
		return
	}
	state := c.DefaultQuery("state", "all")
	if state != "all" && state != "live" && state != "ended" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "state 无效"})
		return
	}
	limit, after, ok := parseCursorPageQuery(c, sessionPageDefault, sessionPageMax)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, a.sessionPageFor(actor, state, limit, after, c.Query("includeAutomation") == "true"))
}

// getSession 取单个会话；守门同 getSessionReplay：无权看 / 不存在一律 404。
func (a *App) getSession(c *gin.Context) {
	sid := c.Param("id")
	if !a.webSessionVisible(webActor(c), sid) {
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
		return
	}
	s, ok := a.sessions.Get(sid)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
		return
	}
	items := []Session{s}
	a.decorateSessionsForWeb(nil, items)
	markForeignTasks(items, webActor(c))
	c.JSON(http.StatusOK, gin.H{"session": items[0]})
}
