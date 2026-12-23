package addonhost

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
)

// A plugin asks its host to send a request with the account token by writing a
// JSON-RPC request with a string id to its standard output. The host checks it,
// adds the token, sends it and answers with the masked response.
const fetchMethod = "com.lumenlan.kite/fetch"

const (
	proxyFrameSize   = 6 << 20
	maxFetchRequest  = 1 << 20
	maxFetchResponse = 4 << 20
	maxFetchHeaders  = 64 << 10
	maxFetchActive   = 8
	maxFetchTotal    = 200
	// maxFetchHandlers bounds the goroutines one process can hold, refusals
	// included. A request beyond it is dropped.
	maxFetchHandlers = 32
)

var errAddressDenied = errors.New("fetch address denied")

// Fetch lets one call send requests with an account token through the host.
// The plugin never receives the token.
type Fetch struct {
	Hosts          []string
	Header, Prefix string
	// Token is owned by the caller, which clears it after Call returns.
	Token []byte

	rejected atomic.Bool
}

// Rejected reports whether a service answered 401 to a request of this call.
func (f *Fetch) Rejected() bool { return f.rejected.Load() }

func (f *Fetch) usable() bool { return len(f.Hosts) > 0 && f.Header != "" && len(f.Token) > 0 }

// newFetchTransport sends the requests. With allow set, every resolved address
// must pass it and no proxy is used; without it the environment's proxy applies,
// and certificate verification is what binds a request to its host.
func newFetchTransport(allow func(netip.Addr) bool) http.RoundTripper {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, DisableCompression: true,
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 16,
		MaxResponseHeaderBytes: maxFetchHeaders,
	}
	if allow != nil {
		transport.Proxy = nil
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errAddressDenied
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || !allow(ip) {
				return errAddressDenied
			}
			return nil
		}
	}
	transport.DialContext = dialer.DialContext
	return transport
}

// fetchTicket is one call's permission, valid only on the process it was issued
// to and only until the call ends.
type fetchTicket struct {
	fetch    *Fetch
	client   http.RoundTripper
	ctx      context.Context
	cancel   context.CancelFunc
	running  sync.WaitGroup
	patterns [][]byte
	// active and total are guarded by the process mutex.
	active, total int
}

// openTicket issues a ticket for a call. close invalidates it, cancels what is
// in flight and waits until no request still reads the token.
func (p *process) openTicket(ctx context.Context, fetch *Fetch, client http.RoundTripper, timeout time.Duration) (string, func(), error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", nil, err
	}
	id := base64.RawURLEncoding.EncodeToString(random)
	// Requests end a little before the call does, so the plugin can still
	// answer with the failure instead of being counted as hung.
	ctx, cancel := context.WithTimeout(ctx, timeout-min(time.Second, timeout/5))
	ticket := &fetchTicket{fetch: fetch, client: client, ctx: ctx, cancel: cancel, patterns: tokenPatterns(fetch.Token)}
	stopped := context.AfterFunc(p.ctx, cancel)
	p.mu.Lock()
	p.tickets[id] = ticket
	p.mu.Unlock()
	return id, func() {
		p.mu.Lock()
		delete(p.tickets, id)
		p.mu.Unlock()
		stopped()
		cancel()
		ticket.running.Wait()
		for _, pattern := range ticket.patterns {
			clear(pattern)
		}
	}, nil
}

// cancelTickets ends every request in flight once the process is gone.
func (p *process) cancelTickets() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ticket := range p.tickets {
		ticket.cancel()
	}
}

type fetchResult struct {
	Status  int                 `json:"status"`
	Headers map[string][]string `json:"headers"`
	Body    []byte              `json:"bodyBase64"`
}

type fetchFault struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Data    map[string]string `json:"data"`
}

// dispatchFetch runs on the goroutine reading the plugin's output: it decides
// whether a request is admitted and hands the work to another goroutine.
func (p *process) dispatchFetch(line []byte) {
	var in struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	var id string
	if json.Unmarshal(line, &in) != nil || in.JSONRPC != "2.0" || in.Method != fetchMethod ||
		json.Unmarshal(in.ID, &id) != nil || id == "" || len(id) > 128 {
		return
	}
	select {
	case p.handlers <- struct{}{}:
	default:
		return
	}
	var named struct {
		Ticket string `json:"ticket"`
	}
	// Parameters that do not parse name no ticket and are refused below.
	_ = json.Unmarshal(in.Params, &named)
	code := ""
	var ticket *fetchTicket
	p.mu.Lock()
	switch found := p.tickets[named.Ticket]; {
	case found == nil || found.ctx.Err() != nil:
		code = "fetch_ticket_invalid"
	case found.active >= maxFetchActive || found.total >= maxFetchTotal:
		code = "fetch_busy"
	default:
		ticket = found
		ticket.active++
		ticket.total++
		ticket.running.Add(1)
	}
	p.mu.Unlock()
	go func() {
		defer func() { <-p.handlers }()
		var result *fetchResult
		if ticket != nil {
			result, code = ticket.perform(in.Params)
			p.mu.Lock()
			ticket.active--
			p.mu.Unlock()
			ticket.running.Done()
		}
		p.answer(id, result, code)
	}()
}

// answer writes the reply, or drops it when the process has ended.
func (p *process) answer(id string, result *fetchResult, code string) {
	reply := struct {
		JSONRPC string       `json:"jsonrpc"`
		ID      string       `json:"id"`
		Result  *fetchResult `json:"result,omitempty"`
		Error   *fetchFault  `json:"error,omitempty"`
	}{JSONRPC: "2.0", ID: id, Result: result}
	fault := func(code string) *fetchFault {
		return &fetchFault{Code: -32050, Message: code, Data: map[string]string{"code": code}}
	}
	if code != "" {
		reply.Result, reply.Error = nil, fault(code)
	}
	data, err := json.Marshal(reply)
	if err != nil || len(data) >= proxyFrameSize {
		reply.Result, reply.Error = nil, fault("fetch_too_large")
		if data, err = json.Marshal(reply); err != nil {
			return
		}
	}
	select {
	case p.writes <- writeFrame{ctx: p.ctx, data: data, done: make(chan error, 1)}:
	case <-p.done:
	case <-p.exited:
	}
}

// perform sends one admitted request. Failures carry only a code: neither the
// query string nor anything the service said.
func (t *fetchTicket) perform(params json.RawMessage) (*fetchResult, string) {
	request, code := t.request(params)
	if code != "" {
		return nil, code
	}
	// RoundTrip follows no redirect, so the token stays with the checked host.
	response, err := t.client.RoundTrip(request)
	if err != nil {
		return nil, t.failure(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		t.fetch.rejected.Store(true)
	}
	body, decoded, code := fetchBody(response)
	if t.ctx.Err() != nil {
		return nil, t.failure(t.ctx.Err())
	}
	if code != "" {
		return nil, code
	}
	header := response.Header.Clone()
	header.Del("Set-Cookie")
	header.Del("Www-Authenticate")
	if decoded {
		header.Del("Content-Encoding")
		header.Del("Content-Length")
	}
	return &fetchResult{Status: response.StatusCode, Headers: t.maskHeader(header), Body: t.mask(body)}, ""
}

func (t *fetchTicket) failure(err error) string {
	switch {
	case errors.Is(t.ctx.Err(), context.DeadlineExceeded):
		return "fetch_timeout"
	case t.ctx.Err() != nil:
		return "fetch_ticket_invalid"
	case errors.Is(err, errAddressDenied):
		return "fetch_host_denied"
	}
	return "fetch_failed"
}

func (t *fetchTicket) request(params json.RawMessage) (*http.Request, string) {
	var in struct {
		Method  string              `json:"method"`
		URL     string              `json:"url"`
		Headers map[string][]string `json:"headers"`
		Body    []byte              `json:"bodyBase64"`
	}
	if json.Unmarshal(params, &in) != nil || !slices.Contains([]string{http.MethodGet, http.MethodHead, http.MethodPost,
		http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}, in.Method) {
		return nil, "fetch_request_invalid"
	}
	if len(in.Body) > maxFetchRequest {
		return nil, "fetch_too_large"
	}
	target, err := url.Parse(in.URL)
	if err != nil {
		return nil, "fetch_request_invalid"
	}
	host := strings.ToLower(target.Hostname())
	if target.Scheme != "https" || target.Opaque != "" || target.User != nil ||
		target.Port() != "" && target.Port() != "443" || !slices.Contains(t.fetch.Hosts, host) {
		return nil, "fetch_host_denied"
	}
	target.Host, target.Fragment, target.RawFragment = host, "", ""
	request, err := http.NewRequestWithContext(t.ctx, in.Method, target.String(), nil)
	if err != nil {
		return nil, "fetch_request_invalid"
	}
	if len(in.Body) > 0 {
		// No GetBody: a request is never sent twice.
		request.Body, request.ContentLength = io.NopCloser(bytes.NewReader(in.Body)), int64(len(in.Body))
	}
	for name, values := range in.Headers {
		if !headerName(name) || t.reserved(name) {
			return nil, "fetch_request_invalid"
		}
		for _, value := range values {
			if strings.ContainsAny(value, "\r\n\x00") {
				return nil, "fetch_request_invalid"
			}
			request.Header.Add(name, value)
		}
	}
	request.Header.Set(t.fetch.Header, t.fetch.Prefix+string(t.fetch.Token))
	request.Header.Set("Accept-Encoding", "identity")
	return request, ""
}

// reserved names the headers a plugin may not set: the ones that carry or
// override a credential, pick the host, or control the connection.
func (t *fetchTicket) reserved(name string) bool {
	name = textproto.CanonicalMIMEHeaderKey(name)
	if name == textproto.CanonicalMIMEHeaderKey(t.fetch.Header) || strings.HasPrefix(name, "Proxy-") {
		return true
	}
	switch name {
	case "Authorization", "Host", "Cookie", "Accept-Encoding", "Connection", "Keep-Alive", "Te", "Trailer",
		"Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

func headerName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
	})
}

// fetchBody reads a response within its limit, decompressing it so that the
// token can be found. decoded reports that the encoding headers no longer apply.
func fetchBody(response *http.Response) (body []byte, decoded bool, code string) {
	raw, code := readLimited(response.Body)
	if code != "" || len(raw) == 0 {
		return raw, false, code
	}
	var reader io.Reader
	var err error
	switch strings.ToLower(strings.TrimSpace(strings.Join(response.Header.Values("Content-Encoding"), ","))) {
	case "", "identity":
		return raw, false, ""
	case "gzip", "x-gzip":
		reader, err = gzip.NewReader(bytes.NewReader(raw))
	case "deflate":
		// Services send it both with and without the zlib wrapper.
		if reader, err = zlib.NewReader(bytes.NewReader(raw)); err != nil {
			reader, err = flate.NewReader(bytes.NewReader(raw)), nil
		}
	default:
		return nil, false, "fetch_encoding_unsupported"
	}
	if err != nil {
		return nil, false, "fetch_failed"
	}
	body, code = readLimited(reader)
	return body, true, code
}

func readLimited(reader io.Reader) ([]byte, string) {
	data, err := io.ReadAll(io.LimitReader(reader, maxFetchResponse+1))
	switch {
	case len(data) > maxFetchResponse:
		return nil, "fetch_too_large"
	case err != nil:
		return nil, "fetch_failed"
	}
	return data, ""
}

// tokenPatterns lists the forms of a token a service might echo back.
func tokenPatterns(token []byte) [][]byte {
	patterns := [][]byte{bytes.Clone(token)}
	for _, variant := range secretguard.Variants(token) {
		patterns = append(patterns, variant.Data)
	}
	if bytes.ContainsRune(token, '/') {
		patterns = append(patterns, bytes.ReplaceAll(token, []byte("/"), []byte(`\/`)))
	}
	return patterns
}

// mask overwrites every echoed form with the same number of asterisks. Matches
// are found in the original, so overlapping forms are all covered.
func (t *fetchTicket) mask(data []byte) []byte {
	out := bytes.Clone(data)
	for _, pattern := range t.patterns {
		for from := 0; ; {
			at := bytes.Index(data[from:], pattern)
			if at < 0 {
				break
			}
			from += at
			for i := range pattern {
				out[from+i] = '*'
			}
			from++
		}
	}
	return out
}

func (t *fetchTicket) maskHeader(header http.Header) map[string][]string {
	token := strings.ToLower(string(t.fetch.Token))
	out := make(map[string][]string, len(header))
	for name, values := range header {
		// Header names change case on the way in, so an echoed one is removed.
		if strings.Contains(strings.ToLower(name), token) {
			continue
		}
		for _, value := range values {
			out[name] = append(out[name], string(t.mask([]byte(value))))
		}
	}
	return out
}

// withTicket adds the ticket to a call's metadata.
func withTicket(meta json.RawMessage, ticket string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if len(meta) != 0 && json.Unmarshal(meta, &fields) != nil {
		return nil, errors.New("invalid plugin metadata")
	}
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	value, err := json.Marshal(map[string]string{"ticket": ticket})
	if err != nil {
		return nil, err
	}
	fields[fetchMethod] = value
	return json.Marshal(fields)
}
