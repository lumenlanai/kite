package relay

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var updateAppLifecycle = flag.Bool("update", false, "update app lifecycle response goldens")

func TestDelegatedLifecycleCoreResponseSnapshots(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "照野会话")
	router := coreLifecycleRouter(a, Identity{Actor: "userA", Kind: credentialWeb})
	routes := []struct {
		name, method, path string
		body               any
	}{
		{"tasks", "GET", "/v1/tasks?state=open", nil}, {"dossier", "GET", "/v1/tasks/" + id + "/dossier", nil}, {"files", "GET", "/v1/tasks/" + id + "/files", nil}, {"docs", "GET", "/v1/tasks/" + id + "/docs?path=" + "目标.md", nil}, {"start-plan", "POST", "/v1/tasks/" + id + "/start-plan", map[string]any{"machineId": "m1", "workspace": "~/work", "agent": "claude"}}, {"end-preview", "GET", "/v1/tasks/" + id + "/end-preview", nil}, {"projects", "GET", "/v1/memory/facts", nil},
		{"dossier-overview", "GET", "/v1/tasks/" + id + "/dossier?view=overview", nil},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			w := lifecycleRequest(router, route.method, route.path, route.body)
			wantStatus := http.StatusOK
			var got map[string]any
			if w.Code != wantStatus || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("read %d (want %d): %s", w.Code, wantStatus, w.Body.String())
			}
			switch route.name {
			case "dossier-overview":
				for _, key := range []string{"log", "todos", "digest"} {
					if _, present := got[key]; present {
						t.Errorf("overview includes %q", key)
					}
				}
				for _, key := range []string{"criteria", "docsStamp", "dossier"} {
					if _, present := got[key]; !present {
						t.Errorf("overview missing %q", key)
					}
				}
			default:
				raw, _ := json.Marshal(got)
				text := strings.ReplaceAll(string(raw), id, "tk_fixture")
				text = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z`).ReplaceAllString(text, "2026-11-16T00:00:00Z")
				text = regexp.MustCompile(`[0-9a-f]{64}`).ReplaceAllString(text, "fixture_digest")
				text = regexp.MustCompile(`d1:[0-9]+:`).ReplaceAllString(text, "d1:0:")
				p := filepath.Join("testdata", "app-lifecycle", route.name+".json")
				want := []byte(text + "\n")
				if *updateAppLifecycle {
					if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
						t.Fatal(e)
					}
					if e := os.WriteFile(p, want, 0644); e != nil {
						t.Fatal(e)
					}
				} else {
					b, e := os.ReadFile(p)
					if e != nil || !bytes.Equal(b, want) {
						t.Fatalf("golden %s differs; generate with -update: %s (%v)", p, want, e)
					}
				}
			}
		})
	}
}
