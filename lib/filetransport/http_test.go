package filetransport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSlowBodyOutlivesControlClientAndIdleIsDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("first"))
		w.(http.Flusher).Flush()
		select {
		case <-time.After(150 * time.Millisecond):
			_, _ = w.Write([]byte("last"))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 40 * time.Millisecond
	// Reproduce the old behavior using the same slow endpoint.
	resp, err := client.Get(server.URL)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("control deadline failed to reproduce: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	resp, err = Do(client, req, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(body) != "firstlast" {
		t.Fatalf("incomplete slow transfer: %q %v", body, err)
	}
	if client.Timeout != 40*time.Millisecond {
		t.Fatal("shared control client mutated")
	}
	req, _ = http.NewRequest(http.MethodGet, server.URL, nil)
	resp, err = Do(client, req, 20*time.Millisecond)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle must be timeout, not user cancellation: %v", err)
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network unavailable")
}
func TestSignedURLIsNotReturnedInHTTPError(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://oss.invalid/file?signature=secret-value", nil)
	_, err := Do(&http.Client{Transport: failingTransport{}}, req, time.Second)
	if err == nil || strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "https://") {
		t.Fatalf("signed URL leaked: %v", err)
	}
}
