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
	"time"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestCloudflareOriginTools(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "cloudflare-origin-fixture"}}
	app, router, daemon := setupMCP(t, vault)
	web := relaytestHTTP(router, "alice")
	settings := map[string]string{"ssl": "full", "tls_client_auth": "off", "always_use_https": "off"}
	var patches, reads, certificates int
	var dnsDeletes, domainDeletes int
	recordID, recordContent, recordStatus := "record-fixture", "192.0.2.1", http.StatusOK
	domainExists := true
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
		if req.URL.Hostname() == "api.postmarkapp.com" {
			switch req.Method + " " + req.URL.Path {
			case "GET /domains":
				return reply(http.StatusOK, `{"TotalCount":1,"Domains":[{"ID":42,"Name":"mail.example.test"}]}`)
			case "GET /domains/42":
				if !domainExists {
					return reply(http.StatusNotFound, `{"ErrorCode":701}`)
				}
				return reply(http.StatusOK, `{"ID":42,"Name":"mail.example.test","DKIMTextValue":"verification-fixture"}`)
			case "DELETE /domains/42":
				domainDeletes++
				domainExists = false
				return reply(http.StatusNoContent, "")
			}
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
		case "GET " + zone + "/dns_records/record-fixture":
			if recordStatus != http.StatusOK {
				return reply(recordStatus, `{"success":false}`)
			}
			return ok(fmt.Sprintf(`{"id":%q,"zone_id":"zone-fixture","name":"www.example.test","type":"A","content":%q}`, recordID, recordContent))
		case "DELETE " + zone + "/dns_records/record-fixture":
			dnsDeletes++
			return ok(`{"id":"record-fixture"}`)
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

	dns := gin.H{"zoneId": "zone-fixture", "recordId": "record-fixture"}
	first := call("delete_dns_record", dns)
	mcpCheck.Contains(t, string(first.Data), `"name":"www.example.test"`)
	mcpCheck.Contains(t, string(first.Data), "192.0.2.1")
	mcpCheck.Equal(t, 0, dnsDeletes)
	recordContent = "192.0.2.2"
	mcpCheck.Contains(t, confirm(first), "ops_preview_stale")
	mcpCheck.Equal(t, 0, dnsDeletes)
	changed := call("delete_dns_record", dns)
	recordID = "other-record"
	mcpCheck.Contains(t, confirm(changed), "ops_preview_stale")
	mcpCheck.Equal(t, 0, dnsDeletes)
	mcpCheck.Equal(t, "ops_upstream_rejected", call("delete_dns_record", dns).ErrorCode)
	recordID = "record-fixture"
	missing := call("delete_dns_record", dns)
	recordStatus = http.StatusNotFound
	mcpCheck.Contains(t, confirm(missing), "ops_preview_stale")
	mcpCheck.Equal(t, 0, dnsDeletes)
	recordStatus = http.StatusOK
	mcpCheck.Contains(t, confirm(call("delete_dns_record", dns)), `"status":"succeeded"`)
	mcpCheck.Equal(t, 1, dnsDeletes)

	postmark := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "postmark", Scope: "user",
		Fields: map[string]string{"token": "postmark-fixture"}, IdempotencyKey: "postmark-delete"})
	mcpCheck.Equal(t, http.StatusOK, postmark.Code, postmark.Body.String())
	var mail wire.OpsConnection
	mcpCheck.NoError(t, json.Unmarshal(postmark.Body.Bytes(), &mail))
	listMail := func(args string) wire.ActionToolResponse {
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
			wire.MCPServicesCall{Name: "postmark__list_resources", Arguments: json.RawMessage(args)})
	}
	for _, args := range []string{`{}`, `{"kind":""}`, `{"kind":"mail_domain"}`} {
		mcpCheck.Contains(t, string(listMail(args).Data), `"name":"mail.example.test"`)
	}
	for field, args := range map[string]string{"kind": `{"kind":"domains"}`, "cursor": `{"cursor":"bad"}`} {
		result := listMail(args)
		mcpCheck.Equal(t, "mcp_input_invalid", result.ErrorCode)
		mcpCheck.Contains(t, string(result.Detail), `"field":"`+field+`"`)
	}
	bad := web.Request(http.MethodGet, "/v1/ops/connections/"+mail.ServiceID+"/resources?kind=domains", nil)
	mcpCheck.Equal(t, http.StatusBadRequest, bad.Code, bad.Body.String())
	mcpCheck.Contains(t, bad.Body.String(), `"field":"kind"`)
	mailArgs := gin.H{"serviceId": mail.ServiceID, "tool": "delete_domain", "arguments": gin.H{"domainId": 42}, "idempotencyKey": "mail-delete-row"}
	row := web.Request(http.MethodPost, "/v1/ops/calls", mailArgs)
	mcpCheck.Equal(t, http.StatusOK, row.Code, row.Body.String())
	var pre struct{ Call wire.OpsCallView }
	mcpCheck.NoError(t, json.Unmarshal(row.Body.Bytes(), &pre))
	mcpCheck.Contains(t, row.Body.String(), `"name":"mail.example.test"`)
	mcpCheck.NotContains(t, row.Body.String(), "verification-fixture")
	mcpCheck.Equal(t, 0, domainDeletes)
	app.sweepOpsCalls(t.Context(), time.Time{})
	pending, err := app.opsCalls().get(t.Context(), pre.Call.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "awaiting_confirmation", pending.Status)
	mailConfirmed := web.Request(http.MethodPost, "/v1/ops/calls/"+pre.Call.CallID+"/confirm", gin.H{"previewHash": pre.Call.Preview.PreviewHash})
	mcpCheck.Contains(t, mailConfirmed.Body.String(), `"status":"succeeded"`)
	mcpCheck.Equal(t, 1, domainDeletes)
	replay := web.Request(http.MethodPost, "/v1/ops/calls", mailArgs)
	mcpCheck.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	mcpCheck.Contains(t, replay.Body.String(), pre.Call.CallID)
	mcpCheck.Contains(t, replay.Body.String(), `"status":"done"`)
	mcpCheck.Equal(t, 1, domainDeletes)

	useTestWebAuthn(app, managementWebIdentity{})
	app.delegatedPolicy = managementDelegatedPolicy{scopes: []string{"kite:mcp.operate"}}
	client := relaytestHTTP(router, "delegated-alice")
	invalid := client.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": gin.H{"name": sessiontools.CallMCPTool, "arguments": gin.H{"name": "postmark__list_resources", "arguments": gin.H{"cursor": "bad"}}}})
	mcpCheck.Equal(t, http.StatusOK, invalid.Code, invalid.Body.String())
	mcpCheck.Contains(t, invalid.Body.String(), `"field":"cursor"`)
}
