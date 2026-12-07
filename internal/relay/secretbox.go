package relay

import (
	"github.com/lumenlanai/kite/lib/cryptobox"
)

// SecretBox 是公共库 cryptobox.SecretBox 的别名（保 kite 侧 *SecretBox 调用点 / 类型引用不变）。
type SecretBox = cryptobox.SecretBox

// ErrSecretBoxDisabled 表示未配密钥（dev 逃生）：上层据此走明文兜底路径。转发公共库同一 sentinel，
// 保 `err == ErrSecretBoxDisabled` 判等不变。
var ErrSecretBoxDisabled = cryptobox.ErrSecretBoxDisabled

// NewSecretBox 从两段 base64(32B) 密钥构建 AES-256-GCM SecretBox（profile 固定 standard）。
// 两者任一为空 → (nil, nil)（dev 逃生）；任一非法 → error（启动期暴露配置错）。
func NewSecretBox(encKeyB64, hmacKeyB64 string) (*SecretBox, error) {
	return cryptobox.NewSecretBox(encKeyB64, hmacKeyB64)
}

// decodeOptionalKey 解可选的 base64(32B) 密钥：空 → (nil, nil)（dev 兜底）；非空非法 → error。
// 供审计哈希链密钥（AuditHMACKey）等「单把钥」场景复用公共库解码逻辑。
func decodeOptionalKey(s, name string) ([]byte, error) {
	return cryptobox.DecodeOptionalKey(s, name)
}

// Zero 覆盖字节缓冲（E9 内存清零；Go string 不可变只能清 []byte）。
func Zero(b []byte) {
	clear(b)
}
