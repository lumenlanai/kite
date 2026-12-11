package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	pathpkg "path"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) registerGroupRoutes(web *gin.RouterGroup) {
	web.GET("/groups", a.groupHTTP(sessiontools.GroupList))
	web.POST("/groups", a.denyDemo("group.create"), a.groupHTTP(sessiontools.GroupCreate))
	web.GET("/groups/:id", a.groupHTTP(sessiontools.GroupGet))
	web.POST("/groups/:id/members", a.denyDemo("group.members"), a.groupHTTP(sessiontools.GroupUpdateMembers))
	web.POST("/groups/:id/messages", a.denyDemo("group.say"), a.groupHTTP(sessiontools.GroupSay))
	web.GET("/groups/:id/messages", a.groupHTTP(sessiontools.GroupReadMessages))
	web.POST("/groups/:id/control", a.denyDemo("group.control"), a.groupHTTP(sessiontools.GroupControl))
	web.POST("/groups/:id/topics", a.denyDemo("group.topic"), a.groupHTTP(sessiontools.GroupStartTopic))
	web.POST("/groups/:id/topic/end", a.denyDemo("group.end"), a.groupHTTP(sessiontools.GroupEndTopic))
	web.POST("/groups/:id/topic/minutes", a.denyDemo("group.minutes"), a.groupHTTP(sessiontools.GroupSubmitMinutes))
	web.POST("/groups/:id/topics/:tid/draft", a.denyDemo("group.draft"), a.groupHTTP(sessiontools.GroupToActionDraft))
	web.POST("/groups/:id/topics/:tid/plan", a.denyDemo("group.plan"), a.groupHTTP(sessiontools.GroupToProjectPlan))
	web.GET("/groups/:id/files", a.groupHTTP(sessiontools.GroupListFiles))
	web.PUT("/groups/:id/files/*path", a.denyDemo("group.file"), a.groupHTTP(sessiontools.GroupPutFile))
	a.registerProjectPlanRoutes(web)
}

func (a *App) getGroupFile(c *gin.Context) {
	path := strings.TrimPrefix(c.Param("path"), "/")
	rawPath := c.Query("path")
	content := path == "content"
	who := groupCaller{Owner: webActor(c)}
	if value, ok := c.Get("agentCredential"); ok {
		credential, ok := value.(ext.AgentCredential)
		if !ok || !content || !a.agentToolPermitted(agentCredential(credential), sessiontools.GroupReadFile) {
			c.JSON(http.StatusForbidden, gin.H{"error": "scope_denied"})
			return
		}
		who.SessionID = callerSessionOf(agentCredential(credential))
	}
	if !content {
		a.groupHTTP(sessiontools.GroupReadFile)(c)
		return
	}
	version := 0
	if value := c.Query("version"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 {
			groupHTTPError(c, errInvalidArguments)
			return
		}
		version = parsed
	}
	_, body, err := a.readGroupFileVersion(c.Request.Context(), who, c.Param("id"), rawPath, version)
	if err != nil {
		groupHTTPError(c, err)
		return
	}
	if c.Query("download") == "1" {
		filename := strings.ReplaceAll(url.QueryEscape(pathpkg.Base(rawPath)), "+", "%20")
		c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+filename)
	}
	c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(body))
}

func (a *App) groupHTTP(method string) gin.HandlerFunc {
	return func(c *gin.Context) {
		values := make(map[string]any)
		if c.Request.Method != http.MethodGet {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 13<<20)
			if err := c.ShouldBindJSON(&values); err != nil || values == nil {
				groupHTTPError(c, errInvalidArguments)
				return
			}
		}
		for _, name := range []string{"after", "memberId", "sessionId", "query"} {
			if v := c.Query(name); v != "" {
				values[name] = v
			}
		}
		if q := c.Query("q"); q != "" {
			values["query"] = q
		}
		for _, name := range []string{"fromSeq", "beforeSeq", "toSeq", "limit", "version", "offset"} {
			if parsed := c.Query(name); parsed != "" {
				n, err := strconv.ParseInt(parsed, 10, 64)
				if err != nil || n < 0 {
					groupHTTPError(c, errInvalidArguments)
					return
				}
				values[name] = n
			}
		}
		if id := c.Param("id"); id != "" {
			values["groupId"] = id
		}
		if tid := c.Param("tid"); tid != "" {
			values["topicId"] = tid
		}
		if path := c.Param("path"); path != "" {
			values["path"] = strings.TrimPrefix(path, "/")
		}
		data, err := json.Marshal(values)
		if err != nil {
			groupHTTPError(c, errInvalidArguments)
			return
		}
		result, err := a.callGroupService(c.Request.Context(), groupCaller{Owner: webActor(c)}, method, data)
		if err != nil {
			groupHTTPError(c, err)
			return
		}
		c.JSON(http.StatusOK, result)
	}
}

func (a *App) groupReadMessages(ctx context.Context, who groupCaller, id string, query groupMessageQuery) ([]wire.GroupMessageView, uint64, error) {
	if query.Query != "" && !groupRuneRange(strings.TrimSpace(query.Query), 2, 160) {
		return nil, 0, errInvalidArguments
	}
	g, err := a.groups.store.get(ctx, who.Owner, id)
	if err != nil {
		return nil, 0, err
	}
	if _, err := groupAuthorize(g, who, "read"); err != nil {
		return nil, 0, err
	}
	if query.Limit < 1 {
		query.Limit = 50
	}
	limit := min(query.Limit, 100)
	query.Limit = limit + 1
	rows, err := a.groups.store.messages(ctx, g.Owner, g.ID, query)
	if err != nil {
		return nil, 0, err
	}
	var next uint64
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].Seq
	}
	views := make([]wire.GroupMessageView, 0, len(rows))
	for _, row := range rows {
		views = append(views, groupMessageView(g.ID, row))
	}
	return views, next, nil
}

func (a *App) groupReadFile(ctx context.Context, who groupCaller, id, path string, version, offset, limit int) (map[string]any, error) {
	if offset < 0 || limit < 0 {
		return nil, errInvalidArguments
	}
	file, body, err := a.readGroupFileVersion(ctx, who, id, path, version)
	if err != nil {
		return nil, err
	}
	out := groupTextWindow(body, offset, limit)
	out["path"], out["version"], out["sha256"], out["size"], out["link"] = path, file.Version, file.Sha256, file.Size, groupFileLink(id, path, file.Version)
	return out, nil
}

func (a *App) readGroupFileVersion(ctx context.Context, who groupCaller, id, path string, version int) (groupFile, string, error) {
	if !groupDocPath(path, true) || version < 0 {
		return groupFile{}, "", errGroupFilePath
	}
	g, err := a.groups.store.get(ctx, who.Owner, id)
	if err != nil {
		return groupFile{}, "", err
	}
	if _, err := groupAuthorize(g, who, "read"); err != nil {
		return groupFile{}, "", err
	}
	rows, err := a.groups.store.files(ctx, g.Owner, g.ID, groupFileQuery{Path: path, Version: version, Limit: 1})
	if err != nil {
		return groupFile{}, "", err
	}
	if len(rows) == 0 {
		return groupFile{}, "", errDocNotFound
	}
	file := rows[0]
	body, err := a.groupObjects.readMarkdown(ctx, file.Key, file.Sha256)
	return file, body, err
}

func groupTextWindow(body string, offset, limit int) map[string]any {
	if limit <= 0 {
		limit = 20_000
	}
	runes := []rune(body)
	from := min(max(offset, 0), len(runes))
	to := min(len(runes), from+min(limit, 100_000))
	result := map[string]any{"text": string(runes[from:to]), "offset": from, "returned": to - from, "totalRunes": len(runes), "truncated": to < len(runes)}
	if to < len(runes) {
		result["nextOffset"] = to
	}
	return result
}
