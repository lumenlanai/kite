package redact

import (
	"bytes"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// workCounter 数 Terminal 做了多少「与字节数成正比」的工作：每次扫描、拷贝、正则匹配实际访问了多少字节，
// 都在扫描发生的地方记一笔（不是函数返回后补一次输入长度）。只有测试会传进来，生产路径一律传 nil。
//
// 线性复杂度的判据靠它：输入放大一倍，线性实现的工作量约放大 2 倍，平方级约 4 倍；这个比例与机器负载无关，
// 而墙钟耗时在满载机器上会被调度噪声淹没（旧用例曾因此在 CI 上偶发变红）。
//
// 纪律：Terminal 调用链里的扫描一律走下面这些带计数的方法，不直接调 bytes.Index / Contains / Count / regexp 等；
// 这条由 work_guard_test.go 用语法树检查，新增扫描入口绕过计数会让它变红。
type workCounter struct{ units int64 }

func (w *workCounter) add(n int) {
	if w != nil && n > 0 {
		w.units += int64(n)
	}
}

// indexByte 记访问到命中位置（未命中为全长）。
func (w *workCounter) indexByte(b []byte, c byte) int {
	i := bytes.IndexByte(b, c)
	if w != nil {
		if i < 0 {
			w.add(len(b))
		} else {
			w.add(i + 1)
		}
	}
	return i
}

func (w *workCounter) index(b, sep []byte) int {
	i := bytes.Index(b, sep)
	if w != nil {
		if i < 0 {
			w.add(len(b))
		} else {
			w.add(i + len(sep))
		}
	}
	return i
}

func (w *workCounter) contains(b, sep []byte) bool { return w.index(b, sep) >= 0 }

// count 一定扫完全长。
func (w *workCounter) count(b, sep []byte) int {
	w.add(len(b))
	return bytes.Count(b, sep)
}

func (w *workCounter) lastIndexByte(b []byte, c byte) int {
	i := bytes.LastIndexByte(b, c)
	if w != nil {
		if i < 0 {
			w.add(len(b))
		} else {
			w.add(len(b) - i)
		}
	}
	return i
}

func (w *workCounter) indexAny(b []byte, chars string) int {
	i := bytes.IndexAny(b, chars)
	if w != nil {
		if i < 0 {
			w.add(len(b))
		} else {
			w.add(i + 1)
		}
	}
	return i
}

// equal 比较两段字节，记较短一段的长度（长度不同时 bytes.Equal 直接返回，不访问内容）。
func (w *workCounter) equal(a, b []byte) bool {
	if w != nil && len(a) == len(b) {
		w.add(len(a))
	}
	return bytes.Equal(a, b)
}

// findAll 对 b 跑一遍正则：RE2 对输入长度线性，记全长。
func (w *workCounter) findAll(re *regexp.Regexp, b []byte) [][]int {
	w.add(len(b))
	return re.FindAllSubmatchIndex(b, -1)
}

func (w *workCounter) validUTF8(b []byte) bool {
	w.add(len(b))
	return utf8.Valid(b)
}

func (w *workCounter) hasControl(b []byte) bool {
	w.add(len(b))
	return bytes.IndexFunc(b, unicode.IsControl) >= 0
}

func (w *workCounter) runeCount(b []byte) int {
	w.add(len(b))
	return utf8.RuneCount(b)
}

func (w *workCounter) stringWidth(b []byte) int {
	w.add(len(b))
	return ansi.StringWidth(string(b))
}

func (w *workCounter) repeat(s string, n int) string {
	w.add(n * len(s))
	return strings.Repeat(s, n)
}
