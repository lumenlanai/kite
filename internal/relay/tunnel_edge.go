package relay

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/web/shared"
	"github.com/lumenlanai/kite/wire"
)

// ── 调试隧道的公网边缘──
//
// 它挂在 gin 之外、http.Server 之内：按 Host 分流——命中 `kite-debug-<id>.<域>` 的请求归隧道，
// 其余原样交给控制台与 API 的路由树。这样隧道承载与 `/v1/...` 完全不相干，既不抢路径，
// 也不吃 gin 的中间件（CORS、鉴权、限流都是给控制台用的，隧道有自己的门）。

//go:embed tunnel_toolbar.js
var tunnelToolbarJS string

// 调试页打不开时给的那一页。它自成一页、不依赖控制台的任何资源——
// 隧道子域与控制台跨源，那边的 CSS / JS / 字体在这里一个都取不到；而且被拒的人未必登录过，
// 把他重定向到控制台只会再撞一道登录门。
//
//go:embed tunnel_closed.html
var tunnelClosedHTML string

// 关闭页用到的图形（品牌 mark、首屏插画、四个能力图标）。按仓规矩每张图都是独立的 SVG 文件，
// 页面用 <img src> 引用，不往 HTML 里内联——改图只改那一个文件。
//
//go:embed assets/kite-hero.svg assets/ic-remote.svg assets/ic-yours.svg assets/ic-unattended.svg assets/ic-audit.svg
var tunnelImages embed.FS

const (
	// tunnelPrefsPath 是工具条存个人偏好（快捷键）的入口：同源、凭这条隧道的 cookie，
	// relay 据登记解出 owner 再按账号存——每条隧道是独立子域，localStorage 换一条就丢。
	tunnelPrefsPath = "/__kite/prefs"
	// tunnelClosePath 让用户在调试页上直接关掉它自己：凭这条隧道的 cookie 就能证明
	// 「你是它的持有者」，不必回控制台再找一遍。
	tunnelClosePath = "/__kite/close"
	// tunnelInjectMaxBytes 是允许注入工具条的 HTML 上限。超过就原样透出——
	// 把一个几十 MB 的页面整个读进内存去插一行，代价远大于收益。
	tunnelInjectMaxBytes = 4 << 20
	// tunnelEnterPath 是「拿一次性票换 cookie」的入口。它是隧道子域下**唯一**由 relay 自己
	// 处理的路径，其余一律转发给本机调试页——所以它带一个不会与真实调试页撞车的前缀。
	tunnelEnterPath = "/__kite/enter"
	// tunnelImgPrefix 下是关闭页用到的静态图。它们在鉴权之前放行——那一页正是给「进不来的人」
	// 看的，图取不到就只剩一排破图框。回的是几个静态 SVG，没有任何副作用；名字必须命中
	// embed 进来的白名单，拼不出目录穿越。
	tunnelImgPrefix = "/__kite/img/"
	// tunnelProxyIdleConns 是每条隧道复用的空闲连接数。复用能省掉每个资源一次开流往返。
	tunnelProxyIdleConns = 8
)

// tunnelEdge 承载隧道子域上的全部 HTTP 流量。
type tunnelEdge struct {
	windowTicket func(ctx context.Context, owner, id, path string) (tunnelView, int, string)
	domain       string // 承载域，例如 debug.example.com。留空时关闭隧道
	portHost     string
	portScheme   string
	portProxy    func(*http.Request) bool
	webBase      string // 控制台基址，用于把失效页交给前端出文案
	textOverlay  sessiontools.TextOverlay
	store        *tunnelStore
	streams      *tunnelStreamHub
	log          *zap.Logger
	onDenied     func(tunnelID, reason, sourceIP string) // 审计钩子
	// onSelfClose 是「用户在调试页上自己按了关闭」的收尾出口，由 App 接上。
	onSelfClose func(tunnelID string)
	// listTargets 列这个账号名下还能接收草稿的对话；deliverDraft 把草稿填进其中一个的输入行。
	// 返回的 code 非空表示「做不到」，由工具条按码出话（relay 不回文案）。
	listTargets  func(owner, machineID string) []tunnelTarget
	deliverDraft func(owner, sessionID, text string, attachments []wire.TermComposeAttachment) (string, error)
	// listStarters 列「可以在哪台机器上起一个什么样的新对话」；startSession 就地起一个；
	// waitReady 等它真的起来。三者一起构成「名下没有在跑的对话时也能把图交出去」。
	listStarters func(owner, machineID string) []debugStartTarget
	startSession func(owner, machineID, agent, workspace string) (string, string, error)
	waitReady    func(sessionID string) bool
	// machineLabel 把机器 id 翻成用户给这台机器起的名字（网页别名 → hostname）。
	// 工具条上只出现名字：id 是内部标识，用户看不懂也认不出是哪台机器。
	machineLabel func(machineID string) string
	// loadPrefs / savePrefs 是工具条个人偏好（快捷键、工具条停靠位置）的出入口，由 App 接到落库仓储上。
	// 抽成回调是为了让边缘不直接依赖仓储——它只认「这条隧道的 owner 是谁」。
	loadPrefs func(owner string) json.RawMessage
	savePrefs func(owner string, raw json.RawMessage) error
	mu        sync.Mutex
	proxies   map[string]*httputil.ReverseProxy
	transport map[string]*http.Transport
}

func newTunnelEdge(domain, webBase string, store *tunnelStore, streams *tunnelStreamHub, log *zap.Logger) *tunnelEdge {
	return &tunnelEdge{
		domain: strings.TrimSpace(domain), webBase: strings.TrimRight(webBase, "/"),
		store: store, streams: streams, log: log,
		proxies: map[string]*httputil.ReverseProxy{}, transport: map[string]*http.Transport{},
	}
}

// enabled 报告本部署是否配了隧道承载域。没配就整条功能关着——API 会如实说，而不是签发一个打不开的地址。
func (e *tunnelEdge) enabled() bool { return e != nil && (e.domain != "" || e.portHost != "") }

func (e *tunnelEdge) externalScheme() string {
	if e.portHost != "" && e.portScheme == "http" {
		return "http"
	}
	return "https"
}

func (e *tunnelEdge) servePort(port int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := net.JoinHostPort(e.portHost, strconv.Itoa(port))
		if !strings.EqualFold(r.Host, expected) || e.portProxy == nil || !e.portProxy(r) {
			writeTunnelClosedPage(w, e.webBase, "gone", http.StatusForbidden, e.textOverlay)
			return
		}
		if strings.HasPrefix(r.URL.Path, tunnelImgPrefix) {
			writeTunnelImage(w, strings.TrimPrefix(r.URL.Path, tunnelImgPrefix))
			return
		}
		rec, ok := e.store.ByExternalPort(port)
		if !ok {
			writeTunnelClosedPage(w, e.webBase, "gone", http.StatusForbidden, e.textOverlay)
			return
		}
		e.serve(w, r, rec.ID)
	})
}

// requestScheme is called after servePort verifies the forwarding peer. The
// public/subdomain edge always uses HTTPS and ignores caller-supplied headers.
func (e *tunnelEdge) requestScheme(r *http.Request) string {
	if e.portHost == "" {
		return "https"
	}
	if proto := r.Header.Values("X-Forwarded-Proto"); len(proto) == 1 && proto[0] == "https" {
		return "https"
	}
	return "http"
}

func teamTunnelPortProxy(trusted []string) func(*http.Request) bool {
	var prefixes []netip.Prefix
	for _, entry := range trusted {
		if addr, err := netip.ParseAddr(entry); err == nil {
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		} else if prefix, err := netip.ParsePrefix(entry); err == nil {
			prefixes = append(prefixes, prefix)
		}
	}
	return func(r *http.Request) bool {
		peer, err := netip.ParseAddr(clientIPOf(r))
		if err != nil {
			return false
		}
		for _, prefix := range prefixes {
			if prefix.Contains(peer.Unmap()) {
				// Docker service discovery tracks the web container when it is recreated.
				ctx, cancel := context.WithTimeout(r.Context(), time.Second)
				defer cancel()
				webIPs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", "web")
				if err != nil {
					return false
				}
				for _, webIP := range webIPs {
					if webIP.Unmap() == peer.Unmap() {
						return true
					}
				}
				return false
			}
		}
		return false
	}
}

// Bind the entire range before serving any request so a partial port range never becomes live.
func (e *tunnelEdge) listenPorts(ctx context.Context, ports tunnelPortRange) error {
	listeners := make([]net.Listener, 0, ports.last-ports.first+1)
	var listen net.ListenConfig
	for port := ports.first; port <= ports.last; port++ {
		ln, err := listen.Listen(ctx, "tcp", ":"+strconv.Itoa(port))
		if err != nil {
			for _, bound := range listeners {
				_ = bound.Close()
			}
			return fmt.Errorf("listen on team tunnel port %d: %w", port, err)
		}
		listeners = append(listeners, ln)
	}
	servers := make([]*http.Server, len(listeners))
	for i, ln := range listeners {
		port := ports.first + i
		server := &http.Server{Handler: e.servePort(port), ReadHeaderTimeout: 10 * time.Second}
		servers[i] = server
		go func() {
			if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.log.Error("team debug listener stopped", zap.Int("port", port), zap.Error(err))
			}
		}()
	}
	context.AfterFunc(ctx, func() {
		for _, server := range servers {
			_ = server.Close()
		}
	})
	return nil
}

// Wrap 把隧道边缘套在控制台路由外面。
func (e *tunnelEdge) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !e.enabled() {
			next.ServeHTTP(w, r)
			return
		}
		id, ok := tunnelIDFromHost(r.Host, e.domain)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		e.serve(w, r, id)
	})
}

// serve 处理一条落在隧道子域上的请求。
func (e *tunnelEdge) serve(w http.ResponseWriter, r *http.Request, tunnelID string) {
	if strings.HasPrefix(r.URL.Path, tunnelImgPrefix) {
		writeTunnelImage(w, strings.TrimPrefix(r.URL.Path, tunnelImgPrefix))
		return
	}
	if r.URL.Path == tunnelEnterPath {
		e.handleEnter(w, r, tunnelID)
		return
	}
	if r.URL.Path == "/__kite/window-ticket" {
		e.handleWindowTicket(w, r, tunnelID)
		return
	}
	if r.URL.Path == tunnelClosePath {
		e.handleSelfClose(w, r, tunnelID)
		return
	}
	if r.URL.Path == tunnelPrefsPath {
		e.handlePrefs(w, r, tunnelID)
		return
	}
	if r.URL.Path == tunnelTargetsPath {
		e.handleTargets(w, r, tunnelID)
		return
	}
	if r.URL.Path == tunnelDeliverPath {
		e.handleDeliver(w, r, tunnelID)
		return
	}
	if r.URL.Path == tunnelReviewFocusPath {
		e.handleReviewFocus(w, r, tunnelID)
		return
	}
	rec, ok := e.store.Get(tunnelID)
	if !ok {
		// 泛解析让任何人都能试到这个地址；不存在与已过期给同一种回答，不泄露哪条隧道曾经存在。
		e.deny(w, r, tunnelID, "gone")
		return
	}
	cookie, err := r.Cookie(tunnelCookieNameFor(rec))
	if err != nil || !e.store.VerifyCookie(tunnelID, cookie.Value) {
		e.deny(w, r, tunnelID, "unauthorized")
		return
	}
	if e.store.CookieStale(cookie.Value, rec) {
		// 隧道续过期：换一枚签着新到期时刻的，不然到了旧时刻照样被踢出去。
		e.setSessionCookie(w, r, rec)
	}
	e.store.Touch(tunnelID)
	e.proxyFor(rec).ServeHTTP(w, r)
}

// setSessionCookie 发一枚这条隧道的会话 cookie。兑票与续期后的换发共用这一处，属性不分两套。
func (e *tunnelEdge) setSessionCookie(w http.ResponseWriter, r *http.Request, rec *tunnelRecord) {
	http.SetCookie(w, &http.Cookie{
		Name:  tunnelCookieNameFor(rec),
		Value: e.store.IssueCookie(rec),
		Path:  "/",
		// 不设 Domain：**host-only**。这枚 cookie 只对这一个隧道子域有效，别的隧道、
		// 控制台、账号域都拿不到它，也读不到彼此的。
		Expires:  rec.ExpiresAt,
		Secure:   e.requestScheme(r) == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// handleEnter 兑一次性票，换一枚该子域下 host-only 的会话 cookie，然后 302 回根路径。
//
// 票只用一次、且不留在地址栏里：跳转之后页面地址是 `/`，Referer 不会把票带出去。
func (e *tunnelEdge) handleEnter(w http.ResponseWriter, r *http.Request, tunnelID string) {
	ticket := r.URL.Query().Get("t")
	rec, ok := e.store.RedeemTicket(ticket)
	if !ok || rec.ID != tunnelID {
		e.deny(w, r, tunnelID, "bad_ticket")
		return
	}
	e.setSessionCookie(w, r, rec)
	e.store.Touch(tunnelID)
	// 落到申请里指定的那一页：next 只认站内绝对路径——它出现在 URL 里，
	// 任何人都能改，所以形态校验在这里而不是在签发方。不合规就落根，不替它猜。
	next := "/"
	if p, ok := wire.SafeDebugPath(r.URL.Query().Get("next")); ok && p != "" {
		next = p
	}
	http.Redirect(w, r, next, http.StatusFound)
}

// deny 拒绝一次访问：审计一条，再把「说人话」这件事交出去。
//
// 按仓内约定，relay 不出文案——有控制台基址时 302 给前端，由它按码查文案；
// 没有配基址（本地部署）才回一个极简兜底页，免得用户看见白屏或裸 502。
func (e *tunnelEdge) deny(w http.ResponseWriter, r *http.Request, tunnelID, reason string) {
	if e.onDenied != nil {
		e.onDenied(tunnelID, reason, clientIPOf(r))
	}
	if acceptsHTML(r) {
		// 就地给一页，不再把人踢回控制台：那是跨源的另一个站，
		// 而被拒的人未必登录过——重定向过去只会再撞一道登录门。
		writeTunnelClosedPage(w, e.webBase, reason, http.StatusForbidden, e.textOverlay)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	// 脚本在拉资源（不是浏览器在要页面）：给一句两种语言的事实，不带内部字段。
	_, _ = w.Write([]byte("这个调试地址已经失效，请回到云鸢重新打开。\nThis debug link is no longer available. Please reopen it from Kite.\n"))
}

// writeTunnelImage 回关闭页上的一张图。名字只认 embed 进来的那几个文件——
// 它们是编译期定死的一组，embed.FS 自己就不接受目录穿越与集合外的名字，别的一律 404。
// 品牌 mark 与网页共用 web/shared 的那一份，只按名字精确放行这一个文件。
func writeTunnelImage(w http.ResponseWriter, name string) {
	var blob []byte
	if name == "kite-mark.svg" {
		blob = shared.KiteMark
	} else {
		b, err := tunnelImages.ReadFile("assets/" + name)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		blob = b
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(blob)
}

// tunnelClosedReasons 把内部拒绝码收敛成这一页认得的三种情形。
//
// 页面只认这三个码，其余一律当「已经关闭」——服务端回码、页面出话（relay 没有账号语言
// 这个概念），码本身也绝不出现在界面上。
func tunnelClosedReason(reason string) string {
	switch reason {
	case "unauthorized", "bad_ticket":
		return "unauthorized"
	case "upstream":
		return "upstream"
	default:
		return "gone"
	}
}

// writeTunnelClosedPage 回那一页：说清为什么打不开，顺带告诉他云鸢是什么。
func writeTunnelClosedPage(w http.ResponseWriter, webBase, reason string, status int, o sessiontools.TextOverlay) {
	cfg, err := json.Marshal(map[string]any{
		"reason":  tunnelClosedReason(reason),
		"webBase": webBase, // 运行时配置：为空时页面自己不显示那个按钮
	})
	if err != nil {
		cfg = []byte("{}")
	}
	body := strings.Replace(sessiontools.ExpandEcoTokens(tunnelClosedHTML, o), "<script>\n(function () {",
		"<script>window.__KITE_CLOSED__="+string(cfg)+";</script>\n<script>\n(function () {", 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// 这一页不引用任何外部资源，锁死到 self 就够——它挂在用户自己的调试子域上。
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self'")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// proxyFor 取（或建）这条隧道的反向代理。
func (e *tunnelEdge) proxyFor(rec *tunnelRecord) *httputil.ReverseProxy {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.proxies[rec.ID]; ok {
		return p
	}
	tunnelID := rec.ID
	// 上游地址恒定指回本机回环：真正连到哪里由 daemon 决定，relay 这边只是给标准库一个
	// 语法上合法的 host。Host 头也用它——见下方 Rewrite 里的说明。
	upstream := "127.0.0.1:" + strconv.Itoa(int(rec.Port))
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return e.streams.Dial(ctx, tunnelID)
		},
		MaxIdleConns:          tunnelProxyIdleConns,
		MaxIdleConnsPerHost:   tunnelProxyIdleConns,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DisableCompression:    true, // 压缩由上游自己按请求头决定，relay 不插手
	}
	proxy := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = upstream
			// 🔴 Host 头改写成本机地址，不是隧道子域。理由是硬的：Vite 一类 dev server 带
			// allowedHosts 校验，看到陌生 Host 会直接回「Blocked request」——而让 Vite 在
			// 隧道下正常工作是这一版点名的判据。改写成 127.0.0.1:<port> 后，上游看到的与
			// 本机直连时完全一样。
			pr.Out.Host = upstream
			pr.Out.Header.Del("Cookie") // 隧道自己的 cookie 不该漏给调试页
			// 让上游回明文：工具条要插进 HTML 里，压缩过的正文插不进去。
			// 只影响这条隧道，代价是少一层压缩——调试页跑在本机，这点带宽换的是能用。
			pr.Out.Header.Del("Accept-Encoding")
			pr.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			stripCookieDomain(resp)
			rewriteUpstreamLocation(resp, upstream)
			// 只限制「谁能把这个页面套进 iframe」——控制台要套它，别人不行。
			// 不加限制脚本来源的 CSP：调试页是用户自己的代码，收紧只会把它弄坏。
			if e.webBase != "" {
				resp.Header.Set("Content-Security-Policy", "frame-ancestors 'self' "+e.webBase)
			}
			var prefs json.RawMessage
			if e.loadPrefs != nil {
				prefs = e.loadPrefs(rec.Owner)
			}
			machineLabel := ""
			if e.machineLabel != nil {
				machineLabel = strings.TrimSpace(e.machineLabel(rec.MachineID))
			}
			return injectToolbar(resp, rec, e.webBase, machineLabel, prefs)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			e.log.Debug("调试隧道转发失败", zap.String("tunnel", tunnelID), zap.Error(err))
			if acceptsHTML(r) {
				writeTunnelClosedPage(w, e.webBase, "upstream", http.StatusBadGateway, e.textOverlay)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("这台机器上的调试页现在没有响应。\nThe debug page on that machine is not responding.\n"))
		},
	}
	e.proxies[tunnelID] = proxy
	e.transport[tunnelID] = tr
	return proxy
}

// forget 释放一条隧道的代理与连接池（隧道关闭 / 到期 / 机器断线时）。
func (e *tunnelEdge) forget(tunnelID string) {
	e.mu.Lock()
	tr := e.transport[tunnelID]
	delete(e.proxies, tunnelID)
	delete(e.transport, tunnelID)
	e.mu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

// stripCookieDomain 把上游响应里 Set-Cookie 的 Domain 属性剥掉，强制 host-only。
//
// 这条是安全边界，不是洁癖：调试页跑的是用户机器上任意进程开的端口，内容里还有一堆第三方
// 依赖的 JS。允许它为父域写入 Cookie 会影响同一父域下的控制台和账号服务。
func stripCookieDomain(resp *http.Response) {
	if resp == nil {
		return
	}
	values := resp.Header.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	cleaned := make([]string, 0, len(values))
	for _, v := range values {
		parts := strings.Split(v, ";")
		kept := parts[:0]
		for _, p := range parts {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(p)), "domain=") {
				continue
			}
			kept = append(kept, p)
		}
		cleaned = append(cleaned, strings.Join(kept, ";"))
	}
	resp.Header.Del("Set-Cookie")
	for _, v := range cleaned {
		resp.Header.Add("Set-Cookie", v)
	}
}

// rewriteUpstreamLocation 把重定向里指回本机地址的绝对 URL 改成相对路径。
//
// 上游以为自己在 127.0.0.1:<port> 上（Host 就是这么给它的），于是它回的 Location 也会是那个地址；
// 原样透出去，浏览器会去连用户自己电脑上的端口，多半直接连不上。改成相对路径即留在隧道里。
func rewriteUpstreamLocation(resp *http.Response, upstream string) {
	if resp == nil {
		return
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return
	}
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" {
		return
	}
	if u.Host != upstream && u.Host != "localhost:"+portOf(upstream) {
		return
	}
	u.Scheme, u.Host = "", ""
	resp.Header.Set("Location", u.String())
}

func portOf(hostport string) string {
	if i := strings.LastIndex(hostport, ":"); i >= 0 {
		return hostport[i+1:]
	}
	return ""
}

// acceptsHTML 判断这次请求是不是浏览器在要页面（而不是脚本在拉资源）。
// 只有前者值得跳转到控制台的说明页；后者拿一个 403 更清楚。
func acceptsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// clientIPOf 取来源 IP（审计用）。relay 的信任反代配置决定 X-Forwarded-For 是否可信，
// 这里只取 RemoteAddr——审计要的是不可伪造的那一个。
func clientIPOf(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// handleSelfClose 让用户在调试页上直接关掉它自己。
//
// 凭据就是这条隧道的 cookie——能出示它就证明你是它的持有者。这条路不碰账号身份，
// 因此它只能关**自己这一条**，关不了别的。真正的收尾动作交给注册进来的回调，
// 由 App 那边把登记、流与连接池一起收干净。
func (e *tunnelEdge) handleSelfClose(w http.ResponseWriter, r *http.Request, tunnelID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	name := tunnelCookieName
	if rec, ok := e.store.Get(tunnelID); ok {
		name = tunnelCookieNameFor(rec)
	}
	cookie, err := r.Cookie(name)
	if err != nil || !e.store.VerifyCookie(tunnelID, cookie.Value) {
		e.deny(w, r, tunnelID, "unauthorized")
		return
	}
	if _, ok := e.store.Get(tunnelID); !ok {
		w.WriteHeader(http.StatusNoContent) // 已经关了：幂等，不报错
		return
	}
	if e.onSelfClose != nil {
		e.onSelfClose(tunnelID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// injectToolbar 把云鸢的悬浮工具条插进经隧道转发的 HTML 页面。
//
// 为什么是注入而不是外层套一个 iframe：隧道子域相对控制台是**第三方**，跨站 iframe 里
// SameSite=Lax 的 cookie 根本不会被发送，改成 SameSite=None 又会被 Safari 默认拦、
// 被 Chrome 的第三方 cookie 设置拦——用户在手机上验收时那条路直接不通。顶层导航没有这个问题。
//
// 注入只碰三种情况之外的都不碰：不是 HTML、正文过大、没有 </body> 可插，一律原样透出。
func injectToolbar(resp *http.Response, rec *tunnelRecord, webBase, machineLabel string, prefs json.RawMessage) error {
	if resp == nil || resp.Body == nil || rec == nil {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return nil
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return nil // 压缩过的正文插不进去，不猜也不解压
	}
	if n, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64); err == nil && n > tunnelInjectMaxBytes {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, tunnelInjectMaxBytes+1))
	resp.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > tunnelInjectMaxBytes {
		// 超限：原样还回去，一个字节都不改。
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	lower := bytes.ToLower(body)
	idx := bytes.LastIndex(lower, []byte("</body>"))
	if idx < 0 {
		// 没有 </body>：只有当它**看起来是一整个页面**时才追加到末尾（浏览器照样会执行）。
		// HTML 片段（HMR 常回这种）一个字节都不碰——往片段里塞东西会污染页面。
		if bytes.Contains(lower, []byte("<html")) || bytes.Contains(lower, []byte("<!doctype html")) {
			idx = len(body)
		} else {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		}
	}
	if len(prefs) == 0 {
		prefs = json.RawMessage("{}")
	}
	cfg, err := json.Marshal(map[string]any{
		// machine 是显示用的机器名；查不到名字时留空，工具条整行不显示——
		// 宁可不说，也不把 m_5f1e… 这种内部 id 摆到用户眼前。
		"machine":   strings.TrimSpace(machineLabel),
		"port":      rec.Port,
		"expiresAt": rec.ExpiresAt.UTC().Format(time.RFC3339),
		"webBase":   webBase,
		"prefs":     prefs,
		// 评审重点：没有就不带这两个键，工具条里也就没有这一段。
		"reviewFocus": rec.Focus,
		"focusKey":    rec.FocusKey,
	})
	if err != nil {
		cfg = []byte("{}")
	}
	var out bytes.Buffer
	out.Grow(len(body) + len(tunnelToolbarJS) + 256)
	out.Write(body[:idx])
	out.WriteString("<script>window.__KITE_DEBUG__=")
	out.Write(cfg)
	out.WriteString(";</script><script>")
	out.WriteString(tunnelToolbarJS)
	out.WriteString("</script>")
	out.Write(body[idx:])

	resp.Body = io.NopCloser(bytes.NewReader(out.Bytes()))
	resp.ContentLength = int64(out.Len())
	resp.Header.Set("Content-Length", strconv.Itoa(out.Len()))
	return nil
}

// handlePrefs 收下工具条的个人偏好（当前只有快捷键）。
//
// 凭据是这条隧道自己的 cookie——能出示它就证明你是它的持有者，relay 据登记解出 owner 再按账号存。
// 这条路只写自己的偏好，读别人的、写别人的都做不到。
func (e *tunnelEdge) handlePrefs(w http.ResponseWriter, r *http.Request, tunnelID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rec, ok := e.authTunnel(w, r, tunnelID)
	if !ok {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, debugPrefsMaxBytes+1))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	prefs, ok := validDebugPrefs(raw)
	if !ok {
		// 存不下的东西不能悄悄截断——下次注入它会毒到页面。
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if e.savePrefs != nil {
		if err := e.savePrefs(rec.Owner, prefs); err != nil {
			e.log.Warn("relay: 存调试工具条偏好失败", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
