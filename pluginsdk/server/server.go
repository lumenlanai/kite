// Package server serves a plugin's MCP tools over newline-delimited stdio.
package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"
)

const ProtocolVersion = "2025-06-18"
const MaxRequestBytes = 1 << 20

const (
	MetaCallID      = "com.lumenlan.kite/callId"
	MetaLocale      = "com.lumenlan.kite/locale"
	MetaCredentials = "com.lumenlan.kite/credentials"
	MetaPreview     = "com.lumenlan.kite/preview"
	MetaReconcile   = "com.lumenlan.kite/reconcile"
)

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Call        Handler         `json:"-"`
}

type Handler func(context.Context, Call) (Result, error)

type Call struct {
	Name      string                     `json:"name"`
	Arguments json.RawMessage            `json:"arguments"`
	Meta      map[string]json.RawMessage `json:"_meta"`
}

type Result struct {
	Content           []json.RawMessage `json:"content"`
	StructuredContent any               `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError,omitempty"`
}

type Server struct {
	name, version string
	tools         []Tool
	byName        map[string]Handler
}

// New builds an immutable tool registry. Handlers may be called concurrently.
func New(name, version string, tools []Tool) (*Server, error) {
	if name == "" || version == "" {
		return nil, errors.New("plugin server name and version are required")
	}
	s := &Server{name: name, version: version, tools: slices.Clone(tools), byName: make(map[string]Handler, len(tools))}
	for i := range s.tools {
		t := &s.tools[i]
		if t.Name == "" || t.Call == nil || s.byName[t.Name] != nil {
			return nil, errors.New("invalid or duplicate plugin tool")
		}
		if len(t.InputSchema) == 0 {
			t.InputSchema = json.RawMessage(`{"type":"object"}`)
		}
		t.InputSchema = bytes.Clone(t.InputSchema)
		var schema struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(t.InputSchema, &schema) != nil || schema.Type != "object" {
			return nil, errors.New("plugin input schema must be an object schema")
		}
		s.byName[t.Name] = t.Call
	}
	if s.tools == nil {
		s.tools = []Tool{}
	}
	return s, nil
}

type request struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// codeBusy tells the host the call was refused before it ran because the
// concurrency limit was reached, so it is safe to retry.
const codeBusy = -32001

// failure reports a handler error as a tool result the host records as a known
// failure. An error with a Code() string method chooses the result code, for
// example mcp_input_invalid or not_found; any other error is reported as
// ops_upstream_rejected. The error text is not sent, so it cannot leak
// credentials.
func failure(err error) Result {
	code := "ops_upstream_rejected"
	var coded interface{ Code() string }
	if errors.As(err, &coded) && coded.Code() != "" {
		code = coded.Code()
	}
	text, _ := json.Marshal(map[string]string{"type": "text", "text": "Tool execution failed: " + code})
	return Result{
		Content:           []json.RawMessage{text},
		StructuredContent: map[string]string{"code": code},
		IsError:           true,
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func reply(id json.RawMessage, result any, problem *rpcError) []byte {
	body, err := json.Marshal(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *rpcError       `json:"error,omitempty"`
	}{"2.0", id, result, problem})
	if err != nil {
		return reply(id, nil, &rpcError{-32603, "Internal error"})
	}
	return body
}

// Handle consumes one JSON-RPC message. Notifications produce no response.
func (s *Server) Handle(ctx context.Context, data []byte) []byte {
	var req request
	if err := json.Unmarshal(data, &req); err != nil {
		if json.Valid(data) {
			return reply(nil, nil, &rpcError{-32600, "Invalid request"})
		}
		return reply(nil, nil, &rpcError{-32700, "Parse error"})
	}
	defer clear(req.Params)
	if req.Version != "2.0" || req.Method == "" {
		return reply(nil, nil, &rpcError{-32600, "Invalid request"})
	}
	if len(req.ID) == 0 {
		return nil
	}
	var id any
	d := json.NewDecoder(bytes.NewReader(req.ID))
	d.UseNumber()
	if d.Decode(&id) != nil {
		return reply(nil, nil, &rpcError{-32600, "Invalid request"})
	}
	switch id.(type) {
	case string, json.Number:
	default:
		return reply(nil, nil, &rpcError{-32600, "Invalid request"})
	}
	return s.handleRequest(ctx, req)
}

func (s *Server) handleRequest(ctx context.Context, req request) []byte {
	switch req.Method {
	case "initialize":
		return reply(req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": struct{}{}},
			"serverInfo":      map[string]string{"name": s.name, "version": s.version},
		}, nil)
	case "ping":
		return reply(req.ID, struct{}{}, nil)
	case "tools/list":
		return reply(req.ID, map[string]any{"tools": s.tools}, nil)
	case "tools/call":
		var call Call
		err := json.Unmarshal(req.Params, &call)
		defer func() {
			clear(call.Arguments)
			for _, value := range call.Meta {
				clear(value)
			}
		}()
		if err != nil || call.Name == "" {
			return reply(req.ID, nil, &rpcError{-32602, "Invalid params"})
		}
		handler := s.byName[call.Name]
		if handler == nil {
			return reply(req.ID, nil, &rpcError{-32602, "Unknown tool"})
		}
		if len(call.Arguments) == 0 {
			call.Arguments = json.RawMessage("{}")
		}
		if raw := bytes.TrimSpace(call.Arguments); len(raw) == 0 || raw[0] != '{' {
			return reply(req.ID, nil, &rpcError{-32602, "Invalid arguments"})
		}
		result, err := handler(withTicket(ctx, call.Meta), call)
		if err != nil {
			result = failure(err)
		}
		if result.Content == nil {
			result.Content = []json.RawMessage{}
		}
		return reply(req.ID, result, nil)
	default:
		return reply(req.ID, nil, &rpcError{-32601, "Method not found"})
	}
}

func (s *Server) ServeStdio(ctx context.Context, input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), MaxFrameBytes)
	var mu sync.Mutex
	var workers sync.WaitGroup
	var writeErr error
	write := func(response []byte) {
		if len(response) == 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if writeErr == nil {
			_, writeErr = output.Write(append(response, '\n'))
			if writeErr != nil {
				cancel()
			}
		}
		clear(response)
	}
	calls := make(chan struct{}, 16)
	host := newBridge(write)
	ctx = context.WithValue(ctx, bridgeKey{}, host)
	for scanner.Scan() && ctx.Err() == nil {
		line := scanner.Bytes()
		if host.deliver(line) {
			clear(line)
			continue
		}
		var req request
		if json.Unmarshal(line, &req) != nil || req.Method != "tools/call" || len(req.ID) == 0 {
			write(s.Handle(ctx, line))
			clear(req.Params)
			clear(line)
			continue
		}
		select {
		case calls <- struct{}{}:
			message := bytes.Clone(line)
			workers.Go(func() {
				defer func() { <-calls }()
				defer clear(message)
				write(s.Handle(ctx, message))
			})
		default:
			write(reply(req.ID, nil, &rpcError{codeBusy, "Plugin server is busy"}))
		}
		clear(req.Params)
		clear(line)
	}
	// No more answers can arrive for requests still waiting.
	close(host.closed)
	workers.Wait()
	if writeErr != nil {
		return writeErr
	}
	return scanner.Err()
}
