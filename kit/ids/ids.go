package ids

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

const WriteKeyMaxBytes = 80

func RandomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败时宁可 panic 也不发一个会撞号的标识。
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func Random(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return prefix + hex.EncodeToString(b), nil
}

func ValidSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func ValidIdemKey(key string) bool {
	return key != "" && len(key) <= WriteKeyMaxBytes && !strings.ContainsAny(key, "\x00\r\n")
}

func ValidOpaqueID(value string, max int) bool {
	return ValidOrchestratorIdentifier(value, max)
}

func ValidOrchestratorIdentifier(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}
