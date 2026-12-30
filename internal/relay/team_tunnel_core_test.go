package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
)

func TestTeamTunnelPortRuntime(t *testing.T) {
	core := newTestApp()
	const owner = "team-tunnel-fixture"
	now := time.Now().UTC()
	subdomain := newTunnelEdge("debug.invalid", "", newTunnelStore([]byte("subdomain-fixture")), nil, core.log)
	core.cfg.TunnelDomain = "debug.invalid"
	sub, ticket, err := subdomain.store.Create(owner, "machine", 5173, tunnelMeta{}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	u := core.tunnelEnterURLAt(sub, ticket, "/")
	want := "https://kite-debug-" + sub.ID + ".debug.invalid/"
	if !strings.HasPrefix(u, want) {
		t.Fatalf("subdomain entry URL = %s", u)
	}
	res := httptest.NewRecorder()
	subdomain.Wrap(http.NotFoundHandler()).ServeHTTP(res, httptest.NewRequest(http.MethodGet, u, nil))
	if cookies := res.Result().Cookies(); res.Code != http.StatusFound || len(cookies) != 1 || cookies[0].Name != tunnelCookieName || !cookies[0].Secure {
		t.Fatalf("subdomain session: %d %+v", res.Code, cookies)
	}
	core.cfg.TunnelDomain = ""

	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	core.cfg.TunnelHost, core.cfg.TunnelTTL = "127.0.0.1", time.Hour
	var tunnelClock atomic.Int64
	tunnelClock.Store(now.UnixNano())
	core.tunnelStore.now = func() time.Time { return time.Unix(0, tunnelClock.Load()) }
	core.tunnelEdge.portHost, core.tunnelEdge.portScheme = core.cfg.TunnelHost, "https"
	core.tunnelEdge.portProxy = func(r *http.Request) bool {
		return clientIPOf(r) == "127.0.0.1" && r.Header.Get("X-Test-Proxy") == "true"
	}
	portRange := tunnelPortRange{}
	var bindErr error
	bindAttempts := 0
	for probe := 0; probe < 40 && bindAttempts < 5; probe++ {
		first, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := first.Addr().(*net.TCPAddr).Port
		bound := []net.Listener{first}
		for i := 1; i < 5 && port+i <= 65535; i++ {
			next, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port+i))
			if err != nil {
				break
			}
			bound = append(bound, next)
		}
		for _, listener := range bound {
			_ = listener.Close()
		}
		if len(bound) == 5 {
			candidate := tunnelPortRange{first: port, last: port + 4}
			bindErr = core.tunnelEdge.listenPorts(ctx, candidate)
			if bindErr == nil {
				portRange = candidate
				break
			}
			bindAttempts++
		}
	}
	if portRange.first == 0 {
		t.Fatalf("could not bind a loopback port range after %d bind attempts: %v", bindAttempts, bindErr)
	}
	core.tunnelStore.configurePorts(portRange, 2)
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(client.CloseIdleConnections)
	request := func(port int, method, path, proto, origin string, trusted bool, cookie *http.Cookie) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+strconv.Itoa(port)+path, bytes.NewBufferString(`{"path":"/next"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-Proto", proto)
		req.Header.Set("Origin", origin)
		req.Header.Set("Accept", "text/html")
		if trusted {
			req.Header.Set("X-Test-Proxy", "true")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response, string(body)
	}
	assertClosed := func(port int, path string, trusted bool, cookie *http.Cookie) {
		t.Helper()
		response, body := request(port, http.MethodGet, path, "https", "", trusted, cookie)
		if response.StatusCode != http.StatusForbidden || !strings.Contains(body, "window.__KITE_CLOSED__=") {
			t.Fatalf("closed page status = %d, body = %s", response.StatusCode, body)
		}
	}
	assertClosed(portRange.first, "/v1/features", true, nil)

	const machine = "m-tunnel-port-fixture"
	dc := seedOwnedMachine(core, owner, machine, "")
	dc.debugTunnelCap = true
	core.views = newMemAgentViewStore()
	view := AgentView{MachineID: machine, Port: 5173}
	one, enter, reused, err := core.tunnelForViewRequired(owner, view, "")
	if err != nil || reused || one.ExternalPort != portRange.first {
		t.Fatalf("first port: %+v reused=%t err=%v", one, reused, err)
	}
	again, _, reused, err := core.tunnelForViewRequired(owner, view, "")
	if err != nil || !reused || again.ID != one.ID || again.ExternalPort != one.ExternalPort {
		t.Fatalf("reopening the workspace came back on a different port: %+v, %v", again, err)
	}

	create := func(member, machine string, port uint16) (*tunnelRecord, string) {
		t.Helper()
		rec, ticket, err := core.tunnelStore.Create(member, machine, port, tunnelMeta{}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return rec, ticket
	}
	two, enter2 := create(owner, machine, 5174)
	if two.ExternalPort != portRange.first+1 {
		t.Fatalf("second port = %d", two.ExternalPort)
	}
	viewOpen := func(port int) *viewOpenErr {
		t.Helper()
		created, err := core.views.CreateOrMerge(ctx, ViewCreate{Owner: owner, MachineID: machine, Port: port, Title: "Test page"})
		if err != nil {
			t.Fatal(err)
		}
		_, openErr := core.openView(ctx, viewOpenIn{Actor: owner, ViewID: created.View.ID, IdemKey: ids.RandomHex(8), Via: viewViaWeb})
		return openErr
	}
	if failed := viewOpen(5175); failed == nil || failed.Status != 429 || failed.Code != errTunnelMemberLimit.Error() {
		t.Fatalf("member limit from decision: %+v", failed)
	}
	cookieFor := func(rec *tunnelRecord, ticket string) *http.Cookie {
		t.Helper()
		res, _ := request(rec.ExternalPort, http.MethodGet, "/__kite/enter?t="+ticket, "https", "", true, nil)
		cookies := res.Cookies()
		if res.StatusCode != http.StatusFound || len(cookies) != 1 || cookies[0].Name != tunnelCookieNameFor(rec) ||
			!cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
			t.Fatalf("port mode cookie: %d %+v", res.StatusCode, cookies)
		}
		return cookies[0]
	}
	assertClosed(one.ExternalPort, "/__kite/enter?t="+enter, false, nil)
	c1, c2 := cookieFor(one, enter), cookieFor(two, enter2)
	if c1.Name == c2.Name || core.tunnelStore.VerifyCookie(two.ID, c1.Value) {
		t.Fatal("debug session cookies are not isolated by page")
	}
	assertClosed(two.ExternalPort, "/v1/features", true, c1)
	origin := core.tunnelBaseURL(one)
	endpoint := "/__kite/window-ticket"
	resHTTP, _ := request(one.ExternalPort, http.MethodPost, endpoint, "https", strings.Replace(origin, "https:", "http:", 1), true, c1)
	resHTTPS, _ := request(one.ExternalPort, http.MethodPost, endpoint, "https", origin, true, c1)
	if resHTTP.StatusCode != 403 || resHTTPS.StatusCode != 200 {
		t.Fatalf("HTTPS port origin checks: %d %d", resHTTP.StatusCode, resHTTPS.StatusCode)
	}
	for _, forwarded := range []string{"http", ""} {
		ticket, ok := core.tunnelStore.IssueTicket(one.ID)
		if !ok {
			t.Fatal("could not issue a debug ticket")
		}
		response, _ := request(one.ExternalPort, http.MethodGet, "/__kite/enter?t="+ticket, forwarded, "", true, nil)
		if cookies := response.Cookies(); response.StatusCode != 302 || len(cookies) != 1 ||
			cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
			t.Fatalf("cookie for forwarded %q: HTTP %d, %+v", forwarded, response.StatusCode, cookies)
		}
		for scheme, want := range map[string]int{"http": 200, "https": 403} {
			res, _ := request(one.ExternalPort, http.MethodPost, endpoint, forwarded,
				scheme+"://"+strings.TrimPrefix(origin, "https://"), true, c1)
			if res.StatusCode != want {
				t.Errorf("%s origin with forwarded %q: %d, want %d", scheme, forwarded, res.StatusCode, want)
			}
		}
	}

	core.closeDebugTunnel(one.ID, "user")
	three, _ := create("second-member", "other-space", 5200)
	four, _ := create("second-member", "other-space", 5201)
	if three.ExternalPort != portRange.first+2 || four.ExternalPort != portRange.first+3 {
		t.Fatal("recently closed port was assigned before unused ports")
	}
	five, _ := create("third-member", "third-space", 5202)
	if five.ExternalPort != portRange.last {
		t.Fatal("last never-used port was skipped")
	}
	six, _ := create("third-member", "third-space", 5203)
	if six.ExternalPort != one.ExternalPort {
		t.Fatal("closed port was not returned to the pool")
	}
	if _, _, err := core.tunnelStore.Create("fourth-member", "fourth-space", 5299, tunnelMeta{}, time.Hour); !errors.Is(err, errTunnelPortsExhausted) {
		t.Fatalf("full deployment did not return exhaustion: %v", err)
	}
	if failed := viewOpen(5176); failed == nil || failed.Status != 503 || failed.Code != errTunnelPortsExhausted.Error() {
		t.Fatalf("exhaustion from decision: %+v", failed)
	}

	core.closeMachineDebugTunnels("other-space", "machine_offline")
	for _, port := range []int{three.ExternalPort, four.ExternalPort} {
		if _, ok := core.tunnelStore.ByExternalPort(port); ok {
			t.Errorf("stopped workspace retained port %d", port)
		}
	}
	tunnelClock.Store(now.Add(2 * time.Hour).UnixNano())
	// M6: core tunnel runtime owns exact expiry and port reclamation.
	if swept := core.sweepExpiredDebugTunnels(); swept != 3 {
		t.Fatalf("swept %d expired tunnels", swept)
	}
	assertClosed(two.ExternalPort, "/v1/features", true, c2)
	for i := range 5 {
		rec, _ := create(fmt.Sprintf("member-%d", i), machine, uint16(6000+i))
		if rec.ExternalPort < portRange.first || rec.ExternalPort > portRange.last {
			t.Fatalf("reclaimed port outside range: %d", rec.ExternalPort)
		}
	}
}
