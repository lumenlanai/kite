package server_test

import (
	"encoding/json"
	"testing"

	"github.com/lumenlanai/kite/pluginsdk/server"
)

func TestInputFile(t *testing.T) {
	for _, tc := range []struct {
		name, meta string
		ok         bool
	}{
		{"valid", `{"path":"/tmp/in/a.bin","name":"a.bin","size":3}`, true},
		{"absent", ``, false},
		{"no path", `{"name":"a.bin","size":3}`, false},
		{"empty path", `{"path":"","size":3}`, false},
		{"relative path", `{"path":"in/a.bin","size":3}`, false},
		{"negative size", `{"path":"/tmp/in/a.bin","size":-1}`, false},
		{"not JSON", `{`, false},
		{"not an object", `"/tmp/in/a.bin"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := server.Call{Meta: map[string]json.RawMessage{}}
			if tc.meta != "" {
				call.Meta[server.MetaFile] = json.RawMessage(tc.meta)
			}
			ref, ok := server.InputFile(call)
			want := server.InputFileRef{}
			if tc.ok {
				want = server.InputFileRef{Path: "/tmp/in/a.bin", Name: "a.bin", Size: 3}
			}
			if ok != tc.ok || ref != want {
				t.Fatalf("InputFile = %+v, %v", ref, ok)
			}
		})
	}
}
