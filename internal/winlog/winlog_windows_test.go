//go:build windows

package winlog

import (
	"bytes"
	"os"
	"testing"
)

func TestWindowsLogsKeepUTF8BOMAcrossRotation(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	for _, name := range []string{"daemon", "launcher"} {
		t.Run(name, func(t *testing.T) {
			check := func(path, firstLine string) {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.HasPrefix(data, []byte("\xef\xbb\xbf"+firstLine)) {
					t.Fatalf("%s: missing UTF-8 BOM followed by the original text", path)
				}
			}
			writer, err := Open(name)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			check(LogPath(name), "")
			if _, err := writer.Write([]byte("云鸢已接入\n")); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			writer, err = Open(name)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			if _, err := writer.Write(bytes.Repeat([]byte{'a'}, maxLogBytes)); err != nil {
				t.Fatal(err)
			}
			check(LogPath(name)+".1", "云鸢已接入\n")
			check(LogPath(name), "")
		})
	}
}
