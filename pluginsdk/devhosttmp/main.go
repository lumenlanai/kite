package main

import (
	"context"

	"github.com/lumenlanai/kite/pluginsdk/devhost"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

func main() {
	srv, err := server.New("sample", "1.0.0", []server.Tool{{Name: "list_entries", Call: func(context.Context, server.Call) (server.Result, error) { return server.Result{}, nil }}})
	if err != nil {
		panic(err)
	}
	panic(devhost.Serve(context.Background(), "", srv))
}
