package relay

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// 会话临时文件预览地址。
//
// 面板里列着这次会话传过的文件，但在这之前双击它什么也不会发生——网页这一侧根本没有取字节的路：
// 文件在 OSS 上，daemon 直传直取，relay 只中转控制帧。这里补上唯一缺的那一环：
// **给网页铸一个短时效的只读地址**，字节仍然不过 relay。
//
// 三道闸，一道都不放宽（与 daemon 那条路同一套判据）：
//   - 会话必须是这个 owner 的（sessionFileScopeOK）；
//   - 中转位必须落在「这个 owner + 这个会话」的 session-files 前缀内（sessionFileKeyInScope）——
//     换一个会话 id 或换一个 owner 的 key 过来，一律当作不存在；
//   - 只铸 GET，不铸 PUT/DELETE；有效期跟着对象存储的短 TTL 走。
//
// 诚实边界（红线 G1）：预签名是纯计算，**不查对象是否还在**（查一次要拉字节，代价比预览本身还大）。
// 会话归档 purge 之后对象就没了——那时这里照样铸得出地址，字节在不在由取回那一刻见分晓，
// 网页取不到就说「这个文件已经不在了」。relay 从不声称对象还在，这是分工，不是遗漏。
const sessionFilePreviewTimeout = 10 * time.Second

func (a *App) getSessionFilePreview(c *gin.Context) {
	owner := webActor(c)
	sessionID := strings.TrimSpace(c.Param("id"))
	ref := strings.TrimSpace(c.Query("ref"))
	if sessionID == "" || ref == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session id and ref required"})
		return
	}
	scoped, err := a.sessionFileScopeOK(owner, sessionID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session ownership temporarily unavailable"})
		return
	}
	// 不区分「不属于你」与「不存在」：两者都是 404，不泄露记录存在性（与展开审计同口径）。
	if !scoped || !sessionFileKeyInScope(owner, sessionID, ref) {
		c.JSON(http.StatusNotFound, gin.H{"error": "session file not found"})
		return
	}
	if a.archiveStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "object storage not configured"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), sessionFilePreviewTimeout)
	defer cancel()
	url, err := a.fileXferGetURL(ctx, ref, ext.TeamFileBrowser)
	if err != nil || url == "" {
		a.log.Warn("kite-relay: 会话临时文件预览地址铸造失败",
			zap.String("session", sessionID), zap.Error(err))
		c.JSON(http.StatusNotFound, gin.H{"error": "session file gone"})
		return
	}
	// 顺带把「这是个什么文件」一并回过去。
	//
	// 🔴 key 是 `…/session-files/{sessionId}/{nonce}`，**不含文件名**，所以判类型只能靠
	// 调用方带上来的 name。它只用来查扩展名表，不参与 key 构造（key 仍是 ref 且已过前缀强校验），
	// 因此这里多收一个 name 不放宽任何一道闸。
	// 表用 wire 那份共享的——与 daemon 给机器文件判类型的是同一张，
	// 否则会长出「机器文件里能预览、临时文件里说不支持」这种两处不一致（正是这次要修的）。
	name := strings.TrimSpace(c.Query("name"))
	kind, mime := wire.PreviewKindOf(name)
	if wire.IsOfficePreviewKind(kind) && c.Query("office") != "1" {
		kind, mime = "", ""
	}
	c.JSON(http.StatusOK, gin.H{
		"url": url, "kind": kind, "mimeType": mime, "lang": wire.GuessLang(name),
	})
}
