package localauth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// ── argon2id 口令哈希（PHC 字符串自描述参数，对齐 account argon2 口径）──────────────
//
// PIN 空间仅 10^6，真正防线是 E6 在线锁定（5 次错 → 临时锁），argon2id 提供「即便库泄露也非明文 / 抬高离线
// 成本」的纵深。参数取 OWASP argon2id 基线（m=19 MiB, t=2, p=1）；哈希串自带参数，校验时按串解析、便于日后调参。

const (
	argonMemKiB  = 19456 // 19 MiB（OWASP argon2id 基线）
	argonTime    = 2
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

// HashSecret 生成 argon2id PHC 串：$argon2id$v=19$m=..,t=..,p=..$<b64salt>$<b64hash>。
func HashSecret(pin string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pin), salt, argonTime, argonMemKiB, argonThreads, argonKeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemKiB, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// VerifySecret 按 PHC 串解析参数 + 盐，重算 argon2id 并常量时间比较。串损坏 / 非 argon2id → false（不 panic）。
func VerifySecret(phc, pin string) bool {
	parts := strings.Split(phc, "$")
	// 期望：["", "argon2id", "v=19", "m=..,t=..,p=..", "<salt>", "<hash>"]
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	var mem, iters, threads int
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &iters, &threads); err != nil {
		return false
	}
	if mem <= 0 || iters <= 0 || threads <= 0 || threads > 255 {
		return false
	}
	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := b64.DecodeString(parts[5])
	if err != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(pin), salt, uint32(iters), uint32(mem), uint8(threads), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}
