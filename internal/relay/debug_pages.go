package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 调试页的三组：等你看（还没处理的请求）/ 已打开（仍然有效的隧道）/ 已结束（处理过、现在已经没有页面的请求）。
// 网页「调试」页与 MCP 工具共用这一份，两边看到的永远是同一组事实。

// endedDebugAskLimit 是「已结束」列表一次最多给多少条。
const endedDebugAskLimit = 50

// debugAskOutcome 是一条已处理请求的结局码：opened = 用户打开过；ignored = 用户忽略了。
// expired = 到期没人处理；withdrawn = 智能体自己撤回了。
const (
	debugAskOutcomeOpened    = "opened"
	debugAskOutcomeIgnored   = "ignored"
	debugAskOutcomeExpired   = "expired"
	debugAskOutcomeWithdrawn = "withdrawn"
)

// notifyHandledLister 是通知库里「已处理」查询的可选能力（内存库与 MySQL 库都有）。
type notifyHandledLister interface {
	ListHandled(ctx context.Context, accountID, typ string, limit int) ([]notify.Notification, error)
}

// endedDebugAskView 是「已结束」里的一条。
type endedDebugAskView struct {
	ID           string            `json:"id"`
	MachineID    string            `json:"machineId"`
	MachineLabel string            `json:"machineLabel"`
	Agent        string            `json:"agent,omitempty"`
	Port         int               `json:"port"`
	Path         string            `json:"path,omitempty"`
	Title        string            `json:"title,omitempty"`
	Note         string            `json:"note,omitempty"`
	ReviewFocus  *wire.ReviewFocus `json:"reviewFocus,omitempty"`
	CreatedAt    time.Time         `json:"createdAt"`
	HandledAt    time.Time         `json:"handledAt"`
	Outcome      string            `json:"outcome"`
}

// listEndedDebugAsks 列出自己名下处理过、并且此刻没有存活隧道的调试请求，处理时间新的在前。
// 数据源两路合并：待看表里已结束的（opened / ignored / expired / withdrawn，含按库时钟已过期但还没落库的），
// 加第二步数据合并之前通知库里已处理的历史记录（打开时标已接受，忽略时标已忽略，切换时被结算掉的也在内）。
// 都不是推测：通知保留期过了被清掉的不会出现，这是如实的上限而不是 bug。历史通知这一半 且 14 天调用为 0 后删除。
func (a *App) listEndedDebugAsks(ctx context.Context, owner string) ([]endedDebugAskView, error) {
	out := []endedDebugAskView{}
	live := map[string]bool{}
	for _, rec := range a.tunnelStore.ListByOwner(owner) {
		live[liveKey(rec.MachineID, int(rec.Port))] = true
	}
	views, err := a.views.List(ctx, owner, viewFilterEnded, endedDebugAskLimit*2)
	if err != nil {
		return nil, err
	}
	for _, v := range views {
		if live[liveKey(v.MachineID, v.Port)] {
			continue
		}
		outcome, handled := debugAskOutcomeExpired, v.ExpiresAt
		switch v.EffectiveStatus() {
		case decisionAnswered:
			outcome = debugAskOutcomeOpened
		case decisionWithdrawn:
			outcome = debugAskOutcomeWithdrawn
			if v.ResolvedBy == decisionByUser {
				outcome = debugAskOutcomeIgnored
			}
		}
		if v.ResolvedAt != nil {
			handled = *v.ResolvedAt
		}
		if v.ResolvedVia == "port_closed" {
			outcome = "closed"
		}
		out = append(out, endedDebugAskView{
			ID: v.ID, MachineID: v.MachineID, MachineLabel: a.machineLabelFor(v.MachineID),
			Agent: v.Agent, Port: v.Port, Path: v.Path, Title: v.Title, Note: v.Note, ReviewFocus: v.ReviewFocus,
			CreatedAt: v.CreatedAt, HandledAt: handled, Outcome: outcome,
		})
	}
	if lister, ok := a.notifyStore.(notifyHandledLister); ok {
		items, err := lister.ListHandled(ctx, owner, notify.TypeDebugTunnelAsk, endedDebugAskLimit*2)
		if err != nil {
			return nil, err
		}
		if len(items) > 0 {
			noteDebugHistoryCompat(ctx)
		}
		for i := range items {
			var p debugAskPayload
			if json.Unmarshal(items[i].Payload, &p) != nil || p.MachineID == "" {
				continue
			}
			if live[liveKey(p.MachineID, p.Port)] {
				continue
			}
			outcome := debugAskOutcomeIgnored
			if items[i].ActionState == notify.ActionAccepted {
				outcome = debugAskOutcomeOpened
			}
			out = append(out, endedDebugAskView{
				ID: items[i].ID, MachineID: p.MachineID, MachineLabel: a.machineLabelFor(p.MachineID),
				Agent: p.Agent, Port: p.Port, Path: p.Path, Title: p.Title, Note: p.Note, ReviewFocus: p.ReviewFocus,
				CreatedAt: items[i].CreatedAt, HandledAt: notify.HandledAt(items[i]), Outcome: outcome,
			})
		}
	}
	// 同一时刻的几条按编号倒序定序：翻页与重新读取时次序固定，不随存储遍历顺序变化。
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].HandledAt.Equal(out[j].HandledAt) {
			return out[i].HandledAt.After(out[j].HandledAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > endedDebugAskLimit {
		out = out[:endedDebugAskLimit]
	}
	return out, nil
}

func liveKey(machineID string, port int) string {
	return machineID + "\x00" + strconv.Itoa(port)
}

// listDebugAsksEnded 是 GET /v1/debug-asks/ended：「调试」页「已结束」那一组。
func (a *App) listDebugAsksEnded(c *gin.Context) {
	asks, err := a.listEndedDebugAsks(notifyCompatContext(c.Request.Context(), notifyCompatHTTPClient(c)), webActor(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "ask.list_failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"asks": asks})
}

type endedDebugAskCursor struct {
	HandledAt time.Time `json:"handledAt"`
	ID        string    `json:"id"`
}

func encodeEndedDebugAskCursor(v endedDebugAskView) string {
	raw, _ := json.Marshal(endedDebugAskCursor{HandledAt: v.HandledAt.UTC(), ID: v.ID})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeEndedDebugAskCursor(raw string) (endedDebugAskCursor, error) {
	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return endedDebugAskCursor{}, err
	}
	if len(body) == 0 || len(body) > 512 {
		return endedDebugAskCursor{}, errors.New("invalid cursor")
	}
	var c endedDebugAskCursor
	if err := json.Unmarshal(body, &c); err != nil || c.ID == "" || len(c.ID) > 160 || c.HandledAt.IsZero() {
		return endedDebugAskCursor{}, errors.New("invalid cursor")
	}
	return c, nil
}

func endedDebugAskComesAfter(v endedDebugAskView, c endedDebugAskCursor) bool {
	if !v.HandledAt.Equal(c.HandledAt) {
		return v.HandledAt.Before(c.HandledAt)
	}
	return v.ID < c.ID
}

// sliceEndedDebugAsks 在已按 (handledAt, id) 倒序截到 50 条的列表上按 after 切片。
// after 是上一页最后一条这两个值的编码；最后一页不返回 nextAfter。
func sliceEndedDebugAsks(list []endedDebugAskView, after string, limit int) ([]endedDebugAskView, string, error) {
	if limit <= 0 || limit > endedDebugAskLimit {
		return nil, "", errors.New("invalid limit")
	}
	start := list
	if after != "" {
		c, err := decodeEndedDebugAskCursor(after)
		if err != nil {
			return nil, "", err
		}
		remaining := make([]endedDebugAskView, 0, len(list))
		for _, item := range list {
			if endedDebugAskComesAfter(item, c) {
				remaining = append(remaining, item)
			}
		}
		start = remaining
	}
	if len(start) <= limit {
		return start, "", nil
	}
	page := start[:limit]
	return page, encodeEndedDebugAskCursor(page[len(page)-1]), nil
}
