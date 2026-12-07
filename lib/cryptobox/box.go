package cryptobox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/lumenlanai/kite/kit/secretmem"
)

var ErrSecretBoxDisabled = errors.New("secret box is disabled")

type SecretBox struct {
	encryption cipher.AEAD
	indexKey   []byte
}

func DecodeOptionalKey(value, label string) ([]byte, error) {
	if value == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		key, err = base64.RawURLEncoding.DecodeString(value)
	}
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", label, err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%s requires 32 bytes, got %d", label, len(key))
	}
	return key, nil
}

func NewSecretBox(encryptionKey, indexKey string) (*SecretBox, error) {
	if encryptionKey == "" || indexKey == "" {
		return nil, nil
	}
	key, err := DecodeOptionalKey(encryptionKey, "encKey")
	if err != nil {
		return nil, err
	}
	index, err := DecodeOptionalKey(indexKey, "hmacKey")
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	// The standard random-nonce AEAD writes its 12-byte nonce at offset zero.
	encryption, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{encryption: encryption, indexKey: index}, nil
}

func (box *SecretBox) Seal(data []byte) ([]byte, error) {
	if box == nil {
		return nil, ErrSecretBoxDisabled
	}
	return box.encryption.Seal(nil, nil, data, nil), nil
}

func (box *SecretBox) Open(data []byte) ([]byte, error) {
	if box == nil {
		return nil, ErrSecretBoxDisabled
	}
	return box.encryption.Open(nil, nil, data, nil)
}

func (box *SecretBox) Lookup(value string) string {
	if box == nil {
		return ""
	}
	index := hmac.New(sha256.New, box.indexKey)
	_, _ = index.Write([]byte(value))
	return hex.EncodeToString(index.Sum(nil))
}

const sealAADPrefix = "\x01AAD1\x00"

// SealBoundBytes authenticates the binding along with the bytes. It uses a
// separate format from the legacy string methods.
func (box *SecretBox) SealBoundBytes(aad string, plain []byte) ([]byte, error) {
	if box == nil {
		return nil, ErrSecretBoxDisabled
	}
	return box.encryption.Seal(nil, nil, plain, []byte(aad)), nil
}

// OpenBoundInto decrypts only into a locked buffer. The caller owns the
// returned buffer and must free it.
func (box *SecretBox) OpenBoundInto(enc []byte, aad string) (*secretmem.Buf, bool) {
	return box.openBoundAllocated(enc, aad, secretmem.NewBuffer)
}

// OpenBoundInPool decrypts into the caller's locked pool so the same buffer
// can be transferred to a secret guard built over that pool.
func (box *SecretBox) OpenBoundInPool(enc []byte, aad string, pool *secretmem.Pool) (*secretmem.Buf, bool) {
	if !pool.Locked() {
		return nil, false
	}
	return box.openBoundAllocated(enc, aad, pool.Alloc)
}

func (box *SecretBox) openBoundAllocated(enc []byte, aad string, alloc func(int) (*secretmem.Buf, error)) (*secretmem.Buf, bool) {
	if box == nil || len(enc) < box.encryption.Overhead() {
		return nil, false
	}
	buf, err := alloc(len(enc) - box.encryption.Overhead())
	if err != nil {
		return nil, false
	}
	if _, err := box.encryption.Open(buf.Bytes()[:0], nil, enc, []byte(aad)); err != nil {
		buf.Free()
		return nil, false
	}
	return buf, true
}

// SealBound 加密 token 并绑定 aad。box 为 nil 返回 ErrSecretBoxDisabled（由调用方决定 dev 是否允许明文兜底）。
func (box *SecretBox) SealBound(aad, plain string) ([]byte, error) {
	if box == nil {
		return nil, ErrSecretBoxDisabled
	}
	buf := []byte(sealAADPrefix + aad + "\x00" + plain)
	defer clear(buf)
	return box.Seal(buf)
}

// OpenBound 解密。ok=false 表示解不开或绑定不符（当作没有凭据）；legacy=true 表示这是没有绑定的旧密文。
func (box *SecretBox) OpenBound(enc []byte, aad string) (plain string, legacy, ok bool) {
	if box == nil || len(enc) == 0 {
		return "", false, false
	}
	p, err := box.Open(enc)
	if err != nil {
		return "", false, false
	}
	defer clear(p)
	text := string(p)
	rest, bound := strings.CutPrefix(text, sealAADPrefix)
	if !bound {
		return text, true, true
	}
	got, token, found := strings.Cut(rest, "\x00")
	if !found || subtle.ConstantTimeCompare([]byte(got), []byte(aad)) != 1 {
		return "", false, false
	}
	return token, false, true
}
