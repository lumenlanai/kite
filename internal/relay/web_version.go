package relay

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

var webVersionRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// parseWebVersion 把 "" / "0.21.0" 解成可比较的三元组，并给出统一写法（带 v 前缀）。
// 空串返回 ok=false 且 err=nil（表示没配）；写法不对返回 err，启动即报，别让一个拼错的版本号静默关掉提示。
func parseWebVersion(raw string) (norm string, nums [3]int, ok bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nums, false, nil
	}
	m := webVersionRe.FindStringSubmatch(raw)
	if m == nil {
		return "", nums, false, fmt.Errorf("版本号需形如 v0.21.0，收到 %q", raw)
	}
	for i := 0; i < 3; i++ {
		n, convErr := strconv.Atoi(m[i+1])
		if convErr != nil {
			return "", nums, false, fmt.Errorf("版本号 %q 的数字过大", raw)
		}
		nums[i] = n
	}
	return fmt.Sprintf("v%d.%d.%d", nums[0], nums[1], nums[2]), nums, true, nil
}

func webVersionLess(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// normalizeWebVersions 校验并规整两个配置值。只配了下限、没配当前版本也是错：网页没有「更新到哪一版」可说。
func normalizeWebVersions(current, min string) (string, string, error) {
	cur, curN, curOK, err := parseWebVersion(current)
	if err != nil {
		return "", "", fmt.Errorf("KITE_RELAY_WEB_VERSION: %w", err)
	}
	low, lowN, lowOK, err := parseWebVersion(min)
	if err != nil {
		return "", "", fmt.Errorf("KITE_RELAY_WEB_MIN_VERSION: %w", err)
	}
	if lowOK && !curOK {
		return "", "", fmt.Errorf("KITE_RELAY_WEB_MIN_VERSION 需要同时配置 KITE_RELAY_WEB_VERSION")
	}
	if lowOK && webVersionLess(curN, lowN) {
		return "", "", fmt.Errorf("KITE_RELAY_WEB_MIN_VERSION(%s) 不能高于 KITE_RELAY_WEB_VERSION(%s)", low, cur)
	}
	return cur, low, nil
}

// webVersionPayload 返回要下发给网页的 web.version 帧载荷；没配当前版本则为 nil（不发帧）。
func (a *App) webVersionPayload() *wire.WebVersion {
	current := a.releaseHooks().WebLiveVersion()
	if current == "" {
		return nil
	}
	minimum := a.cfg.WebMinVersion
	_, low, lowOK, _ := parseWebVersion(minimum)
	_, live, _, _ := parseWebVersion(current)
	if lowOK && webVersionLess(live, low) {
		minimum = ""
	}
	return &wire.WebVersion{Current: current, MinCompatible: minimum}
}

// pushWebVersion 在网页连接建立时把版本信息发给这一条连接。
func (a *App) pushWebVersion(c *wsConn) {
	p := a.webVersionPayload()
	if p == nil {
		return
	}
	if f, err := wire.NewFrame(wire.TypeWebVersion, p); err == nil {
		c.enqueue(f)
	}
}
