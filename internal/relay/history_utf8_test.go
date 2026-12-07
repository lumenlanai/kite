package relay

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitRecordTextValidUTF8(t *testing.T) {
	for _, text := range []string{"中文结尾中文", "a中bc文def🙂尾", "🙂🙃🙂🙃"} {
		for size := 4; size <= len(text)+1; size++ {
			chunks := splitRecordText(text, size, len(text))
			for _, chunk := range chunks {
				if !utf8.ValidString(chunk) || len(chunk) > size {
					t.Fatalf("size=%d: 非法块 %q", size, chunk)
				}
			}
			if strings.Join(chunks, "") != text {
				t.Fatalf("size=%d: 切块丢失正文", size)
			}
		}
	}
}
