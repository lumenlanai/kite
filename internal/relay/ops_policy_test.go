package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestOpsPolicyGatesAgents(t *testing.T) {
	app, router, daemon := setupMCP(t)
	web := relaytestHTTP(router, "alice")
	const session = "s-mcp-fixture"
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		var body string
		switch req.PostForm.Get("Action") {
		case "DescribeInstances":
			body = `{"TotalCount":1,"Instances":{"Instance":[{"InstanceId":"i-fixture","InstanceName":"Fixture","Status":"Stopped","InstanceType":"ecs.e-c1m1.large","ImageId":"ubuntu-fixture","ZoneId":"cn-hangzhou-h"}]}}`
		case "DescribePrice":
			body = `{"PriceInfo":{"Price":{"TradePrice":1.23,"Currency":"CNY"}}}`
		default:
			body = `{"Success":true,"Data":{"AvailableAmount":"200.00","Currency":"CNY"}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "aliyun", Scope: "user",
		Fields: map[string]string{"access_key_id": "ops-policy-fixture", "access_key_secret": "policy-fixture-secret"}, IdempotencyKey: "ops-policy"})
	mcpCheck.Equal(t, 200, added.Code, added.Body.String())
	var service struct{ ServiceID string }
	mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &service))
	mcpCheck.NotEmpty(t, service.ServiceID)
	path := "/v1/ops/connections/" + service.ServiceID + "/policy"
	deniedPolicy := gin.H{"read": "off", "write": "off", "cost": "off", "delete": "off", "unrated": "off"}
	saved := web.Request(http.MethodPatch, path, gin.H{"policy": deniedPolicy, "idempotencyKey": "deny-agents"})
	if saved.Code != 200 {
		t.Errorf("policy update: want 200, got %d: %s", saved.Code, saved.Body.String())
	}
	frame := func(name string, args any) wire.ActionToolResponse {
		return mcpTestCall(t, app, daemon, session, name, args)
	}
	cost := wire.MCPServicesCall{Name: "aliyun__start_server", Arguments: json.RawMessage(`{"region":"cn-hangzhou","instanceId":"i-fixture"}`)}
	t.Run("session cost", func(t *testing.T) {
		got := frame(wire.MethodMCPServicesCall, cost)
		mcpCheck.Equal(t, "ops_not_allowed", got.ErrorCode, got.Message)
		list := frame(wire.MethodMCPServicesList, nil)
		mcpCheck.NotContains(t, string(list.Data), "aliyun__start_server")
	})
	t.Run("overview", func(t *testing.T) {
		got := frame(sessiontools.GetOpsOverview, gin.H{})
		mcpCheck.Contains(t, string(got.Data), `"access":"not_allowed"`)
		mcpCheck.NotContains(t, string(got.Data), `"billing":`)
		mcpCheck.NotContains(t, string(got.Data), `"resources":`)
	})
	t.Run("resources", func(t *testing.T) {
		got := frame(sessiontools.ListOpsResources, gin.H{"serviceId": service.ServiceID})
		mcpCheck.Contains(t, string(got.Data), `"access":"not_allowed"`)
		mcpCheck.Contains(t, string(got.Data), `"rows":[]`)
		mcpCheck.NotContains(t, string(got.Data), "i-fixture")
	})
	t.Run("web", func(t *testing.T) {
		resources := web.Request(http.MethodGet, "/v1/ops/connections/"+service.ServiceID+"/resources", nil)
		mcpCheck.Equal(t, 200, resources.Code, resources.Body.String())
		mcpCheck.Contains(t, resources.Body.String(), "i-fixture")
		call := web.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": service.ServiceID, "tool": "start_server", "arguments": cost.Arguments})
		mcpCheck.Equal(t, 200, call.Code, call.Body.String())
		mcpCheck.Contains(t, call.Body.String(), `"status":"needs_confirmation"`)
	})
}
