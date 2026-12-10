package relay

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

func TestCloudflareOriginTools(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "cloudflare-origin-fixture"}}
	app, router, daemon := setupMCP(t, vault)
	web := relaytestHTTP(router, "alice")
	settings := map[string]string{"ssl": "full", "tls_client_auth": "off", "always_use_https": "off"}
	var patches, reads, certificates int
	var deny, drift bool
	const zone = "/client/v4/zones/zone-fixture"
	const cert = `{"id":"cert-fixture","hostnames":["core.example.test"],"certificate":"public-fixture","expires_on":"2041-12-07 00:00:00 +0000 UTC"}`
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		reply := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		ok := func(body string) (*http.Response, error) {
			return reply(http.StatusOK, `{"success":true,"result":`+body+`}`)
		}
		setting := ""
		for _, testZone := range []string{zone, "/client/v4/zones/zone-drift", "/client/v4/zones/zone-denied"} {
			if value, found := strings.CutPrefix(req.URL.Path, testZone+"/settings/"); found {
				setting = value
				break
			}
		}
		if setting != "" {
			switch req.Method {
			case http.MethodPatch:
				patches++
				if deny {
					return reply(http.StatusBadRequest, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`)
				}
				var payload map[string]string
				if json.NewDecoder(req.Body).Decode(&payload) != nil || len(payload) != 1 || payload["value"] == "" {
					return nil, fmt.Errorf("bad setting payload for %s", setting)
				}
				if !drift {
					settings[setting] = payload["value"]
				}
				return ok(fmt.Sprintf(`{"id":%q,"value":%q}`, setting, payload["value"]))
			case http.MethodGet:
				reads++
				return ok(fmt.Sprintf(`{"id":%q,"value":%q}`, setting, settings[setting]))
			}
		}
		switch req.Method + " " + req.URL.Path {
		case "GET /client/v4/user/tokens/verify":
			return ok(`{"status":"active"}`)
		case "GET /client/v4/zones":
			return ok(`[{"id":"zone-fixture","name":"example.test","status":"active"}]`)
		case "GET " + zone:
			return ok(`{"id":"zone-fixture","name":"example.test","status":"active"}`)
		case "GET " + zone + "/ssl/certificate_packs":
			return ok(`[{"id":"pack-fixture","type":"universal","status":"active"}]`)
		case "GET /client/v4/certificates":
			if req.URL.Query().Get("zone_id") != "zone-fixture" {
				return nil, fmt.Errorf("unexpected certificate list query")
			}
			return ok("[" + cert + "]")
		case "POST /client/v4/certificates":
			certificates++
			var payload map[string]json.RawMessage
			if json.NewDecoder(req.Body).Decode(&payload) != nil || len(payload) != 4 ||
				string(payload["request_type"]) != `"origin-ecc"` || string(payload["requested_validity"]) != "5475" ||
				string(payload["hostnames"]) != `["core.example.test"]` {
				return nil, fmt.Errorf("unexpected certificate request")
			}
			return ok(cert)
		case "GET /client/v4/certificates/cert-fixture":
			return ok(cert)
		case "DELETE /client/v4/certificates/cert-fixture":
			certificates++
			return ok(`{"id":"cert-fixture"}`)
		}
		return nil, fmt.Errorf("unexpected Cloudflare request %s %s", req.Method, req.URL.Path)
	})
	added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{
		CatalogID: "cloudflare", Scope: "user", Fields: map[string]string{"token": "fake"},
		IdempotencyKey: "cloudflare-origin-fixture",
	})
	if added.Code != http.StatusOK {
		t.Fatalf("add Cloudflare fixture: %d %s", added.Code, added.Body)
	}

	call := func(name string, arguments any) wire.ActionToolResponse {
		t.Helper()
		raw, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
			wire.MCPServicesCall{Name: "cloudflare__" + name, Arguments: raw})
	}
	confirm := func(reply wire.ActionToolResponse) string {
		t.Helper()
		var result struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		if reply.Status != wire.ActionToolStatusOK || json.Unmarshal(reply.Data, &result) != nil ||
			result.Structured.Preview == nil || result.Structured.CallID == "" {
			t.Fatalf("missing approval: %s %s", reply.Message, reply.Data)
		}
		r := web.Request(http.MethodPost, "/v1/ops/calls/"+result.Structured.CallID+"/confirm",
			gin.H{"previewHash": result.Structured.Preview.PreviewHash})
		return r.Body.String()
	}

	for _, enabled := range []bool{true, false} {
		want := "off"
		if enabled {
			want = "on"
		}
		out := confirm(call("set_origin_pull", gin.H{"zoneId": "zone-fixture", "enabled": enabled}))
		if settings["tls_client_auth"] != want || !strings.Contains(out, `"status":"succeeded"`) {
			t.Fatalf("setting did not reach global AOP: %s", out)
		}
	}
	if patches != 2 || reads != 2 {
		t.Fatalf("global AOP must PATCH and then GET for each change, got %d writes and %d reads", patches, reads)
	}
	drift = true
	out := confirm(call("set_origin_pull", gin.H{"zoneId": "zone-drift", "enabled": true}))
	mcpCheck.Contains(t, out, `"code":"ops_readback_mismatch"`)
	drift, deny = false, true
	out = confirm(call("set_origin_pull", gin.H{"zoneId": "zone-denied", "enabled": true}))
	mcpCheck.Contains(t, out, `"code":"ops_permission_denied"`)
	deny = false

	mcpCheck.Contains(t, confirm(call("set_ssl_mode", gin.H{"zoneId": "zone-fixture", "mode": "strict"})), `"status":"succeeded"`)
	redirect := call("set_always_use_https", gin.H{"zoneId": "zone-fixture", "enabled": true})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, redirect.Status, redirect.Message)
	mcpCheck.Equal(t, "on", settings["always_use_https"])
	view := call("get_zone_settings", gin.H{"zoneId": "zone-fixture"})
	for _, value := range []string{`"ssl":"strict"`, `"always_use_https":"on"`, `"tls_client_auth":"off"`, "pack-fixture"} {
		mcpCheck.Contains(t, string(view.Data), value)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{"core.example.test"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	csr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	mcpCheck.Contains(t, confirm(call("issue_origin_certificate", gin.H{"zoneId": "zone-fixture", "csr": csr,
		"hostnames": []string{"core.example.test"}, "validityDays": 5475})), `"status":"succeeded"`)
	mcpCheck.Contains(t, string(call("list_origin_certificates", gin.H{"zoneId": "zone-fixture"}).Data), "cert-fixture")
	mcpCheck.Contains(t, confirm(call("revoke_origin_certificate", gin.H{"certId": "cert-fixture"})), `"status":"succeeded"`)
	mcpCheck.Equal(t, 2, certificates)
}
