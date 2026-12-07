// Package gitremote 把 git remote 归一成可比较的指纹。
//
// 🔴 它是**单一来源**：relay 用它认「两台机器上的这两个目录是不是同一个项目」，
// daemon 用它认「落点上已经有的那个仓，是不是 relay 让我取的这一个」。两侧口径必须逐字节
// 一致——各写一份的话，两边对同一个 remote 得出不同结论时没有任何地方会报错，
// 只会安静地多 clone 一份，或者安静地在错的仓上干活。
package gitremote

import (
	"net"
	"net/url"
	"regexp"
	"strings"
)

var (
	scpLikeRemote    = regexp.MustCompile(`^(?:([^@/]+)@)?([^:/]+):(.+)$`)
	windowsDrivePath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// Normalize 把一串 remote 归一成 `host/owner/repo` 形态。
// 认不出来的（本地路径、file://、空串）返回空串——空指纹表示「不参与自动认亲」，
// 这是一条正常路径，不是错误。
func Normalize(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	var host, path string
	switch {
	case strings.Contains(value, "://"):
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" {
			return ""
		}
		// file:// 与本地路径不参与认亲：它们不是「同一个远端」的证据。
		if strings.EqualFold(parsed.Scheme, "file") {
			return ""
		}
		host = parsed.Host
		path = parsed.Path
	default:
		// Windows 本地路径长得和 scp 形式一模一样（`C:\\work\\kite` vs `git@host:owner/repo`）。
		// 盘符是单个字母、后面跟斜杠，remote 的主机名不会长这样——先排掉，
		// 否则 daemon 在 Windows 上扫出来的每个目录都会变成一个假指纹。
		if windowsDrivePath.MatchString(value) {
			return ""
		}
		match := scpLikeRemote.FindStringSubmatch(value)
		if match == nil {
			return ""
		}
		host, path = match[2], match[3]
		// remote 的路径分隔符是 `/`。出现反斜杠说明这是本机路径，不是远端。
		if strings.Contains(path, "\\") {
			return ""
		}
	}
	// 端口不参与：同一个仓走 22 与走 2222 是同一个仓。
	// 用 SplitHostPort 而不是切最后一个冒号——IPv6 主机（`[::1]`）里冒号是地址的一部分，
	// 手切会把它剁成 `[:`。没有端口时 SplitHostPort 报错，原值保留即可。
	if bare, _, err := net.SplitHostPort(host); err == nil && bare != "" {
		host = bare
	}
	host = strings.ToLower(strings.TrimSpace(host))
	path = strings.Trim(strings.TrimSpace(path), "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.Trim(path, "/")
	if host == "" || path == "" {
		return ""
	}
	return host + "/" + path
}

// CarriesCredentials 报告这串 remote 里嵌了凭据。
//
// 🔴 单一来源：relay 用它决定「这条记忆里的地址能不能拿去 clone」，daemon 用它做最后一道
// 拦截。两边各写一份的话，对同一串地址得出不同结论时没有任何地方会报错——
// 而那一次的后果是用户的 token 经中继转发、并落进审计与日志。
//
// 分两档，因为它们不是同一件事：
//   - http/https 上的 userinfo 几乎只有一种用途——传 token（`https://ghp_xxx@…`）；
//   - ssh/git 上的 `git@host` 是**用户名**，是最常见的正规写法，`user:pass@` 才是凭据。
//
// scp 写法（`git@host:owner/repo`）同理：只有 `user:pass@` 那一种算凭据。
func CarriesCredentials(raw string) bool {
	value := strings.TrimSpace(raw)
	if value == "" {
		return false
	}
	lowered := strings.ToLower(value)
	if idx := strings.Index(value, "://"); idx >= 0 {
		userinfo := authorityUserinfo(value[idx+3:])
		if strings.HasPrefix(lowered, "https://") || strings.HasPrefix(lowered, "http://") {
			return userinfo != ""
		}
		return strings.Contains(userinfo, ":")
	}
	match := scpLikeRemote.FindStringSubmatch(value)
	if match == nil {
		return false
	}
	return strings.Contains(match[1], ":")
}

// authorityUserinfo 取 authority 段里 `@` 之前那一截（没有就是空串）。
func authorityUserinfo(rest string) string {
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return ""
	}
	return rest[:at]
}
