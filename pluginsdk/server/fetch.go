package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
)

// A plugin that declares proxy delivery never sees the account token: it hands
// each request to its host, which adds the token and sends it.
//
// What this covers: the host does not give the token to the plugin. It does not
// stop plugin code from mixing up the tickets of calls in flight, from using the
// token's permissions for something else during a call, or from reading the token
// out of a response that echoes it in a form the host does not recognise. Local
// processes of the same user are not isolated from each other.
const (
	MetaFetch = "com.lumenlan.kite/fetch"
	// MaxFrameBytes bounds one line from the host: a response body of 4 MiB
	// travels base64-encoded inside it.
	MaxFrameBytes   = 6 << 20
	maxFetchRequest = 1 << 20
)

// FetchRequest is one request the plugin asks the host to send.
type FetchRequest struct {
	Ticket  string              `json:"ticket"`
	Method  string              `json:"method"`
	URL     string              `json:"url"`
	Headers map[string][]string `json:"headers"`
	Body    []byte              `json:"bodyBase64"`
}

// FetchResponse is what the service answered, with the token masked.
type FetchResponse struct {
	Status  int                 `json:"status"`
	Headers map[string][]string `json:"headers"`
	Body    []byte              `json:"bodyBase64"`
}

// FetchError says why the host did not return a response.
type FetchError struct{ Reason string }

func (e *FetchError) Error() string { return "host request failed: " + e.Reason }

// Code makes a handler that returns this error report it as its result code.
func (e *FetchError) Code() string { return e.Reason }

// Fetcher sends one request on behalf of the current call.
type Fetcher func(context.Context, FetchRequest) (FetchResponse, error)

type fetcherKey struct{}
type bridgeKey struct{}

// WithFetcher gives a handler's context the way Transport reaches its host.
// ServeStdio does this itself; other hosts of a Server call it.
func WithFetcher(ctx context.Context, fetch Fetcher) context.Context {
	return context.WithValue(ctx, fetcherKey{}, fetch)
}

// Transport sends requests through the host of the call that ctx belongs to.
// Do not set Authorization or the account's header: the host adds it. The host
// follows no redirect, so set http.Client.CheckRedirect to return
// http.ErrUseLastResponse and fetch a signed download address directly.
func Transport(ctx context.Context) http.RoundTripper {
	fetch, _ := ctx.Value(fetcherKey{}).(Fetcher)
	return hostTransport{fetch}
}

type hostTransport struct{ fetch Fetcher }

func (t hostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		defer req.Body.Close()
		var err error
		if body, err = io.ReadAll(io.LimitReader(req.Body, maxFetchRequest+1)); err != nil {
			return nil, err
		}
	}
	if len(body) > maxFetchRequest {
		return nil, &FetchError{"fetch_too_large"}
	}
	if t.fetch == nil {
		return nil, &FetchError{"fetch_ticket_invalid"}
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	reply, err := t.fetch(req.Context(), FetchRequest{Method: method, URL: req.URL.String(), Headers: req.Header, Body: body})
	if err != nil {
		return nil, err
	}
	header := make(http.Header, len(reply.Headers))
	for name, values := range reply.Headers {
		for _, value := range values {
			header.Add(name, value)
		}
	}
	return &http.Response{
		Status: fmt.Sprintf("%d %s", reply.Status, http.StatusText(reply.Status)), StatusCode: reply.Status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: header, Request: req,
		Body: io.NopCloser(bytes.NewReader(reply.Body)), ContentLength: int64(len(reply.Body)),
	}, nil
}

// bridge carries fetch requests over the stdio connection and hands each answer
// to the request waiting for it.
type bridge struct {
	write   func([]byte)
	closed  chan struct{}
	next    atomic.Uint64
	mu      sync.Mutex
	pending map[string]chan bridgeReply
}

type bridgeReply struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func newBridge(write func([]byte)) *bridge {
	return &bridge{write: write, closed: make(chan struct{}), pending: make(map[string]chan bridgeReply)}
}

// deliver consumes a line that answers one of this plugin's requests.
func (b *bridge) deliver(line []byte) bool {
	var reply bridgeReply
	if json.Unmarshal(line, &reply) != nil || reply.ID == "" || reply.Method != "" || reply.Result == nil && reply.Error == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// An answer nobody waits for any more is dropped.
	if waiting := b.pending[reply.ID]; waiting != nil {
		delete(b.pending, reply.ID)
		waiting <- reply
	}
	return true
}

func (b *bridge) fetch(ticket string) Fetcher {
	return func(ctx context.Context, request FetchRequest) (FetchResponse, error) {
		var response FetchResponse
		request.Ticket = ticket
		id := "fetch-" + strconv.FormatUint(b.next.Add(1), 10)
		message, err := json.Marshal(struct {
			Version string       `json:"jsonrpc"`
			ID      string       `json:"id"`
			Method  string       `json:"method"`
			Params  FetchRequest `json:"params"`
		}{"2.0", id, MetaFetch, request})
		if err != nil {
			return response, err
		}
		waiting := make(chan bridgeReply, 1)
		b.mu.Lock()
		b.pending[id] = waiting
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			delete(b.pending, id)
			b.mu.Unlock()
		}()
		b.write(message)
		select {
		case reply := <-waiting:
			if reply.Error != nil {
				return response, &FetchError{reply.Error.Data.Code}
			}
			return response, json.Unmarshal(reply.Result, &response)
		case <-ctx.Done():
			return response, ctx.Err()
		case <-b.closed:
			return response, &FetchError{"fetch_failed"}
		}
	}
}

// withTicket connects a tool call that carries a ticket to the stdio bridge.
func withTicket(ctx context.Context, meta map[string]json.RawMessage) context.Context {
	b, _ := ctx.Value(bridgeKey{}).(*bridge)
	var grant struct {
		Ticket string `json:"ticket"`
	}
	if b == nil || json.Unmarshal(meta[MetaFetch], &grant) != nil || grant.Ticket == "" {
		return ctx
	}
	return WithFetcher(ctx, b.fetch(grant.Ticket))
}
