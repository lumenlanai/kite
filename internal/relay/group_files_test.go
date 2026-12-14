package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/objectstore"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

const groupTestS3Secret = "test-only-group-object-store-secret"

func groupTestMySQL(t *testing.T) *MySQLStore {
	t.Helper()
	pg, done := openTestMySQL(t, relaytest.RequireMySQLDSN(t))
	t.Cleanup(done)
	return pg
}

func groupFileTestStore(t *testing.T, backend string) (ext.ObjectStore, *httptest.Server) {
	t.Helper()
	if backend == "local" {
		store, err := objectstore.NewLocal(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return store, nil
	}
	const bucket = "kite-test"
	mem := s3mem.New()
	if err := mem.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gofakes3.New(mem).Server())
	t.Cleanup(server.Close)
	store, err := objectstore.NewS3(objectstore.S3Options{
		Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: bucket, Region: "us-east-1",
		AccessKeyID: "kite-test", SecretAccessKey: groupTestS3Secret, PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, server
}

type groupMCPResult struct {
	StructuredContent json.RawMessage         `json:"structuredContent"`
	Content           []struct{ Text string } `json:"content"`
	IsError           bool                    `json:"isError"`
}

func (f groupHTTPFixture) tool(actor, name string, args any) groupMCPResult {
	f.t.Helper()
	response := f.request(actor, http.MethodPost, "/v1/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	var envelope struct {
		Result *groupMCPResult
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &envelope) != nil || envelope.Result == nil {
		f.t.Fatalf("%s returned %d: %s", name, response.Code, response.Body)
	}
	return *envelope.Result
}

func (f groupHTTPFixture) toolOK(name string, args, out any) {
	f.t.Helper()
	result := f.tool(groupTestOwner, name, args)
	if result.IsError {
		f.t.Fatalf("%s returned %s (%+v)", name, result.StructuredContent, result.Content)
	}
	if out != nil {
		if len(result.Content) == 0 {
			f.t.Fatalf("%s returned no content", name)
		}
		if err := json.Unmarshal([]byte(result.Content[0].Text), out); err != nil {
			f.t.Fatalf("%s: decode %q: %v", name, result.Content[0].Text, err)
		}
	}
}

func (f groupHTTPFixture) toolError(actor, name string, args any, code string) {
	f.t.Helper()
	result := f.tool(actor, name, args)
	var payload struct{ Code string }
	if !result.IsError || json.Unmarshal(result.StructuredContent, &payload) != nil || payload.Code != code {
		f.t.Fatalf("%s returned %s (%+v), want %s", name, result.StructuredContent, result.Content, code)
	}
}

func TestGroupFilesAppendOnlyAndSearch(t *testing.T) {
	for _, repository := range []string{"memory", "mysql"} {
		t.Run(repository, func(t *testing.T) {
			for _, backend := range []string{"local", "s3"} {
				t.Run(backend, func(t *testing.T) {
					core, logs := observer.New(zap.DebugLevel)
					store, server := groupFileTestStore(t, backend)
					deps := AppDeps{ObjectStore: store}
					if repository == "mysql" {
						deps.DB = groupTestMySQL(t)
					}
					app := NewAppWithDeps(&Config{}, zap.New(core), deps)
					daemon := seedOwnedMachine(app, groupTestOwner, "group-files-machine", "")
					seedTUISession(t, app, "group-files-machine", "group-files-a", "claude-code")
					seedTUISession(t, app, "group-files-machine", "group-files-b", "codex")
					outsiderSession := "group-files-outsider-" + repository + "-" + backend
					seedTUISession(t, app, "group-files-machine", outsiderSession, "claude-code")
					api := groupHTTPFor(t, app)
					group := api.create("group-files-a", "group-files-b")
					memberIDs := map[string]string{}
					for _, member := range group.Members {
						memberIDs[member.SessionID] = member.MemberID
					}
					for _, sid := range []string{"group-files-a", "group-files-b"} {
						_, err := app.groupSetNickname(t.Context(), groupCaller{Owner: groupTestOwner, SessionID: sid}, group.GroupID, sid)
						mcpCheck.NoError(t, err)
						out := mcpTestCall(t, app, daemon, sid, "kite_group_say", map[string]any{
							"groupId": group.GroupID, "text": "需要留存的讨论", "idempotencyKey": group.GroupID + "-file-search-" + sid,
						})
						if out.Status != wire.ActionToolStatusOK {
							t.Fatalf("member %s could not speak: %+v", sid, out)
						}
					}
					var search struct {
						Messages []wire.GroupMessageView
					}
					api.toolOK("kite_group_read_messages", map[string]any{
						"groupId": group.GroupID, "query": "留存", "memberId": memberIDs["group-files-b"],
					}, &search)
					if len(search.Messages) != 1 || search.Messages[0].AuthorMemberID != memberIDs["group-files-b"] {
						t.Fatalf("filtered search = %+v", search.Messages)
					}
					var page struct {
						Messages   []wire.GroupMessageView
						NextBefore uint64
					}
					api.toolOK("kite_group_read_messages", map[string]any{"groupId": group.GroupID, "query": "留存", "limit": 1}, &page)
					if len(page.Messages) != 1 || page.NextBefore != page.Messages[0].Seq {
						t.Fatalf("first search page = %+v", page)
					}
					newest := page.Messages[0].Seq
					api.toolOK("kite_group_read_messages", map[string]any{
						"groupId": group.GroupID, "query": "留存", "limit": 1, "beforeSeq": page.NextBefore,
					}, &page)
					if len(page.Messages) != 1 || page.Messages[0].Seq >= newest || page.NextBefore != 0 {
						t.Fatalf("second search page = %+v", page)
					}

					const path = "证据.md"
					const first = "第一版证据"
					const second = "第二版证据"
					put := func(content, key string, expected int) map[string]any {
						return map[string]any{
							"groupId": group.GroupID, "path": path, "content": content,
							"expectedVersion": expected, "idempotencyKey": group.GroupID + "-" + key,
						}
					}
					read := func(version int) map[string]any {
						return map[string]any{"groupId": group.GroupID, "path": path, "version": version}
					}
					var v1, v2, replay wire.GroupFileView
					api.toolOK("kite_group_put_file", put(first, "file-first", 0), &v1)
					api.toolOK("kite_group_put_file", put(second, "file-second", 1), &v2)
					api.toolOK("kite_group_put_file", put(second, "file-repeat", 2), &replay)
					if v1.Version != 1 || v2.Version != 2 || replay.Version != v2.Version || v1.Sha256 == v2.Sha256 {
						t.Fatalf("versions = %+v, %+v, %+v", v1, v2, replay)
					}
					files, err := app.groups.store.files(t.Context(), groupTestOwner, group.GroupID, groupFileQuery{Path: path, Version: 1, Limit: 1})
					if err != nil || len(files) != 1 {
						t.Fatalf("metadata = %+v, err=%v", files, err)
					}
					if bytes, err := store.Get(t.Context(), files[0].Key); err != nil || string(bytes) != first {
						t.Fatalf("object storage body = %q, err=%v", bytes, err)
					}
					for version, want := range map[int]string{1: first, 2: second} {
						var doc struct{ Text string }
						api.toolOK("kite_group_read_file", read(version), &doc)
						if doc.Text != want {
							t.Fatalf("version %d = %q, want %q", version, doc.Text, want)
						}
					}
					api.toolError(groupTestOwner, "kite_group_put_file", put("冲突", "file-stale", 1), "conflict")
					api.toolError(groupTestOwner, "kite_group_put_file",
						put("-----BEGIN RSA PRIVATE KEY-----\nCANARY\n-----END RSA PRIVATE KEY-----", "file-secret-form", 2), "secret_like_content")
					api.toolError("different-owner", "kite_group_read_file", read(1), "group_not_found")
					api.toolError("different-owner", "kite_group_read_messages", map[string]any{"groupId": group.GroupID}, "group_not_found")
					contentURL := "/v1/groups/" + group.GroupID + "/files/content?" + url.Values{"path": {path}, "version": {"1"}}.Encode()
					response := api.request(groupTestOwner, http.MethodGet, contentURL, nil)
					if response.Code != http.StatusOK || response.Body.String() != first ||
						response.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
						t.Fatalf("read content returned %d: %s", response.Code, response.Body)
					}
					missingQuery := url.Values{"path": {"missing.md"}, "version": {"1"}}.Encode()
					missing := api.request(groupTestOwner, http.MethodGet, "/v1/groups/"+group.GroupID+"/files/content?"+missingQuery, nil)
					if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), "doc_not_found") {
						t.Fatalf("missing version returned %d: %s", missing.Code, missing.Body)
					}
					outsider := seedManagementCredential(t, app, agentCredential{
						ID: "session:" + outsiderSession, Owner: groupTestOwner, Scopes: []string{"machines.read"}, Source: "session",
					})
					scoped := seedManagementCredential(t, app, agentCredential{
						ID: "ac_group_scope_" + repository + "_" + backend, Owner: groupTestOwner, Scopes: []string{"machines.read"}, Machines: []string{"group-files-machine"},
					})
					for _, request := range []struct {
						actor, code string
						status      int
					}{
						{"different-owner", "group_not_found", http.StatusNotFound},
						{outsider, "not_group_member", http.StatusForbidden},
						{scoped, "scope_denied", http.StatusForbidden},
					} {
						got := api.request(request.actor, http.MethodGet, contentURL, nil)
						var body struct{ Error string }
						if got.Code != request.status || json.Unmarshal(got.Body.Bytes(), &body) != nil || body.Error != request.code {
							t.Fatalf("read content returned %d: %s, want %s", got.Code, got.Body, request.code)
						}
					}

					for _, invalidPath := range []string{"发言/1.md", "folder/../escape.md"} {
						args := put("非法路径", "file-invalid-"+invalidPath, 0)
						args["path"] = invalidPath
						api.toolError(groupTestOwner, "kite_group_put_file", args, "doc_path_invalid")
					}
					if server != nil {
						for _, entry := range logs.All() {
							rendered, err := json.Marshal(entry.ContextMap())
							if err != nil {
								t.Fatal(err)
							}
							if strings.Contains(entry.Message+string(rendered), groupTestS3Secret) {
								t.Fatal("object store credential appeared in the relay log")
							}
						}
						server.Close()
						api.toolError(groupTestOwner, "kite_group_read_file", read(2), "object_store_unavailable")
						api.toolError(groupTestOwner, "kite_group_put_file", put("第三版证据", "file-down", 2), "object_store_unavailable")
						files, err := app.groups.store.files(t.Context(), groupTestOwner, group.GroupID, groupFileQuery{Path: path, Limit: 10})
						if err != nil || len(files) != 2 {
							t.Fatalf("metadata after store outage: %+v, err=%v", files, err)
						}
					}
				})
			}
		})
	}
}
