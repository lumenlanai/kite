package daemon

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
)

// ── 两家原生记录（Claude Code transcript / Codex rollout）共用的有界增量读核心 ──────────────
//
// 只读、绝不写记录文件。每 tick 一次 stat（文件没长就零读 IO），有界读增量，半截行跨块缓冲；
// 超过 nativeDirectLine 的行边读边瘦身（见 native_slim.go），不按行长丢行。游标 offset 只在读完整块后前进；行的起止偏移随行一起交给消费者
// （对话投影配对送达、续读都靠它）。定位（哪个文件归这个会话）不在这里，由各家的 tailer 负责。

// nativeTick 是读取器的轮询间隔：stat 很便宜，对话要及时（一轮结束、等待出现都从记录里读到）。
const nativeTick = 250 * time.Millisecond

// 读取器的行长常量（两家所有读取点共用）。
const (
	nativeDirectLine = 1 << 20   // 不超过它的行原样交出
	nativeSlimKeep   = 256 << 10 // 瘦身时单个字符串值保留的编码字节数
	nativeSlimOut    = 8 << 20   // 瘦身输出上界，超过整行丢弃（too_large）
	nativeSlimDepth  = 64        // 嵌套上界
	nativeSlimToken  = 1 << 10   // 键 / 数字 / 字面量的长度上界
)

type nativeTail struct {
	path      string
	offset    int64  // 已读到的文件偏移（下一个要读的字节）
	partial   []byte // 跨块的半截行缓冲（≤ nativeDirectLine）
	align     bool   // 读取窗口从文件中段起：丢掉第一个换行之前的半截行
	slim      *nativeSlim
	slimming  bool  // 当前行超过 nativeDirectLine，正在瘦身
	slimStart int64 // 正在瘦身的行在文件里的起点
}

type nativeLimits struct {
	chunk   int64         // 单次读增量的字节上界
	timeout time.Duration // 单次文件操作预算
}

// nativeLine 是交给消费者的一行（不含换行）。Data 的底层缓冲在下一次 splitLines 时复用，要留就拷贝。
// Slim 非 nil 表示这一行超长、交出的是瘦身后的内容；Start/End 永远是原行在文件里的偏移。
type nativeLine struct {
	Data       []byte
	Start, End int64
	Slim       *convproj.Slim
}

// nativeDrop 是一行整条没交出去（瘦身后仍超限，或不是合法的 JSON 对象）。
type nativeDrop struct {
	Start, End int64
	convproj.Drop
}

// nativeLineSink 是 splitLines 的消费者：丢弃必须有人接（记诊断或日志），不能省略。
type nativeLineSink interface {
	nativeLine(l nativeLine)
	nativeDrop(d nativeDrop)
}

// nativeSink 用两个函数拼出一个 nativeLineSink；两个都必须给。
type nativeSink struct {
	line func(nativeLine)
	drop func(nativeDrop)
}

func (s nativeSink) nativeLine(l nativeLine) { s.line(l) }
func (s nativeSink) nativeDrop(d nativeDrop) { s.drop(d) }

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
		n.offset, n.partial, n.align, n.slimming = 0, nil, false, false
		if n.slim != nil {
			n.slim.reset()
		}
		return nil, true, true
	}
	if err != nil {
		return nil, false, false
	}
	n.offset += int64(len(chunk))
	return chunk, true, false
}

// splitLines 把一块增量拆成完整的行交给 sink：不超过 nativeDirectLine 的行原样交出；更长的行边读边瘦身，
// 瘦身成功照常作为一行交出（带原偏移），失败调 sink.nativeDrop。半截行只缓冲到 nativeDirectLine 为止。
func (n *nativeTail) splitLines(chunk []byte, sink nativeLineSink) {
	base := n.offset - int64(len(chunk)) // chunk 首字节在文件里的偏移
	for i := 0; i < len(chunk); {
		idx := bytes.IndexByte(chunk[i:], '\n')
		switch {
		case n.align:
			if idx < 0 {
				return // 窗口起点之前的半截行：整段丢掉
			}
			n.align = false
		case n.slimming:
			if idx < 0 {
				n.slim.write(chunk[i:])
				return
			}
			n.slim.write(chunk[i : i+idx])
			n.slimming = false
			n.finishSlim(n.slimStart, base+int64(i+idx)+1, sink)
		case idx < 0:
			rest := chunk[i:]
			if len(n.partial)+len(rest) > nativeDirectLine {
				n.beginSlim(base + int64(i) - int64(len(n.partial)))
				n.slim.write(n.partial)
				n.slim.write(rest)
				n.partial, n.slimming = nil, true
				return
			}
			n.partial = append(n.partial, rest...)
			return
		default:
			start := base + int64(i) - int64(len(n.partial))
			end := base + int64(i+idx) + 1
			line := chunk[i : i+idx]
			if len(n.partial) > 0 {
				line = append(n.partial, line...)
			}
			if len(line) > nativeDirectLine {
				n.beginSlim(start)
				n.slim.write(line)
				n.finishSlim(start, end, sink)
			} else {
				sink.nativeLine(nativeLine{Data: line, Start: start, End: end})
			}
			n.partial = n.partial[:0]
		}
		i += idx + 1
	}
}

func (n *nativeTail) beginSlim(start int64) {
	if n.slim == nil {
		n.slim = &nativeSlim{}
	}
	n.slim.reset()
	n.slimStart = start
}

func (n *nativeTail) finishSlim(start, end int64, sink nativeLineSink) {
	out, stats, drop := n.slim.finish()
	if drop != nil {
		sink.nativeDrop(nativeDrop{Start: start, End: end, Drop: *drop})
		return
	}
	sink.nativeLine(nativeLine{Data: out, Start: start, End: end, Slim: &stats})
}

// clone 深拷贝读取状态（半截行与瘦身器），供「读了再撤回」的调用方回退用。
func (n *nativeTail) clone() nativeTail {
	c := *n
	c.partial = bytes.Clone(n.partial)
	if n.slim != nil {
		c.slim = n.slim.clone()
	}
	return c
}

// logNativeDrop 记一行整条没交出去。
func logNativeDrop(log *zap.Logger, session, path string, d nativeDrop) {
	if log == nil {
		return
	}
	log.Warn("原生记录有一行未能读取，已跳过", zap.String("session", session), zap.String("file", filepath.Base(path)),
		zap.Int64("start", d.Start), zap.Int64("orig", d.Orig), zap.String("recordType", d.RecordType), zap.String("reason", d.Reason))
}

// logNativeSlim 记一行被瘦身：只去掉图片数据记 Info，截了文字记 Warn。
func logNativeSlim(log *zap.Logger, session, path string, l nativeLine) {
	if log == nil || l.Slim == nil {
		return
	}
	fields := []zap.Field{zap.String("session", session), zap.String("file", filepath.Base(path)),
		zap.Int64("start", l.Start), zap.Int64("orig", l.Slim.Orig), zap.Int("out", len(l.Data)), zap.String("recordType", l.Slim.RecordType),
		zap.Int("binary", l.Slim.Binary), zap.Int64("binaryBytes", l.Slim.BinaryBytes), zap.Int("text", l.Slim.Text),
		zap.Int64("textBytes", l.Slim.TextBytes), zap.Strings("textKeys", l.Slim.TextKeys)}
	if l.Slim.Text > 0 {
		log.Warn("原生记录超长行截去了部分文字", fields...)
		return
	}
	log.Info("原生记录超长行已去掉内嵌图片数据", fields...)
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
