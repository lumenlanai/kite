// Package capwriter holds bounded output while continuing to drain the producer.
package capwriter

import (
	"bytes"
	"strings"
	"sync"

	"github.com/lumenlanai/kite/kit/agenttext"
)

const MaxRemoteOutputBytes = 1 << 20

// New creates a bounded writer; onLine may be nil.
func New(limit int, onLine func(string)) *Writer {
	return &Writer{limit: limit, onLine: onLine}
}

// capWriter 是一个「封顶缓冲」io.Writer：只保留前 limit 字节，但记录写入总量，供诚实标注「已截断」。
// 通常仅由 os/exec 的单个拷贝 goroutine 写；但 [B10 真机验] 超时逃逸路径下，主流程可能在 io-copy 仍在写时
// 取 String 快照（孙进程逃出进程组、继承 stdout 管道使 Read 不 EOF）——故加锁保并发安全（防 data race）。
type Writer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
	total int
	// onLine 在每收满一行时被调用（事件流进度用）。
	//
	// 🔴 它跑在子进程的 IO 路径上：慢一点就是让子进程的 stdout 憋着。实现必须只做解析
	// 与一次非阻塞发帧，绝不能在里面等锁、等网络。回调**在本对象的锁外**发生——
	// 否则一个卡住的回调会连带把 Write 锁死，子进程从此写不出一个字节。
	onLine  func(string)
	partial bytes.Buffer
}

func (w *Writer) Write(p []byte) (int, error) {
	lines := w.appendAndSplit(p)
	for _, line := range lines {
		w.onLine(line)
	}
	return len(p), nil // 谎报「全写」让子进程继续跑（不因下游封顶而 EPIPE 早死）
}

// appendAndSplit 在锁内收下这一段字节，并切出**已经完整**的行（没有 onLine 时不切）。
func (w *Writer) appendAndSplit(p []byte) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total += len(p)
	if rem := w.limit - w.buf.Len(); rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
		} else {
			w.buf.Write(p)
		}
	}
	if w.onLine == nil {
		return nil
	}
	w.partial.Write(p)
	var lines []string
	for {
		chunk := w.partial.Bytes()
		index := bytes.IndexByte(chunk, '\n')
		if index < 0 {
			break
		}
		line := string(chunk[:index])
		w.partial.Next(index + 1)
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
		// 一行长到离谱时不再攒：事件流的行是 JSON，正常不会有这种东西。
		if w.partial.Len() > MaxRemoteOutputBytes {
			w.partial.Reset()
		}
	}
	return lines
}

// String 返回封顶后的字节；被截断时**诚实**追加一行标注（含截断前总字节数）。
func (w *Writer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.buf.String()
	if w.total > w.buf.Len() {
		s += agenttext.T(agenttext.ZH, "remote.output_truncated", agenttext.P{"total": w.total, "kept": w.buf.Len()})
	}
	return s
}

// Truncated reports whether any bytes were omitted from the bounded output.
func (w *Writer) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total > w.buf.Len()
}

// BoundedString returns only captured bytes; callers can report truncation separately.
func (w *Writer) BoundedString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
