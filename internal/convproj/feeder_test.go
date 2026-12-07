package convproj

import "bytes"

// LineFeeder 是测试用的整行切分器（生产的切分在 daemon 的 nativeTail，同样的不变量由 daemon 的分块不变测试守）。
// 半截行留在缓冲里等下一块。分块方式（1 字节 / 7 字节 / 随机）不影响结果。
type LineFeeder struct {
	p    *Projection
	off  int64 // 缓冲里第一个字节在文件里的偏移
	buf  []byte
	skip bool // 正在丢一条超长行，丢到下一个换行为止
}

func NewLineFeeder(p *Projection, startOffset int64) *LineFeeder {
	return &LineFeeder{p: p, off: startOffset}
}

// Write 喂入一块字节。
func (f *LineFeeder) Write(chunk []byte) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			if f.skip {
				f.off += int64(len(chunk))
				return
			}
			f.buf = append(f.buf, chunk...)
			if len(f.buf) > MaxLineBytes {
				f.off += int64(len(f.buf))
				f.buf, f.skip = f.buf[:0], true
				f.p.NoteOversize()
			}
			return
		}
		seg := chunk[:i]
		chunk = chunk[i+1:]
		if f.skip {
			f.skip = false
			f.off += int64(i) + 1
			continue
		}
		line := seg
		if len(f.buf) > 0 {
			f.buf = append(f.buf, seg...)
			line = f.buf
		}
		end := f.off + int64(len(line)) + 1
		if len(bytes.TrimSpace(line)) > 0 {
			feedOne(f.p, line, f.off, end)
		}
		f.off = end
		f.buf = f.buf[:0]
	}
}

// feedOne 把一行记录当成独立的一块喂进去，不暂缓：样本回归只关心正式层怎么投影，
// 暂缓是进行中层的事（它的行为由 live_*_test.go 单独覆盖）。
func feedOne(p *Projection, line []byte, off, end int64) {
	p.FeedBatchNoDefer([]Line{{Data: line, Off: off, End: end}}, liveT0)
}
