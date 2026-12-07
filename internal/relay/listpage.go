package relay

import (
	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/num"
)

// ── 列表分页/查询共享 helper（范式对齐委派列表 [F 批] getDelegations）────────────
//
// 统一 query 契约：`?q=<关键字>&limit=<页大小>&offset=<起点>`；响应带 `total`（匹配总数，前端算页数）、
// `limit`、`offset` 回显。缺省 = 第一页 + 默认页大小（各端点自定），向后兼容旧「一次全拉」客户端。

// pageParams 是解析后的列表查询参数。
type pageParams struct {
	Q      string
	Limit  int
	Offset int
}

// parsePageParams 解析 ?q&limit&offset：limit 钳 [1,maxPage]（缺省 = maxPage）、offset ≥ 0。
func parsePageParams(c *gin.Context, maxPage int) pageParams {
	return pageParams{
		Q:      c.Query("q"),
		Limit:  clampInt(num.AtoiDefault(c.Query("limit"), maxPage), 1, maxPage),
		Offset: max(num.AtoiDefault(c.Query("offset"), 0), 0),
	}
}

// pageSlice 对**已过滤**的全集做 offset/limit 切片，返回 (当前页, 匹配总数)。
// 越界 offset 返回空页 + 正确 total（前端据此回弹到有效页）。
func pageSlice[T any](rows []T, p pageParams) ([]T, int) {
	total := len(rows)
	if p.Offset >= total {
		return []T{}, total
	}
	end := p.Offset + p.Limit
	if end > total {
		end = total
	}
	return rows[p.Offset:end], total
}
