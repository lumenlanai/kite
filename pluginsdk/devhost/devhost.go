// Package devhost exposes a developer's plugin tools on a loopback MCP URL.
package devhost

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/lumenlanai/kite/pluginsdk/server"
)

// Serve runs a stateless streamable HTTP endpoint at /mcp on a loopback address.
func Serve(ctx context.Context, address string, plugin *server.Server) error {
	if address == "" {
		address = "127.0.0.1:18792"
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || plugin == nil {
		return errors.New("a loopback address and plugin server are required")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" &&
			origin != "http://"+r.Host {
			http.Error(w, "Origin forbidden", http.StatusForbidden)
			return
		}
		requestHost, _, err := net.SplitHostPort(r.Host)
		requestIP, ipErr := netip.ParseAddr(requestHost)
		if err != nil || ipErr != nil || requestIP != ip {
			http.Error(w, "Host forbidden", http.StatusForbidden)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, server.MaxRequestBytes))
		defer clear(body)
		if err != nil {
			http.Error(w, "Unable to read request", http.StatusBadRequest)
			return
		}
		response := plugin.Handle(r.Context(), body)
		if response == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(response)
		clear(response)
	})
	svc := &http.Server{
		Addr: address, Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { _ = svc.Close() })
	defer stop()
	if err := svc.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
