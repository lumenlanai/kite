package relay

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/num"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/relay/localauth"
)

const soloCookie = "kite_solo_session"
const soloSessionTTL = 7 * 24 * time.Hour

func soloError(c *gin.Context, status int, code string) {
	c.AbortWithStatusJSON(status, gin.H{"code": code})
}

func (p *soloPlugin) MountAuth(r ext.Router) {
	auth := r.Group("/solo-auth", p.host.Web().Cors(), p.host.Actions().Nosniff(), func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !p.host.Web().CheckWebOrigin(c.Request) {
			soloError(c, 403, "origin_denied")
			return
		}
		c.Next()
	})
	auth.GET("/status", p.status)
	limited := auth.Group("", rateLimitByIPWith(ratelimit.NewKeyed(30, 10), func(ip string) string { return ip }, func(c *gin.Context, retry time.Duration) {
		c.Header("Retry-After", strconv.Itoa(num.RetryAfterSecs(retry)))
		soloError(c, 429, "rate_limited")
	}))
	limited.POST("/setup", p.setup)
	limited.POST("/login", p.login)
	auth.GET("/session", p.session)
	auth.POST("/token", p.token)
	auth.POST("/logout", p.logout)
	limited.POST("/password", p.password)
}
func soloDecode(c *gin.Context, v any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
	if c.ContentType() != "application/json" || c.ShouldBindJSON(v) != nil {
		soloError(c, 400, "invalid_arguments")
		return false
	}
	return true
}
func validSoloPassword(s string) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) >= 12 && len(s) <= 1024
}
func (p *soloPlugin) read(c *gin.Context) (soloAdmin, bool) {
	a, err := p.store.read(c.Request.Context())
	if err != nil {
		soloError(c, 503, "request_unavailable")
	}
	return a, err == nil
}
func (p *soloPlugin) status(c *gin.Context) {
	if a, ok := p.read(c); ok {
		c.JSON(200, gin.H{"initialized": a.hash != ""})
	}
}
func (p *soloPlugin) setup(c *gin.Context) {
	a, ok := p.read(c)
	if !ok {
		return
	}
	if a.hash != "" {
		soloError(c, 410, "setup_closed")
		return
	}
	var req struct{ Code, Password string }
	if !soloDecode(c, &req) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(digest.SHA256Hex(req.Code)), []byte(p.setupDigest)) != 1 {
		soloError(c, 401, "setup_code_invalid")
		return
	}
	hash, ok := soloPasswordHash(c, req.Password)
	if ok {
		p.startWebSession(c, a, hash)
	}
}

func soloPasswordHash(c *gin.Context, password string) (string, bool) {
	if !validSoloPassword(password) {
		soloError(c, 400, "password_weak")
		return "", false
	}
	hash, err := localauth.HashSecret(password)
	if err != nil {
		soloError(c, 503, "request_unavailable")
	}
	return hash, err == nil
}
func (p *soloPlugin) checkPassword(c *gin.Context, a soloAdmin, password string) bool {
	k := "solo-login:" + a.actor + ":" + c.ClientIP()
	locked := func() bool {
		yes, retry := p.lockout.Locked(k)
		if yes {
			c.Header("Retry-After", strconv.Itoa(num.RetryAfterSecs(retry)))
			soloError(c, 429, "login_locked")
		}
		return yes
	}
	if locked() {
		return false
	}
	if a.hash == "" || len(password) > 1024 || !localauth.VerifySecret(a.hash, password) {
		p.lockout.Fail(k)
		p.host.Audit().LogRequest(c, AuditEntry{Kind: AuditAuthLogin, Actor: a.actor, Result: "denied", Detail: "solo_password_invalid"})
		if !locked() {
			soloError(c, 401, "login_invalid")
		}
		return false
	}
	p.lockout.Reset(k)
	return true
}

func soloSetCookie(c *gin.Context, raw string, age int) {
	http.SetCookie(c.Writer, &http.Cookie{Name: soloCookie, Value: raw, Path: "/solo-auth", MaxAge: age, HttpOnly: true, Secure: !soloLocalHTTP(c.Request), SameSite: http.SameSiteStrictMode})
}

// soloLocalHTTP reports a browser that opened this computer's own address over
// plain http, where WebKit does not keep a Secure cookie. Every signal must
// agree: a forwarded header can only keep the cookie Secure, never clear it,
// and a proxy that rewrites Host still leaves the page's https Origin.
func soloLocalHTTP(r *http.Request) bool {
	origin, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && r.TLS == nil && !slices.Contains(r.Header.Values("X-Forwarded-Proto"), "https") &&
		origin.Scheme == "http" && loopbackHost(origin.Hostname()) && loopbackHost((&url.URL{Host: r.Host}).Hostname())
}

func loopbackHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || err == nil && ip.IsLoopback()
}
func soloCSRF(raw string) string { return digest.SHA256Hex("solo/csrf/" + raw) }
func (p *soloPlugin) login(c *gin.Context) {
	var req struct{ Password string }
	if !soloDecode(c, &req) {
		return
	}
	a, ok := p.read(c)
	if !ok || !p.checkPassword(c, a, req.Password) {
		return
	}
	p.startWebSession(c, a, "")
}

// Both endpoints sign before publishing state and send credentials only after persistence.
func (p *soloPlugin) startWebSession(c *gin.Context, admin soloAdmin, setupHash string) {
	raw := ids.RandomHex(32)
	until := time.Now().Add(soloSessionTTL)
	reply, err := p.accessReply(raw, admin.actor, until)
	if err != nil {
		soloError(c, 503, "request_unavailable")
		return
	}
	ctx := c.Request.Context()
	id := digest.SHA256Hex(raw)
	session := soloSession{version: admin.version, expires: until.Unix()}
	if setupHash != "" {
		session.version++
		ip, ua := auditFrom(c)
		entry := AuditEntry{Kind: AuditAuthLogin, Actor: admin.actor, Result: "ok", Detail: "solo_admin_setup", SourceIP: ip, UA: ua}
		err = p.store.initialize(ctx, admin, setupHash, id, session, p.host.Audit(), entry)
		if errors.Is(err, errSoloChanged) {
			soloError(c, 410, "setup_closed")
			return
		}
	} else {
		err = p.store.issue(ctx, id, session)
		if errors.Is(err, errSoloChanged) {
			soloError(c, 401, "login_invalid")
			return
		}
		if err == nil {
			p.host.Audit().LogRequest(c, AuditEntry{Kind: AuditAuthLogin, Actor: admin.actor, Result: "ok", Detail: "solo_login"})
		}
	}
	if err != nil {
		soloError(c, 503, "request_unavailable")
		return
	}
	soloSetCookie(c, raw, int(soloSessionTTL.Seconds()))
	c.JSON(200, reply)
}

type soloAccessReply struct {
	AccessToken string `json:"accessToken"`
	ExpiresIn   int64  `json:"expiresIn"`
	CSRFToken   string `json:"csrfToken"`
}

func (p *soloPlugin) accessReply(raw, actor string, until time.Time) (soloAccessReply, error) {
	now := time.Now()
	expiry := now.Add(15 * time.Minute)
	if expiry.After(until) {
		expiry = until
	}
	token, err := p.signer.Sign(actor, digest.SHA256Hex(raw), now, expiry)
	if err != nil {
		return soloAccessReply{}, err
	}
	return soloAccessReply{AccessToken: token, ExpiresIn: expiry.Unix() - now.Unix(), CSRFToken: soloCSRF(raw)}, nil
}
func (p *soloPlugin) cookie(c *gin.Context, write bool) (raw, actor string, until time.Time, ok bool) {
	raw, err := c.Cookie(soloCookie)
	if err != nil || !ids.ValidSHA256Hex(raw) {
		soloError(c, 401, "session_invalid")
		return
	}
	actor, until, err = p.store.session(c.Request.Context(), digest.SHA256Hex(raw))
	if errors.Is(err, ext.ErrWebTokenInvalid) || errors.Is(err, ext.ErrWebTokenExpired) {
		soloError(c, 401, "session_invalid")
		return
	}
	if err != nil {
		soloError(c, 503, "request_unavailable")
		return
	}
	if write && subtle.ConstantTimeCompare([]byte(c.GetHeader("X-CSRF-Token")), []byte(soloCSRF(raw))) != 1 {
		soloError(c, 403, "csrf_invalid")
		return
	}
	return raw, actor, until, true
}
func (p *soloPlugin) session(c *gin.Context) {
	if raw, actor, _, ok := p.cookie(c, false); ok {
		c.JSON(200, gin.H{"actor": actor, "csrfToken": soloCSRF(raw)})
	}
}
func (p *soloPlugin) token(c *gin.Context) {
	if raw, actor, until, ok := p.cookie(c, true); ok {
		reply, err := p.accessReply(raw, actor, until)
		if err != nil {
			soloError(c, 503, "request_unavailable")
			return
		}
		c.JSON(200, reply)
	}
}
func (p *soloPlugin) logout(c *gin.Context) {
	raw, actor, _, ok := p.cookie(c, true)
	if !ok {
		return
	}
	if err := p.store.revoke(c.Request.Context(), digest.SHA256Hex(raw)); err != nil {
		soloError(c, 503, "request_unavailable")
		return
	}
	soloSetCookie(c, "", -1)
	p.host.Audit().LogRequest(c, AuditEntry{Kind: AuditAuthLogin, Actor: actor, Result: "ok", Detail: "solo_logout"})
	c.Status(204)
}
func (p *soloPlugin) password(c *gin.Context) {
	if _, _, _, ok := p.cookie(c, true); !ok {
		return
	}
	var req struct{ OldPassword, NewPassword string }
	if !soloDecode(c, &req) {
		return
	}
	a, ok := p.read(c)
	if !ok || !p.checkPassword(c, a, req.OldPassword) {
		return
	}
	hash, ok := soloPasswordHash(c, req.NewPassword)
	if !ok {
		return
	}
	if err := p.store.replacePassword(c.Request.Context(), a, hash); err != nil {
		if errors.Is(err, errSoloChanged) {
			soloError(c, 401, "session_invalid")
		} else {
			soloError(c, 503, "request_unavailable")
		}
		return
	}
	soloSetCookie(c, "", -1)
	p.host.Audit().LogRequest(c, AuditEntry{Kind: AuditAuthLogin, Actor: a.actor, Result: "ok", Detail: "solo_password_changed"})
	c.Status(204)
}
func (p *soloPlugin) resetPIN(c *gin.Context) {
	if !p.host.Web().IsUserSession(c) {
		denyNonWebLogin(c)
		return
	}
	var req struct{ Password, Pin string }
	if !soloDecode(c, &req) {
		return
	}
	if !validPIN(req.Pin) {
		soloError(c, 400, "invalid_arguments")
		return
	}
	a, ok := p.read(c)
	if !ok || !p.checkPassword(c, a, req.Password) {
		return
	}
	if err := p.operationPIN.ResetPIN(c.Request.Context(), a.actor, req.Pin); err != nil {
		soloError(c, 503, "request_unavailable")
		return
	}
	p.host.Identity().GrantOpPasswordSession(c, a.actor)
	p.host.Audit().LogRequest(c, AuditEntry{Kind: AuditAuthStepUp, Actor: a.actor, Result: "ok", Detail: "op_password_reset"})
	c.JSON(200, gin.H{"ok": true, "freshUntil": p.operationPIN.FreshUntil(a.actor)})
}
