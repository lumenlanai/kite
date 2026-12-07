package daemon

import (
	"bytes"
	"errors"
	"io"
	"os"
	"time"
)

// ── 两家原生记录（Claude Code transcript / Codex rollout）共用的有界增量读核心 ──────────────
//
// 只读、绝不写记录文件。每 tick 一次 stat（文件没长就零读 IO），有界读增量，半截行跨块缓冲，
// 超长行进丢弃模式直到下个换行。游标 offset 只在读完整块后前进；行的起止偏移随行一起交给消费者
// （对话投影配对送达、续读都靠它）。定位（哪个文件归这个会话）不在这里，由各家的 tailer 负责。

// nativeTick 是读取器的轮询间隔：stat 很便宜，对话要及时（一轮结束、等待出现都从记录里读到）。
const nativeTick = 250 * time.Millisecond

type nativeTail struct {
	path    string
	offset  int64  // 已读到的文件偏移（下一个要读的字节）
	partial []byte // 跨块的半截行缓冲
	discard bool   // 丢弃模式：当前行超长，丢字节直到下个换行
}

type nativeLimits struct {
	chunk   int64         // 单次读增量的字节上界
	maxLine int           // 单行上界
	timeout time.Duration // 单次文件操作预算
}

var errNativeTruncated = errors.New("原生记录比已读偏移短（被替换或截断）")

// readChunk 从 offset 读一段增量。没增长只付一次 stat；文件变短（被换掉）回卷到开头重来，
// rewound=true 让调用方清掉依赖旧文件的状态。瞬时读错返回 ok=false，下个 tick 再试。
func (n *nativeTail) readChunk(lim nativeLimits) (chunk []byte, ok, rewound bool) {
	path, off := n.path, n.offset
	chunk, err := fsCall(lim.timeout, func() ([]byte, error) {
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		size := st.Size()
		if size < off {
			return nil, errNativeTruncated
		}
		if size == off {
			return nil, nil
		}
		f, err := os.Open(path) //nolint:gosec // path 由各家 locate 在 ~/.claude/projects 或 ~/.codex/sessions 下定位
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		want := size - off
		if want > lim.chunk {
			want = lim.chunk
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return nil, err
		}
		buf := make([]byte, want)
		rn, err := io.ReadFull(f, buf)
		if rn == 0 && err != nil {
			return nil, err
		}
		return buf[:rn], nil
	})
	if errors.Is(err, errNativeTruncated) {
		n.offset, n.partial, n.discard = 0, nil, false
		return nil, true, true
	}
	if err != nil {
		return nil, false, false
	}
	n.offset += int64(len(chunk))
	return chunk, true, false
}

// splitLines 把一块增量拆成完整的行。onLine 收到整行（不含换行）和它在文件里的 [start, end) 偏移；
// 超长的行不交给 onLine，改调 onOversize（可为 nil）。
func (n *nativeTail) splitLines(chunk []byte, maxLine int, onLine func(line []byte, start, end int64), onOversize func()) {
	data := chunk
	// pos 是 data 首字节在文件里的偏移：offset 已越过本块，半截行缓冲接在它前面。
	pos := n.offset - int64(len(chunk)) - int64(len(n.partial))
	if len(n.partial) > 0 {
		data = append(n.partial, chunk...)
		n.partial = nil
	}
	for {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := data[:idx]
		start := pos
		pos += int64(idx) + 1
		data = data[idx+1:]
		if n.discard {
			n.discard = false
			continue
		}
		if len(line) > maxLine {
			if onOversize != nil {
				onOversize()
			}
			continue
		}
		onLine(line, start, pos)
	}
	if n.discard {
		return // 丢弃模式且本段没有换行：整段丢掉
	}
	if len(data) > maxLine {
		if onOversize != nil {
			onOversize()
		}
		n.discard, n.partial = true, nil
		return
	}
	n.partial = append(n.partial[:0], data...)
}

// size 取文件当前大小（有超时兜底）。
func (n *nativeTail) size(timeout time.Duration) (int64, bool) {
	path := n.path
	st, err := fsCall(timeout, func() (os.FileInfo, error) { return os.Stat(path) })
	if err != nil {
		return 0, false
	}
	return st.Size(), true
}
