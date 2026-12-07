package daemon

import (
	"os"
	"strings"
)

// ── 系统代理透传────────────────────────────────────────────────────────
//
// 背景：daemon 起 agent 真 TUI（codex / claude / opencode / shell）时由 ptyEnv() 构造子进程环境，
// 全量继承 os.Environ()。Windows 的系统代理常只落在注册表 Internet Settings（非进程级 env），
// daemon 进程 env 里没有 *_PROXY → codex 子进程拿不到代理 → 直连 OpenAI 失败。
//
// 本文件是 OS 无关的纯函数（便于单测）：把「探测到的系统代理」并进子进程 env，且只在用户**未**显式
// 设过任何 *_PROXY 时才注入——尊重用户已有显式配置（与 proc_login.go 同款「读宿主 env ≠ 注入 key」
// 红线立场：代理只决定流量出口、不是 API key，不违「daemon 不注入 key / 不覆盖 HOME」）。
//
// 平台相关的「读系统设置」由 detectSystemProxy() 分文件实现（proxyenv_windows.go / proxyenv_other.go）。

// systemProxy 是探测到的系统代理：Server 形如 "http://127.0.0.1:7890"（空=无代理），
// Bypass 是平台原始的绕行列表（如 Windows ProxyOverride："<local>;*.aliyuncs.com"）。
type systemProxy struct {
	Server string
	Bypass string
}

// proxyEnvKeys 是子进程可能携带的全部代理相关环境变量名（统一大写比对，命中即视为用户已显式配置）。
// 只要 existing 里命中任一（不分大小写），mergeProxyEnv 即原样返回不覆盖。
var proxyEnvKeys = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
}

// hasAnyProxyEnv 报告 existing（"K=V" 形式）里是否已含任一代理变量（大小写均算）。
func hasAnyProxyEnv(existing []string) bool {
	for _, e := range existing {
		i := strings.IndexByte(e, '=')
		if i <= 0 {
			continue
		}
		key := strings.ToUpper(e[:i])
		for _, pk := range proxyEnvKeys {
			if key == pk {
				return true
			}
		}
	}
	return false
}

// mergeProxyEnv 把探测到的系统代理 sp 并进 existing 子进程环境，返回新的 env 列表：
//   - existing 已含任一 *_PROXY（大小写都算）→ 原样返回，尊重用户显式配置，不覆盖；
//   - sp.Server 为空（未探测到代理）→ 原样返回，不注入；
//   - 否则追加 HTTP_PROXY/HTTPS_PROXY/ALL_PROXY（大写 + 小写各一份，覆盖只认大写或只认小写的程序），
//     以及 NO_PROXY/no_proxy（由 sp.Bypass 转换；为空则不加），existing 其它项原样保留、不丢不重复。
func mergeProxyEnv(existing []string, sp systemProxy) []string {
	if sp.Server == "" || hasAnyProxyEnv(existing) {
		return existing
	}
	out := make([]string, 0, len(existing)+8)
	out = append(out, existing...)
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		out = append(out, k+"="+sp.Server)
	}
	if no := winBypassToNoProxy(sp.Bypass); no != "" {
		out = append(out, "NO_PROXY="+no, "no_proxy="+no)
	}
	return out
}

// applySystemProxyToProcess 把探测到的系统代理 sp 应用到 **daemon 自身进程环境**（opt-in
// KITE_DAEMON_USE_SYSTEM_PROXY）：仅当用户未显式设过任何 *_PROXY（os.Environ 里无命中）且
// 探测到代理（sp.Server 非空）时，os.Setenv HTTP(S)_PROXY/ALL_PROXY（大小写各一份）+ NO_PROXY（由 Bypass
// 转换）。使 account 设备授权 / enroll / 自更新 + relay 长连统一走同一代理。返回是否真应用 + 应用的代理串。
//
// 与 mergeProxyEnv（给 agent 子进程注代理）同款判据「已设不覆盖」，区别仅作用域：这里改 daemon 进程本身的
// env。红线：只设代理出口、绝不注入 API key、不覆盖 HOME（订阅计费红线，与 ptyEnv / proc_login 一致）。
func applySystemProxyToProcess(sp systemProxy) (applied bool, server string) {
	if sp.Server == "" || hasAnyProxyEnv(os.Environ()) {
		return false, ""
	}
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		_ = os.Setenv(k, sp.Server)
	}
	if no := winBypassToNoProxy(sp.Bypass); no != "" {
		_ = os.Setenv("NO_PROXY", no)
		_ = os.Setenv("no_proxy", no)
	}
	return true, sp.Server
}

// parseWinProxyServer 把 Windows ProxyServer 原始值规整成单个 "http://host:port"：
//   - 空 → 空串；
//   - "host:port"（无 scheme）→ "http://host:port"；
//   - "http=host:port;https=host:port;socks=host:port"（按协议分列）→ 优先取 https，其次 http，
//     再次 socks（socks 转 socks5://），全无则取第一个；
//   - 已带 scheme（"http://…" / "socks5://…"）→ 原样（去空白）。
func parseWinProxyServer(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "=") {
		// 按协议分列：http=… ;https=… ;socks=…
		byScheme := map[string]string{}
		var first string
		for _, part := range strings.Split(raw, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			j := strings.IndexByte(part, '=')
			if j <= 0 {
				continue
			}
			scheme := strings.ToLower(strings.TrimSpace(part[:j]))
			hostport := strings.TrimSpace(part[j+1:])
			if hostport == "" {
				continue
			}
			byScheme[scheme] = hostport
			if first == "" {
				first = hostport
			}
		}
		if hp := byScheme["https"]; hp != "" {
			return normalizeProxyURL(hp, "http")
		}
		if hp := byScheme["http"]; hp != "" {
			return normalizeProxyURL(hp, "http")
		}
		if hp := byScheme["socks"]; hp != "" {
			return normalizeProxyURL(hp, "socks5")
		}
		if first != "" {
			return normalizeProxyURL(first, "http")
		}
		return ""
	}
	return normalizeProxyURL(raw, "http")
}

// normalizeProxyURL 给无 scheme 的 host:port 补默认 scheme；已带 scheme 的原样返回。
func normalizeProxyURL(hostport, defScheme string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	if strings.Contains(hostport, "://") {
		return hostport
	}
	return defScheme + "://" + hostport
}

// winBypassToNoProxy 把 Windows ProxyOverride 转成 NO_PROXY 列表（逗号分隔）：
//   - 分号分隔 → 逗号分隔；
//   - "<local>" 标记 → 展开成本机回环 / 内网常见别名（localhost,127.0.0.1,::1）；
//   - 去空白 / 去空项 / 去重；空输入 → 空串。
func winBypassToNoProxy(override string) string {
	override = strings.TrimSpace(override)
	if override == "" {
		return ""
	}
	var items []string
	seen := map[string]bool{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		items = append(items, v)
	}
	for _, part := range strings.Split(override, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.EqualFold(part, "<local>") {
			add("localhost")
			add("127.0.0.1")
			add("::1")
			continue
		}
		add(part)
	}
	return strings.Join(items, ",")
}
