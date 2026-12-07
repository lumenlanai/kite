package relay

import (
	"os"
	"strings"

	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type InfConfig struct {
	DBPolicy           dbpolicy.Mode
	InboxWatermarkOnly bool
	ActionUsageSummary bool
	UsageRedisAddr     string
	UsageRedisUsername string
	UsageRedisPassword string
	UsageRedisDB       int
}

func loadInfConfig() InfConfig {
	mode := dbpolicy.ModeReport
	if strings.EqualFold(strings.TrimSpace(os.Getenv("KITE_RELAY_DB_POLICY")), "strict") {
		mode = dbpolicy.ModeStrict
	}
	return InfConfig{
		DBPolicy:           mode,
		InboxWatermarkOnly: envBool("KITE_RELAY_INBOX_WATERMARK_ONLY", false),
		ActionUsageSummary: envBool("KITE_RELAY_ACTION_USAGE_SUMMARY", false),
		UsageRedisAddr:     strings.TrimSpace(env("KITE_RELAY_USAGE_REDIS_ADDR", "")),
		UsageRedisUsername: env("KITE_RELAY_USAGE_REDIS_USERNAME", ""),
		UsageRedisPassword: env("KITE_RELAY_USAGE_REDIS_PASSWORD", ""),
		UsageRedisDB:       envInt("KITE_RELAY_USAGE_REDIS_DB", 2),
	}
}
