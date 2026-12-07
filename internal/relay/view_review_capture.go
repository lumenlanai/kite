package relay

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/wire"
)

type captureGrant struct {
	ID, Secret, Machine string
	Port                int
}
type captureProxy struct {
	streams *tunnelStreamHub
	grants  sync.Map
}

func (p *captureProxy) register(v AgentView) (captureGrant, error) {
	id, e := ids.Random("cap_")
	if e != nil {
		return captureGrant{}, e
	}
	secret, e := ids.Random("")
	if e != nil {
		return captureGrant{}, e
	}
	g := captureGrant{ID: id[:36], Secret: secret, Machine: v.MachineID, Port: v.Port}
	p.streams.Register(g.ID, g.Machine, uint16(g.Port))
	p.grants.Store(g.ID, g)
	return g, nil
}
func (p *captureProxy) revoke(g captureGrant) {
	p.grants.Delete(g.ID)
	p.streams.Close(g.ID, wire.TunnelCloseGone)
}
func (p *captureProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deny := func() { w.WriteHeader(http.StatusForbidden) }
	if r.Header.Get("Proxy-Authorization") == "" {
		w.Header().Set("Proxy-Authenticate", `Basic realm="kite-shot"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	auth := strings.TrimPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
	raw, e := base64.StdEncoding.DecodeString(auth)
	if e != nil {
		deny()
		return
	}
	user, pass, ok := strings.Cut(string(raw), ":")
	if !ok {
		deny()
		return
	}
	value, ok := p.grants.Load(user)
	if !ok {
		deny()
		return
	}
	g := value.(captureGrant)
	if subtle.ConstantTimeCompare([]byte(pass), []byte(g.Secret)) != 1 || r.Method == http.MethodConnect || r.URL.Scheme != "http" || r.URL.User != nil || r.URL.Opaque != "" {
		deny()
		return
	}
	host := r.URL.Hostname()
	port, e := strconv.Atoi(r.URL.Port())
	if e != nil || port != g.Port || (host != "127.0.0.1" && host != "localhost") || !strings.EqualFold(r.Host, r.URL.Host) {
		deny()
		return
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return p.streams.Dial(ctx, g.ID) }, DisableKeepAlives: true, ResponseHeaderTimeout: 20 * time.Second}
	defer tr.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header = r.Header.Clone()
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
	out.Header.Del("Connection")
	resp, e := tr.RoundTrip(out)
	if e != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Proxy-Authenticate") {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
func (s *reviewService) startProxy(ctx context.Context) error {
	if s.app.cfg.ShotURL == "" {
		return nil
	}
	if s.app.cfg.ShotProxyListen == "" {
		return errors.New("shot proxy listen missing")
	}
	ln, e := net.Listen("tcp", s.app.cfg.ShotProxyListen)
	if e != nil {
		return e
	}
	srv := &http.Server{Handler: s.proxy, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

type shotClient struct {
	url, proxyAddress string
	proxy             *captureProxy
	store             archiveStore
	http              *http.Client
}
type shotRenderResponse struct {
	Shots []struct {
		Path         string  `json:"path"`
		Viewport     string  `json:"viewport"`
		State        string  `json:"state"`
		Code         string  `json:"code"`
		HTTPStatus   int     `json:"httpStatus"`
		RedirectedTo string  `json:"redirectedTo"`
		Width        int     `json:"width"`
		Height       int     `json:"height"`
		DPR          float64 `json:"dpr"`
		CSSWidth     int     `json:"cssWidth"`
		Truncated    bool    `json:"truncated"`
		Mime         string  `json:"mime"`
		Data         string  `json:"data"`
		ThumbData    string  `json:"thumbData"`
	} `json:"shots"`
	Code string `json:"code"`
}

func (c *shotClient) render(ctx context.Context, v AgentView, r reviewRecord) ([]reviewShot, string) {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	grant, e := c.proxy.register(v)
	if e != nil {
		return nil, "capture_unavailable"
	}
	defer c.proxy.revoke(grant)
	paths := []string{}
	byPath := map[string][]int{}
	for _, it := range r.Items {
		if _, ok := byPath[it.Path]; !ok {
			paths = append(paths, it.Path)
		}
		byPath[it.Path] = append(byPath[it.Path], it.Index)
	}
	body, _ := json.Marshal(map[string]any{"origin": fmt.Sprintf("http://127.0.0.1:%d", v.Port), "paths": paths, "spec": r.Spec, "proxy": map[string]string{"server": "http://" + c.proxyAddress, "username": grant.ID, "password": grant.Secret}})
	request, e := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.url, "/")+"/render", bytes.NewReader(body))
	if e != nil {
		return nil, "capture_unavailable"
	}
	request.Header.Set("Content-Type", "application/json")
	client := c.http
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	response, e := client.Do(request)
	if e != nil {
		return nil, "capture_unavailable"
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, "capture_unavailable"
	}
	raw, e := io.ReadAll(io.LimitReader(response.Body, 140<<20))
	if e != nil || len(raw) >= 140<<20 {
		return nil, "capture_unavailable"
	}
	var result shotRenderResponse
	if json.Unmarshal(raw, &result) != nil {
		return nil, "capture_unavailable"
	}
	out := []reviewShot{}
	seen := map[string]bool{}
	for _, got := range result.Shots {
		key := got.Path + "\x00" + got.Viewport
		valid := false
		for _, vp := range r.Spec.Viewports {
			if vp == got.Viewport {
				valid = true
			}
		}
		if len(byPath[got.Path]) == 0 || !valid || seen[key] {
			return out, "capture_unavailable"
		}
		seen[key] = true
		id, e := ids.Random("sh_")
		if e != nil {
			return out, "capture_unavailable"
		}
		id = id[:35]
		sh := reviewShot{ID: id, Round: r.Attempt.Round, Items: byPath[got.Path], Path: got.Path, Viewport: got.Viewport, State: "failed", Code: got.Code, HTTPStatus: got.HTTPStatus, RedirectedTo: got.RedirectedTo, CapturedAt: time.Now().UTC()}
		if got.State == "ok" {
			data, e := base64.StdEncoding.DecodeString(got.Data)
			thumb, te := base64.StdEncoding.DecodeString(got.ThumbData)
			cfg, format, ce := image.DecodeConfig(bytes.NewReader(data))
			tc, tf, tce := image.DecodeConfig(bytes.NewReader(thumb))
			if e != nil || te != nil || ce != nil || tce != nil || len(data) > 6<<20 || len(thumb) > 150<<10 || cfg.Width != got.Width || cfg.Height != got.Height || cfg.Width <= 0 || cfg.Width > 2880 || cfg.Height <= 0 || cfg.Height > 10000 || tf != "jpeg" || tc.Width > 360 || tc.Height > 10000 || !((format == "png" && got.Mime == "image/png") || (format == "jpeg" && got.Mime == "image/jpeg")) {
				sh.Code = "too_large"
			} else {
				sh.Width, sh.Height, sh.DPR, sh.CSSWidth, sh.Truncated, sh.Bytes, sh.Mime = got.Width, got.Height, got.DPR, got.CSSWidth, got.Truncated, int64(len(data)), got.Mime
				ext := "png"
				if format == "jpeg" {
					ext = "jpg"
				}
				sh.ObjectKey = archivestore.UserKey(archiveUserID(v.Owner), "view-shots", v.ID, strconv.Itoa(sh.Round), sh.ID+"."+ext)
				sh.ThumbKey = archivestore.UserKey(archiveUserID(v.Owner), "view-shots", v.ID, strconv.Itoa(sh.Round), sh.ID+".thumb.jpg")
				sh.SHA256 = digest.Bytes(data)
				if e = c.store.Put(ctx, sh.ObjectKey, data, sh.Mime); e == nil {
					e = c.store.Put(ctx, sh.ThumbKey, thumb, "image/jpeg")
				}
				if e != nil {
					if cleanup := errors.Join(c.store.Delete(ctx, sh.ObjectKey), c.store.Delete(ctx, sh.ThumbKey)); cleanup != nil {
						sh.Code = "capture_unavailable"
						out = append(out, sh)
						return out, "capture_unavailable"
					}
					sh.ObjectKey, sh.ThumbKey = "", ""
					sh.Code = "capture_unavailable"
				} else {
					sh.State = "ok"
					sh.Code = ""
				}
			}
		}
		if sh.State != "ok" && sh.Code == "" {
			sh.Code = "capture_unavailable"
		}
		out = append(out, sh)
	}
	missingCode := result.Code
	if missingCode == "" {
		missingCode = "capture_unavailable"
	}
	for _, path := range paths {
		for _, vp := range r.Spec.Viewports {
			if !seen[path+"\x00"+vp] {
				id, _ := ids.Random("sh_")
				out = append(out, reviewShot{ID: id[:35], Round: r.Attempt.Round, Items: byPath[path], Path: path, Viewport: vp, State: "failed", Code: missingCode, CapturedAt: time.Now().UTC()})
			}
		}
	}
	code := result.Code
	for _, sh := range out {
		if sh.State != "ok" && code == "" {
			code = sh.Code
		}
	}
	return out, code
}

var _ http.Handler = (*captureProxy)(nil)
