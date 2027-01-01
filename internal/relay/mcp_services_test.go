package relay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/opscatalog"
	"github.com/lumenlanai/kite/internal/relay/opsconn"
	"github.com/lumenlanai/kite/internal/tunnel"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type mcpTestCatalog struct {
	mu             sync.Mutex
	headers        []string
	sessions       []string
	nextSession    int
	forceDenied    bool
	publicCatalog  bool
	callAttempts   int
	nextCallStatus int
	interruptCall  func()
	rawReply       func(token string) string
}

type opsTestTransport func(*http.Request) (*http.Response, error)

func (p opsTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return p(req) }

// opsAliyunRegionCheck 逐个核对发往两个公网接入点的请求：它们只服务 cn-hangzhou。
func opsAliyunRegionCheck(t *testing.T, next opsTestTransport) opsTestTransport {
	return func(req *http.Request) (*http.Response, error) {
		if host := req.URL.Hostname(); host == "ecs-cn-hangzhou.aliyuncs.com" || host == "vpc.aliyuncs.com" {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			raw, err := io.ReadAll(body)
			if err != nil {
				return nil, err
			}
			form, err := url.ParseQuery(string(raw))
			if err != nil {
				return nil, err
			}
			if region := form.Get("RegionId"); region != "cn-hangzhou" {
				t.Errorf("%s %s: RegionId %q", host, form.Get("Action"), region)
			}
		}
		return next(req)
	}
}

type mcpTestChecks struct{}

var mcpCheck mcpTestChecks

func (mcpTestChecks) True(t *testing.T, ok bool, msg ...any) {
	t.Helper()
	if !ok {
		t.Fatal("assertion failed", msg)
	}
}

func (mcpTestChecks) False(t *testing.T, ok bool) {
	t.Helper()
	mcpCheck.True(t, !ok)
}

func (mcpTestChecks) Equal(t *testing.T, want, got any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("want %v, got %v (%v)", want, got, msg)
	}
}

func (mcpTestChecks) NotEqual(t *testing.T, want, got any) {
	t.Helper()
	if reflect.DeepEqual(want, got) {
		t.Fatalf("unexpected value %v", got)
	}
}

func (mcpTestChecks) NoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (mcpTestChecks) ErrorIs(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("want %v, got %v", target, err)
	}
}

func (mcpTestChecks) NotEmpty(t *testing.T, got string) {
	t.Helper()
	if got == "" {
		t.Fatal("unexpected empty value")
	}
}

func (mcpTestChecks) Contains(t *testing.T, got, part string) {
	t.Helper()
	if !strings.Contains(got, part) {
		t.Fatalf("%q missing from %s", part, got)
	}
}

func (mcpTestChecks) NotContains(t *testing.T, got, part string) {
	t.Helper()
	if strings.Contains(got, part) {
		t.Fatalf("%q unexpectedly present in %s", part, got)
	}
}

func (mcpTestChecks) ElementsMatch(t *testing.T, want, got []string) {
	t.Helper()
	if !slices.Equal(slices.Sorted(slices.Values(want)), slices.Sorted(slices.Values(got))) {
		t.Fatalf("want elements %v, got %v", want, got)
	}
}

func (mcpTestChecks) Len(t *testing.T, sequence any, want int) {
	t.Helper()
	mcpCheck.Equal(t, want, reflect.ValueOf(sequence).Len())
}

func (mcpTestChecks) Zero(t *testing.T, got int32) {
	t.Helper()
	mcpCheck.Equal(t, int32(0), got)
}

func (mcpTestChecks) JSONEq(t *testing.T, want, got string) {
	t.Helper()
	var a, b any
	mcpCheck.NoError(t, json.Unmarshal([]byte(want), &a))
	mcpCheck.NoError(t, json.Unmarshal([]byte(got), &b))
	mcpCheck.Equal(t, a, b)
}

func (fixture *mcpTestCatalog) serve(w http.ResponseWriter, r *http.Request) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.rpc(w, r, "X-Fixture-Token")
}

func (fixture *mcpTestCatalog) rpc(w http.ResponseWriter, r *http.Request, header string) {
	token := r.Header.Get(header)
	var req struct{ Method string }
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if header != "" && (token == "" || fixture.forceDenied) &&
		(!fixture.publicCatalog || req.Method == "tools/call") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch req.Method {
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "initialize":
		fixture.nextSession++
		w.Header().Set("Mcp-Session-Id", time.Unix(int64(fixture.nextSession), 0).UTC().Format("150405"))
		mcpTestJSON(w, gin.H{"jsonrpc": "2.0", "id": 1, "result": gin.H{
			"protocolVersion": mcpProtocolVersion, "capabilities": gin.H{"tools": gin.H{}}, "instructions": "fixture-upstream-instructions",
		}})
	case "tools/list":
		mcpTestJSON(w, gin.H{"jsonrpc": "2.0", "id": 1, "result": gin.H{"tools": []gin.H{
			{"name": "report.read", "inputSchema": gin.H{"type": "object"}, "annotations": gin.H{"readOnlyHint": true}},
			{"name": "report.write", "inputSchema": gin.H{"type": "object"}},
		}}})
	case "tools/call":
		fixture.callAttempts++
		if status := fixture.nextCallStatus; status != 0 {
			fixture.nextCallStatus = 0
			w.WriteHeader(status)
			return
		}
		if interrupt := fixture.interruptCall; interrupt != nil {
			fixture.interruptCall = nil
			interrupt()
			return
		}
		if reply := fixture.rawReply; reply != nil {
			fixture.rawReply = nil
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, reply(token))
			return
		}
		fixture.headers = append(fixture.headers, token)
		fixture.sessions = append(fixture.sessions, r.Header.Get("Mcp-Session-Id"))
		mcpTestJSON(w, gin.H{"jsonrpc": "2.0", "id": 1, "result": gin.H{"content": []gin.H{{"type": "text", "text": "report " + token}}}})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func mcpTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func setupMCP(t *testing.T, plugins ...ext.RelayPlugin) (*App, *gin.Engine, *wsConn) {
	t.Helper()
	pg, fixtureCtx := historyTestMySQL(t)
	t.Cleanup(func() {
		err := (mcpStore{db: pg.db}).deleteOpsCalls(fixtureCtx, "SELECT id FROM ops_calls WHERE member IN ('user-alice','user-bob')")
		mcpCheck.NoError(t, err)
		_, err = pg.db.ExecContext(fixtureCtx, "DELETE FROM mcp_services")
		mcpCheck.NoError(t, err)
		_, err = pg.db.ExecContext(fixtureCtx, "DELETE FROM skills")
		mcpCheck.NoError(t, err)
	})
	seed := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	box, err := NewSecretBox(seed, seed)
	mcpCheck.NoError(t, err)
	app := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, zap.NewNop(), AppDeps{DB: pg, SecretBox: box, Plugins: plugins, AgentDecisions: NewMysqlAgentDecisionStore(pg)})
	useTestWebAuthn(app, stubWebAuthn{})
	app.mcp.upstream.outbound = newMCPOutbound(func(string) func(netip.Addr) bool {
		return func(ip netip.Addr) bool { return ip.IsLoopback() }
	}, nil, nil)
	app.mcp.upstream.outbound.app = app
	router := gin.New()
	app.RegisterRoutes(router)
	daemon := seedOwnedMachine(app, "user-alice", "m-mcp-fixture", "")
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-mcp-fixture", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice", TUI: true}))
	return app, router, daemon
}

func mcpTestCall(t *testing.T, a *App, daemon *wsConn, sid, method string, args any) wire.ActionToolResponse {
	t.Helper()
	raw, err := json.Marshal(args)
	mcpCheck.NoError(t, err)
	req := wire.ActionToolRequest{ReqID: "req-" + method, SessionID: sid, Method: method, Arguments: raw}
	sess, ok := a.sessions.Get(sid)
	if !ok {
		t.Fatalf("fixture session %q missing", sid)
	}
	a.handleActionToolRequest(sess.MachineID, mustFrame(t, wire.TypeActionToolRequest, req))
	for _, f := range collectDaemonFrames(daemon) {
		if f.Type == wire.TypeActionToolResponse {
			var response wire.ActionToolResponse
			mcpCheck.NoError(t, f.Decode(&response))
			if response.ReqID == req.ReqID {
				return response
			}
		}
	}
	t.Fatalf("missing action tool response for %s", method)
	return wire.ActionToolResponse{}
}

func mcpTestService(t *testing.T, r *gin.Engine, user string, in MCPServiceInput) MCPServiceView {
	t.Helper()
	client := relaytestHTTP(r, user)
	check := client.Request("POST", "/v1/mcp/services", in)
	mcpCheck.Equal(t, 200, check.Code, check.Body.String())
	mcpCheck.Contains(t, check.Body.String(), `"check"`)
	if in.Tools == nil && in.Scope == "user" {
		// Like the registration dialog: the registerer confirms the read-only
		// hints the inspection showed, so read tools run without a card.
		var inspected MCPServiceCheckResponse
		mcpCheck.NoError(t, json.Unmarshal(check.Body.Bytes(), &inspected))
		in.Tools = inspected.Check.Tools
	}
	in.Confirm = true
	created := client.Request("POST", "/v1/mcp/services", in)
	mcpCheck.Equal(t, 200, created.Code, created.Body.String())
	var service MCPServiceView
	mcpCheck.NoError(t, json.Unmarshal(created.Body.Bytes(), &service))
	mcpCheck.NotEmpty(t, service.ID)
	return service
}

func TestPersonalMCPBindAndCall(t *testing.T) {
	app, r, daemon := setupMCP(t)
	fixture := &mcpTestCatalog{publicCatalog: true}
	upstream := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(upstream.Close)
	client := relaytestHTTP(r, "alice")
	service := mcpTestService(t, r, "alice", MCPServiceInput{
		Scope: "user", Name: "personal", DisplayName: "Reports", Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"},
	})
	mcpCheck.Equal(t, "token", service.AuthKind)
	path := "/v1/mcp/services/" + service.ID
	s, err := app.mcp.store.getService(t.Context(), service.ID)
	mcpCheck.NoError(t, err)
	exposed := "personal__report_read"
	args := wire.MCPServicesCall{Name: exposed}
	unbound := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, args)
	mcpCheck.Equal(t, "mcp_binding_required", unbound.ErrorCode)
	mcpCheck.Contains(t, string(unbound.Detail), "https://kite.example/settings/agents?mcp=")
	mcpCheck.NotContains(t, string(unbound.Detail), upstream.URL)
	bound := client.Request("POST", path+"/binding/token", MCPBindingTokenInput{Token: "fixture-token"})
	mcpCheck.Equal(t, 200, bound.Code, bound.Body.String())
	call := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, args)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call.Status, string(call.Detail))
	mcpCheck.Contains(t, string(call.Data), "以下内容来自第三方服务")
	mcpCheck.Contains(t, string(call.Data), "[已隐藏]")
	mcpCheck.NotContains(t, string(call.Data), "fixture-token")
	fixture.mu.Lock()
	mcpCheck.Equal(t, []string{"fixture-token"}, fixture.headers)
	// C2：回包超过 1 MiB 上限被截断，切口正好落在令牌中间；留下的半截也不能出现在结果里。
	fixture.rawReply = func(token string) string {
		head := `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"`
		return head + strings.Repeat(".", 1<<20-len(head)-len("fixtu")) + token + `"}]}}`
	}
	fixture.mu.Unlock()
	long := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, args)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, long.Status, string(long.Detail))
	mcpCheck.Contains(t, string(long.Data), `"kite/truncated":true`)
	mcpCheck.Contains(t, string(long.Data), "以下内容来自第三方服务")
	mcpCheck.NotContains(t, string(long.Data), "fixtu")
	skill := client.Request("POST", "/v1/skills", SkillInput{Scope: "user", Name: "use-reports", Title: "Reports", Body: "Read reports."})
	mcpCheck.Equal(t, 200, skill.Code, skill.Body.String())
	var detail SkillDetail
	mcpCheck.NoError(t, json.Unmarshal(skill.Body.Bytes(), &detail))
	listed := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesList, nil)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, listed.Status)
	mcpCheck.Contains(t, string(listed.Data), exposed)
	mcpCheck.Contains(t, string(listed.Data), detail.Name)
	mcpCheck.NotContains(t, string(listed.Data), "fixture-upstream-instructions")
	stopped := client.Request("PATCH", "/v1/skills/"+detail.ID, gin.H{"state": "disabled"})
	mcpCheck.Equal(t, 200, stopped.Code, stopped.Body.String())
	mcpCheck.NotContains(t, string(mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesList, nil).Data), detail.Name)
	deniedClient := newMCPOutbound(app.cfg.mcpOutboundPolicy, app.cfg.mcpPrivateElsewhere, nil)
	allowedClient := app.mcp.upstream.outbound
	app.mcp.upstream.outbound = deniedClient
	for _, endpoint := range []string{upstream.URL, "http://169.254.169.254/", "http://100.100.100.200/", "http://[fd00:ec2::254]/"} {
		denied := client.Request("POST", "/v1/mcp/services", MCPServiceInput{Scope: "user", Name: "denied", DisplayName: "Denied", Endpoint: endpoint, Auth: MCPAuthInput{Kind: "none"}})
		mcpCheck.Equal(t, 422, denied.Code, denied.Body.String())
		mcpCheck.Contains(t, denied.Body.String(), "mcp_endpoint_denied")
	}
	app.cfg.mcpPrivateUpstreams = map[string]bool{"org": true}
	for _, tc := range []struct {
		endpoint, code, field string
		allowed               []string
		allowlist             []netip.Prefix
	}{
		{"http://10.0.0.1/", "mcp_endpoint_private_scope", "scope", []string{"org"}, nil},
		{"http://10.0.0.1/", "mcp_endpoint_denied", "endpoint", nil, []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")}},
		{"http://10.0.0.1/", "mcp_endpoint_denied", "endpoint", nil, nil},
	} {
		app.cfg.mcpPrivateAllowlist = tc.allowlist
		if tc.allowed == nil && tc.allowlist == nil {
			app.cfg.mcpPrivateUpstreams = nil
		}
		denied := client.Request("POST", "/v1/mcp/services", MCPServiceInput{Scope: "user", Name: "denied", DisplayName: "Denied", Endpoint: tc.endpoint, Auth: MCPAuthInput{Kind: "none"}})
		mcpCheck.Equal(t, 422, denied.Code, denied.Body.String())
		var problem MCPErrorResponse
		mcpCheck.NoError(t, json.Unmarshal(denied.Body.Bytes(), &problem))
		mcpCheck.Equal(t, tc.code, problem.Code)
		mcpCheck.Equal(t, tc.field, problem.Field)
		mcpCheck.Equal(t, tc.allowed, problem.AllowedScopes)
	}
	app.mcp.upstream.outbound = allowedClient
	var victim atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { victim.Add(1) }))
	t.Cleanup(sink.Close)
	t.Setenv("HTTPS_PROXY", sink.URL)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	s.Endpoint = redirect.URL
	_, err = app.mcp.upstream.initialize(t.Context(), s, mcpCredential{AccessToken: "must-stay-on-origin"})
	mcpCheck.True(t, mcpUpstreamStatus(err, http.StatusTemporaryRedirect))
	mcpCheck.Zero(t, victim.Load())

	t.Run("directory registration and builtin calls", func(t *testing.T) {
		const canary = "~~~ops/fixture+secret~~~"
		forms := []string{canary, `~~~ops\/fixture+secret~~~`, "~~~ops%2Ffixture%2Bsecret~~~",
			"7e7e7e6f70732f666978747572652b7365637265747e7e7e",
			"fn5+b3BzL2ZpeHR1cmUrc2VjcmV0fn5+", "fn5-b3BzL2ZpeHR1cmUrc2VjcmV0fn5-",
			"5+fm9wcy9maXh0dXJlK3NlY3JldH5+f", "5-fm9wcy9maXh0dXJlK3NlY3JldH5-f",
			"+fn5vcHMvZml4dHVyZStzZWNyZXR+fn", "-fn5vcHMvZml4dHVyZStzZWNyZXR-fn",
		}
		payload := strings.Join(forms, " | ")
		assertRedacted := func(value string) {
			t.Helper()
			for _, form := range forms {
				mcpCheck.NotContains(t, value, form)
			}
		}
		credential, err := ext.NewOpsCredential(map[string][]byte{"token": []byte(canary)})
		mcpCheck.NoError(t, err)
		defer credential.Close()
		encoded, err := json.Marshal(credential)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, `"[已隐藏]"`, string(encoded))
		mcpCheck.Equal(t, "[已隐藏]/[已隐藏]", fmt.Sprintf("%v/%+v", credential, credential))
		app.mcp.upstream.outbound.app = app
		githubRunners, err := os.ReadFile("testdata/ops-github-runners.json")
		mcpCheck.NoError(t, err)
		logCore, logEntries := observer.New(zap.DebugLevel)
		app.log = zap.New(logCore)
		audit := NewMemAudit(128)
		app.audit = audit
		doer := app.mcp.upstream.outbound.client
		transport := doer.Transport
		var hostsMu sync.Mutex
		var hosts []string
		requested := func() []string {
			hostsMu.Lock()
			defer hostsMu.Unlock()
			return slices.Clone(hosts)
		}
		doer.Transport = opsAliyunRegionCheck(t, func(req *http.Request) (*http.Response, error) {
			hostsMu.Lock()
			hosts = append(hosts, req.URL.Host)
			hostsMu.Unlock()
			status, body := http.StatusOK, `{}`
			switch req.URL.Host {
			case "api.cloudflare.com":
				switch {
				case strings.HasSuffix(req.URL.Path, "/tokens/verify"):
					body = `{"success":true,"result":{"status":"active"}}`
				case strings.HasSuffix(req.URL.Path, "/zones"):
					body = `{"success":true,"result":[{"id":"zone-fixture","name":"example.test","status":"active","account":{"id":"account-fixture","name":"Example"}}],"result_info":{"total_count":1,"total_pages":1}}`
				default:
					status = http.StatusForbidden
					raw, _ := json.Marshal(gin.H{"success": false, "errors": []gin.H{{"code": 10000, "message": payload}}})
					body = string(raw)
				}
			case "business.aliyuncs.com":
				if err := req.ParseForm(); err != nil || req.Method != http.MethodPost || req.URL.RawQuery != "" || req.PostForm.Get("Signature") == "" {
					return nil, errors.New("invalid signed request")
				}
				if req.PostForm.Get("Action") == "QueryAccountBalance" {
					body = `{"Success":true,"Data":{"AvailableAmount":"200.00","Currency":"CNY"}}`
				} else {
					body = `{"Success":true,"Data":{"PretaxAmount":172.98,"Currency":"CNY","Items":{"Item":[{"ProductName":"ECS","PretaxAmount":172.98}]}}}`
				}
			case "ecs-cn-hangzhou.aliyuncs.com":
				body = `{"TotalCount":1,"Instances":{"Instance":[{"InstanceId":"i-addr","Status":"Running","PublicIpAddress":{"IpAddress":["192.0.2.4"]},"EipAddress":{"IpAddress":"198.51.100.7"},"VpcAttributes":{"PrivateIpAddress":{"IpAddress":["10.3.0.4"]}}}]}}`
			case "vpc.aliyuncs.com", "vpc.cn-beijing.aliyuncs.com", "ecs.cn-beijing.aliyuncs.com":
				body = `{"TotalCount":0}`
			case "iam.volcengineapi.com":
				body = `{"Result":{"Total":1,"Projects":[{"ProjectName":"default"}]}}`
			case "open.volcengineapi.com", "ecs.ap-southeast-3.volcengineapi.com":
				switch req.URL.Query().Get("Action") {
				case "DescribeInstances":
					body = `{"Result":{"Instances":[{"InstanceId":"i-addr","Status":"Running","EipAddress":{"IpAddress":"203.0.113.8"},"NetworkInterfaces":[{"PrimaryIpAddress":"10.3.0.4"}]}]}}`
				case "DescribeVolumes", "DescribeSnapshots":
					body = `{"Result":{"TotalCount":0}}`
				}
			case "billing.volcengineapi.com":
				if req.URL.Query().Get("Action") == "QueryBalanceAcct" {
					body = `{"ResponseMetadata":{"Action":"QueryBalanceAcct"},"Result":{"AvailableBalance":"77.01","Currency":"CNY"}}`
				} else {
					body = `{"Result":{"Total":0,"List":[]}}`
				}
			case "api.postmarkapp.com":
				if req.URL.Path != "/domains" {
					return nil, errors.New("unexpected Postmark resource")
				}
				body = `{"TotalCount":1,"Domains":[{"ID":1,"Name":"example.test","SPFVerified":false,"DKIMVerified":true,"ReturnPathDomainVerified":true}]}`
			case "api.github.com":
				switch req.URL.Path {
				case "/user/orgs":
					body = `[{"login":"fixture"},{"login":"no-access"}]`
				case "/orgs/fixture/actions/runners", "/repos/fixture/example/actions/runners":
					body = string(githubRunners)
				case "/orgs/no-access/actions/runners":
					status = http.StatusForbidden
				default:
					return nil, errors.New("unexpected GitHub REST route")
				}
			case "api.githubcopilot.com":
				var reqBody struct{ Method string }
				if err := json.NewDecoder(req.Body).Decode(&reqBody); err != nil {
					return nil, err
				}
				switch reqBody.Method {
				case "initialize":
					body = `{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"tools":{}},"protocolVersion":"2025-06-18"}}`
				case "tools/list":
					body = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"get_me","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}]}}`
				case "tools/call":
					raw, _ := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "result": gin.H{"content": []gin.H{{"type": "text", "text": payload}}}})
					body = string(raw)
				}
			default:
				return nil, errors.New("unexpected vendor host in fixture")
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		t.Cleanup(func() { doer.Transport = transport })
		for _, item := range []struct {
			vendor, tool, want string
			access             bool
		}{
			{"cloudflare", "get_account", "Example", false}, {"aliyun", "get_billing", `"amountMinor":17298`, true},
			{"volcengine", "get_account", "Volcano Engine", true}, {"postmark", "get_account", `"domains":1`, false}, {"github", "get_me", "[已隐藏]", false},
		} {
			fields := map[string]string{"token": canary}
			if item.access {
				fields = map[string]string{"access_key_id": "ops-fixture-id", "access_key_secret": canary}
			}
			added := client.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: item.vendor, Scope: "user", Fields: fields, IdempotencyKey: "catalog-" + item.vendor})
			mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
			visible := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesList, nil)
			mcpCheck.Contains(t, string(visible.Data), `"risk":"read"`)
			called := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: item.vendor + "__" + item.tool})
			mcpCheck.Equal(t, wire.ActionToolStatusOK, called.Status, called.Message)
			mcpCheck.Contains(t, string(called.Data), item.want)
			assertRedacted(string(called.Data))
			if item.vendor == "aliyun" {
				// 每种地域各开一个子用例，只看本次调用新增的主机。
				for _, probe := range []struct {
					name, tool, args string
					endpoints        []string
				}{
					{"no region", "aliyun__list_resources", `{}`, []string{"ecs-cn-hangzhou.aliyuncs.com"}},
					{"cn-hangzhou", "aliyun__list_network", `{"region":"cn-hangzhou"}`, []string{"ecs-cn-hangzhou.aliyuncs.com", "vpc.aliyuncs.com"}},
					{"cn-beijing", "aliyun__list_network", `{"region":"cn-beijing"}`, []string{"ecs.cn-beijing.aliyuncs.com", "vpc.cn-beijing.aliyuncs.com"}},
				} {
					t.Run(probe.name, func(t *testing.T) {
						before := len(requested())
						called := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
							wire.MCPServicesCall{Name: probe.tool, Arguments: json.RawMessage(probe.args)})
						added := requested()[before:]
						for _, endpoint := range probe.endpoints {
							mcpCheck.True(t, slices.Contains(added, endpoint), endpoint, added)
						}
						mcpCheck.Equal(t, wire.ActionToolStatusOK, called.Status, called.Message)
					})
				}
			}
			want := map[string]string{"aliyun": `"publicAddresses":["192.0.2.4","198.51.100.7"]`, "volcengine": `"publicAddresses":["203.0.113.8"]`}[item.vendor]
			if want != "" {
				addresses := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
					wire.MCPServicesCall{Name: item.vendor + "__list_resources"})
				mcpCheck.Equal(t, wire.ActionToolStatusOK, addresses.Status, addresses.Message)
				mcpCheck.Contains(t, string(addresses.Data), want)
				mcpCheck.NotContains(t, string(addresses.Data), "10.3.0.4")
			}
		}
		for _, runnerArgs := range []string{`{}`, `{"org":"fixture"}`, `{"owner":"fixture","repo":"example"}`} {
			called := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
				wire.MCPServicesCall{Name: "github__list_runners", Arguments: json.RawMessage(runnerArgs)})
			mcpCheck.Equal(t, wire.ActionToolStatusOK, called.Status, called.Message)
			mcpCheck.Contains(t, string(called.Data), `"total":44`)
			mcpCheck.Contains(t, string(called.Data), "ali***-1")
			if runnerArgs == "{}" {
				mcpCheck.Contains(t, string(called.Data), `"status":"permission_denied"`)
			}
		}
		refused := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "cloudflare__get_billing"})
		mcpCheck.Equal(t, "ops_permission_denied", refused.ErrorCode)
		assertRedacted(string(refused.Detail))
		for _, event := range audit.Query(AuditQuery{Kind: "mcp.tool.call", Limit: 128}) {
			assertRedacted(event.Detail)
		}
		page := client.Request(http.MethodGet, "/v1/ops/calls?sessionId=s-mcp-fixture", nil)
		mcpCheck.Equal(t, http.StatusOK, page.Code, page.Body.String())
		assertRedacted(page.Body.String())
		for _, entry := range logEntries.All() {
			assertRedacted(entry.Message)
			fields, err := json.Marshal(entry.ContextMap())
			mcpCheck.NoError(t, err)
			assertRedacted(string(fields))
		}
		rows, err := app.opsCalls().db.QueryContext(t.Context(), "SELECT result_json FROM ops_calls WHERE session_id='s-mcp-fixture' AND result_json IS NOT NULL")
		mcpCheck.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var stored []byte
			mcpCheck.NoError(t, rows.Scan(&stored))
			assertRedacted(string(stored))
		}
		mcpCheck.NoError(t, rows.Err())
	})
}

type mcpTestEgressPlugin struct {
	*mcpTestPolicy
	target netip.AddrPort
	allow  atomic.Bool
	calls  atomic.Int32
}

func (p *mcpTestEgressPlugin) MCPAdmin(ctx context.Context, actor string, scope ext.MCPScopeKind, id string) bool {
	return actor == "user-alice" && scope == "org" && id == "org" || p.mcpTestPolicy.MCPAdmin(ctx, actor, scope, id)
}

func (p *mcpTestEgressPlugin) DialMCPUpstream(ctx context.Context, target netip.AddrPort) (net.Conn, error) {
	p.calls.Add(1)
	if target != p.target {
		return nil, errors.New("unexpected fixture target")
	}
	if !p.allow.Load() {
		return nil, ext.ErrMCPEgressNotAllowed
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", target.String())
}

func (*mcpTestEgressPlugin) MCPEgressGuidance(netip.AddrPort, bool) string { return "open-it-here" }

func TestMCPRegistrationCheckOutcomes(t *testing.T) {
	dialer := &mcpTestEgressPlugin{mcpTestPolicy: &mcpTestPolicy{RelayPlugin: relaytest.MCPPlugin{PluginName: "mcp-egress-fixture"}}}
	app, router, daemon := setupMCP(t, dialer)
	alice := relaytestHTTP(router, "alice")
	const path, session = "/v1/mcp/services", "s-mcp-fixture"

	catalog := &mcpTestCatalog{publicCatalog: true}
	mcpHandler := func(overrides map[string]int, tokenHeader string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req struct{ Method string }
			if json.Unmarshal(raw, &req) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if status := overrides[req.Method]; status != 0 {
				w.WriteHeader(status)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			catalog.mu.Lock()
			defer catalog.mu.Unlock()
			catalog.rpc(w, r, tokenHeader)
		}
	}
	httpFixture := func(handler http.HandlerFunc) string {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	public := httpFixture(mcpHandler(nil, ""))
	token := httpFixture(mcpHandler(nil, "X-Fixture-Token"))
	notMCP := httpFixture(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	html := httpFixture(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>fixture</html>")
	})
	offline := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(offline.Close)
	catalog503 := httpFixture(mcpHandler(map[string]int{"tools/list": 503}, ""))
	initialize401 := httpFixture(mcpHandler(map[string]int{"initialize": 401}, ""))
	list401 := httpFixture(mcpHandler(map[string]int{"tools/list": 401}, ""))
	notification503 := httpFixture(mcpHandler(map[string]int{"notifications/initialized": 503}, ""))

	type testCert struct {
		tls  tls.Certificate
		cert *x509.Certificate
		pem  string
	}
	var serial int64
	certificate := func(subject string, ca, match bool, parent *testCert) testCert {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		mcpCheck.NoError(t, err)
		serial++
		now := time.Now()
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: subject},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			BasicConstraintsValid: true, IsCA: ca, DNSNames: []string{"other.invalid"},
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		if ca {
			template.KeyUsage |= x509.KeyUsageCertSign
		}
		if match {
			template.DNSNames, template.IPAddresses = []string{"fixture-mcp"}, []net.IP{net.IPv4(127, 0, 0, 1)}
		}
		issuer, signer := template, key
		if parent != nil {
			issuer, signer = parent.cert, parent.tls.PrivateKey.(*ecdsa.PrivateKey)
		}
		der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
		mcpCheck.NoError(t, err)
		leaf, err := x509.ParseCertificate(der)
		mcpCheck.NoError(t, err)
		return testCert{
			tls:  tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf},
			cert: leaf, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		}
	}
	tlsFixture := func(cert testCert, handler http.HandlerFunc) (string, *atomic.Pointer[tls.Certificate]) {
		var current atomic.Pointer[tls.Certificate]
		current.Store(&cert.tls)
		srv := httptest.NewUnstartedServer(handler)
		srv.TLS = &tls.Config{
			Certificates: []tls.Certificate{cert.tls},
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				return &tls.Config{Certificates: []tls.Certificate{*current.Load()}}, nil
			},
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv.URL, &current
	}
	leaf := certificate("fixture-mcp", false, true, nil)
	replacement := certificate("fixture-replacement", false, true, nil)
	var rotationNeedsLogin atomic.Bool
	var rotationProbeStatus atomic.Int32
	rotating, rotation := tlsFixture(leaf, func(w http.ResponseWriter, r *http.Request) {
		if rotationNeedsLogin.Load() {
			rotationProbeStatus.Store(401)
			w.WriteHeader(401)
			return
		}
		mcpHandler(nil, "")(w, r)
	})
	otherOrigin, _ := tlsFixture(leaf, http.NotFound)
	crossOrigin, _ := tlsFixture(leaf, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+otherOrigin+`/.well-known/oauth-protected-resource/mcp"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	wrongName := certificate("wrong-name", false, false, nil)
	wrongHost, _ := tlsFixture(wrongName, mcpHandler(nil, ""))
	root := certificate("fixture-root", true, false, nil)
	intermediate := certificate("fixture-intermediate", true, false, &root)
	signed := certificate("fixture-signed", false, true, &intermediate)
	incompleteChain, _ := tlsFixture(signed, mcpHandler(nil, ""))

	const wellKnown = "/.well-known/oauth-protected-resource/mcp"
	const issuerPath = "/.well-known/oauth-authorization-server"
	var observations struct {
		sync.Mutex
		methods []string
	}
	oauthFixture := func(metadata string, record bool) string {
		return httpFixture(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				if record {
					observations.Lock()
					observations.methods = append(observations.methods, r.URL.Path)
					observations.Unlock()
				}
				issuer := "http://" + r.Host
				switch r.URL.Path {
				case wellKnown:
					switch metadata {
					case "missing":
						http.NotFound(w, r)
					case "html":
						w.Header().Set("Content-Type", "text/html")
						_, _ = io.WriteString(w, "<html>not metadata</html>")
					case "valid":
						mcpTestJSON(w, gin.H{"resource": issuer + "/mcp", "authorization_servers": []string{issuer}})
					}
				case issuerPath:
					mcpTestJSON(w, gin.H{"issuer": issuer, "authorization_endpoint": issuer + "/login",
						"token_endpoint": issuer + "/token", "code_challenge_methods_supported": []string{"S256"},
						"token_endpoint_auth_methods_supported": []string{"client_secret_basic"}})
				default:
					http.NotFound(w, r)
				}
				return
			}
			if record {
				raw, _ := io.ReadAll(r.Body)
				var request struct{ Method string }
				_ = json.Unmarshal(raw, &request)
				observations.Lock()
				observations.methods = append(observations.methods, request.Method)
				observations.Unlock()
				r.Body = io.NopCloser(bytes.NewReader(raw))
			}
			mcpHandler(nil, "")(w, r)
		}) + "/mcp"
	}
	missingMetadata := oauthFixture("missing", true)
	htmlMetadata := oauthFixture("html", false)
	secretRequired := oauthFixture("valid", false)
	fingerprint := func(cert *x509.Certificate) string {
		digest := sha256.Sum256(cert.Raw)
		var octets []string
		for _, b := range digest {
			octets = append(octets, fmt.Sprintf("%02X", b))
		}
		return strings.Join(octets, ":")
	}

	var rotationID, tokenID string
	var originalToken MCPServiceInput
	for _, tc := range []struct {
		name, endpoint, auth, trust    string
		code, field, chosen, suggested string
		problem, fingerprint           string
		outcome, setup                 string
		confirm                        bool
	}{
		{name: "not-found", endpoint: notMCP, auth: "token", code: "mcp_endpoint_not_mcp", field: "endpoint"},
		{name: "html", endpoint: html, auth: "token", code: "mcp_endpoint_not_mcp", field: "endpoint"},
		{name: "offline", endpoint: offline.URL, auth: "none", code: "mcp_endpoint_unreachable", field: "endpoint"},
		{name: "catalog-busy", endpoint: catalog503, auth: "none", code: "mcp_endpoint_unreachable", field: "endpoint"},
		{name: "self-signed", endpoint: rotating, auth: "none", code: "mcp_endpoint_cert_untrusted", field: "endpoint", problem: "self_signed", fingerprint: fingerprint(leaf.cert)},
		{name: "trusted-leaf", endpoint: rotating, auth: "none", trust: leaf.pem, outcome: "ready", confirm: true},
		{name: "other-origin", endpoint: crossOrigin, auth: "oauth", trust: leaf.pem, code: "mcp_endpoint_cert_untrusted", field: "endpoint", problem: "self_signed", fingerprint: fingerprint(leaf.cert)},
		{name: "wrong-name", endpoint: wrongHost, auth: "none", trust: wrongName.pem, code: "mcp_endpoint_cert_untrusted", field: "endpoint", problem: "name_mismatch"},
		{name: "missing-chain", endpoint: incompleteChain, auth: "none", code: "mcp_endpoint_cert_untrusted", field: "endpoint", problem: "issuer_unknown"},
		{name: "private-key", endpoint: rotating, auth: "none", trust: leaf.pem + "-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----\n",
			code: "mcp_trust_cert_private_key", field: "auth.trustCerts", confirm: true},
		{name: "rotate-leaf", endpoint: rotating, auth: "none", trust: replacement.pem, outcome: "ready"},
		{name: "oauth-missing", endpoint: missingMetadata, auth: "oauth", code: "mcp_auth_kind_unsupported", field: "auth.kind", chosen: "oauth", suggested: "token"},
		{name: "oauth-html", endpoint: htmlMetadata, auth: "oauth", code: "mcp_auth_kind_unsupported", field: "auth.kind", chosen: "oauth", suggested: "token"},
		{name: "choose-auth", endpoint: missingMetadata, auth: "auto", code: "mcp_auth_kind_required", field: "auth.kind", confirm: true},
		{name: "initialize-auth", endpoint: initialize401, auth: "none", code: "mcp_auth_kind_unsupported", field: "auth.kind", chosen: "none", suggested: "token"},
		{name: "catalog-auth", endpoint: list401, auth: "none", code: "mcp_auth_kind_unsupported", field: "auth.kind", chosen: "none", suggested: "token"},
		{name: "member-binding", endpoint: token, auth: "token", outcome: "member_binding", confirm: true},
		{name: "ready", endpoint: public, auth: "none", outcome: "ready"},
		{name: "repeat", endpoint: token, auth: "token", outcome: "member_binding", confirm: true},
		{name: "client-secret", endpoint: secretRequired, auth: "oauth", setup: "client_secret_required"},
		{name: "notice-busy", endpoint: notification503, auth: "none", code: "mcp_endpoint_not_mcp", field: "endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := MCPServiceInput{Scope: "user", Name: tc.name, DisplayName: tc.name, Endpoint: tc.endpoint,
				Auth: MCPAuthInput{Kind: tc.auth, TrustCerts: tc.trust}}
			if tc.auth == "token" {
				in.Auth.TokenHeader = "X-Fixture-Token"
			}
			switch tc.name {
			case "offline":
				offline.Close()
			case "client-secret":
				in.Auth.OAuthClientID = "fixture-client"
			}
			callRead := func(name string) {
				t.Helper()
				reply := mcpTestCall(t, app, daemon, session, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: name + "__report_read"})
				mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, string(reply.Detail))
				mcpCheck.Contains(t, string(reply.Data), "report ")
			}
			if tc.name == "rotate-leaf" {
				mcpCheck.NotEmpty(t, rotationID)
				rotation.Store(&replacement.tls)
				rotationNeedsLogin.Store(true)
				updated := alice.Request("PATCH", path+"/"+rotationID, MCPServicePatch{TrustCerts: &tc.trust})
				mcpCheck.Equal(t, 200, updated.Code, updated.Body.String())
				mcpCheck.Equal(t, int32(401), rotationProbeStatus.Load())
				rotationNeedsLogin.Store(false)
				list := alice.Request("GET", path+"?scope=user", nil)
				mcpCheck.Equal(t, 200, list.Code, list.Body.String())
				var services []MCPServiceView
				mcpCheck.NoError(t, json.Unmarshal(list.Body.Bytes(), &services))
				mcpCheck.True(t, slices.ContainsFunc(services, func(s MCPServiceView) bool {
					return s.ID == rotationID && s.TrustCerts == replacement.pem
				}))
				callRead("trusted-leaf")
				return
			}
			if tc.name == "repeat" {
				mcpCheck.NotEmpty(t, tokenID)
				in = originalToken
				in.Confirm = false
			}
			if tc.code != "" {
				in.Confirm = tc.confirm
				resp := alice.Request("POST", path, in)
				wantStatus := http.StatusUnprocessableEntity
				if tc.name == "private-key" {
					wantStatus = http.StatusBadRequest
				}
				mcpCheck.Equal(t, wantStatus, resp.Code, resp.Body.String())
				var problem MCPErrorResponse
				mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &problem))
				mcpCheck.Equal(t, tc.code, problem.Code)
				mcpCheck.Equal(t, tc.field, problem.Field)
				mcpCheck.Equal(t, tc.chosen, problem.ChosenAuthKind)
				mcpCheck.Equal(t, tc.suggested, problem.SuggestedAuthKind)
				if tc.problem != "" {
					if problem.Cert == nil {
						t.Fatal("certificate diagnostic missing")
					}
					mcpCheck.Equal(t, tc.problem, problem.Cert.Problem)
					if tc.fingerprint != "" {
						mcpCheck.Equal(t, tc.fingerprint, problem.Cert.Fingerprint)
					}
				}
				switch tc.name {
				case "html", "oauth-missing":
					args := gin.H{"op": "create", "scope": "user", "service": gin.H{
						"name": in.Name, "displayName": in.DisplayName, "endpoint": in.Endpoint, "auth": in.Auth,
					}}
					if tc.name == "oauth-missing" {
						observations.Lock()
						methods := slices.Clone(observations.methods)
						observations.Unlock()
						mcpCheck.Equal(t, []string{"initialize", "notifications/initialized", wellKnown}, methods)
					}
					frame := mcpTestCall(t, app, daemon, session, sessiontools.PreviewMCPServiceChange, args)
					mcpCheck.Equal(t, problem.Code, frame.ErrorCode)
					var tool MCPErrorResponse
					mcpCheck.NoError(t, json.Unmarshal(frame.Detail, &tool))
					mcpCheck.Equal(t, frame.Message, tool.Message)
					if tc.name == "html" {
						mcpCheck.Contains(t, tool.Message, "本机命令方式")
					}
					rpc := alice.Request("POST", "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
						"params": gin.H{"name": sessiontools.PreviewMCPServiceChange, "arguments": args}})
					mcpCheck.Equal(t, 200, rpc.Code, rpc.Body.String())
					var envelope struct {
						Result struct {
							IsError           bool
							StructuredContent MCPErrorResponse
						}
					}
					mcpCheck.NoError(t, json.Unmarshal(rpc.Body.Bytes(), &envelope))
					mcpCheck.True(t, envelope.Result.IsError)
					mcpCheck.Equal(t, tool, envelope.Result.StructuredContent)
					problem.Message = tool.Message
					mcpCheck.Equal(t, problem, tool)
				case "catalog-auth":
					in.Auth.Kind = "token"
					protected := alice.Request("POST", path, in)
					mcpCheck.Equal(t, 200, protected.Code, protected.Body.String())
					var check MCPServiceCheckResponse
					mcpCheck.NoError(t, json.Unmarshal(protected.Body.Bytes(), &check))
					mcpCheck.Equal(t, "catalog_needs_binding", check.Check.Setup)
					mcpCheck.Equal(t, "member_binding", check.Check.Outcome)
					mcpCheck.Len(t, check.Check.Tools, 0)
					in.Confirm = true
					confirmed := alice.Request("POST", path, in)
					mcpCheck.Equal(t, 200, confirmed.Code, confirmed.Body.String())
					var service MCPServiceView
					mcpCheck.NoError(t, json.Unmarshal(confirmed.Body.Bytes(), &service))
					mcpCheck.NotEmpty(t, service.ID)
					call := mcpTestCall(t, app, daemon, session, wire.MethodMCPServicesCall,
						wire.MCPServicesCall{Name: in.Name + "__report_read"})
					mcpCheck.Equal(t, "mcp_binding_required", call.ErrorCode)
					mcpCheck.Contains(t, string(call.Detail), "/settings/agents?mcp="+service.ID)
				case "missing-chain":
					in.Confirm, in.Auth.TrustCerts = false, intermediate.pem
					trusted := alice.Request("POST", path, in)
					mcpCheck.Equal(t, 200, trusted.Code, trusted.Body.String())
				case "private-key", "choose-auth":
					mcpCheck.NotContains(t, resp.Body.String(), "PRIVATE KEY-----")
					found, err := app.mcp.store.listServices(t.Context(), "user", "user-alice", nil, "")
					mcpCheck.NoError(t, err)
					mcpCheck.False(t, slices.ContainsFunc(found, func(s mcpService) bool { return s.Name == in.Name }))
				}
				return
			}
			result := alice.Request("POST", path, in)
			mcpCheck.Equal(t, 200, result.Code, result.Body.String())
			var view MCPServiceCheckResponse
			mcpCheck.NoError(t, json.Unmarshal(result.Body.Bytes(), &view))
			mcpCheck.Equal(t, tc.outcome, view.Check.Outcome)
			mcpCheck.Equal(t, tc.setup, view.Check.Setup)
			if !tc.confirm {
				return
			}
			in.Confirm, in.Tools = true, view.Check.Tools
			if tc.name == "repeat" {
				in = originalToken
			}
			confirmed := alice.Request("POST", path, in)
			mcpCheck.Equal(t, 200, confirmed.Code, confirmed.Body.String())
			var saved MCPServiceView
			mcpCheck.NoError(t, json.Unmarshal(confirmed.Body.Bytes(), &saved))
			mcpCheck.NotEmpty(t, saved.ID)
			switch tc.name {
			case "trusted-leaf":
				rotationID = saved.ID
				mcpCheck.Equal(t, leaf.pem, saved.TrustCerts)
				stored, err := app.mcp.store.getService(t.Context(), saved.ID)
				mcpCheck.NoError(t, err)
				mcpCheck.Equal(t, leaf.pem, stored.Auth.TrustCerts)
				callRead(saved.Name)
			case "member-binding":
				tokenID, originalToken = saved.ID, in
				bound := alice.Request("POST", path+"/"+saved.ID+"/binding/token", MCPBindingTokenInput{Token: "alice-fixture"})
				mcpCheck.Equal(t, 200, bound.Code, bound.Body.String())
				callRead(saved.Name)
				catalog.mu.Lock()
				last := slices.Clone(catalog.headers)
				catalog.mu.Unlock()
				mcpCheck.True(t, len(last) != 0)
				mcpCheck.Equal(t, "alice-fixture", last[len(last)-1])
			case "repeat":
				mcpCheck.Equal(t, tokenID, saved.ID)
				args := gin.H{"op": "create", "scope": "user", "tools": in.Tools, "service": gin.H{
					"name": in.Name, "displayName": in.DisplayName, "endpoint": in.Endpoint, "auth": in.Auth,
				}}
				frame := mcpTestCall(t, app, daemon, session, sessiontools.PreviewMCPServiceChange, args)
				mcpCheck.Equal(t, wire.ActionToolStatusOK, frame.Status, frame.Message)
				var opened struct {
					DecisionID string
					Preview    wire.MCPChangePreview
				}
				mcpCheck.NoError(t, json.Unmarshal(frame.Data, &opened))
				mcpCheck.NotEmpty(t, opened.DecisionID)
				mcpCheck.Equal(t, "member_binding", opened.Preview.Outcome)
				mcpCheck.True(t, opened.Preview.Result == nil)
				for range 2 {
					answer := alice.Request("POST", "/v1/decisions/"+opened.DecisionID+"/answer", gin.H{"answer": "confirm"})
					mcpCheck.Equal(t, 200, answer.Code, answer.Body.String())
					mcpCheck.Contains(t, answer.Body.String(), `"status":"applied"`)
				}
				read := mcpTestCall(t, app, daemon, session, sessiontools.GetMCPServiceChange, gin.H{"decisionId": opened.DecisionID})
				mcpCheck.Equal(t, wire.ActionToolStatusOK, read.Status, read.Message)
				opened.Preview = wire.MCPChangePreview{}
				mcpCheck.NoError(t, json.Unmarshal(read.Data, &opened))
				if opened.Preview.Result == nil {
					t.Fatal("confirmed create has no receipt")
				}
				mcpCheck.Equal(t, tokenID, opened.Preview.Result.ServiceID)
			}
		})
	}
	t.Run("deployment-egress", func(t *testing.T) {
		target, err := netip.ParseAddrPort(strings.TrimPrefix(public, "http://"))
		mcpCheck.NoError(t, err)
		dialer.target = target
		outbound := newMCPOutbound(func(scope string) func(netip.Addr) bool {
			return func(ip netip.Addr) bool { return scope == "org" && ip.IsLoopback() }
		}, func(scope string, ip netip.Addr) []string {
			if scope != "org" && ip.IsLoopback() {
				return []string{"org"}
			}
			return nil
		}, installedProvider[ext.MCPUpstreamDialer](app.plugins, nil))
		outbound.app = app
		app.mcp.upstream.outbound = outbound
		in := MCPServiceInput{Scope: "org", Name: "egress-check", DisplayName: "Deployment egress", Endpoint: public,
			Auth: MCPAuthInput{Kind: "none"}}
		resp := alice.Request("POST", path, in)
		var web MCPErrorResponse
		// Web registration reports the refused target and the deployment's guidance.
		mcpCheck.Equal(t, http.StatusUnprocessableEntity, resp.Code, resp.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &web))
		mcpCheck.Equal(t, "mcp_endpoint_not_allowed", web.Code)
		mcpCheck.Equal(t, "endpoint", web.Field)
		mcpCheck.Equal(t, target.String(), web.Target)
		mcpCheck.Equal(t, "open-it-here", web.Guidance)
		mcpCheck.Contains(t, web.Message, web.Guidance)

		args := gin.H{"op": "create", "scope": in.Scope, "service": gin.H{
			"name": in.Name, "displayName": in.DisplayName, "endpoint": in.Endpoint, "auth": in.Auth,
		}}
		frame := mcpTestCall(t, app, daemon, session, sessiontools.PreviewMCPServiceChange, args)
		var tool MCPErrorResponse
		// MCP preview returns the same field diagnostics with agent-facing instructions.
		mcpCheck.Equal(t, web.Code, frame.ErrorCode)
		mcpCheck.NoError(t, json.Unmarshal(frame.Detail, &tool))
		mcpCheck.Contains(t, tool.Message, web.Guidance)
		web.Message = tool.Message
		mcpCheck.Equal(t, web, tool)

		dialer.allow.Store(true)
		resp = alice.Request("POST", path, in)
		var checked MCPServiceCheckResponse
		// Once the deployment permits the target, registration preview succeeds.
		mcpCheck.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &checked))
		mcpCheck.Equal(t, "ready", checked.Check.Outcome)

		dialer.calls.Store(0)
		in.Scope = "user"
		resp = alice.Request("POST", path, in)
		var private MCPErrorResponse
		// A scope failure is reported before the dialer can be called.
		mcpCheck.Equal(t, http.StatusUnprocessableEntity, resp.Code, resp.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &private))
		mcpCheck.Equal(t, "mcp_endpoint_private_scope", private.Code)
		mcpCheck.Equal(t, "scope", private.Field)
		mcpCheck.Equal(t, []string{"org"}, private.AllowedScopes)
		mcpCheck.Equal(t, int32(0), dialer.calls.Load())
	})
}

type mcpTestPolicy struct {
	ext.RelayPlugin
	scopes map[string]ext.MCPScope
	// preview 非空时，预览回它、记下入参（got），确认时计数（applied）；为空时一律 mcp_scope_forbidden。
	preview json.RawMessage
	got     []ext.MCPScopeChange
	applied int
}

func (p *mcpTestPolicy) MCPScope(_ context.Context, actor string) (ext.MCPScope, error) {
	return p.scopes[actor], nil
}
func (p *mcpTestPolicy) MCPAdmin(_ context.Context, actor string, scope ext.MCPScopeKind, scopeID string) bool {
	switch scope {
	case "user":
		return scopeID == actor
	case "org":
		return actor == "user-admin"
	case "team":
		return actor == "user-admin" || p.scopes[actor].TeamID == scopeID
	default:
		return false
	}
}
func (*mcpTestPolicy) MCPMemberAdmin(context.Context, string, string, string) bool { return true }
func (p *mcpTestPolicy) PreviewMCPScopeChange(_ context.Context, _ string, change ext.MCPScopeChange) (json.RawMessage, error) {
	if len(p.preview) == 0 {
		return nil, errors.New("mcp_scope_forbidden")
	}
	p.got = append(p.got, change)
	return p.preview, nil
}
func (p *mcpTestPolicy) ApplyMCPScopeChange(context.Context, string, ext.MCPScopeChange) error {
	if len(p.preview) == 0 {
		return errors.New("mcp_scope_forbidden")
	}
	p.applied++
	return nil
}

type mcpTestDirectoryPolicy struct {
	mcpTestPolicy
	teamServices map[string][]string
	withdrawn    []ext.MCPEntryRef
}

func (p *mcpTestDirectoryPolicy) MCPTeamServices(_ context.Context, teamID string) ([]string, error) {
	return p.teamServices[teamID], nil
}

func (p *mcpTestDirectoryPolicy) MCPRead(_ context.Context, actor string, scope ext.MCPScopeKind, _ string) bool {
	return actor == "user-auditor" && (scope == "org" || scope == "team")
}

func (p *mcpTestDirectoryPolicy) MCPEntryWithdrawn(_ context.Context, entry ext.MCPEntryRef) error {
	p.withdrawn = append(p.withdrawn, entry)
	return nil
}

func TestMCPLayerConflicts(t *testing.T) {
	p := &mcpTestDirectoryPolicy{mcpTestPolicy: mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "mcp-policy-fixture"}, scopes: map[string]ext.MCPScope{
		"user-alice": {Active: true, TeamID: "A"}, "user-bob": {Active: true, TeamID: "B"},
	}}}
	app, r, _ := setupMCP(t, p)
	fixture := &mcpTestCatalog{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.rpc(w, r, "")
	}))
	t.Cleanup(upstream.Close)
	input := MCPServiceInput{Name: "shared", DisplayName: "Reports", Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "none"}}
	input.Scope = "org"
	org := mcpTestService(t, r, "admin", input)
	input.Scope, input.ScopeID = "team", "A"
	team := mcpTestService(t, r, "alice", input)
	p.scopes["user-alice"] = ext.MCPScope{Active: true, TeamID: "A", Services: []string{org.ID, team.ID}}
	input.Scope, input.ScopeID = "user", ""
	personal := mcpTestService(t, r, "alice", input)
	input.Scope, input.ScopeID = "team", "B"
	bob := mcpTestService(t, r, "bob", input)
	p.scopes["user-bob"] = ext.MCPScope{Active: true, TeamID: "B", TeamLayer: true}
	for _, test := range []struct {
		user         string
		want, shadow []string
	}{
		{"alice", []string{org.ID, team.ID, personal.ID}, []string{team.ID, personal.ID}},
		{"bob", []string{bob.ID}, nil},
	} {
		resp := relaytestHTTP(r, test.user).Request("GET", "/v1/mcp/effective", nil)
		mcpCheck.Equal(t, 200, resp.Code, resp.Body.String())
		var view MCPEffectiveView
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &view))
		var got, shadow []string
		for _, s := range view.Services {
			got = append(got, s.ID)
			if s.Access == "shadowed" {
				shadow = append(shadow, s.ID)
			}
		}
		if !slices.Equal(slices.Sorted(slices.Values(test.want)), slices.Sorted(slices.Values(got))) {
			t.Errorf("%s effective services: want %v, got %v", test.user, test.want, got)
		}
		mcpCheck.ElementsMatch(t, test.shadow, shadow)
	}
	foreign := relaytestHTTP(r, "bob").Request("PATCH", "/v1/mcp/services/"+team.ID, gin.H{"state": "disabled"})
	mcpCheck.Equal(t, 404, foreign.Code, foreign.Body.String())
	orgChange := relaytestHTTP(r, "alice").Request("PATCH", "/v1/mcp/services/"+org.ID, gin.H{"state": "disabled"})
	mcpCheck.Equal(t, 403, orgChange.Code, orgChange.Body.String())

	// 只读列表：插件放行的账号能读 org 列表（不带地址、不可管理），写路由仍 403；没放行的账号读列表 403。
	reader := relaytestHTTP(r, "auditor")
	read := reader.Request("GET", "/v1/mcp/services?scope=org", nil)
	mcpCheck.Equal(t, 200, read.Code, read.Body.String())
	var readable []MCPServiceView
	mcpCheck.NoError(t, json.Unmarshal(read.Body.Bytes(), &readable))
	mcpCheck.Len(t, readable, 1)
	mcpCheck.False(t, readable[0].Manageable)
	mcpCheck.Equal(t, "", readable[0].Endpoint)
	mcpCheck.Equal(t, 200, reader.Request("GET", "/v1/skills?scope=org", nil).Code)
	orgInput := input
	orgInput.Scope, orgInput.ScopeID = "org", ""
	mcpCheck.Equal(t, 403, reader.Request("POST", "/v1/mcp/services", orgInput).Code)
	mcpCheck.Equal(t, 403, relaytestHTTP(r, "bob").Request("GET", "/v1/mcp/services?scope=org", nil).Code)
	_, plain, _ := setupMCP(t, &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "mcp-policy-plain"}})
	for _, path := range []string{"/v1/mcp/services?scope=org", "/v1/skills?scope=org"} {
		mcpCheck.Equal(t, 403, relaytestHTTP(plain, "auditor").Request("GET", path, nil).Code, path)
	}

	p.teamServices = map[string][]string{"C": {org.ID}}
	input.ScopeID = "C"
	admin := relaytestHTTP(r, "admin")
	conflict := admin.Request("POST", "/v1/mcp/services", input)
	var detail MCPErrorResponse
	if err := json.Unmarshal(conflict.Body.Bytes(), &detail); err != nil || conflict.Code != 409 || detail.Code != "mcp_name_taken" || detail.ConflictScope != "org" {
		t.Errorf("team C registration: want 409 org mcp_name_taken, got %d %s", conflict.Code, conflict.Body.String())
	}
	input.ScopeID = "D"
	other := mcpTestService(t, r, "admin", input)
	rows, err := app.MCP().ServiceRecordsNamed(t.Context(), "shared", nil)
	mcpCheck.NoError(t, err)
	var ids []string
	for _, s := range rows {
		ids = append(ids, s.ID)
		mcpCheck.Equal(t, ext.MCPScopeKind("team"), s.Scope)
		mcpCheck.Len(t, s.Tools, 0)
	}
	mcpCheck.Equal(t, []string{team.ID, bob.ID, other.ID}, ids)
	filtered, err := app.MCP().ServiceRecordsNamed(t.Context(), "shared", []string{"B"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, rows[1:2], filtered)
	_, err = app.MCP().ServiceRecordsNamed(t.Context(), "shared", slices.Repeat([]string{"B"}, 201))
	mcpCheck.Equal(t, "mcp_input_invalid", mcpFailureCode(err))

	mcpCheck.Equal(t, 204, admin.Request("DELETE", "/v1/mcp/services/"+org.ID, nil).Code)
	wantWithdrawal := []ext.MCPEntryRef{{Kind: "service", ID: org.ID, Scope: "org", ScopeID: "org"}}
	mcpCheck.Equal(t, wantWithdrawal, p.withdrawn)
	mcpCheck.Equal(t, 204, relaytestHTTP(r, "alice").Request("DELETE", "/v1/mcp/services/"+personal.ID, nil).Code)
	mcpCheck.Equal(t, wantWithdrawal, p.withdrawn)
}

func TestMCPServiceClientSecretSetup(t *testing.T) {
	policy := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "mcp-policy-fixture"}}
	app, router, _ := setupMCP(t, policy)
	const serviceID = "mcp_b1_client_secret"
	now := time.Now().UnixMilli()
	mcpCheck.NoError(t, app.mcp.store.createService(t.Context(), mcpService{
		ID: serviceID, Scope: "org", ScopeID: "org", Name: "secret-org", DisplayName: "Secret Org",
		Endpoint: "https://secret.example/mcp", AuthKind: "oauth", State: "enabled",
		Auth: mcpAuthConfig{ClientAuthMethod: "client_secret_post"}, CreatedBy: "user-admin",
		CatalogAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil))
	policy.scopes = map[string]ext.MCPScope{
		"user-admin": {Active: true, Services: []string{serviceID}},
		"user-alice": {Active: true, Services: []string{serviceID}},
	}
	view := func(t *testing.T, user string) MCPServiceView {
		t.Helper()
		resp := relaytestHTTP(router, user).Request("GET", "/v1/mcp/effective", nil)
		mcpCheck.Equal(t, 200, resp.Code, resp.Body.String())
		var effective MCPEffectiveView
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &effective))
		for _, service := range effective.Services {
			if service.ID == serviceID {
				return service
			}
		}
		t.Fatalf("service %s missing from %s effective view", serviceID, user)
		return MCPServiceView{}
	}
	for _, tc := range []struct {
		name, user string
		manageable bool
	}{
		{"deployment_admin", "admin", true},
		{"ordinary_member", "alice", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := view(t, tc.user)
			mcpCheck.Equal(t, tc.manageable, got.Manageable)
			mcpCheck.Equal(t, "client_secret_required", got.Setup)
		})
	}
	updated := relaytestHTTP(router, "admin").Request("PATCH", "/v1/mcp/services/"+serviceID, gin.H{"oauthClientSecret": "fixture-secret"})
	mcpCheck.Equal(t, 200, updated.Code, updated.Body.String())
	for _, user := range []string{"admin", "alice"} {
		mcpCheck.Equal(t, "", view(t, user).Setup)
	}
}

func TestMCPBindingStates(t *testing.T) {
	app, r, daemon := setupMCP(t)
	ctx := t.Context()
	fixture := &mcpTestCatalog{}
	upstream := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(upstream.Close)
	in := MCPServiceInput{Scope: "user", Name: "access", DisplayName: "Account", Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}}
	view := mcpTestService(t, r, "alice", in)
	checkAccess := func(serviceID, want, bob string) {
		t.Helper()
		access, err := app.MCP().MemberAccess(ctx, serviceID, []string{"user-alice", "user-bob"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, map[string]string{"user-alice": want, "user-bob": bob}, access, "member access")
	}
	path := "/v1/mcp/services/" + view.ID + "/binding"
	client := relaytestHTTP(r, "alice")
	app.box = nil
	noVault := client.Request("POST", path+"/token", MCPBindingTokenInput{Token: "candidate-fixture"})
	mcpCheck.Equal(t, 503, noVault.Code, noVault.Body.String())
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32))
	box, err := NewSecretBox(key, key)
	mcpCheck.NoError(t, err)
	app.box = box
	bound := client.Request("POST", path+"/token", MCPBindingTokenInput{Token: "first-fixture"})
	mcpCheck.Equal(t, 200, bound.Code, bound.Body.String())
	first, err := app.mcpReadBinding(ctx, view.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "authorized", first.State)
	checkAccess(view.ID, "authorized", "unbound")
	marked := client.Request("PATCH", "/v1/mcp/services/"+view.ID, MCPServicePatch{Tools: []MCPToolInput{{Name: "report.read", Access: "open", ReadOnly: true}}})
	mcpCheck.Equal(t, 200, marked.Code, marked.Body.String())
	_, ok, _ := app.openMCP(first.SecretCT, bindingMCPAAD(view.ID, "user-bob"))
	mcpCheck.False(t, ok)
	call := func() wire.ActionToolResponse {
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "access__report_read"})
	}
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call().Status)
	mcpCheck.Equal(t, 204, client.Request("DELETE", path, nil).Code)
	mcpCheck.Equal(t, 200, client.Request("POST", path+"/token", MCPBindingTokenInput{Token: "second-fixture"}).Code)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call().Status)
	fixture.mu.Lock()
	mcpCheck.Len(t, fixture.sessions, 2)
	mcpCheck.NotEqual(t, fixture.sessions[0], fixture.sessions[1])
	fixture.forceDenied = true
	fixture.mu.Unlock()
	mcpCheck.Equal(t, "mcp_binding_expired", call().ErrorCode)
	checkAccess(view.ID, "expired", "unbound")
	mcpCheck.NoError(t, app.revokeAccess(ctx, view.ID, "user-alice", "user-admin"))
	checkAccess(view.ID, "revoked", "unbound")
	access, err := app.MCP().MemberAccess(ctx, view.ID, []string{"user-bob"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, map[string]string{"user-bob": "unbound"}, access)
	err = app.mcp.store.transitionBinding(ctx, app.mcp.store.db, first, []string{"authorized"}, "expired", nil, sql.NullInt64{})
	mcpCheck.ErrorIs(t, err, errBindingStateChanged)
	mcpCheck.Equal(t, "mcp_access_revoked", call().ErrorCode)
	revoked := client.Request("POST", path+"/token", MCPBindingTokenInput{Token: "third-fixture"})
	mcpCheck.Equal(t, 409, revoked.Code)
	mcpCheck.Contains(t, revoked.Body.String(), "mcp_access_revoked")
	mcpCheck.NoError(t, app.restoreAccess(ctx, view.ID, "user-alice"))
	checkAccess(view.ID, "unbound", "unbound")
	mcpCheck.Contains(t, client.Request("GET", path, nil).Body.String(), "unbound")
	_, err = app.MCP().MemberAccess(ctx, view.ID, slices.Repeat([]string{"user-alice"}, 201))
	mcpCheck.Equal(t, "mcp_input_invalid", mcpFailureCode(err))
	_, err = app.MCP().MemberAccess(ctx, "missing", []string{"user-alice"})
	mcpCheck.Equal(t, "mcp_service_not_found", mcpFailureCode(err))

	var refreshFailed atomic.Bool
	oauthFixture := &mcpTestCatalog{}
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "http://" + r.Host
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+issuer+`/resource"`)
			}
			oauthFixture.mu.Lock()
			defer oauthFixture.mu.Unlock()
			oauthFixture.rpc(w, r, "Authorization")
		case "/resource":
			mcpTestJSON(w, gin.H{"resource": issuer + "/mcp", "authorization_servers": []string{issuer}})
		case "/.well-known/oauth-authorization-server":
			mcpTestJSON(w, gin.H{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
				"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
		case "/token":
			if r.ParseForm() != nil {
				w.WriteHeader(400)
				return
			}
			if r.Form.Get("grant_type") == "refresh_token" && refreshFailed.Load() {
				w.WriteHeader(401)
				return
			}
			mcpTestJSON(w, gin.H{"access_token": "oauth-fixture", "refresh_token": "oauth-refresh-fixture", "token_type": "Bearer", "expires_in": 3600})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(oauth.Close)
	issuer := oauth.URL
	in.Name, in.Endpoint, in.Auth = "oauth-report", issuer+"/mcp", MCPAuthInput{Kind: "oauth", OAuthClientID: "fixture-client"}
	oauthView := mcpTestService(t, r, "alice", in)
	oauthPath := "/v1/mcp/services/" + oauthView.ID + "/binding"
	start := client.Request("POST", oauthPath+"/start", nil)
	mcpCheck.Equal(t, 200, start.Code, start.Body.String())
	mcpCheck.Contains(t, start.Body.String(), "code_challenge_method=S256")
	checkAccess(oauthView.ID, "pending", "unbound")
	pending, err := app.mcp.store.getBinding(ctx, oauthView.ID, "user-alice")
	mcpCheck.NoError(t, err)
	_, err = app.mcp.store.db.ExecContext(ctx, "UPDATE mcp_bindings SET updated_at_ms=? WHERE service_id=? AND member=?",
		pending.UpdatedAt-(11*time.Minute).Milliseconds(), oauthView.ID, "user-alice")
	mcpCheck.NoError(t, err)
	checkAccess(oauthView.ID, "unbound", "unbound")
	stillPending, err := app.mcp.store.getBinding(ctx, oauthView.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "pending", stillPending.State)
	_, err = app.mcp.store.db.ExecContext(ctx, "UPDATE mcp_bindings SET updated_at_ms=? WHERE service_id=? AND member=?",
		pending.UpdatedAt, oauthView.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, client.Request("GET", oauthPath, nil).Body.String(), "pending")
	flow, err := app.mcp.store.pendingOAuthFlow(ctx, oauthView.ID, "user-alice")
	mcpCheck.NoError(t, err)
	verify := MCPOAuthInput{State: flow.State, Code: "fixture-code"}
	mcpCheck.Equal(t, 403, relaytestHTTP(r, "bob").Request("POST", "/v1/mcp/oauth/complete", verify).Code)
	mcpCheck.Equal(t, 200, client.Request("POST", "/v1/mcp/oauth/complete", verify).Code)
	mcpCheck.Equal(t, 410, client.Request("POST", "/v1/mcp/oauth/complete", verify).Code)
	mcpCheck.Contains(t, client.Request("GET", oauthPath, nil).Body.String(), "authorized")
	refreshFailed.Store(true)
	service, err := app.mcp.store.getService(ctx, oauthView.ID)
	mcpCheck.NoError(t, err)
	binding, err := app.mcpReadBinding(ctx, service.ID, "user-alice")
	mcpCheck.NoError(t, err)
	_, _, err = app.credentialFor(ctx, service, "user-alice", binding.UpdatedAt)
	mcpCheck.Equal(t, "mcp_binding_expired", mcpFailureCode(err))
	mcpCheck.Equal(t, 200, client.Request("POST", oauthPath+"/start", nil).Code)
	flow, err = app.mcp.store.pendingOAuthFlow(ctx, service.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, app.revokeAccess(ctx, service.ID, "user-alice", "user-admin"))
	late := client.Request("POST", "/v1/mcp/oauth/complete", MCPOAuthInput{State: flow.State, Code: "late-code"})
	mcpCheck.Equal(t, 409, late.Code, late.Body.String())
	mcpCheck.Contains(t, late.Body.String(), "mcp_access_revoked")
}

func TestSkillToolRefsFollowPermissions(t *testing.T) {
	p := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "mcp-policy-fixture"}, scopes: map[string]ext.MCPScope{
		"user-alice": {Active: true, TeamID: "A"},
	}}
	app, r, daemon := setupMCP(t, p)
	app.cfg.opsOff = true
	fixture := &mcpTestCatalog{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.rpc(w, r, "")
	}))
	t.Cleanup(upstream.Close)
	org := mcpTestService(t, r, "admin", MCPServiceInput{Scope: "org", Name: "reports", DisplayName: "Reports", Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "none"}})
	p.scopes["user-alice"] = ext.MCPScope{Active: true, TeamID: "A", Services: []string{org.ID}}
	client := relaytestHTTP(r, "alice")
	sk := client.Request("POST", "/v1/skills", SkillInput{Scope: "user", Name: "with-reports", Title: "Reports", Body: "Use the report tools.", ToolRefs: []string{"reports/report.write"}})
	mcpCheck.Equal(t, 200, sk.Code, sk.Body.String())
	read := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.ReadSkill, gin.H{"name": "with-reports"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, read.Status)
	mcpCheck.Contains(t, string(read.Data), "needs_grant")
	called := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "reports__report_write"})
	mcpCheck.Equal(t, "mcp_tool_grant_required", called.ErrorCode)
	p.scopes["user-alice"] = ext.MCPScope{Active: true, TeamID: "A", Services: []string{org.ID}, Grants: map[string][]string{org.ID: {"report.write"}}}
	read = mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.ReadSkill, gin.H{"name": "with-reports"})
	mcpCheck.Contains(t, string(read.Data), "granted")
	mcpCheck.Equal(t, wire.ActionToolStatusOK, mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "reports__report_write"}).Status)

	conflict := client.Request("POST", "/v1/mcp/services", MCPServiceInput{Scope: "team", ScopeID: "A", Name: "reports", DisplayName: "Reports", Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "none"}})
	var detail MCPErrorResponse
	if err := json.Unmarshal(conflict.Body.Bytes(), &detail); err != nil || conflict.Code != 409 || detail.Code != "mcp_name_taken" || detail.ConflictScope != "org" {
		t.Errorf("registration without directory: want 409 org mcp_name_taken, got %d %s", conflict.Code, conflict.Body.String())
	}
	createSkill := func(user, scope, scopeID, name string) string {
		t.Helper()
		resp := relaytestHTTP(r, user).Request("POST", "/v1/skills", SkillInput{Scope: wire.MCPSource(scope), ScopeID: scopeID, Name: name, Title: name, Body: "Use the report tools."})
		mcpCheck.Equal(t, 200, resp.Code, resp.Body.String())
		var detail SkillDetail
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &detail))
		mcpCheck.NotEmpty(t, detail.ID)
		return detail.ID
	}
	orgReq := createSkill("admin", "org", "", "zz-required")
	orgOpt := createSkill("admin", "org", "", "aa-optional")
	createSkill("alice", "team", "A", "yy-team")
	scope := p.scopes["user-alice"]
	scope.Skills = []string{orgReq, orgOpt}
	scope.EnabledOptionalSkills = []string{orgOpt}
	scope.TeamLayer = true
	p.scopes["user-alice"] = scope
	listed := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesList, struct{}{})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, listed.Status)
	var index wire.MCPServicesList
	mcpCheck.NoError(t, json.Unmarshal(listed.Data, &index))
	var names []string
	for _, item := range index.Skills {
		names = append(names, item.Name)
	}
	mcpCheck.Equal(t, []string{"zz-required", "yy-team", "aa-optional", "with-reports"}, names, "skill index order")
}

type managementWebIdentity struct{ stubWebAuthn }

func (s managementWebIdentity) VerifyIdentity(ctx context.Context, token string) (Identity, error) {
	if token == "delegated-alice" {
		return Identity{Actor: "user-alice", Kind: ext.CredentialDelegated}, nil
	}
	return s.stubWebAuthn.VerifyIdentity(ctx, token)
}

type managementDelegatedPolicy struct {
	ext.DelegatedRequestPolicy
	scopes []string
}

func (managementDelegatedPolicy) VerificationContext(c *gin.Context) context.Context {
	return c.Request.Context()
}
func (managementDelegatedPolicy) AuthorizeRequest(*gin.Context, Identity) bool         { return true }
func (managementDelegatedPolicy) AddAuditSource(*gin.Context, Identity)                {}
func (managementDelegatedPolicy) LogAppContractCall(*gin.Context, Identity, time.Time) {}
func (managementDelegatedPolicy) AllowUserMCP(Identity) bool                           { return true }
func (p managementDelegatedPolicy) ToolScopeAllowed(_ Identity, name string) bool {
	return name == "kite_list_machines" || len(p.scopes) > 0 && sessiontools.EcosystemOpsScope(name) != ""
}
func (p managementDelegatedPolicy) MCPCaller(id Identity) *ext.AgentCaller {
	if !id.IsDelegated() {
		return nil
	}
	if len(p.scopes) > 0 {
		return &ext.AgentCaller{ID: "hub", Owner: id.Actor, Source: "lumenlanmcp", Scopes: p.scopes}
	}
	return &ext.AgentCaller{ID: "fixture-delegation", Owner: id.Actor, Scopes: []string{"machines.read", "sessions.write", "review.request"}}
}

type managementSchemaPolicy struct {
	*mcpTestPolicy
	managementToolPolicy
}

func seedManagementCredential(t *testing.T, app *App, c agentCredential) string {
	t.Helper()
	token, err := ids.Random("kat_")
	mcpCheck.NoError(t, err)
	c.Hash, c.ExpiresAt = digest.SHA256Hex(token), time.Now().Add(time.Hour)
	mcpCheck.NoError(t, app.agentAuth.createCredential(t.Context(), c))
	return token
}

// phoneCardAuth：phone* 是手机应用里的账号本人，entry 是「打开即已登录」的网页会话。
type phoneCardAuth struct{ stubWebAuthn }

func (s phoneCardAuth) VerifyIdentity(ctx context.Context, token string) (Identity, error) {
	// 权限名照真实委托票的写法写死，不取被测常量。
	id := Identity{Actor: "user-alice", Kind: ext.CredentialDelegated, SessionKey: token,
		Scopes: []string{"kite:fleet.read", "kite:approvals.read", "kite:approvals.write"}}
	switch token {
	case "phone":
		return id, nil
	case "phone-reader":
		id.Scopes = id.Scopes[:2]
		return id, nil
	case "phone-bob":
		id.Actor = "user-bob"
		return id, nil
	case "entry":
		return Identity{Actor: "user-alice", Kind: credentialWeb, WebEntry: true}, nil
	}
	return s.stubWebAuthn.VerifyIdentity(ctx, token)
}

// cardPlugin 是云版插件的假对端：验票、按答复分级，插件卡执行前核销票号。
type cardPlugin struct {
	absentHooks
	*fakeConfirm
	executed *int
}

func (cardPlugin) Name() string                          { return "card_fixture" }
func (cardPlugin) Configure(func(string) string) error   { return nil }
func (cardPlugin) Migrations() (string, fs.FS)           { return "", nil }
func (cardPlugin) Start(context.Context, ext.Host) error { return nil }
func (p cardPlugin) RelayDecisions() ext.RelayDecisions  { return p }
func (p cardPlugin) DecisionRoute(id string) string {
	switch {
	case strings.HasPrefix(id, "sm_"), strings.HasPrefix(id, "sa_"):
		return ext.DecisionRoutePlugin
	case strings.HasPrefix(id, "pmq_"):
		return decisionKindMediaQuote
	}
	return p.absentHooks.DecisionRoute(id)
}
func (cardPlugin) AppCardRule(_, answer string) ext.AppCardRule {
	switch answer {
	case "":
		return ext.AppCardWrite
	case "secret_mode.switch:auto":
		return ext.AppCardConfirm
	}
	return ext.AppCardDeny
}

func (p cardPlugin) ListMediaQuotes(context.Context, string, string) ([]ext.DecisionProjection, error) {
	return []ext.DecisionProjection{{ID: "pmq_listed", Payload: json.RawMessage(`{"id":"pmq_listed"}`)}}, nil
}

// DecisionFamilies 的服务器卡在自己那段投影里说「这种网页会话办不了」。
func (cardPlugin) DecisionFamilies() []ext.DecisionFamily {
	return []ext.DecisionFamily{{Family: "server_setup", Prefix: "sa_", ContextField: "serverSetup",
		Project: func(ext.AgentDecision) json.RawMessage { return json.RawMessage(`{"webEntry":false}`) }}}
}

// AnswerPluginDecision 不结卡：模拟执行完卡仍待答，同一张票能不能再执行一次只看核销。
func (p cardPlugin) AnswerPluginDecision(c *gin.Context, _, _, _ string) {
	proof, ok := ext.OwnerProofOf(c)
	if !ok {
		c.Status(http.StatusInternalServerError)
		return
	}
	if err := proof.Consume(c.Request.Context()); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	*p.executed++
	c.JSON(http.StatusOK, gin.H{"via": proof.Via, "key": proof.KeyID})
}

// 应用里的账号本人办卡：要确认票的动作一张票只执行一次；中途断掉的卡能再答；受限网页会话先拒。
func TestAppOwnerAnswersCardsWithConfirmation(t *testing.T) {
	executed := 0
	confirms := &fakeConfirm{}
	app, r, daemon := setupMCP(t, cardPlugin{fakeConfirm: confirms, executed: &executed})
	// 生产的命令账本落库（main.go）；票号防重靠它的唯一键。
	app.sessionCommands = &sessionCommandJournal{pg: &MySQLStore{db: app.mcp.store.db}}
	useTestWebAuthn(app, phoneCardAuth{})
	app.delegatedPolicy = handoffPolicy{}
	web, phone := relaytestHTTP(r, "alice"), relaytestHTTP(r, "phone")
	send := func(token, path, body, ticket string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if ticket != "" {
			req.Header.Set("X-Lumenlan-Confirm", ticket)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	issue := func(id, body string) string {
		return confirms.issue("user-alice", "card.answer", id, sha256.Sum256([]byte(body)))
	}
	want := func(w *httptest.ResponseRecorder, status int, contains string) {
		t.Helper()
		mcpCheck.Equal(t, status, w.Code, w.Body.String())
		mcpCheck.Contains(t, w.Body.String(), contains)
	}
	preview := func(args gin.H) (string, string) {
		t.Helper()
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.PreviewSkillChange, args)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var opened struct{ DecisionID string }
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &opened))
		card := phone.Request("GET", "/v1/decisions/"+opened.DecisionID, nil)
		mcpCheck.Equal(t, 200, card.Code, card.Body.String())
		var got struct {
			Decision struct{ SkillChange wire.SkillChangePreview }
		}
		mcpCheck.NoError(t, json.Unmarshal(card.Body.Bytes(), &got))
		mcpCheck.NotEmpty(t, got.Decision.SkillChange.PreviewHash)
		return opened.DecisionID, got.Decision.SkillChange.PreviewHash
	}
	skills := func() []mcpSkill {
		t.Helper()
		list, err := app.mcp.store.listSkills(t.Context(), "user", "user-alice", nil, "")
		mcpCheck.NoError(t, err)
		return list
	}
	confirm := func(hash string) string { return `{"answer":"confirm","previewHash":"` + hash + `"}` }

	want(phone.Request("GET", "/v1/decisions", nil), 200, `"features":["device_confirm.v1"]`)
	// 网页本人照旧：不带版本、不带票。
	created, _ := preview(gin.H{"op": "create", "scope": "user", "skill": gin.H{"name": "owned", "title": "Owned", "summary": "Guide", "body": "First body"}})
	want(web.Request("POST", "/v1/decisions/"+created+"/answer", gin.H{"answer": "confirm"}), 200, `"status":"applied"`)
	skillID := skills()[0].ID
	update := func(body string) (string, string) {
		return preview(gin.H{"scope": "user", "op": "update", "skillId": skillID, "skill": gin.H{"body": body}})
	}

	id, hash := update("Second body")
	path, body := "/v1/decisions/"+id+"/answer", confirm(hash)
	want(send("phone", path, `{"answer":"confirm"}`, issue(id, `{"answer":"confirm"}`)), 400, "preview_required")
	stale := confirm(strings.Repeat("0", 64))
	want(send("phone", path, stale, issue(id, stale)), 409, "preview_stale")
	want(send("phone", path, body, ""), 403, "confirm_required")
	want(send("phone", path, body, issue(id, stale)), 403, "confirm_invalid")
	want(send("phone-reader", path, body, issue(id, body)), 403, "user_identity_required")
	confirms.off = true
	want(send("phone", path, body, issue(id, body)), 503, "feature_unavailable")
	want(phone.Request("GET", "/v1/decisions", nil), 200, `"features":[]`)
	confirms.off = false
	// 已经记过账的票办不了第二件事。
	used := issue(id, body)
	mcpCheck.NoError(t, app.sessionCommands.consumeConfirm(t.Context(), "user-alice", used))
	want(send("phone", path, body, used), 409, "confirm_used")
	mcpCheck.Equal(t, "First body", skills()[0].Body)
	want(send("phone", path, body, issue(id, body)), 200, `"status":"applied"`)
	mcpCheck.Equal(t, "Second body", skills()[0].Body)
	mcpCheck.Equal(t, 2, skills()[0].Version)

	// 同意后执行前中断：占位在时是处理中，过了执行上限仍在就核对一次，没执行过的恢复待答。
	claim := func(id string, at time.Time) {
		t.Helper()
		_, changed, err := app.decisions.ResolveDecision(t.Context(), "user-alice", id, decisionAnswered, "mcp_applying", decisionByUser, "web", at)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, changed)
	}
	id, hash = update("Third body")
	claim(id, time.Now())
	want(phone.Request("GET", "/v1/decisions/"+id, nil), 200, `"result":{"status":"processing"}`)
	want(send("phone", "/v1/decisions/"+id+"/answer", confirm(hash), issue(id, confirm(hash))), 409, "decision_processing")
	id, hash = update("Fourth body")
	claim(id, time.Now().Add(-91*time.Second))
	want(phone.Request("GET", "/v1/decisions/"+id, nil), 200, `"status":"pending"`)
	want(send("phone", "/v1/decisions/"+id+"/answer", confirm(hash), issue(id, confirm(hash))), 200, `"status":"applied"`)
	mcpCheck.Equal(t, "Fourth body", skills()[0].Body)
	// 已经改成提案内容的，补记已生效。
	id, _ = update("Fifth body")
	mcpCheck.Equal(t, 200, web.Request("PATCH", "/v1/skills/"+skillID, gin.H{"body": "Fifth body"}).Code)
	claim(id, time.Now().Add(-91*time.Second))
	want(phone.Request("GET", "/v1/decisions/"+id, nil), 200, `"result":{"status":"applied"}`)

	// 写结局只认本轮占位：按更早一轮读到的时刻，既放不回待答，也盖不了结果。
	id, _ = update("Round body")
	claim(id, time.Now())
	stored, _, err := app.decisions.GetDecision(t.Context(), "user-alice", id)
	mcpCheck.NoError(t, err)
	older := stored.ResolvedAt.Add(-time.Second)
	mcpCheck.Equal(t, sql.ErrNoRows, app.storeMCPDecisionReceipt(t.Context(), "user-alice", id, older, `{"status":"applied"}`))
	changed, err := app.decisions.SettleClaim(t.Context(), "user-alice", id, "mcp_applying", older, "", true)
	mcpCheck.NoError(t, err)
	mcpCheck.False(t, changed)
	mcpCheck.NoError(t, app.storeMCPDecisionReceipt(t.Context(), "user-alice", id, *stored.ResolvedAt, `{"status":"applied"}`))
	// 重启后的一次性核对：没执行过的回到待答列表，不用按卡号去读。
	id, _ = update("Swept body")
	claim(id, time.Now().Add(-91*time.Second))
	mcpCheck.NoError(t, app.settleStaleMCPClaims(t.Context()))
	want(phone.Request("GET", "/v1/decisions?status=pending&kind=all", nil), 200, id)
	want(web.Request("POST", "/v1/decisions/"+id+"/answer", gin.H{"answer": "reject"}), 200, `"status":"rejected"`)
	// 新建卡中断、同名已在但内容不同：结果不明，不放回去再建。
	id, _ = preview(gin.H{"op": "create", "scope": "user", "skill": gin.H{"name": "taken", "title": "Taken", "summary": "Guide", "body": "Proposed"}})
	_, err = app.createMCPSkill(t.Context(), "user-alice", SkillInput{Scope: "user", Name: "taken", Title: "Taken", Summary: "Guide", Body: "Someone else"})
	mcpCheck.NoError(t, err)
	claim(id, time.Now().Add(-91*time.Second))
	want(phone.Request("GET", "/v1/decisions/"+id, nil), 200, `"result":{"status":"unknown"}`)
	// 删除卡中断、技能还在只是看不见：不能记成已删。
	hidden, err := app.createMCPSkill(t.Context(), "user-bob", SkillInput{Scope: "user", Name: "hidden", Title: "Hidden", Summary: "Guide", Body: "Theirs"})
	mcpCheck.NoError(t, err)
	_, _, err = app.recordReviewDecision(t.Context(), "user-alice", wire.ReviewRequest{ReqID: "sk_hidden", Question: "Skill", Persistent: true,
		Context: `{"request":{"op":"delete","scope":"user","skillId":"` + hidden.ID + `"},"preview":{"op":"delete"},"hash":"h"}`}, "", "")
	mcpCheck.NoError(t, err)
	claim("sk_hidden", time.Now().Add(-91*time.Second))
	want(phone.Request("GET", "/v1/decisions/sk_hidden", nil), 200, `"status":"answered"`)
	stored, _, err = app.decisions.GetDecision(t.Context(), "user-alice", "sk_hidden")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, `{"status":"unknown"}`, stored.Answer)

	// 删除卡冻结时没带正文，应用读卡时补上。
	removal, _ := preview(gin.H{"scope": "user", "op": "delete", "skillId": skillID})
	want(phone.Request("GET", "/v1/decisions/"+removal, nil), 200, `"bodyBefore":"Fifth body"`)
	mcpCheck.NotContains(t, web.Request("GET", "/v1/decisions?status=pending&kind=all", nil).Body.String(), `"bodyBefore"`)
	// 正文只给应用本人，不进智能体的工具结果。
	agentRead := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.GetSkillChange, gin.H{"decisionId": removal})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, agentRead.Status, agentRead.Message)
	mcpCheck.NotContains(t, string(agentRead.Data), "Fifth body")
	// 功能关着：应用回 503，网页仍是 404。
	app.cfg.mcpServicesOff = true
	want(send("phone", "/v1/decisions/"+removal+"/answer", `{"answer":"reject"}`, ""), 503, "feature_unavailable")
	mcpCheck.Equal(t, 404, web.Request("POST", "/v1/decisions/"+removal+"/answer", gin.H{"answer": "reject"}).Code)
	app.cfg.mcpServicesOff = false

	// 插件卡：分级由插件给，需要确认的一张票只执行一次。
	const mode = "sm_fixture"
	choice := `{"answer":"secret_mode.switch:auto"}`
	want(send("phone", "/v1/decisions/"+mode+"/answer", choice, ""), 403, "confirm_required")
	want(send("phone", "/v1/decisions/"+mode+"/answer", `{"answer":"something"}`, ""), 403, "decision_requires_owner_web")
	once := issue(mode, choice)
	want(send("phone", "/v1/decisions/"+mode+"/answer", choice, once), 200, `"key":"key-fixture"`)
	want(send("phone", "/v1/decisions/"+mode+"/answer", choice, once), 409, "confirm_used")
	mcpCheck.Equal(t, 1, executed)
	// 服务器访问卡只给网页本人：插件规则放行也不算。
	want(send("phone", "/v1/decisions/sa_fixture/answer", `{"answer":"confirm"}`, ""), 403, "decision_requires_owner_web")
	want(send("phone", "/v1/decisions/sa_fixture/dismiss", `{}`, ""), 403, "decision_requires_owner_web")
	audits := app.audit.Query(AuditQuery{Kind: AuditDecisionConfirm})
	mcpCheck.True(t, len(audits) > 0, "no confirm audit")
	for _, entry := range audits {
		mcpCheck.NotEmpty(t, entry.SourceIP)
	}

	// 停用密钥：应用本人要拿绑在这份请求体上的票，一张票只进得去一次。
	revoked := 0
	app.agentKeys = newAgentKeyService(newMemAgentKeyRepo(), &agentKeyStub{state: agentKeyState("rb_fixture", 1, true),
		onRevoke: func(context.Context, string, string, uint64) (ext.RuntimeRetired, error) {
			revoked++
			return ext.RuntimeRetired{}, nil
		}})
	keys := gin.New()
	keys.POST("/v1/agent-keys/deepseek:stop", app.webAuth(), app.postAgentKeyStop)
	stop := `{"bindingId":"rb_fixture","operationId":"stop-fixture"}`
	stopKey := func(ticket string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/agent-keys/deepseek:stop", strings.NewReader(stop))
		req.Header.Set("Authorization", "Bearer phone")
		req.Header.Set("X-Lumenlan-Confirm", ticket)
		w := httptest.NewRecorder()
		keys.ServeHTTP(w, req)
		return w
	}
	want(stopKey(""), 403, "confirm_required")
	allowed := confirms.issue("user-alice", "agent_key.stop", "rb_fixture", sha256.Sum256([]byte(stop)))
	first := stopKey(allowed)
	mcpCheck.NotContains(t, first.Body.String(), "confirm")
	mcpCheck.NotContains(t, first.Body.String(), "execution_denied")
	want(stopKey(allowed), 409, "confirm_used")
	// 这几类核销后没有另记结局：合并视图里照常显示，一条不少。
	spent := 0
	for _, entry := range app.audit.Query(AuditQuery{Kind: AuditDecisionConfirm}) {
		if entry.Actor == "user-alice" && entry.Result == "ok" {
			spent++
		}
	}
	listed := web.Request("GET", "/v1/audit/threads?category=authorization&limit=100", nil)
	var threads struct {
		Entries []struct {
			Event, Result string
			Steps         int
		}
	}
	mcpCheck.NoError(t, json.Unmarshal(listed.Body.Bytes(), &threads))
	shown := 0
	for _, thread := range threads.Entries {
		if thread.Event == "decision.confirm" && thread.Result == "ok" {
			shown += max(1, thread.Steps)
		}
	}
	mcpCheck.True(t, spent > 0, "no accepted confirm")
	mcpCheck.Equal(t, spent, shown, listed.Body.String())
	mcpCheck.Equal(t, 1, revoked)

	// 带条件改写：内容对不上就不改。
	_, _, err = app.recordReviewDecision(t.Context(), "user-alice", wire.ReviewRequest{ReqID: mode, Question: "Delivery", Context: "Before", Persistent: true}, "", "")
	mcpCheck.NoError(t, err)
	for _, step := range []struct {
		old, next string
		changed   bool
	}{{"before", "Lost", false}, {"Before", "After", true}, {"Before", "Late", false}} {
		changed, err := app.Decisions().UpdatePendingIf(t.Context(), "user-alice", mode, step.old, step.next, nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, step.changed, changed, step.next)
	}
	row, _, err := app.decisions.GetDecision(t.Context(), "user-alice", mode)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "After", row.Context)

	// webEntry 只标投影：核心判办不了的（pmq_ 按插件给的归类）补上 false，插件填的值不被盖掉；
	// 只是标了的卡不进拒绝名单。
	app.mediaQuotesConfigured = true
	_, _, err = app.recordReviewDecision(t.Context(), "user-alice", wire.ReviewRequest{ReqID: "sa_listed", Question: "Server", Context: `{}`, Persistent: true}, "", "")
	mcpCheck.NoError(t, err)
	var inbox struct{ Decisions []map[string]any }
	mcpCheck.NoError(t, json.Unmarshal(web.Request("GET", "/v1/decisions?kind=all", nil).Body.Bytes(), &inbox))
	entries := map[any]any{}
	for _, card := range inbox.Decisions {
		entries[card["id"]] = card["webEntry"]
	}
	for _, listed := range []string{"pmq_listed", "sa_listed"} {
		mcpCheck.Equal(t, false, entries[listed], listed)
	}
	want(send("entry", "/v1/decisions/sa_listed/dismiss", `{}`, ""), 404, "not_found")

	// 打开即已登录的网页会话：先拒，不读卡、不调外部。
	for _, target := range []string{"/v1/decisions/pmq_fixture/answer", "/v1/decisions/apc_fixture/answer", "/v1/decisions/en_fixture/dismiss",
		"/v1/machines/enroll-requests/en_fixture/approve", "/v1/auth/op-password/reset/send",
		"/v1/machines", "/v1/machines/enroll", "/v1/machines/enroll/preflight"} {
		want(send("entry", target, `{"answer":"confirm"}`, ""), 403, "web_entry_restricted")
	}
	// 安装码路由由插件挂载，照插件的挂法单独装一份。
	mounted := gin.New()
	mountInstallCodeRoutes(mounted, mounted.Group("/v1", app.webAuth()), app)
	install := httptest.NewRequest(http.MethodPost, "/v1/install-codes", strings.NewReader(`{"os":"linux"}`))
	install.Header.Set("Authorization", "Bearer entry")
	refused := httptest.NewRecorder()
	mounted.ServeHTTP(refused, install)
	want(refused, 403, "web_entry_restricted")

	// 受限网页会话建不出长期智能体凭据；普通网页会话照常。
	credential := `{"name":"entry-probe","scopes":["machines.read"],"days":7}`
	want(send("entry", "/v1/agent-auth/credentials", credential, ""), 403, "web_entry_restricted")
	mcpCheck.NotContains(t, web.Request("GET", "/v1/agent-auth/credentials", nil).Body.String(), "entry-probe")
	want(web.Request("POST", "/v1/agent-auth/credentials", gin.H{"name": "entry-probe", "scopes": []string{"machines.read"}, "days": 7}), 201, "entry-probe")
}

func TestMCPChangesNeedUserDecision(t *testing.T) {
	app, r, daemon := setupMCP(t)
	p := gin.H{"op": "create", "scope": "user", "skill": gin.H{"name": "reviewed", "title": "Reviewed", "summary": "Guide", "body": "Full body"}}
	preview := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.PreviewSkillChange, p)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, preview.Status, preview.Message)
	var v struct{ DecisionID string }
	mcpCheck.NoError(t, json.Unmarshal(preview.Data, &v))
	mcpCheck.NotEmpty(t, v.DecisionID)
	mcpCheck.Contains(t, string(preview.Data), "Full body")
	client := relaytestHTTP(r, "alice")
	httpError := func(c relaytest.Client, name string, args any) sessiontools.ToolResult {
		t.Helper()
		w := c.Request("POST", "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": gin.H{"name": name, "arguments": args}})
		var rpc struct{ Result sessiontools.ToolResult }
		mcpCheck.Equal(t, 200, w.Code, w.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(w.Body.Bytes(), &rpc))
		mcpCheck.True(t, rpc.Result.IsError, w.Body.String())
		return rpc.Result
	}
	scopes := []string{"machines.read", "sessions.write", "review.request"}
	token := client.AgentBearer(t, "MCP publisher", scopes...)
	agent := relaytestHTTP(r, token)
	withoutReview := client.AgentBearer(t, "No review", scopes[:2]...)
	readOnly := client.AgentBearer(t, "Read only", scopes[:1]...)
	useTestWebAuthn(app, managementWebIdentity{})
	app.delegatedPolicy = managementDelegatedPolicy{}
	reads := []string{"kite_list_mcp_services", "kite_list_skills", "kite_read_skill", "kite_get_mcp_service_change", "kite_get_skill_change", "kite_call_mcp_tool"}
	previews := []string{"kite_preview_mcp_service_change", "kite_preview_skill_change"}
	excluded := []string{"kite_get_mcp_binding_link", "kite_get_mcp_limits", "kite_preview_mcp_limits_change"}
	for _, entry := range []struct {
		token         string
		read, preview bool
	}{
		{"alice", true, true}, {token, true, true}, {withoutReview, true, false}, {readOnly, true, false}, {"delegated-alice", false, false},
	} {
		got, _ := relaytest.ListMCPTools(t, r, func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+entry.token) })
		for _, name := range append(append(slices.Clone(reads), previews...), excluded...) {
			offered := slices.ContainsFunc(got, func(g sessiontools.Tool) bool { return g.Name == name })
			mcpCheck.Equal(t, entry.read && slices.Contains(reads, name) || entry.preview && slices.Contains(previews, name), offered, name)
		}
	}
	for _, name := range append(slices.Clone(reads), previews...) {
		failure := httpError(relaytestHTTP(r, "delegated-alice"), name, gin.H{})
		mcpCheck.Contains(t, failure.Content[0].Text, "unknown_tool")
	}
	app.delegatedPolicy = nil
	var opened struct{ DecisionID string }
	mcpCheck.True(t, agent.Tool(t, sessiontools.PreviewSkillChange, p, &opened))
	mcpCheck.Equal(t, v.DecisionID, opened.DecisionID)
	boundClient := relaytestHTTP(r, seedManagementCredential(t, app, localSessionAgent("user-alice", "s-mcp-fixture")))
	for _, entry := range []struct {
		client      relaytest.Client
		name, asker string
	}{
		{client, "direct", "你的智能体"}, {agent, "remote", "MCP publisher"}, {boundClient, "bound", ""},
	} {
		input := gin.H{"op": "create", "scope": "user", "skill": gin.H{"name": entry.name, "title": entry.name, "body": "Guide"}}
		mcpCheck.True(t, entry.client.Tool(t, sessiontools.PreviewSkillChange, input, &opened))
		card, found, err := app.decisions.GetDecision(t.Context(), "user-alice", opened.DecisionID)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found)
		if entry.asker == "" {
			mcpCheck.Equal(t, "", card.AskerCredential)
			mcpCheck.Equal(t, "s-mcp-fixture", card.SessionID)
			mcpCheck.True(t, boundClient.Tool(t, sessiontools.GetDecision, gin.H{"decisionId": card.ID}, nil))
		} else {
			mcpCheck.Equal(t, decisionAsker{Kind: "agent", Name: entry.asker}, app.decisionViewOf(card).Asker)
		}
	}
	baseList := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.ListMCPServices, gin.H{"scope": "user"})
	meList := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.ListMCPServices, gin.H{"scope": "user", "scopeId": "me"})
	otherList := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.ListMCPServices, gin.H{"scope": "user", "scopeId": "user-bob"})
	mcpCheck.JSONEq(t, string(baseList.Data), string(meList.Data))
	mcpCheck.Equal(t, "mcp_scope_forbidden", otherList.ErrorCode)
	mcpCheck.Equal(t, 200, client.Request("GET", "/v1/mcp/services?scope=user&scopeId=me", nil).Code)
	zero := client.Request("GET", "/v1/skills", nil)
	mcpCheck.JSONEq(t, `[]`, zero.Body.String())
	path := "/v1/decisions/" + v.DecisionID + "/answer"
	foreign := relaytestHTTP(r, "bob").Request("POST", path, gin.H{"answer": "confirm"})
	mcpCheck.Equal(t, 404, foreign.Code, foreign.Body.String())
	mcpCheck.False(t, app.resolveSessionReview("user-alice", mustFrame(t, wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: v.DecisionID, Answer: "confirm"}), "agent"))
	for range 2 {
		res := client.Request("POST", path, gin.H{"answer": "confirm"})
		mcpCheck.Equal(t, 200, res.Code, res.Body.String())
		mcpCheck.Contains(t, res.Body.String(), `"status":"applied"`)
	}
	items, err := app.mcp.store.listSkills(t.Context(), "user", "user-alice", nil, "")
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, items, 1)
	mcpCheck.Equal(t, 1, items[0].Version)
	update := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.PreviewSkillChange,
		gin.H{"scope": "user", "op": "update", "skillId": items[0].ID, "skill": gin.H{"body": "Updated body"}})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, update.Status, update.Message)
	mcpCheck.Contains(t, string(update.Data), "Full body")
	mcpCheck.Contains(t, string(update.Data), "Updated body")
	mcpCheck.NoError(t, json.Unmarshal(update.Data, &v))
	mcpCheck.Equal(t, 200, client.Request("PATCH", "/v1/skills/"+items[0].ID, gin.H{"body": "Changed separately"}).Code)
	stale := client.Request("POST", "/v1/decisions/"+v.DecisionID+"/answer", gin.H{"answer": "confirm"})
	mcpCheck.Equal(t, 409, stale.Code, stale.Body.String())
	mcpCheck.Contains(t, stale.Body.String(), "decision_stale")
	block := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.PreviewMCPServiceChange,
		gin.H{"scope": "user", "op": "create", "service": gin.H{"auth": gin.H{"oauthClientSecret": "fixture-secret"}}})
	mcpCheck.Equal(t, "mcp_input_invalid", block.ErrorCode)
	mcpCheck.NotContains(t, string(block.Data), "fixture-secret")

	catalog := &mcpTestCatalog{publicCatalog: true}
	upstream := httptest.NewServer(http.HandlerFunc(catalog.serve))
	t.Cleanup(upstream.Close)
	opsService := mcpTestService(t, r, "alice", MCPServiceInput{Scope: "user", Name: "opschange", DisplayName: "Operation change",
		Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}})
	mcpCheck.Equal(t, 200, client.Request("POST", "/v1/mcp/services/"+opsService.ID+"/binding/token", gin.H{"token": "fixture-ops-change"}).Code)
	operation := gin.H{"serviceId": opsService.ID, "tool": "report.write", "arguments": gin.H{"record": "fixture"}}
	var callID string
	for range 2 {
		reply := client.Request("POST", "/v1/ops/calls", operation)
		mcpCheck.Equal(t, 200, reply.Code, reply.Body.String())
		var opened struct{ Call wire.OpsCallView }
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &opened))
		mcpCheck.NotEmpty(t, opened.Call.CallID)
		if callID != "" {
			mcpCheck.Equal(t, callID, opened.Call.CallID)
		}
		callID = opened.Call.CallID
	}
	rejected := client.Request("POST", "/v1/ops/calls/"+callID+"/confirm", gin.H{"previewHash": strings.Repeat("0", 64)})
	mcpCheck.Equal(t, 409, rejected.Code, rejected.Body.String())
	mcpCheck.Contains(t, rejected.Body.String(), "ops_preview_stale")
	catalog.mu.Lock()
	mcpCheck.Equal(t, 0, catalog.callAttempts, "stale approval must not call the upstream")
	catalog.mu.Unlock()

	app.sshDB, app.sshServersOn = app.mcp.store.db, true
	server, err := app.createSSHServer(t.Context(), "user-alice", wire.SSHServerCreateRequest{
		Scope: wire.SSHServerScope{Kind: "personal"}, Name: "Ops terminal fixture", Host: "192.0.2.4",
		Port: 22, Username: "fixture", AuthMethod: "key", IdempotencyKey: "ops-terminal-fixture",
	})
	mcpCheck.NoError(t, err)
	sshDB := app.sshDB
	t.Cleanup(func() {
		_, err := sshDB.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM ssh_servers WHERE id=?", server.ServerID)
		mcpCheck.NoError(t, err)
	})
	before := len(app.hostedSessions("user-alice", server.ServerID))
	var shellLink struct{ URL, ServerID, Name string }
	mcpCheck.True(t, client.Tool(t, "kite_open_device_shell", gin.H{"serverId": server.ServerID}, &shellLink))
	mcpCheck.Equal(t, "/ops?terminal=open&server="+server.ServerID, shellLink.URL)
	mcpCheck.Equal(t, server.ServerID, shellLink.ServerID)
	mcpCheck.Equal(t, "Ops terminal fixture", shellLink.Name)
	mcpCheck.Equal(t, before, len(app.hostedSessions("user-alice", server.ServerID)))
	both := httpError(client, "kite_open_device_shell", gin.H{"serverId": server.ServerID, "machine": "m-mcp-fixture"})
	encoded, err := json.Marshal(both)
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(encoded), "invalid_arguments")
	mcpCheck.False(t, relaytestHTTP(r, "bob").Tool(t, "kite_open_device_shell", gin.H{"serverId": server.ServerID}, nil))

	// 指定成员：解码处校验、预览字段原样带出、名单变了走「预览已过期」。
	policy := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "mcp-policy-members"},
		preview: json.RawMessage(`{"op":"publish","scope":"org","audienceMembers":["张三","李四"],"shadowMembers":[{"team":"后端组","count":2}]}`)}
	app, r, daemon = setupMCP(t, managementSchemaPolicy{mcpTestPolicy: policy})
	app.sessions.SetLocaleResolver(func(string) string { return "en-US" })
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-mcp-en", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice", TUI: true}))
	members := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "m" + strconv.Itoa(i)
		}
		return out
	}
	publish := func(session, service string, ids []string) wire.ActionToolResponse {
		return mcpTestCall(t, app, daemon, session, sessiontools.PreviewMCPServiceChange, gin.H{"op": "publish", "scope": "org", "serviceId": service,
			"change": gin.H{"op": "publish", "serviceId": service, "memberIds": ids}})
	}
	tooMany := publish("s-mcp-fixture", "svc-a", members(201))
	mcpCheck.Equal(t, "mcp_members_too_many", tooMany.ErrorCode)
	mcpCheck.Equal(t, "一次最多指定 200 位成员，人更多时请改用「指定团队」。", tooMany.Message)
	publisher := relaytestHTTP(r, relaytestHTTP(r, "alice").AgentBearer(t, "Publisher", scopes...))
	failure := httpError(publisher, sessiontools.PreviewMCPServiceChange, gin.H{"op": "publish", "scope": "org",
		"serviceId": "svc-a", "change": gin.H{"op": "publish", "serviceId": "svc-a", "memberIds": members(201)}})
	mcpCheck.Equal(t, tooMany.Message, failure.Content[0].Text)
	mcpCheck.Equal(t, map[string]any{"code": "mcp_members_too_many", "message": tooMany.Message, "field": "memberIds", "limit": float64(200)}, failure.StructuredContent)
	mcpCheck.Equal(t, "You can pick up to 200 members at a time. To reach more people, publish to teams instead.", publish("s-mcp-en", "svc-a", members(201)).Message)
	mcpCheck.Equal(t, "mcp_input_invalid", publish("s-mcp-fixture", "svc-a", []string{"m1", ""}).ErrorCode)
	skillTooMany := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.PreviewSkillChange, gin.H{"op": "skill_publish", "scope": "org", "skillId": "sk-a",
		"change": gin.H{"op": "skill_publish", "skillId": "sk-a", "memberIds": members(201)}})
	mcpCheck.Equal(t, "mcp_members_too_many", skillTooMany.ErrorCode)
	mcpCheck.Len(t, policy.got, 0)
	first := publish("s-mcp-fixture", "svc-a", append(members(200), members(200)...))
	mcpCheck.Equal(t, wire.ActionToolStatusOK, first.Status, first.Message)
	mcpCheck.Equal(t, members(200), policy.got[0].MemberIDs)
	var cardA, cardB struct{ DecisionID string }
	mcpCheck.NoError(t, json.Unmarshal(first.Data, &cardA))
	// 同一入参再预览一次：归一化结果与哈希都不变，回到同一张卡。
	again := publish("s-mcp-fixture", "svc-a", append(members(200), members(200)...))
	mcpCheck.Equal(t, wire.ActionToolStatusOK, again.Status, again.Message)
	mcpCheck.Contains(t, string(again.Data), cardA.DecisionID)
	mcpCheck.Equal(t, policy.got[0].MemberIDs, policy.got[1].MemberIDs)
	read := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.GetMCPServiceChange, gin.H{"decisionId": cardA.DecisionID})
	for _, field := range []string{`"audienceMembers":["张三","李四"]`, `"shadowMembers":[{"team":"后端组","count":2}]`} {
		mcpCheck.Contains(t, string(read.Data), field)
	}

	second := publish("s-mcp-fixture", "svc-b", members(2))
	mcpCheck.NoError(t, json.Unmarshal(second.Data, &cardB))
	client = relaytestHTTP(r, "alice")
	for range 2 {
		res := client.Request("POST", "/v1/decisions/"+cardB.DecisionID+"/answer", gin.H{"answer": "confirm"})
		mcpCheck.Equal(t, 200, res.Code, res.Body.String())
	}
	var applied map[string]json.RawMessage
	mcpCheck.True(t, publisher.Tool(t, sessiontools.GetMCPServiceChange, gin.H{"decisionId": cardB.DecisionID}, &applied))
	mcpCheck.Equal(t, `"answered"`, string(applied["status"]))
	mcpCheck.Contains(t, string(applied["preview"]), `"result":{"status":"applied"}`)
	mcpCheck.Equal(t, 1, policy.applied)
	mcpCheck.Equal(t, []string{"m0", "m1"}, policy.got[len(policy.got)-1].MemberIDs) // 确认时重新归一化，顺序与预览一致
	policy.preview = json.RawMessage(`{"op":"publish","scope":"org","audienceMembers":["张三","李四五"]}`)
	changed := client.Request("POST", "/v1/decisions/"+cardA.DecisionID+"/answer", gin.H{"answer": "confirm"})
	mcpCheck.Equal(t, 409, changed.Code, changed.Body.String())
	mcpCheck.Contains(t, changed.Body.String(), "decision_stale")
	mcpCheck.Equal(t, 1, policy.applied)
}

type mcpTestWorkspacePolicy struct {
	ext.RelayPlugin
	singleUserPolicy
}

func (mcpTestWorkspacePolicy) TeamWorkspaceMachine(machine string) bool {
	return machine == "m-mcp-team-space"
}

func TestMCPServiceMachineEgress(t *testing.T) {
	app, router, origin := setupMCP(t, mcpTestWorkspacePolicy{RelayPlugin: frameTestPlugin{name: "mcp-workspace-policy"}})
	const machine = "m-mcp-egress"
	const session = "s-mcp-fixture"
	egress := seedOwnedMachine(app, "user-alice", machine, "")
	egress.mcpEgressCap = true
	other := seedOwnedMachine(app, "user-bob", "m-mcp-foreign", "")
	other.mcpEgressCap = true
	seedOwnedMachine(app, "user-alice", "m-mcp-team-space", "").mcpEgressCap = true
	audit := NewMemAudit(1000)
	app.audit = audit

	var opens, direct atomic.Int32
	var streamBytes bytes.Buffer
	var mu sync.Mutex
	newClient := func(enabled bool) *tunnel.Client {
		var options []tunnel.ClientOption
		if enabled {
			options = append(options, tunnel.WithEgress(tunnel.DialMachineEgress(nil)))
		}
		return tunnel.NewClient(zap.NewNop(), func(frame []byte) bool {
			return app.tunnelStreams.OnDaemonFrame(machine, frame)
		}, options...)
	}
	var current atomic.Pointer[tunnel.Client]
	current.Store(newClient(true))
	type outboundFrame struct {
		client *tunnel.Client
		data   []byte
	}
	sendQueue := make(chan outboundFrame, 64)
	stopBridge := make(chan struct{})
	go func() {
		for {
			select {
			case frame := <-sendQueue:
				frame.client.OnFrame(frame.data)
			case <-stopBridge:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stopBridge)
		current.Load().CloseAll()
	})
	app.tunnelStreams.sendEgress = func(target string, frame []byte) bool {
		if target != machine {
			t.Errorf("egress sent to %q instead of %q", target, machine)
			return false
		}
		kind, _, _, err := wire.TunnelRoute(frame)
		if err != nil {
			t.Errorf("invalid frame: %v", err)
			return false
		}
		if kind == wire.BinTunnelEgressOpen {
			opens.Add(1)
		}
		if kind == wire.BinTunnelData {
			_, _, data, err := wire.DecodeTunnelData(frame)
			if err != nil {
				t.Errorf("invalid data frame: %v", err)
				return false
			}
			mu.Lock()
			_, _ = streamBytes.Write(data)
			mu.Unlock()
		}
		select {
		case sendQueue <- outboundFrame{client: current.Load(), data: frame}:
			return true
		case <-stopBridge:
			return false
		}
	}
	fixture := &mcpTestCatalog{publicCatalog: true}
	upstream := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(upstream.Close)
	transport := app.mcp.upstream.outbound.client.Transport.(*mcpScopeTransport).base["user"]
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		direct.Add(1)
		return dial(ctx, network, address)
	}
	alice := relaytestHTTP(router, "alice")
	bob := relaytestHTTP(router, "bob")
	input := MCPServiceInput{Scope: "user", Name: "egress-report", DisplayName: "Report", Endpoint: upstream.URL,
		Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}, EgressMachineID: new(machine)}
	for _, id := range []string{"m-mcp-foreign", "m-mcp-missing", "m-mcp-team-space"} {
		probe := input
		probe.EgressMachineID = &id
		denied := alice.Request("POST", "/v1/mcp/services", probe)
		mcpCheck.Equal(t, 403, denied.Code, denied.Body.String())
		mcpCheck.Contains(t, denied.Body.String(), "mcp_machine_not_owned")
	}
	for _, scope := range []wire.MCPSource{"org", "team"} {
		probe := input
		probe.Scope = scope
		denied := alice.Request("POST", "/v1/mcp/services", probe)
		mcpCheck.Equal(t, 400, denied.Code, denied.Body.String())
		mcpCheck.Contains(t, denied.Body.String(), "egressMachineId")
	}
	grant := ShareGrant{ID: "share-egress", MachineID: machine, SharerAccount: "user-alice", GranteeAccount: "user-bob", Status: ShareStatusActive}
	mcpCheck.NoError(t, app.shares.SaveGrant(t.Context(), grant))
	shared := alice.Request("POST", "/v1/mcp/services", input)
	mcpCheck.Equal(t, 422, shared.Code, shared.Body.String())
	mcpCheck.Contains(t, shared.Body.String(), "mcp_machine_shared_plaintext")
	sharedForeign := bob.Request("POST", "/v1/mcp/services", input)
	mcpCheck.Equal(t, 403, sharedForeign.Code, sharedForeign.Body.String())
	mcpCheck.Contains(t, sharedForeign.Body.String(), "mcp_machine_not_owned")
	removeShare := func() {
		t.Helper()
		_, _, err := app.shares.MutateGrant(t.Context(), grant.ID, func(g *ShareGrant) bool { g.Revoked = true; return true })
		mcpCheck.NoError(t, err)
	}
	removeShare()
	service := mcpTestService(t, router, "alice", input)
	mcpCheck.NotEqual(t, (*mcpServiceEgressView)(nil), service.Egress)
	mcpCheck.Equal(t, "online", service.Egress.State)
	path := "/v1/mcp/services/" + service.ID
	mcpCheck.Equal(t, 200, alice.Request("POST", path+"/binding/token", gin.H{"token": "fixture-egress-token"}).Code)
	call := func(name string) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, origin, session, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: name + "__report_read"})
	}
	assertMachine := func(state string) {
		t.Helper()
		before := opens.Load()
		resp := call(input.Name)
		mcpCheck.Equal(t, "mcp_machine_unavailable", resp.ErrorCode, resp.Message)
		var denied wire.MCPServicesDenied
		mcpCheck.NoError(t, json.Unmarshal(resp.Detail, &denied))
		mcpCheck.Equal(t, state, denied.MachineState)
		mcpCheck.Equal(t, before, opens.Load())
	}
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call(input.Name).Status)
	opened := opens.Load()
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call(input.Name).Status)
	mcpCheck.Equal(t, opened, opens.Load(), "reused HTTP connection")
	mcpCheck.Equal(t, int32(0), direct.Load(), "relay direct dials for a device-bound service")
	fixture.mu.Lock()
	attempts, initializes := fixture.callAttempts, fixture.nextSession
	fixture.nextCallStatus = http.StatusNotFound
	fixture.mu.Unlock()
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call(input.Name).Status)
	fixture.mu.Lock()
	afterAttempts, afterInitializes := fixture.callAttempts, fixture.nextSession
	fixture.interruptCall = func() { app.mcpEgressMachineGone(machine) }
	fixture.mu.Unlock()
	mcpCheck.Equal(t, attempts+2, afterAttempts, "404 recovered once")
	mcpCheck.Equal(t, initializes+1, afterInitializes, "404 opened a new MCP session")
	interrupted := call(input.Name)
	mcpCheck.Equal(t, "mcp_machine_interrupted", interrupted.ErrorCode, interrupted.Message)
	var recorded int
	mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ops_calls WHERE service_id=?
		AND session_id=? AND tool='report.read' AND risk='read' AND status='failed' AND code='mcp_machine_interrupted'`, service.ID, session).Scan(&recorded))
	mcpCheck.Equal(t, 1, recorded)
	fixture.mu.Lock()
	interruptedAttempts := fixture.callAttempts
	fixture.mu.Unlock()
	mcpCheck.Equal(t, afterAttempts+1, interruptedAttempts, "unknown result must not be replayed")
	opened = opens.Load()

	plainUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.rpc(w, r, "")
	}))
	t.Cleanup(plainUpstream.Close)
	unbound := input
	unbound.Name, unbound.Endpoint, unbound.EgressMachineID, unbound.Auth.Kind = "relay-report", plainUpstream.URL, nil, "none"
	mcpTestService(t, router, "alice", unbound)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call(unbound.Name).Status)
	mcpCheck.True(t, direct.Load() > 0)
	mcpCheck.Equal(t, opened, opens.Load())
	meta := input
	meta.Name, meta.Endpoint, meta.Auth.Kind = "denied-metadata", "https://169.254.169.254/", "none"
	denied := alice.Request("POST", "/v1/mcp/services", meta)
	mcpCheck.Equal(t, 422, denied.Code, denied.Body.String())
	mcpCheck.Contains(t, denied.Body.String(), "mcp_machine_egress_denied")

	app.hub.removeDaemon(machine, egress)
	assertMachine("offline")
	app.sessions.SetLocaleResolver(func(string) string { return "en" })
	const englishSession = "s-mcp-egress-english"
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: englishSession, MachineID: "m-mcp-fixture",
		Agent: "codex", StartedBy: "user-alice", TUI: true}))
	app.sessions.SetLocaleResolver(app.sessionLocaleResolver)
	english := mcpTestCall(t, app, origin, englishSession, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: input.Name + "__report_read"})
	mcpCheck.Equal(t, "mcp_machine_unavailable", english.ErrorCode, english.Message)
	mcpCheck.Contains(t, english.Message, "is offline")
	app.hub.addDaemon(machine, egress)
	egress.mcpEgressCap = false
	assertMachine("outdated")
	egress.mcpEgressCap = true
	app.cfg.mcpMachineEgress = "off"
	assertMachine("deployment_off")
	view := alice.Request("GET", "/v1/mcp/effective", nil)
	mcpCheck.Contains(t, view.Body.String(), `"state":"deployment_off"`)
	app.cfg.mcpMachineEgress = ""
	mcpCheck.NoError(t, app.shares.SaveGrant(t.Context(), grant))
	assertMachine("shared")
	removeShare()

	app.mcpEgressMachineGone(machine)
	current.Load().CloseAll()
	current.Store(newClient(false))
	got := call(input.Name)
	mcpCheck.Equal(t, "mcp_machine_unavailable", got.ErrorCode, got.Message)
	mcpCheck.Contains(t, string(got.Detail), `"machineState":"egress_off"`)
	current.Store(newClient(true))
	app.mcpEgressMachineGone(machine)

	card := func(args gin.H) string {
		t.Helper()
		before := opens.Load()
		res := mcpTestCall(t, app, origin, session, sessiontools.PreviewMCPServiceChange, args)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, res.Status, res.Message)
		mcpCheck.Equal(t, before, opens.Load(), "preview sent traffic to a machine")
		var out struct{ DecisionID string }
		mcpCheck.NoError(t, json.Unmarshal(res.Data, &out))
		mcpCheck.NotEmpty(t, out.DecisionID)
		return out.DecisionID
	}
	previewInput := input
	previewInput.Name = "preview-report"
	id := card(gin.H{"op": "create", "scope": "user", "service": previewInput})
	before := opens.Load()
	confirm := func(id string) *httptest.ResponseRecorder {
		return alice.Request("POST", "/v1/decisions/"+id+"/answer", gin.H{"answer": "confirm"})
	}
	confirmed := confirm(id)
	mcpCheck.Contains(t, confirmed.Body.String(), `"status":"applied"`)
	mcpCheck.True(t, opens.Load() > before || current.Load().StreamCount() > 0, "confirmation did not make upstream requests")

	badInput := input
	badInput.Name, badInput.Endpoint, badInput.Auth.Kind = "bad-egress", upstream.URL+"/missing", "none"
	// The non-MCP endpoint replies only during confirmation.
	badServer := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(badServer.Close)
	badInput.Endpoint = badServer.URL
	badID := card(gin.H{"op": "create", "scope": "user", "service": badInput})
	mcpCheck.Contains(t, confirm(badID).Body.String(), `"status":"failed"`)
	mcpCheck.NotContains(t, alice.Request("GET", "/v1/mcp/effective", nil).Body.String(), badInput.Name)

	t.Run("OAuth destinations and refresh outcomes", func(t *testing.T) {
		var tokenRequests atomic.Int32
		var invalidRefresh atomic.Bool
		var refreshReached atomic.Bool
		var failRefreshTransport atomic.Bool
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenRequests.Add(1)
			if r.ParseForm() != nil {
				w.WriteHeader(400)
				return
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				refreshReached.Store(true)
				if failRefreshTransport.Load() {
					app.mcpEgressMachineGone(machine)
					return
				}
				if invalidRefresh.Load() {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
			}
			mcpTestJSON(w, gin.H{"access_token": "fixture-oauth", "refresh_token": "fixture-refresh", "token_type": "Bearer", "expires_in": 3600})
		}))
		t.Cleanup(tokenServer.Close)
		oauthCatalog := &mcpTestCatalog{publicCatalog: true}
		oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			issuer := "http://" + r.Host
			switch r.URL.Path {
			case "/mcp":
				oauthCatalog.mu.Lock()
				defer oauthCatalog.mu.Unlock()
				oauthCatalog.rpc(w, r, "Authorization")
			case "/.well-known/oauth-protected-resource/mcp":
				mcpTestJSON(w, gin.H{"resource": issuer + "/mcp", "authorization_servers": []string{issuer}})
			case "/.well-known/oauth-authorization-server":
				mcpTestJSON(w, gin.H{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": tokenServer.URL + "/token",
					"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
			default:
				w.WriteHeader(404)
			}
		}))
		t.Cleanup(oauth.Close)
		probe := input
		probe.Name, probe.Endpoint, probe.Auth = "oauth-egress", oauth.URL+"/mcp", MCPAuthInput{Kind: "oauth", OAuthClientID: "fixture-client"}
		check := alice.Request("POST", "/v1/mcp/services", probe)
		mcpCheck.Equal(t, 200, check.Code, check.Body.String())
		var checkView MCPServiceCheckResponse
		mcpCheck.NoError(t, json.Unmarshal(check.Body.Bytes(), &checkView))
		mcpCheck.Equal(t, []string{strings.TrimPrefix(tokenServer.URL, "http://")}, checkView.Check.ExtraHosts)
		mcpCheck.Equal(t, int32(0), tokenRequests.Load())
		probe.Confirm = true
		pending := alice.Request("POST", "/v1/mcp/services", probe)
		mcpCheck.Equal(t, 200, pending.Code, pending.Body.String())
		var pendingView MCPServiceView
		mcpCheck.NoError(t, json.Unmarshal(pending.Body.Bytes(), &pendingView))
		mcpCheck.Equal(t, "egress_hosts_required", pendingView.Setup)
		bindPath := "/v1/mcp/services/" + pendingView.ID + "/binding/start"
		mcpCheck.Contains(t, alice.Request("POST", bindPath, nil).Body.String(), "mcp_machine_egress_denied")
		mcpCheck.Equal(t, int32(0), tokenRequests.Load())
		change := alice.Request("PATCH", "/v1/mcp/services/"+pendingView.ID, gin.H{"egressHosts": checkView.Check.ExtraHosts})
		mcpCheck.Equal(t, 200, change.Code, change.Body.String())
		startBinding := alice.Request("POST", bindPath, nil)
		mcpCheck.Equal(t, 200, startBinding.Code, startBinding.Body.String())
		flow, err := app.mcp.store.pendingOAuthFlow(t.Context(), pendingView.ID, "user-alice")
		mcpCheck.NoError(t, err)
		finish := alice.Request("POST", "/v1/mcp/oauth/complete", MCPOAuthInput{State: flow.State, Code: "fixture-oauth-code"})
		mcpCheck.Equal(t, 200, finish.Code, finish.Body.String())
		mcpCheck.Equal(t, int32(1), tokenRequests.Load())
		// OAuth 服务绑定后才列得出工具；登记人随后确认 report.read 只读，读调用才不出卡。
		marked := alice.Request("PATCH", "/v1/mcp/services/"+pendingView.ID, MCPServicePatch{Tools: []MCPToolInput{{Name: "report.read", Access: "open", ReadOnly: true}}})
		mcpCheck.Equal(t, 200, marked.Code, marked.Body.String())
		mcpCheck.Equal(t, wire.ActionToolStatusOK, call(probe.Name).Status)
		oauthCatalog.mu.Lock()
		previousAttempts := oauthCatalog.callAttempts
		oauthCatalog.nextCallStatus = http.StatusUnauthorized
		oauthCatalog.mu.Unlock()
		mcpCheck.Equal(t, wire.ActionToolStatusOK, call(probe.Name).Status)
		mcpCheck.Equal(t, int32(2), tokenRequests.Load(), "401 refreshed once")
		oauthCatalog.mu.Lock()
		afterAttempts := oauthCatalog.callAttempts
		oauthCatalog.mu.Unlock()
		mcpCheck.Equal(t, previousAttempts+2, afterAttempts, "401 replayed once after refresh")
		refreshReached.Store(false)
		_, err = app.mcp.store.db.ExecContext(t.Context(), `UPDATE mcp_bindings SET expires_at_ms=? WHERE service_id=? AND member=?`,
			mcpNow()+30_000, pendingView.ID, "user-alice")
		mcpCheck.NoError(t, err)

		failRefreshTransport.Store(true)
		refresh := call(probe.Name)
		mcpCheck.True(t, refreshReached.Load())
		mcpCheck.Equal(t, "mcp_machine_interrupted", refresh.ErrorCode, refresh.Message)
		binding, err := app.mcp.store.getBinding(t.Context(), pendingView.ID, "user-alice")
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "authorized", binding.State)

		failRefreshTransport.Store(false)
		invalidRefresh.Store(true)
		mcpCheck.Equal(t, "mcp_binding_expired", call(probe.Name).ErrorCode)
		binding, err = app.mcp.store.getBinding(t.Context(), pendingView.ID, "user-alice")
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "expired", binding.State)
	})

	closedTLS := httptest.NewTLSServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(closedTLS.Close)
	tlsInput := input
	tlsInput.Name, tlsInput.Endpoint = "tls-report", closedTLS.URL
	untrusted := alice.Request("POST", "/v1/mcp/services", tlsInput)
	mcpCheck.Equal(t, 422, untrusted.Code, untrusted.Body.String())
	mcpCheck.Contains(t, untrusted.Body.String(), "mcp_endpoint_cert_untrusted")
	// Trust only the test CA on the relay. The daemon still forwards raw TLS.
	app.mcpEgressMachineGone(machine)
	tlsClient := app.mcp.upstream.outbound.machineClient(machine)
	tlsClient.Transport.(*http.Transport).TLSClientConfig = closedTLS.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsService := mcpTestService(t, router, "alice", tlsInput)
	const tlsMarker = "credential-only-visible-inside-fixture-tls"
	mcpCheck.Equal(t, 200, alice.Request("POST", "/v1/mcp/services/"+tlsService.ID+"/binding/token", gin.H{"token": tlsMarker}).Code)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call(tlsInput.Name).Status)
	mu.Lock()
	wireBytes := streamBytes.String()
	mu.Unlock()
	mcpCheck.NotContains(t, wireBytes, tlsMarker)

	id = card(gin.H{"op": "set_egress", "scope": "user", "serviceId": service.ID, "egressMachineId": ""})
	app.cfg.mcpMachineEgress = "off"
	confirmed = confirm(id)
	mcpCheck.Contains(t, confirmed.Body.String(), `"status":"applied"`)
	app.cfg.mcpMachineEgress = ""
	moved, err := app.mcp.store.getService(t.Context(), service.ID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "", moved.EgressMachineID)
	mcpCheck.Len(t, moved.EgressHosts, 0)
	_, err = app.mcp.store.getBinding(t.Context(), service.ID, "user-alice")
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	_, cached := app.mcp.upstream.cachedSession(mcpSessionKey{service.ID, "user-alice"}, 0)
	mcpCheck.False(t, cached)

	for _, tc := range []struct {
		reason      byte
		wrote       bool
		code, state string
	}{
		{wire.TunnelCloseGone, false, "mcp_machine_unavailable", "offline"},
		{wire.TunnelCloseGone, true, "mcp_machine_interrupted", ""},
		{wire.TunnelCloseCongested, false, "mcp_upstream_timeout", ""},
		{wire.TunnelCloseCongested, true, "mcp_machine_interrupted", ""},
		{wire.TunnelCloseRefused, false, "mcp_upstream_unreachable", ""},
		{wire.TunnelCloseDenied, false, "mcp_machine_egress_denied", ""},
		{wire.TunnelCloseDisabled, false, "mcp_machine_unavailable", "egress_off"},
		{wire.TunnelCloseUpstream, false, "mcp_upstream_unreachable", ""},
		{wire.TunnelCloseUpstream, true, "mcp_machine_interrupted", ""},
	} {
		code, state := egressErrorCode(&tunnelClosedError{Reason: tc.reason}, tc.wrote)
		mcpCheck.Equal(t, tc.code, code, tc)
		mcpCheck.Equal(t, tc.state, state, tc)
	}
	upstreamAddr := upstream.Listener.Addr().(*net.TCPAddr)
	oldConnection, err := app.tunnelStreams.DialEgress(t.Context(), machine, upstreamAddr.IP.String(), uint16(upstreamAddr.Port))
	mcpCheck.NoError(t, err)
	replacement := fakeDaemonConn()
	replacement.mcpEgressCap = true
	app.hub.addDaemon(machine, replacement)
	app.mcpEgressMachineGone(machine)
	mcpCheck.NoError(t, oldConnection.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = oldConnection.Read(make([]byte, 1))
	mcpCheck.ErrorIs(t, err, errTunnelGone)

	mcpCheck.True(t, app.authn.Remove(machine))
	mcpCheck.True(t, app.registry.Remove(machine))
	opened = opens.Load()
	resp := call(tlsInput.Name)
	mcpCheck.Equal(t, "mcp_machine_unavailable", resp.ErrorCode, resp.Message)
	mcpCheck.Contains(t, string(resp.Detail), `"machineState":"removed"`)
	mcpCheck.Equal(t, opened, opens.Load(), "ownership must be checked on every call")
	for _, entry := range audit.Query(AuditQuery{MaxRows: 1000}) {
		mcpCheck.NotContains(t, entry.Detail, tlsMarker)
	}
}

type mcpTestCredentialVault struct {
	ext.RelayPlugin
	err error
}

func (v *mcpTestCredentialVault) UseMCPCredential(_ context.Context, member, ref, _ string) ([]byte, error) {
	if member != "user-alice" || ref != "fixture-ref" {
		return nil, ext.ErrMCPCredentialGone
	}
	if v.err != nil {
		return nil, v.err
	}
	return []byte("vault-fixture-marker"), nil
}

func TestMCPTenantLimits(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "mcp-vault-fixture"}}
	app, router, daemon := setupMCP(t, vault)
	app.cfg.SystemAdmins = []string{"user-alice"}
	app.mcp.resources = func() hostResources {
		return hostResources{MilliCores: 2000, MemMiB: 4096, MemKnown: true, CPUFrom: "quota"}
	}
	// Reuse the same database and decision store without a second fixture cleanup.
	pg := app.restartReceipts.(*mysqlRestartReceipts).pg
	ctx := dbpolicytest.FixtureContext(context.Background())
	t.Cleanup(func() {
		_, err := pg.db.ExecContext(ctx, "DELETE FROM mcp_call_counters")
		mcpCheck.NoError(t, err)
		_, err = pg.db.ExecContext(ctx, "DELETE FROM mcp_limit_settings")
		mcpCheck.NoError(t, err)
	})
	second := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example", SystemAdmins: []string{"user-alice"}}, zap.NewNop(),
		AppDeps{DB: pg, SecretBox: app.box, AgentDecisions: NewMysqlAgentDecisionStore(pg)})
	useTestWebAuthn(second, stubWebAuthn{})
	second.mcp.upstream.outbound = newMCPOutbound(func(string) func(netip.Addr) bool {
		return netip.Addr.IsLoopback
	}, nil, nil)
	second.mcp.resources = func() hostResources {
		return hostResources{MilliCores: 500, MemMiB: 1024, MemKnown: true, CPUFrom: "quota"}
	}
	secondRouter := gin.New()
	second.RegisterRoutes(secondRouter)
	otherDaemon := seedOwnedMachine(second, "user-alice", "m-mcp-fixture", "")
	mcpCheck.NoError(t, second.sessions.Start(wire.SessionStarted{SessionID: "s-limits-replica", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice", TUI: true}))
	const session = "s-mcp-fixture"
	audit := NewMemAudit(1000)
	app.audit = audit

	alice, bob, replica := relaytestHTTP(router, "alice"), relaytestHTTP(router, "bob"), relaytestHTTP(secondRouter, "alice")
	const limitsPath = "/v1/mcp/limits"
	read := func(c relaytest.Client) MCPLimitsView {
		t.Helper()
		r := c.Request("GET", limitsPath, nil)
		mcpCheck.Equal(t, 200, r.Code, r.Body.String())
		var v MCPLimitsView
		mcpCheck.NoError(t, json.Unmarshal(r.Body.Bytes(), &v))
		return v
	}
	put := func(c relaytest.Client, version int64, value wire.MCPLimitValues) *httptest.ResponseRecorder {
		t.Helper()
		return c.Request("PUT", limitsPath, gin.H{"version": version, "values": value})
	}
	set := func(value wire.MCPLimitValues) MCPLimitsView {
		t.Helper()
		r := put(alice, read(alice).Version, value)
		mcpCheck.Equal(t, 200, r.Code, r.Body.String())
		var v MCPLimitsView
		mcpCheck.NoError(t, json.Unmarshal(r.Body.Bytes(), &v))
		mcpCheck.Equal(t, value, v.Values)
		return v
	}
	count := func(where string) int {
		t.Helper()
		var rows int
		mcpCheck.NoError(t, pg.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_call_counters "+where).Scan(&rows))
		return rows
	}
	current := read(alice)
	mcpCheck.Equal(t, int64(0), current.Version)
	mcpCheck.Equal(t, wire.MCPLimitValues{}, current.Values)
	mcpCheck.Equal(t, wire.MCPLimitValues{MaxUserServices: 50, BindingCallsPerMin: 70, UserCallsPerMin: 150, UserCallsPerDay: 18000}, current.Recommended)
	mcpCheck.Equal(t, int64(2000), current.Basis.MilliCores)
	mcpCheck.Equal(t, new(int64(4096)), current.Basis.MemoryMiB)
	replicaView := read(replica)
	mcpCheck.Equal(t, wire.MCPLimitValues{MaxUserServices: 50, BindingCallsPerMin: 20, UserCallsPerMin: 30, UserCallsPerDay: 3500}, replicaView.Recommended)
	second.mcp.resources = func() hostResources { return hostResources{MilliCores: 4000, CPUFrom: "host"} }
	unknown := read(replica)
	mcpCheck.Equal(t, wire.MCPLimitValues{MaxUserServices: 20, BindingCallsPerMin: 150, UserCallsPerMin: 300, UserCallsPerDay: 36000}, unknown.Recommended)
	mcpCheck.Equal(t, (*int64)(nil), unknown.Basis.MemoryMiB)
	mcpCheck.Equal(t, wire.MCPLimitValues{}, unknown.Values)

	for _, r := range []*httptest.ResponseRecorder{bob.Request("GET", limitsPath, nil), put(bob, 0, wire.MCPLimitValues{})} {
		mcpCheck.Equal(t, 403, r.Code, r.Body.String())
		mcpCheck.Contains(t, r.Body.String(), "mcp_scope_forbidden")
	}
	mcpCheck.NotContains(t, bob.Request("GET", "/v1/mcp/effective", nil).Body.String(), "limitsManageable")
	mcpCheck.Contains(t, alice.Request("GET", "/v1/mcp/effective", nil).Body.String(), `"limitsManageable":true`)
	for _, identity := range []string{"agentCredential", "delegated"} {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("identity", ext.Principal{Actor: "user-alice"})
			if identity == "delegated" {
				c.Set("authMode", "delegated")
			} else {
				c.Set("agentCredential", true)
			}
		})
		r.GET(limitsPath, app.getMCPLimits)
		r.PUT(limitsPath, app.putMCPLimits)
		c := relaytestHTTP(r, "")
		denied := put(c, 0, wire.MCPLimitValues{MaxUserServices: 5})
		mcpCheck.Equal(t, 403, denied.Code, denied.Body.String())
		mcpCheck.Contains(t, denied.Body.String(), "user_identity_required")
		mcpCheck.Equal(t, int64(0), read(c).Version)
	}
	bad := put(alice, 0, wire.MCPLimitValues{MaxUserServices: 1001})
	mcpCheck.Equal(t, 400, bad.Code, bad.Body.String())
	mcpCheck.Contains(t, bad.Body.String(), `"field":"maxUserServices"`)

	fixture := &mcpTestCatalog{publicCatalog: true}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.rpc(w, r, "")
	}))
	t.Cleanup(upstream.Close)
	in := MCPServiceInput{Scope: "user", Name: "quota-alpha", DisplayName: "Quota A", Endpoint: upstream.URL, Auth: MCPAuthInput{Kind: "none"}}
	mcpTestService(t, router, "alice", in)
	other := in
	other.Name = "quota-beta"
	mcpTestService(t, router, "alice", other)
	tool := func(a *App, d *wsConn, sid, name string) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, a, d, sid, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: name + "__report_read"})
	}
	call := func(name string) wire.ActionToolResponse { return tool(app, daemon, session, name) }
	callReplica := func(name string) wire.ActionToolResponse { return tool(second, otherDaemon, "s-limits-replica", name) }
	ok := func(r wire.ActionToolResponse) {
		t.Helper()
		mcpCheck.Equal(t, wire.ActionToolStatusOK, r.Status, r.ErrorCode, r.Message)
	}
	callCount := func() int { fixture.mu.Lock(); defer fixture.mu.Unlock(); return len(fixture.headers) }
	for range 100 {
		ok(call(in.Name))
	}
	mcpCheck.Equal(t, 100, callCount())
	mcpCheck.Equal(t, 0, count(""))
	closed, err := sql.Open("mysql", mysqlDSN(t))
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, closed.Close())
	app.mcp.quota.db = closed
	ok(call(in.Name))
	mcpCheck.Equal(t, 101, callCount())
	app.mcp.quota.db = pg.db

	first := set(wire.MCPLimitValues{BindingCallsPerMin: 2})
	stale := put(replica, 0, wire.MCPLimitValues{BindingCallsPerMin: 3})
	mcpCheck.Equal(t, 409, stale.Code, stale.Body.String())
	mcpCheck.Contains(t, stale.Body.String(), "mcp_limits_stale")
	mcpCheck.Equal(t, first.Version, set(first.Values).Version)
	entries := audit.Query(AuditQuery{Kind: "mcp.limits.set", Limit: 10})
	mcpCheck.Len(t, entries, 1)
	mcpCheck.Contains(t, entries[0].Detail, `"before"`)
	mcpCheck.Contains(t, entries[0].Detail, `"after"`)

	refused := func(r wire.ActionToolResponse, window string) wire.MCPServicesDenied {
		t.Helper()
		mcpCheck.Equal(t, "mcp_rate_limited", r.ErrorCode, r.Message)
		var deny wire.MCPServicesDenied
		mcpCheck.NoError(t, json.Unmarshal(r.Detail, &deny))
		mcpCheck.Equal(t, window, deny.Window)
		mcpCheck.True(t, deny.RetryAfterSec > 0)
		return deny
	}
	ok(call(in.Name))
	ok(call(in.Name))
	before := callCount()
	refused(call(in.Name), "binding_minute")
	mcpCheck.Equal(t, before, callCount())

	set(wire.MCPLimitValues{UserCallsPerMin: 3})
	ok(call(in.Name))
	ok(call(in.Name))
	ok(callReplica(other.Name))
	refused(callReplica(other.Name), "user_minute")
	app.mcp.quota.db = closed
	before = callCount()
	mcpCheck.Equal(t, "mcp_quota_unavailable", call(in.Name).ErrorCode)
	mcpCheck.Equal(t, before, callCount())
	app.mcp.quota.db = pg.db

	set(wire.MCPLimitValues{UserCallsPerDay: 5})
	ok(call(in.Name))
	ok(call(in.Name))
	ok(callReplica(other.Name))
	set(wire.MCPLimitValues{})
	mcpCheck.Equal(t, 0, count("WHERE window_kind='day'"))
	ok(call(in.Name))
	mcpCheck.Equal(t, 0, count(""))
	set(wire.MCPLimitValues{UserCallsPerDay: 5})
	for range 4 {
		ok(call(in.Name))
	}
	ok(callReplica(other.Name))
	day := refused(callReplica(other.Name), "user_day")
	mcpCheck.Contains(t, day.Next, "小时后恢复")
	mcpCheck.Contains(t, day.Next, "MCP / Skills")
	var limited int
	mcpCheck.NoError(t, pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_calls WHERE session_id='s-limits-replica'
		AND member='user-alice' AND tool='report.read' AND risk='read' AND status='denied' AND code='mcp_rate_limited'`).Scan(&limited))
	mcpCheck.True(t, limited > 0)

	set(wire.MCPLimitValues{BindingCallsPerMin: 5, UserCallsPerMin: 200})
	for range 3 {
		ok(call(in.Name))
	}
	set(wire.MCPLimitValues{UserCallsPerMin: 200})
	mcpCheck.Equal(t, 0, count("WHERE window_kind='minute' AND service_id<>''"))
	mcpCheck.True(t, count("WHERE window_kind='minute' AND service_id=''") > 0)
	set(wire.MCPLimitValues{BindingCallsPerMin: 5, UserCallsPerMin: 200})
	for range 5 {
		ok(call(in.Name))
	}
	refused(call(in.Name), "binding_minute")

	set(wire.MCPLimitValues{MaxUserServices: 2})
	svc := in
	svc.Name, svc.Confirm = "quota-gamma", true
	r := alice.Request("POST", "/v1/mcp/services", svc)
	mcpCheck.Equal(t, 409, r.Code, r.Body.String())
	mcpCheck.Contains(t, r.Body.String(), "mcp_service_limit")
	set(wire.MCPLimitValues{MaxUserServices: 3})
	runCreates := func(user string) []int {
		t.Helper()
		results := make(chan int, 2)
		for i, c := range []relaytest.Client{relaytestHTTP(router, user), relaytestHTTP(secondRouter, user)} {
			go func() {
				next := svc
				next.Name += "-" + string(rune('a'+i))
				results <- c.Request("POST", "/v1/mcp/services", next).Code
			}()
		}
		have := []int{<-results, <-results}
		slices.Sort(have)
		return have
	}
	mcpCheck.Equal(t, []int{200, 409}, runCreates("alice"))
	mcpCheck.Equal(t, []int{200, 200}, runCreates("bob"))
	set(wire.MCPLimitValues{MaxUserServices: 1, BindingCallsPerMin: 1000, UserCallsPerMin: 1000, UserCallsPerDay: 1000})
	mcpCheck.Equal(t, 409, alice.Request("POST", "/v1/mcp/services", svc).Code)
	done := make(chan wire.ActionToolResponse, 40)
	for i := range 2 {
		go func() {
			for range 20 {
				if i == 0 {
					done <- call(in.Name)
				} else {
					done <- callReplica(other.Name)
				}
			}
		}()
	}
	for range 40 {
		ok(<-done)
	}

	set(wire.MCPLimitValues{})
	begin := read(alice)
	get := mcpTestCall(t, app, daemon, session, sessiontools.GetMCPLimits, gin.H{})
	ok(get)
	var mcpView MCPLimitsView
	mcpCheck.NoError(t, json.Unmarshal(get.Data, &mcpView))
	mcpCheck.Equal(t, begin, mcpView)
	preview := func(a *App, d *wsConn, sid string, version int64, values gin.H) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, a, d, sid, sessiontools.PreviewMCPLimitsChange, gin.H{"version": version, "values": values})
	}
	open := func(version int64, values gin.H) string {
		t.Helper()
		res := preview(app, daemon, session, version, values)
		ok(res)
		var card struct{ DecisionID string }
		mcpCheck.NoError(t, json.Unmarshal(res.Data, &card))
		mcpCheck.True(t, strings.HasPrefix(card.DecisionID, "mc_"))
		mcpCheck.Equal(t, 1, decisionNotices(t, app, "user-alice", card.DecisionID))
		return card.DecisionID
	}
	confirm := func(c relaytest.Client, id string) *httptest.ResponseRecorder {
		t.Helper()
		return c.Request("POST", "/v1/decisions/"+id+"/answer", gin.H{"answer": "confirm"})
	}
	id := open(begin.Version, gin.H{"userCallsPerMin": 5})
	mcpCheck.Equal(t, id, open(begin.Version, gin.H{"userCallsPerMin": 5, "userCallsPerDay": 0}))
	mcpCheck.Equal(t, begin, read(alice))
	mcpCheck.Contains(t, confirm(replica, id).Body.String(), `"status":"applied"`)
	mcpCheck.Contains(t, confirm(alice, id).Body.String(), `"status":"applied"`)
	after := read(alice)
	mcpCheck.Equal(t, begin.Version+1, after.Version)
	mcpCheck.Equal(t, wire.MCPLimitValues{UserCallsPerMin: 5}, after.Values)
	noChange := preview(app, daemon, session, after.Version, gin.H{"userCallsPerMin": 5})
	mcpCheck.Equal(t, "mcp_input_invalid", noChange.ErrorCode)

	id = open(after.Version, gin.H{"userCallsPerMin": 6})
	set(wire.MCPLimitValues{UserCallsPerMin: 7})
	stale = confirm(alice, id)
	mcpCheck.Equal(t, 409, stale.Code, stale.Body.String())
	mcpCheck.Contains(t, stale.Body.String(), "decision_stale")
	id = open(read(alice).Version, gin.H{"userCallsPerMin": 8})
	app.cfg.SystemAdmins = nil
	stale = confirm(alice, id)
	mcpCheck.Equal(t, 409, stale.Code, stale.Body.String())
	mcpCheck.Contains(t, stale.Body.String(), "decision_stale")
	app.cfg.SystemAdmins = []string{"user-alice"}
	mcpCheck.Equal(t, 7, read(alice).Values.UserCallsPerMin)

	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-limits-unattended", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice"}))
	mcpCheck.Equal(t, "mcp_attended_required", preview(app, daemon, "s-limits-unattended", read(alice).Version, gin.H{"userCallsPerMin": 9}).ErrorCode)
	bobDaemon := seedOwnedMachine(app, "user-bob", "m-mcp-bob", "")
	const bobSession = "s-mcp-bob"
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: bobSession, MachineID: "m-mcp-bob", Agent: "codex", StartedBy: "user-bob", TUI: true}))
	mcpCheck.Equal(t, "mcp_scope_forbidden", preview(app, bobDaemon, bobSession, read(alice).Version, gin.H{"userCallsPerMin": 9}).ErrorCode)
	set(wire.MCPLimitValues{})
	bobSvc := mcpTestService(t, router, "bob", in)
	mcpCheck.NotEmpty(t, bobSvc.ID)
	set(wire.MCPLimitValues{UserCallsPerDay: 1})
	ok(tool(app, bobDaemon, bobSession, in.Name))
	bobDay := refused(tool(app, bobDaemon, bobSession, in.Name), "user_day")
	mcpCheck.Contains(t, bobDay.Next, "小时后恢复")
	mcpCheck.NotContains(t, bobDay.Next, "MCP / Skills")
	set(wire.MCPLimitValues{})

	vaultSvc := in
	vaultSvc.Name, vaultSvc.Auth.Kind = "vault-report", "token"
	vaultUpstream := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(vaultUpstream.Close)
	vaultSvc.Endpoint, vaultSvc.Auth.TokenHeader = vaultUpstream.URL, "X-Fixture-Token"
	saved := mcpTestService(t, router, "alice", vaultSvc)
	path := "/v1/mcp/services/" + saved.ID + "/binding/token"
	mcpCheck.Equal(t, 404, replica.Request("GET", "/v1/mcp/credentials", nil).Code)
	mcpCheck.Equal(t, 404, alice.Request("GET", "/v1/mcp/credentials", nil).Code)
	bind := alice.Request("POST", path, gin.H{"credentialRef": "fixture-ref"})
	mcpCheck.Equal(t, 200, bind.Code, bind.Body.String())
	stored, err := app.mcp.store.getBinding(t.Context(), saved.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, stored.SecretCT, 0)
	mcpCheck.Equal(t, "fixture-ref", stored.CredentialRef)
	ok(call(vaultSvc.Name))
	fixture.mu.Lock()
	mcpCheck.Equal(t, "vault-fixture-marker", fixture.headers[len(fixture.headers)-1])
	fixture.mu.Unlock()
	vault.err = context.DeadlineExceeded
	mcpCheck.Equal(t, "mcp_vault_unreachable", call(vaultSvc.Name).ErrorCode)
	stored, err = app.mcp.store.getBinding(t.Context(), saved.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "authorized", stored.State)
	vault.err = ext.ErrMCPCredentialGone
	mcpCheck.Equal(t, "mcp_binding_expired", call(vaultSvc.Name).ErrorCode)
	stored, err = app.mcp.store.getBinding(t.Context(), saved.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "expired", stored.State)
	mcpCheck.NoError(t, app.revokeAccess(t.Context(), saved.ID, "user-alice", "user-admin"))
	mcpCheck.Equal(t, "mcp_access_revoked", call(vaultSvc.Name).ErrorCode)
	stored, err = app.mcp.store.getBinding(t.Context(), saved.ID, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "revoked", stored.State)

	calls := audit.Query(AuditQuery{Kind: "mcp.tool.call", Target: saved.ID, Limit: 20})
	mcpCheck.True(t, len(calls) > 0)
	mcpCheck.Contains(t, calls[0].Detail, `"egress":"relay"`)
	mcpCheck.Contains(t, calls[0].Detail, `"host":"127.0.0.1"`)
	mcpCheck.Contains(t, calls[0].Detail, `"respBytes":`)
	egresses := audit.Query(AuditQuery{Kind: "mcp.egress", Target: saved.ID, Limit: 20})
	mcpCheck.True(t, len(egresses) > 0)
	var purposes []string
	for _, entry := range egresses {
		var detail struct{ Purpose string }
		mcpCheck.NoError(t, json.Unmarshal([]byte(entry.Detail), &detail))
		purposes = append(purposes, detail.Purpose)
	}
	mcpCheck.True(t, slices.Contains(purposes, "check"))
	mcpCheck.True(t, slices.Contains(purposes, "catalog"))
	for _, entry := range audit.Query(AuditQuery{MaxRows: 1000}) {
		mcpCheck.NotContains(t, entry.Detail, "vault-fixture-marker")
	}
}

func TestMCPManagementDeclarationsMatchServer(t *testing.T) {
	jsonFields := func(v any) map[string]bool {
		fields := map[string]bool{}
		for _, f := range reflect.VisibleFields(reflect.TypeOf(v)) {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			fields[name] = true
		}
		return fields
	}
	service := jsonFields(mcpServiceChange{})
	delete(service, "limits")
	fields := jsonFields(ext.MCPScopeChange{})
	for _, tool := range sessiontools.MCPServiceTools() {
		props := tool.InputSchema["properties"].(map[string]any)
		switch tool.Name {
		case sessiontools.ListMCPServices, sessiontools.ListSkills:
			mcpCheck.NotEmpty(t, props["scopeId"].(map[string]any)["description"].(string))
		case sessiontools.CallMCPTool:
			mcpCheck.True(t, sessiontools.IsMCPManagementSurface(tool.Name))
			mcpCheck.Equal(t, 2, len(props))
		case sessiontools.PreviewMCPServiceChange, sessiontools.PreviewSkillChange:
			top := service
			if tool.Name == sessiontools.PreviewSkillChange {
				top = jsonFields(mcpSkillChange{})
			}
			for name := range props {
				if !top[name] {
					t.Errorf("%s exposes an unsupported parameter %s", tool.Name, name)
				}
			}
			change := props["change"].(map[string]any)["properties"].(map[string]any)
			got := map[string]bool{}
			for name, schema := range change {
				got[name] = true
				var zero any = ""
				if schema.(map[string]any)["type"] == "array" {
					zero = []string{}
				}
				raw, _ := json.Marshal(gin.H{"op": "publish", "scope": "user", "change": gin.H{name: zero}})
				mcpCheck.NoError(t, decodeActionArguments(raw, &mcpServiceChange{}))
			}
			mcpCheck.Equal(t, fields, got, tool.Name)
		}
	}
}

func TestVolcengineReads(t *testing.T) {
	data, err := os.ReadFile("testdata/ops-volcengine.json")
	mcpCheck.NoError(t, err)
	var fixtures map[string]json.RawMessage
	mcpCheck.NoError(t, json.Unmarshal(data, &fixtures))
	entry := opscatalog.Entry{
		ID: "volcengine", Hosts: []string{"open.volcengineapi.com", "billing.volcengineapi.com", "iam.volcengineapi.com", "ecs.ap-southeast-3.volcengineapi.com"},
		Regions: []string{"cn-beijing", "cn-shanghai", "cn-guangzhou", "cn-hongkong", "ap-southeast-1", "ap-southeast-3"},
	}
	cred, err := ext.NewOpsCredential(map[string][]byte{"access_key_id": []byte("fixture-ak"), "access_key_secret": []byte("fixture-sk")})
	mcpCheck.NoError(t, err)
	defer cred.Close()
	const zeroInstances = `{"Result":{"Instances":[],"NextToken":""}}`

	for _, tc := range []struct {
		name, badRegion, tool string
		withRows, missingECS  bool
	}{
		{name: "billing JSON including zero month", tool: "get_billing"},
		{name: "two projects in all six regions", tool: "list_resources"},
		{name: "cloud disk uses TotalCount and ECS counts all pages", tool: "list_resources", withRows: true},
		{name: "HTTP 200 metadata error makes one kind unreachable", tool: "list_resources", badRegion: "cn-shanghai"},
		{name: "missing ECS result makes servers unreachable", tool: "list_resources", missingECS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			requests := map[string]int{}
			connector := opsconn.For(entry, func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				auth := req.Header.Get("Authorization")
				action := query.Get("Action")
				status, body := http.StatusOK, ""
				switch action {
				case "QueryBalanceAcct", "ListBillOverviewByProd":
					if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" ||
						req.URL.Host != "billing.volcengineapi.com" || query.Get("Version") != "2022-01-01" || !strings.Contains(auth, "/cn-north-1/billing/request") {
						return nil, errors.New("wrong billing transport")
					}
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if action == "QueryBalanceAcct" {
						if string(raw) != `{}` {
							return nil, errors.New("unexpected balance request")
						}
						body = string(fixtures["balance"])
						break
					}
					var bill struct {
						BillPeriod    string
						Offset, Limit int
					}
					if json.Unmarshal(raw, &bill) != nil || bill.Offset != 0 || bill.Limit != 100 || query.Has("BillPeriod") {
						return nil, errors.New("invalid bill JSON parameters")
					}
					now := time.Now().UTC()
					switch bill.BillPeriod {
					case now.Format("2006-01"):
						body = string(fixtures["emptyBill"])
					case time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01"):
						body = string(fixtures["bill"])
					default:
						return nil, errors.New("incorrect billing period")
					}
				case "ListProjects":
					if req.Method != http.MethodGet || req.URL.Host != "iam.volcengineapi.com" || query.Get("Version") != "2021-08-01" || !strings.Contains(auth, "/cn-north-1/iam/request") {
						return nil, errors.New("wrong IAM transport")
					}
					switch query.Get("Offset") {
					case "0":
						body = `{"Result":{"Total":2,"Projects":[{"ProjectName":"lumenlan"}]}}`
					case "1":
						body = `{"Result":{"Total":2,"Projects":[{"ProjectName":"default"}]}}`
					}
				case "DescribeInstances", "DescribeVolumes", "DescribeSnapshots":
					scope := strings.Split(strings.SplitN(auth, ",", 2)[0], "/")
					if len(scope) != 5 || !slices.Contains(entry.Regions, scope[2]) {
						return nil, errors.New("wrong resource signing region")
					}
					region, service := scope[2], scope[3]
					params := query
					if action == "DescribeInstances" {
						if region == "ap-southeast-3" {
							if req.Method != http.MethodGet || req.URL.Host != "ecs.ap-southeast-3.volcengineapi.com" {
								return nil, errors.New("wrong Jakarta ECS endpoint")
							}
						} else {
							if req.Method != http.MethodPost || req.URL.Host != "open.volcengineapi.com" || req.ParseForm() != nil {
								return nil, errors.New("wrong ECS form transport")
							}
							params = req.PostForm
						}
						if service != "ecs" || params.Get("MaxResults") != "50" {
							return nil, errors.New("wrong ECS signing service or request size")
						}
						body = zeroInstances
						if tc.missingECS && region == "cn-shanghai" {
							body = `{"Result":{}}`
						}
						if tc.withRows && region == "cn-beijing" && params.Get("ProjectName") == "default" {
							if params.Get("NextToken") == "" {
								body = `{"Result":{"Instances":[{"InstanceId":"i-1"}],"NextToken":"page-two"}}`
							} else {
								body = `{"Result":{"Instances":[{"InstanceId":"i-2"}],"NextToken":""}}`
							}
						}
					} else {
						if req.Method != http.MethodGet || service != "storage_ebs" || req.URL.Host != "open.volcengineapi.com" ||
							query.Get("PageNumber") != "1" || query.Get("PageSize") != "50" {
							return nil, errors.New("wrong cloud storage GET transport")
						}
						body = string(fixtures["disk"])
						switch {
						case action == "DescribeSnapshots" && region == "cn-beijing":
							status, body = http.StatusBadRequest, string(fixtures["snapshotNotActivated"])
						case action == "DescribeVolumes" && region == tc.badRegion:
							body = string(fixtures["diskHTTP200Error"])
						case action == "DescribeVolumes" && tc.withRows && region == "cn-beijing" && params.Get("ProjectName") == "default":
							body = `{"Result":{"TotalCount":5,"Volumes":[{"VolumeId":"vol-fixture"}]}}`
						}
					}
					project := params.Get("ProjectName")
					if project != "default" && project != "lumenlan" {
						return nil, errors.New("missing resource project")
					}
					mu.Lock()
					requests[action+"/"+region+"/"+project]++
					mu.Unlock()
				}
				if body == "" {
					return nil, errors.New("no matching fixture")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			raw, err := connector.Call(t.Context(), cred, tc.tool, nil, "")
			mcpCheck.NoError(t, err)
			if tc.tool == "get_billing" {
				mcpCheck.Contains(t, string(raw), `"balance":{"amountMinor":7701,"currency":"CNY"}`)
				mcpCheck.Contains(t, string(raw), `"monthToDate":{"amountMinor":0,"currency":"CNY"}`)
				mcpCheck.Contains(t, string(raw), `"lastMonth":{"amountMinor":667,"currency":"CNY"}`)
				return
			}
			var got wire.OpsResources
			mcpCheck.NoError(t, json.Unmarshal(raw, &got))
			mcpCheck.Equal(t, 36, len(requests))
			mcpCheck.Equal(t, 3, len(got.Kinds))
			switch {
			case tc.badRegion != "":
				mcpCheck.Equal(t, "unreachable", got.Kinds[1].Status)
				if got.Kinds[1].Count != nil {
					t.Fatalf("unreachable disks have a count: %s", raw)
				}
			case tc.missingECS:
				mcpCheck.Equal(t, "unreachable", got.Kinds[0].Status)
				if got.Kinds[0].Count != nil {
					t.Fatalf("unreachable servers have a count: %s", raw)
				}
			case tc.withRows:
				mcpCheck.Contains(t, string(raw), `"kind":"server","status":"ok","count":2`)
				mcpCheck.Contains(t, string(raw), `"kind":"disk","status":"ok","count":5`)
				mcpCheck.Equal(t, 7, got.Total)
				mcpCheck.Equal(t, 2, requests["DescribeInstances/cn-beijing/default"])
				next, _ := json.Marshal(map[string]string{"cursor": got.Next})
				more, err := connector.Call(t.Context(), cred, tc.tool, next, "")
				mcpCheck.NoError(t, err)
				mcpCheck.Contains(t, string(more), `"id":"i-2"`)
				mcpCheck.Contains(t, string(more), `"id":"vol-fixture"`)
				mcpCheck.NotContains(t, string(more), `"id":"i-1"`)
			default:
				mcpCheck.Equal(t, 0, got.Total)
				mcpCheck.Contains(t, string(raw), `"kind":"server","status":"ok","count":0`)
				mcpCheck.Contains(t, string(raw), `"kind":"disk","status":"ok","count":0`)
			}
			mcpCheck.Equal(t, "not_activated", got.Kinds[2].Status)
			if got.Kinds[2].Count != nil {
				t.Fatalf("inactive snapshot has a count: %s", raw)
			}
		})
	}
}
