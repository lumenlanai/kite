package relay

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// ── 长列表的游标分页约定（全站通用，流量面板是第一个用户）──
//
// 请求：GET <list>?limit=<n>&after=<cursor>
//   - limit 缺省取调用方的默认页大小，超过上限按上限；非正整数回 400。
//   - after 缺省 = 第一页；其余必须是上一页响应里的 next，原样带回。网页和智能体都不解析它。
// 响应：{"items":[...],"next":"<cursor>"}
//   - next 缺省（空）= 到底了，没有下一页；有值 = 还有，用它取下一页。
//   - 列表本身按「排序键从大到小、同键按 id 升序」排好，游标记的是上一页最后一行的位置（键 + id），不是页码。
//     翻页期间数据在变时的保证（如实说明，不要多承诺）：
//       · 已翻过的行不会重复出现——前提是排序键只增不减（累计用量、创建时间这类）；键会下降的列表，
//         已翻过的行可能掉到游标之后再出现一次，这类列表要么不用本约定，要么在调用方去重；
//       · 翻页期间排名上升、越过当前游标位置的行（例如后面某个会话的用量猛涨到比游标键还大），本轮翻页不会再出现，
//         重新从第一页拉（刷新 / 重新打开）后可见；新插入的、键比游标大的行同理。
//   - 名字之类要额外查询的字段，只为当页的行去查（先 pageDescByKey 切页，再补字段）。
// 网页一侧对应 apps/kite-web/src/composables/useCursorPager.ts 与 components/PagerFooter.vue，三者同一份约定，改一处要改两处。

const (
	cursorParamLimit = "limit"
	cursorParamAfter = "after"
)

// CursorPage 是任意列表的一页。Next 为空表示到底。
type CursorPage[T any] = ext.CursorPage[T]

// cursorPos 是「上一页最后一行」的位置。
type cursorPos = ext.CursorPos

func encodeCursor(key int64, id string) string { return ext.EncodeCursor(key, id) }

// decodeCursor：空串 = 第一页（返回 nil, true）；形态不对返回 ok=false。
func decodeCursor(s string) (*cursorPos, bool) {
	if s == "" {
		return nil, true
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	keyStr, id, found := strings.Cut(string(raw), ":")
	if !found {
		return nil, false
	}
	key, err := strconv.ParseInt(keyStr, 10, 64)
	if err != nil || key < 0 {
		return nil, false
	}
	return &cursorPos{Key: key, ID: id}, true
}

// parseCursorLimit 读 limit；不合法时已经回了 400，调用方直接 return。
func parseCursorLimit(c *gin.Context, defLimit, maxLimit int) (int, bool) {
	limit := defLimit
	if v := c.Query(cursorParamLimit); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "limit 无效"})
			return 0, false
		}
		limit = n
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	return limit, true
}

// parseCursorPageQuery 读 limit 与游标。游标默认用 after，接口可以指定自己的查询参数名。
func parseCursorPageQuery(c *gin.Context, defLimit, maxLimit int, cursorParam ...string) (limit int, after *cursorPos, ok bool) {
	limit, ok = parseCursorLimit(c, defLimit, maxLimit)
	if !ok {
		return 0, nil, false
	}
	key := cursorParamAfter
	if len(cursorParam) > 0 {
		key = cursorParam[0]
	}
	after, valid := decodeCursor(c.Query(key))
	if !valid {
		if key == cursorParamAfter {
			c.JSON(http.StatusBadRequest, gin.H{"error": "分页位置无效，请刷新后重试"})
		} else {
			rejectInvalidPageCursor(c)
		}
		return 0, nil, false
	}
	return limit, after, true
}

func rejectInvalidPageCursor(c *gin.Context) { ext.RejectInvalidPageCursor(c) }

// 按路径字典序升序翻页的列表（行动档案文件）：排序键是字符串、不是数字，游标记「上一页最后一个路径」。
// 仍是不透明串（base64url），网页和智能体都不解析它；翻页期间新增的路径若排在游标之前，本轮翻页不会再出现，刷新后可见。
func encodePathCursor(path string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(path))
}

// parsePathCursorQuery 读 limit / after（路径游标）；after 空 = 第一页。不合法时已经回了 400。
func parsePathCursorQuery(c *gin.Context, defLimit, maxLimit int) (limit int, after string, ok bool) {
	limit, ok = parseCursorLimit(c, defLimit, maxLimit)
	if !ok {
		return 0, "", false
	}
	if v := c.Query(cursorParamAfter); v != "" {
		raw, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil || len(raw) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "分页位置无效，请刷新后重试"})
			return 0, "", false
		}
		after = string(raw)
	}
	return limit, after, true
}
