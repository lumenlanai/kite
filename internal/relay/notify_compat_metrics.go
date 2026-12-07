package relay

import (
	"context"
	"strings"

	"github.com/gin-gonic/gin"
)

type notifyCompatClientKey struct{}

// Bound the label set: never expose actor IDs, arbitrary UA strings or tokens.
func notifyCompatHTTPClient(c *gin.Context) string {
	if id, ok := webIdentityOf(c); ok && id.IsDelegated() {
		return "delegated"
	}
	ua := strings.ToLower(c.Request.UserAgent())
	switch {
	case strings.Contains(ua, "lumenlan"):
		return "app"
	case strings.Contains(ua, "mozilla/"):
		return "web"
	default:
		return "unknown"
	}
}
func notifyCompatContext(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, notifyCompatClientKey{}, client)
}
func noteDebugHistoryCompat(ctx context.Context) {
	client, _ := ctx.Value(notifyCompatClientKey{}).(string)
	if client == "" {
		client = "unknown"
	}
	Metrics().debugCompatCalls.WithLabelValues("history_merge", client).Inc()
}
