package daemon

import "strings"

// 自然序比较按数值比较数字段，例如 2 < 10、1 < 13、a2 < a10。
// ASCII 字母不区分大小写，其余字节（含 UTF-8 中文）按字节序。文件列表 / 分支列表等对用户可见的
// 名称类排序一律走这里——裸 `<` 的字节字典序会把 13 排在 1 后（用户报障根因）。

// naturalLess 报告 a 是否应排在 b 前。
func naturalLess(a, b string) bool { return naturalCmp(a, b) < 0 }

// naturalCmp 三态比较：<0 a 前、>0 b 前、0 等价。完全等价（仅大小写/前导零差异）时回退原串
// 字典序钉确定性（sort.Slice 非稳定，比较器自身必须全序）。
func naturalCmp(a, b string) int {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		ca, cb := a[i], b[j]
		da, db := isDigit(ca), isDigit(cb)
		if da && db {
			// 数字段整体取出：先比剥前导零后的位数（长者大），再逐位比。
			si, sj := i, j
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			na, nb := strings.TrimLeft(a[si:i], "0"), strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				if len(na) < len(nb) {
					return -1
				}
				return 1
			}
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			continue // 数值相等（如 01 vs 1）→ 比后续段
		}
		fa, fb := foldASCII(ca), foldASCII(cb)
		if fa != fb {
			if fa < fb {
				return -1
			}
			return 1
		}
		i++
		j++
	}
	// 一方是另一方前缀：短者在前。
	switch {
	case len(a)-i < len(b)-j:
		return -1
	case len(a)-i > len(b)-j:
		return 1
	}
	// 折叠意义下等价 → 原串字典序保证全序确定性。
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func foldASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}
