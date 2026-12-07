package filetransport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTaggedCacheUploadAndLegacyURL(t *testing.T) {
	for _, tagged := range []bool{false, true} {
		expected := ""
		fragment := ""
		if tagged {
			expected = CacheTagFragment
			fragment = "#" + CacheTagFragment
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-oss-tagging") != expected {
				t.Errorf("tag header=%q want %q", r.Header.Get("x-oss-tagging"), expected)
			}
			w.WriteHeader(200)
		}))
		req, err := http.NewRequestWithContext(context.Background(), "PUT", server.URL+fragment, strings.NewReader("cache"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := Do(server.Client(), req, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		server.Close()
	}
}
