package daemon

import (
	_ "embed"
	"testing"
)

// reset 清空判定缓存（仅测试用）。
func (c *opencodeFeatureCache) reset() {
	c.mu.Lock()
	c.entries = map[string]opencodeFeatureEntry{}
	c.last = map[string]opencodeFeatures{}
	c.mu.Unlock()
}

// completionInjectArgs 是不带 OpenCode 判定（按 1.x）的旧写法，沿用给既有用例。
func completionInjectArgs(vendor, daemonBin, sessionID string) (completionInjectResult, error) {
	return completionInjectArgsWith(vendor, daemonBin, sessionID, opencodeFeatures{}, tuiCompletionEffort{})
}

// useRealOpencodeProbe 让用例走真探测（真机门、桩二进制用例用）。
func useRealOpencodeProbe(t *testing.T) {
	t.Helper()
	prev := opencodeProbeRun
	opencodeProbeRun = runOpencodeProbe
	opencodeFeatureStore.reset()
	t.Cleanup(func() {
		opencodeProbeRun = prev
		opencodeFeatureStore.reset()
	})
}
