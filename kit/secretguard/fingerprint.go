package secretguard

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/bits"
	"strings"

	"github.com/lumenlanai/kite/kit/redact"
)

// 使用带密钥的指纹校验候选值。
//
//	确认值 = HMAC-SHA256(K_guard, "kite/secret-guard/v1" ‖ 会话 id ‖ 变形种类 ‖ 变形)，截断 16 字节；
//	预筛值 = 在 2^61−1 上的多项式滚动哈希，底数由 HKDF-SHA256(K_guard, 会话 id, "kite/secret-guard/prefilter/v1") 派生。
//
// 没有 K_guard 就算不出预筛值，所以单独拿到指纹文件的人猜不出原值。
// 禁止存任何不带密钥的哈希（SHA-256、Rabin–Karp 一类的普通指纹）。

const (
	mod61             = (1 << 61) - 1
	confirmLen        = 16
	confirmDomain     = "kite/secret-guard/v1"
	prefilterDomain   = "kite/secret-guard/prefilter/v1"
	prefilterDomainV2 = "kite/secret-guard/prefilter/v2"
	// 长值持有期间的分段检查点（只在内存里、值作废即清掉，从不落盘）与续接遮罩记录（同样只在内存里）。
	checkpointDomain = "kite/secret-guard/checkpoint/v1"
	taintDomain      = "kite/secret-guard/taint/v1"
)

// Fingerprint 是一个变形的带密钥指纹。
type Fingerprint struct {
	Kind       string
	Len        int
	Pre        uint64
	Confirm    [confirmLen]byte
	machine    uint64
	hasMachine bool
}

func mulmod61(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	r := (hi<<3 | lo>>61) + (lo & mod61)
	if r >= mod61 {
		r -= mod61
	}
	if r >= mod61 {
		r -= mod61
	}
	return r
}

// prefilterBase 为一个会话派生滚动哈希的底数。
func prefilterBase(key []byte, sessionID string) uint64 {
	return deriveBase(key, sessionID, prefilterDomain)
}

func machineBase(key []byte) uint64 {
	return deriveBase(key, "machine", prefilterDomainV2)
}

func deriveBase(key []byte, salt, info string) uint64 {
	raw, err := hkdf.Key(sha256.New, key, []byte(salt), info, 8)
	if err != nil {
		return 1 << 20
	}
	v := binary.BigEndian.Uint64(raw) % mod61
	if v < 1<<20 {
		v += 1 << 20
	}
	return v
}

// rollHash 是 data 的多项式哈希：Σ (c_i+1)·B^(n−1−i) mod p。
func rollHash(base uint64, data []byte) uint64 {
	var h uint64
	for _, c := range data {
		h = mulmod61(h, base) + uint64(c) + 1
		if h >= mod61 {
			h -= mod61
		}
	}
	return h
}

func confirmValue(key []byte, sessionID, kind string, data []byte) [confirmLen]byte {
	return confirmIn(key, confirmDomain, sessionID, kind, data)
}

func confirmIn(key []byte, domain, sessionID, kind string, data []byte) [confirmLen]byte {
	m := hmac.New(sha256.New, key)
	writeConfirmHeader(m, domain, sessionID, kind)
	m.Write(data)
	var out [confirmLen]byte
	copy(out[:], m.Sum(nil))
	return out
}

// writeConfirmHeader 写 confirmIn 在数据之前的那段（域、会话、类别）；复用同一个 HMAC 实例时用它。
func writeConfirmHeader(m byteWriter, domain, sessionID, kind string) {
	_, _ = m.Write([]byte(domain))
	writeLP(m, sessionID)
	writeLP(m, kind)
}

type byteWriter interface{ Write([]byte) (int, error) }

func writeLP(w byteWriter, s string) {
	var l [2]byte
	binary.BigEndian.PutUint16(l[:], uint16(len(s)))
	_, _ = w.Write(l[:])
	_, _ = w.Write([]byte(s))
}

// MakeFingerprint 为一个变形生成带密钥指纹。
func MakeFingerprint(key []byte, sessionID string, v Variant) Fingerprint {
	return Fingerprint{
		Kind:    v.Kind,
		Len:     len(v.Data),
		Pre:     rollHash(prefilterBase(key, sessionID), v.Data),
		Confirm: confirmValue(key, sessionID, v.Kind, v.Data),
	}
}

// 已知令牌前缀；与 internal/redact 的形态规则并用。
var knownTokenPrefixes = []string{
	"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "sk-ant-", "sk-", "AKIA", "ASIA", "xox", "glpat-", "hf_", "AIza", "eyJ",
}

// HighEntropy 判断一个值能否在钥匙串不可用的降级状态下把指纹落盘：
// 匹配已知令牌格式，或长度不少于 20 字节且按字符集估算的熵不少于 100 位。
func HighEntropy(value []byte) bool {
	s := string(value)
	for _, p := range knownTokenPrefixes {
		if strings.HasPrefix(s, p) && len(s) >= len(p)+8 {
			return true
		}
	}
	if _, found := redact.FindSecretForm(value); found {
		return true
	}
	if len(value) < 20 {
		return false
	}
	return estimateEntropyBits(value) >= 100
}

// estimateEntropyBits 按出现的字符类估算熵：长度 × log2(字符集大小)，并对重复字符打折。
func estimateEntropyBits(value []byte) float64 {
	var lower, upper, digit, symbol, other bool
	distinct := map[byte]bool{}
	for _, c := range value {
		distinct[c] = true
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		case c < 0x80:
			symbol = true
		default:
			other = true
		}
	}
	size := 0
	if lower {
		size += 26
	}
	if upper {
		size += 26
	}
	if digit {
		size += 10
	}
	if symbol {
		size += 33
	}
	if other {
		size += 128
	}
	if size == 0 {
		return 0
	}
	bitsPerChar := math.Log2(float64(size))
	// 重复字符打折：只有 k 个不同字符的串，每位最多 log2(k) 位。
	if d := math.Log2(float64(len(distinct))); d < bitsPerChar {
		bitsPerChar = d
	}
	return float64(len(value)) * bitsPerChar
}

// 指纹文件里的序列化形态。

// FileFingerprint 是 secret-guards.json 里一个变形的记录。
type FileFingerprint struct {
	Kind    string `json:"k"`
	Len     int    `json:"l"`
	Pre     string `json:"p"`
	Confirm string `json:"c"`
	M       string `json:"m,omitempty"`
}

func (f Fingerprint) toFile() FileFingerprint {
	var p [8]byte
	binary.BigEndian.PutUint64(p[:], f.Pre)
	out := FileFingerprint{Kind: f.Kind, Len: f.Len, Pre: hex.EncodeToString(p[:]), Confirm: hex.EncodeToString(f.Confirm[:])}
	if f.hasMachine {
		binary.BigEndian.PutUint64(p[:], f.machine)
		out.M = hex.EncodeToString(p[:])
	}
	return out
}

func (f FileFingerprint) toFingerprint() (Fingerprint, bool) {
	c, err := hex.DecodeString(f.Confirm)
	if err != nil || len(c) != confirmLen || f.Len < MinVariantLen {
		return Fingerprint{}, false
	}
	out := Fingerprint{Kind: f.Kind, Len: f.Len}
	copy(out.Confirm[:], c)
	if m, err := hex.DecodeString(f.M); err == nil && len(m) == 8 {
		out.machine = binary.BigEndian.Uint64(m)
		out.hasMachine = out.machine < mod61
	}
	if p, err := hex.DecodeString(f.Pre); err == nil && len(p) == 8 {
		out.Pre = binary.BigEndian.Uint64(p)
	} else if !out.hasMachine {
		return Fingerprint{}, false
	}
	return out, true
}
