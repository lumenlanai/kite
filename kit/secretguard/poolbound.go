package secretguard

import "github.com/lumenlanai/kite/kit/secretmem"

// 锁页池容量的核算：池一旦太小，合法的最大值也登记不进去（secret run 在 16 KB 的池里就踩过：一个 8 KB 的值
// 先放一份、守卫再放一份，还没放变形就满了）。这里把「登记一个值最多占多少池空间」写成可以断言的数，
// 池的规格（secretmem.ClientPoolSize）与最大值的上限（wire.SecretMaxValueBytes）对不上时，单测当场变红。

// MaxVariantCount 是 Variants 对任何输入最多返回的变形个数：raw、去换行的 raw、4 种 base64、6 种未对齐 base64、
// 2 种 base32、2 种 hex、3 种 URL 百分号编码、3 种 JSON 转义、2 种 shell 转义、2 种 UTF-16。
const MaxVariantCount = 26

// maxVariantExpansion 是各变形的总长相对原值长度的最大倍数：每种变形的最坏情形逐个相加——raw 与去换行各 1，
// 4 种 base64 各 4/3，6 种未对齐 base64 各 4/3，2 种 base32 各 8/5，2 种 hex 各 2，3 种 URL 编码各 3，
// 3 种 JSON 转义各 6（控制字节与非法 UTF-8 都转成 6 字节的 \uXXXX），单引号转义 4，双引号转义 2，2 种 UTF-16 各 2，
// 合计约 59.6，取整到 60。各变形不可能同时取到最坏，所以这是上界，不是预期值。
const maxVariantExpansion = 60

// maxVariantSlack 是每个变形在「倍数 × 长度」之外的余量：填充字符、对齐尾巴，再加上池按 granule 向上取整的损耗。
const maxVariantSlack = 72

// EntryPoolBytes 是登记一个长度为 valueLen 的值，守卫最多要在池里占的字节数：值本身一份，加上变形
// （exactMax 以内的值放精确变形表，更长的值每个变形只留开头 longHeadLen 个字节）。不含 K_guard（见 KeyPoolBytes）。
// exactMax ≤ 0 表示用 MaxExactValueLen，和 Options.ExactMaxLen 同一个约定。
func EntryPoolBytes(valueLen, exactMax int) int {
	if exactMax <= 0 || exactMax > MaxExactValueLen {
		exactMax = MaxExactValueLen
	}
	variants := MaxVariantCount * secretmem.RoundUp(longHeadLen)
	if valueLen <= exactMax {
		variants = maxVariantExpansion*valueLen + MaxVariantCount*maxVariantSlack
	}
	return secretmem.RoundUp(valueLen) + variants
}

// KeyPoolBytes 是 K_guard（32 字节）在池里占的空间。
func KeyPoolBytes() int { return secretmem.RoundUp(32) }
