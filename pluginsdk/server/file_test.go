package server_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lumenlanai/kite/pluginsdk/server"
)

func TestInputFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.bin")
	quoted := func(p string) string {
		b, _ := json.Marshal(p)
		return string(b)
	}
	sep := string(filepath.Separator)
	meta := func(path, rest string) string { return fmt.Sprintf(`{"path":%s,"name":"a.bin"%s}`, quoted(path), rest) }
	for _, tc := range []struct {
		name, meta string
		size       int64
		ok         bool
	}{
		{"valid", meta(path, `,"size":3`), 3, true},
		{"empty file", meta(path, `,"size":0`), 0, true},
		{"absent", ``, 0, false},
		{"no path", `{"name":"a.bin","size":3}`, 0, false},
		{"empty path", meta("", `,"size":3`), 0, false},
		{"relative path", meta(filepath.Join("in", "a.bin"), `,"size":3`), 0, false},
		{"parent segment", meta(filepath.Dir(path)+sep+".."+sep+"a.bin", `,"size":3`), 0, false},
		{"not clean", meta(path+sep, `,"size":3`), 0, false},
		{"NUL byte", meta(path+"\x00", `,"size":3`), 0, false},
		{"no size", meta(path, ``), 0, false},
		{"null size", meta(path, `,"size":null`), 0, false},
		{"negative size", meta(path, `,"size":-1`), 0, false},
		{"not JSON", `{`, 0, false},
		{"not an object", quoted(path), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := server.Call{Meta: map[string]json.RawMessage{}}
			if tc.meta != "" {
				call.Meta[server.MetaFile] = json.RawMessage(tc.meta)
			}
			ref, ok := server.InputFile(call)
			want := server.InputFileRef{}
			if tc.ok {
				want = server.InputFileRef{Path: path, Name: "a.bin", Size: tc.size}
			}
			if ok != tc.ok || ref != want {
				t.Fatalf("InputFile = %+v, %v", ref, ok)
			}
		})
	}
}
