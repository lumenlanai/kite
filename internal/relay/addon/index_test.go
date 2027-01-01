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
	fetch := func(body []byte) *addon.Index {
		t.Helper()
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
		return index
	}
	index := fetch(body)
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
	// on what the same package says. The manifest digests are the registered ones.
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
	real := []struct{ name, version, protocol, manifest, said string }{
		{"aliyun", "1.5.0", "1.3", "3086d23a3721b2c6bef7b538cc32d7b0902a87680970b68140da07a95c4f8bb7",
			"阿里云 ops app=false connects=true kite [] icon="},
		{"office-preview", "1.0.0", "1.5", "65ba43c3739d6778172fed3c4221d1c32bebd53d0ec50faf9dcb84cb9cb746b1",
			"文档预览 other app=true connects=false  [.docx .pptx .xlsx] icon=bad7a70ee6cbad798c37ae5dd832d90e4ef021c36fe17ae90b3dfba06b7c626a"},
		{"postmark", "1.0.0", "1.0", "fda85c1dc753dd5e812848d65bd356c8facd3937690edc5b40f2fbb568c1d966",
			"Postmark ops app=false connects=true kite [] icon="},
	}
	var releases []string
	for _, r := range real {
		releases = append(releases, fmt.Sprintf(`{"name":%q,"version":%q,"protocol":%q,"source":"official","manifestSha256":%q,
			"artifacts":[{"platform":"any","url":"https://plugins.lumenlan.com/v1/packages/%s/%s/p.zip","sha256":%q}]}`,
			r.name, r.version, r.protocol, r.manifest, r.name, r.version, digest))
	}
	summaries, err := json.Marshal(sample.Summaries)
	if err != nil {
		t.Fatal(err)
	}
	listed := fetch([]byte(`{"plugins":[` + strings.Join(releases, ",") + `],"summaries":` + string(summaries) + `}`))
	for _, r := range real {
		said, found := listed.Summary(r.name, r.version)
		icon := ""
		if said.Icon != nil {
			icon = said.Icon.SHA256
		}
		if got := fmt.Sprintf("%s %s app=%t connects=%t %s %v icon=%s", said.DisplayName.ZH, said.Category, said.App,
			said.Connects, said.OpsSource, said.FileExtensions, icon); !found || got != r.said {
			t.Fatalf("%s: %v %s", r.name, found, got)
		}
		file := sample.Details[said.DetailSHA256]
		var detail addon.Detail
		if err := json.Unmarshal([]byte(file), &detail); err != nil || fmt.Sprintf("%x", sha256.Sum256([]byte(file))) != said.DetailSHA256 ||
			fmt.Sprintf("%x", sha256.Sum256([]byte(detail.Plugin))) != r.manifest {
			t.Fatalf("%s: detail or manifest digest, %v", r.name, err)
		}
		manifest, err := addon.Parse([]byte(detail.Plugin), []byte(detail.MCP))
		if err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		if options := fmt.Sprint(manifest.RunOptions("official")); options != "[machine cloud]" {
			t.Fatalf("%s: run options %s", r.name, options)
		}
		manifest.Icon = said.Icon
		built := manifest.Summary("official")
		built.DetailSHA256 = said.DetailSHA256
		if !reflect.DeepEqual(built, said) {
			t.Fatalf("%s: core says %+v, directory says %+v", r.name, built, said)
		}
	}
}
