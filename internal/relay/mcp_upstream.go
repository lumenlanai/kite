package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/opsredact"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
)

const (
	mcpProtocolVersion = "2025-06-18"
	mcpReplyLimit      = 1 << 20
	mcpToolSchemaLimit = 8 << 10
	mcpToolDescRunes   = 1024
	mcpToolTitleRunes  = 255
	mcpCatalogLimit    = 128
	mcpSessionIdle     = 10 * time.Minute
)

var (
	errMCPBadResponse = errors.New("invalid MCP upstream response")
	mcpToolNameChars  = regexp.MustCompile(`[^A-Za-z0-9_-]`)
)

type mcpUpstream struct {
	outbound *mcpOutbound
	mu       sync.Mutex
	sessions map[mcpSessionKey]mcpUpstreamSession
}

type mcpSessionKey struct{ service, member, addon string }

type mcpUpstreamSession struct {
	id, version    string
	bindingVersion int64
	expires        time.Time
}

type mcpCredential struct {
	// method is the connection method it was filled for; empty for the only one.
	method       string
	AccessToken  string             `json:"accessToken"`
	RefreshToken string             `json:"refreshToken,omitempty"`
	Ops          *ext.OpsCredential `json:"-"`
}

func (c mcpCredential) redactionFields() [][]byte {
	var fields [][]byte
	for _, value := range []string{c.AccessToken, c.RefreshToken} {
		if value != "" {
			fields = append(fields, []byte(value))
		}
	}
	c.Ops.Visit(func(field []byte) { fields = append(fields, field) })
	return fields
}

type mcpUpstreamError struct {
	status    int
	challenge string
	oauthCode string
}

func (e *mcpUpstreamError) Error() string { return fmt.Sprintf("MCP upstream status %d", e.status) }

func mcpUpstreamStatus(err error, status int) bool {
	var upstream *mcpUpstreamError
	return errors.As(err, &upstream) && upstream.status == status
}

type mcpInitFacts struct {
	session         mcpUpstreamSession
	initializeErr   error
	notificationErr error
}

func (u *mcpUpstream) initialize(ctx context.Context, s mcpService, credential mcpCredential) (mcpUpstreamSession, error) {
	facts := u.initializeFacts(ctx, s, credential)
	if facts.initializeErr != nil {
		return facts.session, facts.initializeErr
	}
	return facts.session, facts.notificationErr
}

func (u *mcpUpstream) initializeFacts(ctx context.Context, s mcpService, credential mcpCredential) mcpInitFacts {
	var session mcpUpstreamSession
	raw, headers, _, err := u.rpc(ctx, s, credential, session, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "kite", "version": "1"},
	}, false)
	if err != nil {
		return mcpInitFacts{initializeErr: err}
	}
	var init struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(raw, &init) != nil || init.Capabilities == nil {
		return mcpInitFacts{initializeErr: errMCPBadResponse}
	}
	switch init.ProtocolVersion {
	case "2025-11-25", "2025-06-18", "2025-03-26":
	default:
		return mcpInitFacts{initializeErr: errMCPBadResponse}
	}
	session.id, session.version = headers.Get("Mcp-Session-Id"), init.ProtocolVersion
	if len(session.id) > 1024 || strings.ContainsFunc(session.id, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return mcpInitFacts{initializeErr: errMCPBadResponse}
	}
	_, _, _, err = u.rpc(ctx, s, credential, session, "notifications/initialized", nil, false)
	return mcpInitFacts{session: session, notificationErr: err}
}

func (u *mcpUpstream) rpc(ctx context.Context, s mcpService, credential mcpCredential, session mcpUpstreamSession,
	method string, params any, truncate bool) (json.RawMessage, http.Header, bool, error) {
	envelope := map[string]any{"jsonrpc": "2.0", "method": method}
	notification := method == "notifications/initialized"
	if !notification {
		envelope["id"] = 1
	}
	if params != nil {
		envelope["params"] = params
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session.id != "" {
		req.Header.Set("Mcp-Session-Id", session.id)
	}
	if session.version != "" {
		req.Header.Set("MCP-Protocol-Version", session.version)
	}
	accessToken := credential.AccessToken
	if accessToken == "" && credential.Ops != nil {
		accessToken = string(credential.Ops.Bytes("token"))
	}
	if accessToken != "" {
		header, prefix := "Authorization", "Bearer "
		if s.AuthKind == "token" {
			header, prefix = s.Auth.TokenHeader, s.Auth.TokenPrefix
		}
		req.Header.Set(header, prefix+accessToken)
	}
	for name, value := range s.addonHeaders {
		req.Header.Set(name, value)
	}
	member, use := mcpEgressContext(ctx)
	if method == "tools/call" {
		use = "call"
	} else if use == "" || method == "tools/list" {
		use = "catalog"
	}
	egress := s.outboundFor(member, use)
	if s.AddonInstallID != "" && method == "tools/call" {
		if input, ok := params.(map[string]any); ok {
			egress.tool, _ = input["name"].(string)
		}
	}
	resp, err := u.outbound.do(egress, req)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, false, &mcpUpstreamError{status: resp.StatusCode, challenge: strings.Join(resp.Header.Values("WWW-Authenticate"), ", ")}
	}
	if notification {
		return nil, resp.Header, false, nil
	}
	limited := io.LimitReader(resp.Body, mcpReplyLimit+1)
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType == "text/event-stream" {
		raw, cut, err := mcpSSEReply(limited, truncate)
		return raw, resp.Header, cut, err
	}
	if contentType != "application/json" {
		return nil, nil, false, errMCPBadResponse
	}
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, nil, false, err
	}
	result, cut, err := mcpRPCReply(raw, truncate)
	return result, resp.Header, cut, err
}

func mcpSSEReply(r io.Reader, truncate bool) (json.RawMessage, bool, error) {
	reader := bufio.NewReader(r)
	var data []byte
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(value, " ")...)
			data = append(data, '\n')
		}
		if (line == "" || err != nil) && len(data) > 0 {
			if result, cut, decodeErr := mcpRPCReply(data, truncate); decodeErr == nil {
				return result, cut, nil
			}
			data = data[:0]
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, false, errMCPBadResponse
			}
			return nil, false, err
		}
	}
}

func mcpRPCReply(raw []byte, truncate bool) (json.RawMessage, bool, error) {
	if len(raw) > mcpReplyLimit {
		if truncate {
			result, err := mcpTruncatedReply(raw[:mcpReplyLimit])
			return result, true, err
		}
		return nil, false, errMCPBadResponse
	}
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.JSONRPC != "2.0" || envelope.ID != 1 ||
		len(envelope.Result) == 0 || len(envelope.Error) != 0 {
		return nil, false, errMCPBadResponse
	}
	return envelope.Result, false, nil
}

// Recover complete blocks from the bounded prefix of a tool reply. A partial
// text block is useful when its type is already present in the prefix.
func mcpTruncatedReply(raw []byte) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, _ := dec.Token(); tok != json.Delim('{') {
		return nil, errMCPBadResponse
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			break
		}
		if key != "result" {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				break
			}
			continue
		}
		if tok, _ := dec.Token(); tok != json.Delim('{') {
			break
		}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				break
			}
			if key != "content" {
				var skip json.RawMessage
				if dec.Decode(&skip) != nil {
					break
				}
				continue
			}
			if tok, _ := dec.Token(); tok != json.Delim('[') {
				break
			}
			blocks := make([]json.RawMessage, 0)
			for dec.More() {
				start := dec.InputOffset()
				var block json.RawMessage
				if dec.Decode(&block) != nil {
					if text := mcpPartialText(raw[start:]); text != "" {
						block, _ := json.Marshal(map[string]any{"type": "text", "text": text})
						blocks = append(blocks, block)
					}
					break
				}
				blocks = append(blocks, block)
			}
			return json.Marshal(map[string]any{"content": blocks})
		}
	}
	return json.Marshal(map[string]any{"content": []any{}})
}

func mcpPartialText(raw []byte) string {
	raw = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(raw), []byte(",")))
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, _ := dec.Token(); tok != json.Delim('{') {
		return ""
	}
	knownText := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return ""
		}
		start := dec.InputOffset()
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			if key != "text" || !knownText {
				return ""
			}
			return mcpTextPrefix(raw[start:])
		}
		if key == "type" {
			knownText = bytes.Equal(value, []byte(`"text"`))
		}
	}
	return ""
}

func mcpTextPrefix(raw []byte) string {
	raw = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(raw), []byte(":")))
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	closed := make([]byte, len(raw)+1)
	copy(closed, raw)
	// The final UTF-8 or JSON escape sequence can be incomplete.
	for last := len(raw); last > max(0, len(raw)-8); last-- {
		closed[last] = '"'
		var text string
		if utf8.Valid(closed[:last+1]) && json.Unmarshal(closed[:last+1], &text) == nil {
			return text
		}
	}
	return ""
}

func (u *mcpUpstream) cachedSession(key mcpSessionKey, bindingVersion int64) (mcpUpstreamSession, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	session, ok := u.sessions[key]
	if !ok || session.bindingVersion != bindingVersion || !time.Now().Before(session.expires) {
		delete(u.sessions, key)
		return mcpUpstreamSession{}, false
	}
	session.expires = time.Now().Add(mcpSessionIdle)
	u.sessions[key] = session
	return session, true
}

func (u *mcpUpstream) saveSession(key mcpSessionKey, session mcpUpstreamSession, bindingVersion int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.sessions == nil {
		u.sessions = make(map[mcpSessionKey]mcpUpstreamSession)
	}
	now := time.Now()
	for id, existing := range u.sessions {
		if !now.Before(existing.expires) {
			delete(u.sessions, id)
		}
	}
	session.expires, session.bindingVersion = now.Add(mcpSessionIdle), bindingVersion
	u.sessions[key] = session
}

func (u *mcpUpstream) dropSession(service, member string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for key := range u.sessions {
		if key.service == service && (member == "" || key.member == member) {
			delete(u.sessions, key)
		}
	}
}

func (u *mcpUpstream) dropService(service string) { u.dropSession(service, "") }

func (u *mcpUpstream) dropMemberSessions(member string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for key := range u.sessions {
		if key.member == member {
			delete(u.sessions, key)
		}
	}
}

func (u *mcpUpstream) withSession(ctx context.Context, s mcpService, member string, binding int64, credential mcpCredential,
	retry bool, call func(mcpUpstreamSession) error) error {
	key := mcpSessionKey{service: s.ID, member: member, addon: s.addonSessionKey}
	session, cached := u.cachedSession(key, binding)
	if cached {
		err := call(session)
		if !mcpUpstreamStatus(err, http.StatusNotFound) {
			return err
		}
		u.dropSession(s.ID, member)
		if !retry {
			return err
		}
	}
	session, err := u.initialize(ctx, s, credential)
	if err != nil {
		return err
	}
	if s.ID != "" && member != "" {
		u.saveSession(key, session, binding)
	}
	return call(session)
}

func (u *mcpUpstream) listTools(ctx context.Context, s mcpService, member string, binding int64, credential mcpCredential, initial bool) ([]mcpCatalogTool, error) {
	var tools []mcpCatalogTool
	err := u.withSession(ctx, s, member, binding, credential, true, func(session mcpUpstreamSession) error {
		var err error
		tools, err = u.listToolsInSession(ctx, s, session, credential, initial)
		return err
	})
	if err != nil {
		return nil, err
	}
	return tools, nil
}

func (u *mcpUpstream) listToolsInSession(ctx context.Context, s mcpService, session mcpUpstreamSession, credential mcpCredential, initial bool) ([]mcpCatalogTool, error) {
	tools := make([]mcpCatalogTool, 0)
	cursor := ""
	seen := make(map[string]bool)
	for page := 0; page < mcpCatalogLimit; page++ {
		params := map[string]string{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, _, _, err := u.rpc(ctx, s, credential, session, "tools/list", params, false)
		if err != nil {
			return nil, err
		}
		if carriesCredential(raw, credential) {
			return nil, mcpFailure("mcp_catalog_sensitive", "")
		}
		var next string
		tools, next, _, err = mcpToolsFromListPage(raw, s, initial, seen, tools)
		if err != nil {
			return nil, err
		}
		if next == "" || len(tools) == mcpCatalogLimit {
			return tools, assignExposedNames(s.Name, tools, nil)
		}
		if next == cursor {
			return nil, errMCPBadResponse
		}
		cursor = next
	}
	return nil, errMCPBadResponse
}

// carriesCredential reports whether a tool listing repeats the token it was
// asked for with: as it is, escaped for JSON or encoded for an address.
func carriesCredential(raw json.RawMessage, credential mcpCredential) bool {
	var forms []string
	for _, value := range []string{credential.AccessToken, credential.RefreshToken} {
		if len(value) < secretguard.MinVariantLen {
			continue
		}
		escaped, _ := json.Marshal(value)
		forms = append(forms, value, strings.Trim(string(escaped), `"`),
			strings.ToLower(url.QueryEscape(value)), strings.ToLower(url.PathEscape(value)))
	}
	var listing any
	if len(forms) == 0 || json.Unmarshal(raw, &listing) != nil {
		return false
	}
	found := func(text string) bool {
		lower := strings.ToLower(text)
		return slices.ContainsFunc(forms, func(form string) bool { return strings.Contains(text, form) || strings.Contains(lower, form) })
	}
	var walk func(any) bool
	walk = func(v any) bool {
		switch v := v.(type) {
		case string:
			return found(v)
		case []any:
			return slices.ContainsFunc(v, walk)
		case map[string]any:
			for key, value := range v {
				if found(key) || walk(value) {
					return true
				}
			}
		}
		return false
	}
	return walk(listing)
}

func mcpToolsFromListPage(raw json.RawMessage, service mcpService, initial bool, seen map[string]bool, tools []mcpCatalogTool) ([]mcpCatalogTool, string, int, error) {
	var list struct {
		Tools []struct {
			Name, Title, Description string
			InputSchema              json.RawMessage
			Annotations              struct{ ReadOnlyHint bool }
		}
		NextCursor string
	}
	if json.Unmarshal(raw, &list) != nil || list.Tools == nil {
		return nil, "", 0, errMCPBadResponse
	}
	for _, tool := range list.Tools {
		if len(tools) == mcpCatalogLimit {
			break
		}
		if tool.Name == "" || len(tool.Name) > 512 || seen[tool.Name] ||
			!json.Valid(tool.InputSchema) || len(tool.InputSchema) > mcpToolSchemaLimit || tool.InputSchema[0] != '{' {
			continue
		}
		seen[tool.Name] = true
		readOnly := initial && tool.Annotations.ReadOnlyHint
		access := "grant"
		if readOnly || service.Scope == "user" {
			access = "open"
		}
		tools = append(tools, mcpCatalogTool{
			Name: tool.Name, Title: mcpTrimRunes(tool.Title, mcpToolTitleRunes), Description: mcpTrimRunes(tool.Description, mcpToolDescRunes),
			InputSchema: tool.InputSchema, ReadOnly: readOnly, Access: access,
		})
	}
	return tools, list.NextCursor, len(list.Tools), nil
}

func assignExposedNames(service string, tools []mcpCatalogTool, prior map[string]mcpCatalogTool) error {
	byExposed := make(map[string]string, len(tools))
	token := func(name string) string { return service + "__" + mcpToolNameChars.ReplaceAllString(name, "_") }
	multiplicity := make(map[string]int, len(tools))
	for _, t := range tools {
		multiplicity[token(t.Name)]++
	}
	for i := range tools {
		if old, ok := prior[tools[i].Name]; ok {
			tools[i].ExposedName = old.ExposedName
			byExposed[old.ExposedName] = old.Name
		}
	}
	for i := range tools {
		t := &tools[i]
		if _, ok := prior[t.Name]; ok {
			continue
		}
		exposed := token(t.Name)
		_, used := byExposed[exposed]
		if len(exposed) > 48 || multiplicity[exposed] > 1 || used {
			digest := sha256.Sum256([]byte(t.Name))
			exposed = exposed[:min(41, len(exposed))] + "_" + hex.EncodeToString(digest[:3])
		}
		if _, used := byExposed[exposed]; used {
			return errMCPBadResponse
		}
		t.ExposedName, byExposed[exposed] = exposed, t.Name
	}
	return nil
}

func mcpTrimRunes(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	for i := range text {
		if maxRunes == 0 {
			return text[:i]
		}
		maxRunes--
	}
	return text
}

type mcpPreventToolReplay struct{}

func (u *mcpUpstream) callTool(ctx context.Context, s mcpService, member string, binding int64, credential mcpCredential,
	tool string, args json.RawMessage) (json.RawMessage, bool, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var content json.RawMessage
	var truncated bool
	err := u.withSession(ctx, s, member, binding, credential, ctx.Value(mcpPreventToolReplay{}) == nil, func(session mcpUpstreamSession) error {
		var err error
		content, _, truncated, err = u.rpc(ctx, s, credential, session, "tools/call",
			map[string]any{"name": tool, "arguments": args}, true)
		return err
	})
	return content, truncated, err
}

func frameResult(raw json.RawMessage, name string, en, truncated bool, credential mcpCredential) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var result map[string]any
	if dec.Decode(&result) != nil {
		return nil, errMCPBadResponse
	}
	content, ok := result["content"].([]any)
	if !ok {
		return nil, errMCPBadResponse
	}
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	source := agenttext.T(locale, "mcp.result.source", agenttext.P{"name": name})
	cut := agenttext.T(locale, "mcp.result.truncated", nil)
	content = append([]any{map[string]any{"type": "text", "text": source}}, content...)
	if truncated {
		if text, ok := content[len(content)-1].(map[string]any); ok {
			if value, ok := text["text"].(string); ok {
				text["text"] = opsredact.Redact(value, true, credential.redactionFields()...)
			}
		}
		content = append(content, map[string]any{"type": "text", "text": cut})
		delete(result, "structuredContent")
		meta, ok := result["_meta"].(map[string]any)
		if !ok {
			meta = make(map[string]any)
		}
		meta["kite/truncated"] = true
		result["_meta"] = meta
	}
	result["content"] = content
	clean := redactCredential(result, credential)
	return json.Marshal(clean)
}

func mcpNetworkFailure(err error) error {
	var known mcpError
	if errors.As(err, &known) {
		return known
	}
	code := mcpNetworkCode(err)
	var refused *mcpEgressNotAllowedError
	if code == "mcp_upstream_not_allowed" && errors.As(err, &refused) {
		return refused.problem(code, "")
	}
	return mcpFailure(code, "")
}

func mcpNetworkCode(err error) string {
	var known mcpError
	if errors.As(err, &known) {
		return known.code
	}
	var extra *mcpExtraHostError
	if errors.As(err, &extra) {
		return "mcp_machine_egress_denied"
	}
	var privateScope *mcpPrivateScopeError
	if errors.As(err, &privateScope) {
		return "mcp_upstream_denied"
	}
	var refused *mcpEgressNotAllowedError
	if errors.As(err, &refused) {
		return "mcp_upstream_not_allowed"
	}
	if mcpCertProblem(err) != nil {
		return "mcp_upstream_cert_untrusted"
	}
	switch {
	case errors.Is(err, errMCPUpstreamDenied):
		return "mcp_upstream_denied"
	case errors.Is(err, context.DeadlineExceeded):
		return "mcp_upstream_timeout"
	case errors.Is(err, errMCPBadResponse):
		return "mcp_upstream_error"
	}
	var upstream *mcpUpstreamError
	if errors.As(err, &upstream) {
		return "mcp_upstream_error"
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return "mcp_upstream_timeout"
	}
	return "mcp_upstream_unreachable"
}
