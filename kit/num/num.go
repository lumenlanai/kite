package num

import (
	"strconv"
	"strings"
	"time"
)

func AtoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return def
	}
	return n
}

// RetryAfterSecs 把剩余冷却向上取整为秒（至少 1）。
func RetryAfterSecs(d time.Duration) int {
	secs := int(d.Seconds())
	if time.Duration(secs)*time.Second < d {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	return secs
}

func RetryAfterHeader(retry time.Duration) string {
	secs := int(retry.Seconds())
	if time.Duration(secs)*time.Second < retry {
		secs++ // 向上取整
	}
	if secs < 1 {
		secs = 1
	}
	return strconv.Itoa(secs)
}
