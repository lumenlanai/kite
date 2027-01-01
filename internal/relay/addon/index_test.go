package addon_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
)

type directory func(path string) []byte

func (d directory) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader(string(d(r.URL.Path))))}, nil
}

func TestIndexProtocolReleases15AndTriStateApp(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("ab", 32)
	release := func(name, protocol, extra string) string {
		return fmt.Sprintf(`{"name":%q,"version":"1.0.0","protocol":%q,"source":"official","manifestSha256":%q%s,
			"artifacts":[{"platform":"any","url":"https://plugins.lumenlan.com/v1/packages/%s/1.0.0/p.zip","sha256":%q}]}`,
			name, protocol, digest, extra, name, digest)
	}
	summary := func(name, app string) string {
		return fmt.Sprintf(`{"name":%q,"version":"1.0.0","displayName":{"zh":"名","en":"Name"},"description":{"zh":"","en":""},
			"category":"other","app":%s,"connects":false,"detailSha256":%q}`, name, app, digest)
	}
	body := []byte(`{"plugins":[` + release("unmarked", "1.4", "") + "," + release("listed-twice", "1.4", "") + `],
		"protocolReleases":{"1.5":[` + release("viewer", "1.5", `,"app":true,"fileExtensions":[".abc"]`) + "," +
		release("channel", "1.5", `,"app":false,"notifyEvents":["authz_pending"]`) + "," +
		release("listed-twice", "1.5", "") + "," + release("future", "1.7", "") + `],
		"1.6":[` + release("current", "1.6", `,"app":true,"fileExtensions":[".def"],"notifyEvents":["delegation_done"]`) + `]},
		"summaries":[` + summary("viewer", `true`) + "," + summary("channel", `"false"`) + `]}`)
	client := &http.Client{Transport: directory(func(path string) []byte {
		if !strings.HasSuffix(path, ".sig") {
			return body
		}
		sig, _ := json.Marshal(map[string]string{"keyId": "k", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body))})
		return sig
	})}
	index, err := addon.FetchIndex(t.Context(), client, "https://plugins.lumenlan.com/index.json",
		addonsig.KeySet{{ID: "k", Public: public}})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, r := range index.Plugins {
		app := "unsaid"
		if r.App != nil {
			app = fmt.Sprint(*r.App)
		}
		seen = append(seen, fmt.Sprint(r.Name, " ", app, " ", r.FileExtensions, r.NotifyEvents))
	}
	want := "unmarked unsaid [] []|viewer true [.abc] []|channel false [] [authz_pending]|current true [.def] [delegation_done]"
	if got := strings.Join(seen, "|"); got != want {
		t.Fatalf("releases = %s", got)
	}
	// A summary that does not parse costs only itself.
	viewer, said := index.Summary("viewer", "1.0.0")
	if _, broken := index.Summary("channel", "1.0.0"); broken || !said || !viewer.App || viewer.DetailSHA256 != digest {
		t.Fatalf("summaries: viewer %+v %v, channel %v", viewer, said, broken)
	}
	if current, ok := index.Release("current", "1.0.0"); !ok || current.Protocol != "1.6" {
		t.Fatalf("1.6 slot release = %+v, %v", current, ok)
	}
	if _, ok := index.Release("future", "1.0.0"); ok {
		t.Fatal("1.7 release must stay unsupported")
	}

	// The directory repository's rehearsal wrote these; both sides have to agree
	// on what the same package says.
	raw, err := os.ReadFile("testdata/directory-summaries.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Summaries []json.RawMessage
		Details   map[string]string
	}
	if err := json.Unmarshal(raw, &sample); err != nil || len(sample.Summaries) != 3 {
		t.Fatalf("sample: %v, %d summaries", err, len(sample.Summaries))
	}
	var listed addon.Index
	for _, entry := range sample.Summaries {
		var named addon.Summary
		if err := json.Unmarshal(entry, &named); err != nil {
			t.Fatal(err)
		}
		listed.Plugins = append(listed.Plugins, addon.Release{Name: named.Name, Version: named.Version})
	}
	listed.SetSummaries(sample.Summaries)
	for _, r := range listed.Plugins {
		said, found := listed.Summary(r.Name, r.Version)
		file := sample.Details[said.DetailSHA256]
		if !found || fmt.Sprintf("%x", sha256.Sum256([]byte(file))) != said.DetailSHA256 {
			t.Fatalf("%s: summary %v, detail digest", r.Name, found)
		}
		var detail addon.Detail
		if err := json.Unmarshal([]byte(file), &detail); err != nil {
			t.Fatal(err)
		}
		manifest, err := addon.Parse([]byte(detail.Plugin), []byte(detail.MCP))
		if err != nil {
			t.Fatalf("%s: %v", r.Name, err)
		}
		manifest.Icon = said.Icon
		built := manifest.Summary("official")
		built.DetailSHA256 = said.DetailSHA256
		if !reflect.DeepEqual(built, said) {
			t.Fatalf("%s: core says %+v, directory says %+v", r.Name, built, said)
		}
	}
}
