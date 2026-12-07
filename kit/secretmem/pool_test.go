package secretmem

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

func TestAllocFreeZeroes(t *testing.T) {
	p := NewUnlocked(4096)
	b, err := p.Copy([]byte("hunter2-hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	raw := b.Bytes()
	if string(raw) != "hunter2-hunter2" {
		t.Fatalf("内容不对: %q", raw)
	}
	b.Free()
	if !bytes.Equal(p.mem[:64], make([]byte, 64)) {
		t.Fatal("释放后池里仍有明文")
	}
	b.Free() // 幂等
	if p.Live() != 0 {
		t.Fatalf("live=%d", p.Live())
	}
}

func TestBufNeverFormats(t *testing.T) {
	p := NewUnlocked(256)
	b, _ := p.Copy([]byte("super-secret-value"))
	for _, s := range []string{fmt.Sprint(b), fmt.Sprintf("%v %+v %#v %s", b, b, b, b)} {
		if bytes.Contains([]byte(s), []byte("super-secret")) {
			t.Fatalf("格式化泄露: %s", s)
		}
	}
	j, _ := json.Marshal(map[string]any{"v": b})
	if bytes.Contains(j, []byte("super-secret")) {
		t.Fatalf("JSON 泄露: %s", j)
	}
}
