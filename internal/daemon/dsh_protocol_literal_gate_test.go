package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 门：DSH 选项协议名只能在 dsh_protocol.go 里出现。曾因同一个「思考深度」在多个文件里裸写成
// thought_level / reasoning_effort、改一处漏一处，DeepSeek 一直查不到模型（2026-11-04）。
// 只管 DSH 自己的文件与就绪检查；Codex 的 rollout 字段名 reasoning_effort 是另一家的协议，不在此列。
func TestDSHProtocolNamesOnlyInProtocolFile(t *testing.T) {
	files, err := filepath.Glob("dsh_*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f == "dsh_protocol.go" || strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{`"thought_level"`, `"reasoning_effort"`} {
			if strings.Contains(string(data), name) {
				t.Errorf("%s 里裸写了 DSH 协议名 %s：改用 dsh_protocol.go 的常量", f, name)
			}
		}
	}
}
