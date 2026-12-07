package winlog

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRotateOnSizeExceeded 验证写超界即轮转：当前文件清零、产出 .1 备份、内容不丢。
func TestRotateOnSizeExceeded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DirEnv, dir)
	w, err := Open("daemon")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()

	// 写超过 maxLogBytes（2MB）触发轮转：分块写，最后一块跨过阈值。
	chunk := make([]byte, 256*1024)
	for i := range chunk {
		chunk[i] = 'a'
	}
	total := 0
	for total < maxLogBytes+512*1024 {
		n, werr := w.Write(chunk)
		if werr != nil {
			t.Fatalf("Write: %v", werr)
		}
		total += n
	}

	backup := filepath.Join(dir, "daemon.log.1")
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("轮转后应产出备份 %s：%v", backup, err)
	}
	// 备份非空（旧内容已转移），当前文件大小已回落（< maxLogBytes）。
	bi, _ := os.Stat(backup)
	if bi.Size() == 0 {
		t.Fatal("备份文件不应为空")
	}
	ci, err := os.Stat(filepath.Join(dir, "daemon.log"))
	if err != nil {
		t.Fatalf("当前日志文件应存在：%v", err)
	}
	if ci.Size() >= maxLogBytes {
		t.Fatalf("轮转后当前文件应回落 < %d，得 %d", maxLogBytes, ci.Size())
	}
}
