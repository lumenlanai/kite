package daemon

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// ownerLoginScopes 是「只为确认登录的是哪个账号」那次授权申请的权限：只有身份，没有 kite 等其它权限。
var ownerLoginScopes = []string{"identity"}

var userCodePattern = regexp.MustCompile(`^[A-Za-z0-9-]{4,24}$`)

// validUserCode 机器码只能是字母数字和短横线：它会原样出现在给用户的提示里。
func validUserCode(code string) bool { return userCodePattern.MatchString(code) }

// validateAuthorizationURL 核对账号服务响应里的授权地址，它会被放进给用户的提示里。
// 地址的 origin（协议 + 主机 + 端口）必须**精确等于**本机配置的某个授权 origin（authorizationOrigins）：
//   - 不从上级域推导信任，因为同一注册域下也可能托管用户内容，
//     推导出来的信任会把用户能放内容的地方认成登录页；
//   - 必须是 https；只有配置里明确写了 http 回环 origin（开发环境）时，才接受同一个 http 回环 origin；
//   - 不带用户信息（user:pass@）。
//
// 允许的 origin 只来自本机配置，不从云鸢或账号服务的响应里取。
func validateAuthorizationURL(raw string, allowedOrigins []string) error {
	if len(allowedOrigins) == 0 {
		return errors.New("本机没有配置账号服务地址")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("地址无法解析")
	}
	if u.User != nil {
		return errors.New("地址里带了用户信息")
	}
	origin, ok := originOf(u)
	if !ok {
		return errors.New("地址不是 https")
	}
	if slices.Contains(allowedOrigins, origin) {
		return nil
	}
	return errors.New("地址不在本机信任的登录地址里")
}

// authorizationOrigins 算出本机信任的授权 origin：账号服务自己的 origin（默认且必有），加上配置里显式列入的
// （账号服务的授权页确实在另一台主机上时才需要，KITE_DAEMON_AUTH_ORIGINS）。每一项必须是不带路径的精确 origin；
// 不合格的（含非回环的 http）一律丢弃并返回出来，调用方记日志——宁可少信一个，也不放宽。
func authorizationOrigins(accountBaseURL string, extra []string) (origins, dropped []string) {
	add := func(raw string) {
		if o, ok := parseOriginSpec(raw); ok {
			if !slices.Contains(origins, o) {
				origins = append(origins, o)
			}
			return
		}
		dropped = append(dropped, raw)
	}
	if strings.TrimSpace(accountBaseURL) != "" {
		add(accountBaseURL)
	}
	for _, e := range extra {
		add(e)
	}
	return origins, dropped
}

// parseOriginSpec 解析一条配置里的 origin：只能是 协议://主机[:端口]，允许末尾一个 /。
func parseOriginSpec(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	return originOf(u)
}

// originOf 取地址的 origin：协议与主机小写，默认端口（https 的 443、http 的 80）去掉。
// 只认 https，以及主机是回环地址的 http（开发环境）；其它一律不是一个可以信任的 origin。
func originOf(u *url.URL) (string, bool) {
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname())
	if !validOriginHost(host) {
		return "", false
	}
	switch {
	case scheme == "https":
	case scheme == "http" && isLoopbackHost(host):
	default:
		return "", false
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host, true
}

// hostPattern 是主机名的合法形态：字母数字和短横线组成的标签，用点分开。通配符（*.example.com）、下划线、空格之类
// 一律不是主机名：它们在 URL 里能被解析出来，但不能让它们混进「精确的 origin」里去。
var hostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func validOriginHost(host string) bool {
	if host == "" {
		return false
	}
	return net.ParseIP(host) != nil || hostPattern.MatchString(host)
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
