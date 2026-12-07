package updatedownload

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackoffAndRestartBudget(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	key := "https://example.test/download/v1/daemon.exe"
	for i, delay := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 80 * time.Minute} {
		if err := Reserve(dir, key, now); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
		// Every call reloads from disk, as a fresh daemon would.
		if err := Reserve(dir, key, now.Add(delay-time.Nanosecond)); err == nil {
			t.Fatalf("attempt %d: retry admitted before %v", i+1, delay)
		}
		now = now.Add(delay)
	}
	if err := Reserve(dir, key, now); err != nil {
		t.Fatal(err)
	}
	if err := Reserve(dir, key, now.Add(80*time.Minute)); err == nil {
		t.Fatal("seventh attempt admitted inside rolling 24h after restart")
	}
	if err := Reserve(dir, key, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("budget should recover: %v", err)
	}
	if err := Reserve(dir, key+"-new-version", now); err != nil {
		t.Fatalf("another version/file must have independent budget: %v", err)
	}
}

func TestResumeAfterInterruption(t *testing.T) {
	body := "abcdefghij"
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte(body[:4]))
			return
		}
		if r.Header.Get("Range") != "bytes=4-" {
			t.Errorf("resume Range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 4-9/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(body[4:]))
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "partial")
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	if n, err := Fetch(srv.Client(), srv.URL, path, 100, sum); err == nil || n != 4 {
		t.Fatalf("interruption: received %d, err %v", n, err)
	}
	if got, _ := os.ReadFile(path); string(got) != body[:4] {
		t.Fatalf("partial not retained: %q", got)
	}
	if n, err := Fetch(srv.Client(), srv.URL, path, 100, sum); err != nil || n != 6 {
		t.Fatalf("resume: received %d, err %v", n, err)
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("resumed bytes = %q", got)
	}
	if n, err := Fetch(srv.Client(), srv.URL, path, 100, sum); err != nil || n != 0 {
		t.Fatalf("cached: received %d, err %v", n, err)
	}
	if calls != 2 {
		t.Fatalf("verified complete download fetched again: %d calls", calls)
	}
}

func TestRejectInvalidRangesAndOversize(t *testing.T) {
	for _, tc := range []struct {
		name, cr, body string
		status         int
	}{
		{"wrong-offset", "bytes 3-9/10", "defghij", 206},
		{"unknown-total", "bytes 4-9/*", "efghij", 206},
		{"oversize-total", "bytes 4-999/1000", "efghij", 206},
		{"short-range", "bytes 4-8/10", "efghi", 206},
		{"oversize-body", "", strings.Repeat("x", 21), 200},
		{"unsatisfiable", "", "", 416},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", tc.cr)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			path := filepath.Join(t.TempDir(), "partial")
			if err := os.WriteFile(path, []byte("abcd"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Fetch(srv.Client(), srv.URL, path, 20, "bad-digest"); err == nil {
				t.Fatal("invalid response accepted")
			}
			if tc.status == 416 {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("stale partial survived 416: %v", err)
				}
			}
		})
	}
}
