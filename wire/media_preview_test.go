package wire

import (
	"os"
	"regexp"
	"strconv"
	"testing"
)

// c_7529db661d25：网页的媒体上限与 MaxMediaPreviewBytes 是同一个数（与 TestFileFormatTableMatchesWeb 同法读网页源文件）。
func TestMediaPreviewLimitMatchesWeb(t *testing.T) {
	raw, err := os.ReadFile("../web/src/wire/events.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`export const MAX_MEDIA_PREVIEW_BYTES = (\d+) << (\d+)`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("events.ts 里没有 MAX_MEDIA_PREVIEW_BYTES = N << M")
	}
	n, _ := strconv.Atoi(string(m[1]))
	sh, _ := strconv.Atoi(string(m[2]))
	if got := n << sh; got != MaxMediaPreviewBytes {
		t.Fatalf("网页 %d != Go %d", got, MaxMediaPreviewBytes)
	}
}
