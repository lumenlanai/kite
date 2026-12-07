package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"
)

func TestPeerCallNotificationAndReverseRequest(t *testing.T) {
	serverOut, clientIn := io.Pipe()
	clientOut, serverIn := io.Pipe()
	notified := make(chan string, 1)
	client := NewPeer(clientIn, clientOut, func(_ context.Context, req Request) (any, *Error) {
		if req.Method != "session/request_permission" {
			t.Fatalf("unexpected reverse method %q", req.Method)
		}
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}, nil
	}, func(method string, _ json.RawMessage) { notified <- method })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Serve(ctx) }()
	serverDone := make(chan error, 1)
	go func() {
		dec := json.NewDecoder(serverOut)
		enc := json.NewEncoder(serverIn)
		var call map[string]any
		_ = dec.Decode(&call)
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": call["id"], "result": map[string]any{"ok": true}})
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{}})
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 91, "method": "session/request_permission", "params": map[string]any{}})
		var response map[string]any
		if err := dec.Decode(&response); err != nil {
			serverDone <- err
			return
		}
		if response["id"] != float64(91) {
			serverDone <- fmt.Errorf("reverse response id = %#v", response["id"])
			return
		}
		serverDone <- nil
	}()
	callCtx, callCancel := context.WithTimeout(ctx, time.Second)
	defer callCancel()
	var out struct {
		OK bool `json:"ok"`
	}
	if err := client.Call(callCtx, "initialize", map[string]any{}, &out); err != nil || !out.OK {
		t.Fatalf("Call: out=%+v err=%v", out, err)
	}
	select {
	case got := <-notified:
		if got != "session/update" {
			t.Fatalf("notification = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("notification timed out")
	}
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("reverse response timed out")
	}
	_ = serverIn.Close()
	_ = serverOut.Close()
}

func TestPeerCallCancellationAndEOF(t *testing.T) {
	serverOut, clientIn := io.Pipe()
	clientOut, serverIn := io.Pipe()
	peer := NewPeer(clientIn, clientOut, nil, nil)
	ctx := context.Background()
	go func() { _ = peer.Serve(ctx) }()
	go func() { _, _ = io.Copy(io.Discard, serverOut) }()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := peer.Call(cancelCtx, "slow", nil, nil); err == nil {
		t.Fatal("cancelled call unexpectedly succeeded")
	}
	_ = serverIn.Close()
	_ = clientOut.Close()
	_ = serverOut.Close()
	_ = clientIn.Close()
}
