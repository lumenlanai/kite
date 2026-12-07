package daemon

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/secrethpke"
)

// secret_hpke.go —— 密钥交付的 HPKE（RFC 9180）封装。
//
// 套件：mode_base；KEM DHKEM(X25519, HKDF-SHA256)（0x0020）；KDF HKDF-SHA256（0x0001）；
// AEAD ChaCha20-Poly1305（0x0003）。info 固定。aad 由请求 id、本机登录账号、会话 id 和变量名组成。
// 浏览器按密钥保管应用的请求记录组装 AAD，daemon 按自己内存里的登记组装，两边必须逐字节一致。

const (
	secretDeliveryInfo = "lumenlan/keytail/secret-delivery/v1"
	secretSuiteID      = secrethpke.SuiteID
	// 种子 = X25519 私钥原始 32 字节。
	secretSeedLen = 32
	// 取件码 P 长 32 字节。
	secretPickupLen = 32
)

func secretKEM() hpke.KEM             { return hpke.DHKEM(ecdh.X25519()) }
func secretInfo() []byte              { return []byte(secretDeliveryInfo) }
func b64u(b []byte) string            { return base64.RawURLEncoding.EncodeToString(b) }
func unb64u(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// secretKeyMaterial 是一次请求的一次性密钥材料：全部在锁页池里。
type secretKeyMaterial struct {
	seed *secretmem.Buf // X25519 私钥种子
	pick *secretmem.Buf // 取件码 P
}

// newSecretKeyMaterial 生成种子与取件码。池用满时整体失败。
func newSecretKeyMaterial(pool *secretmem.Pool) (*secretKeyMaterial, error) {
	seed, err := pool.Alloc(secretSeedLen)
	if err != nil {
		return nil, err
	}
	pick, err := pool.Alloc(secretPickupLen)
	if err != nil {
		seed.Free()
		return nil, err
	}
	if _, err := rand.Read(seed.Bytes()); err != nil {
		seed.Free()
		pick.Free()
		return nil, err
	}
	if _, err := rand.Read(pick.Bytes()); err != nil {
		seed.Free()
		pick.Free()
		return nil, err
	}
	return &secretKeyMaterial{seed: seed, pick: pick}, nil
}

// zero 清零并归还。幂等。
func (m *secretKeyMaterial) zero() {
	if m == nil {
		return
	}
	m.seed.Free()
	m.pick.Free()
}

// regenPickup 换一个取件码（密钥保管应用报 locator 撞车时用）。
func (m *secretKeyMaterial) regenPickup() error {
	_, err := rand.Read(m.pick.Bytes())
	return err
}

// publicKey 由种子派生接收方公钥（base64url 无填充，43 字符）。
func (m *secretKeyMaterial) publicKey() (string, error) {
	priv, err := secretKEM().NewPrivateKey(m.seed.Bytes())
	if err != nil {
		return "", err
	}
	return b64u(priv.PublicKey().Bytes()), nil
}

// verifier = SHA-256("ktpickup/verify/v1" ‖ P)，base64url 无填充。
func (m *secretKeyMaterial) verifier() string {
	h := sha256.New()
	h.Write([]byte("ktpickup/verify/v1"))
	h.Write(m.pick.Bytes())
	return b64u(h.Sum(nil))
}

// locator = base64url(SHA-256("ktpickup/locate/v1" ‖ P))[:22]。
func (m *secretKeyMaterial) locator() string {
	h := sha256.New()
	h.Write([]byte("ktpickup/locate/v1"))
	h.Write(m.pick.Bytes())
	return b64u(h.Sum(nil))[:22]
}

// pickupHeader 是取件请求头的值 b64url(P)。它会进 HTTP 头，调用方用完不要留着。
func (m *secretKeyMaterial) pickupHeader() string { return b64u(m.pick.Bytes()) }

// openDelivery 用种子解开密钥保管应用给的密文。enc / ct 都是 base64url 无填充。
// 返回的明文在堆上，调用方拷进锁页池后立刻清零。
func (m *secretKeyMaterial) openDelivery(suite, encB64, ctB64 string, aad []byte) ([]byte, error) {
	if suite != secretSuiteID {
		return nil, fmt.Errorf("不认识的密文套件")
	}
	enc, err := unb64u(encB64)
	if err != nil || len(enc) != 32 {
		return nil, errors.New("密文封装密钥格式不对")
	}
	ct, err := unb64u(ctB64)
	if err != nil || len(ct) < 16 {
		return nil, errors.New("密文格式不对")
	}
	recipient, err := secrethpke.Recipient(m.seed.Bytes(), enc, secretInfo())
	if err != nil {
		return nil, err
	}
	pt, err := recipient.Open(aad, ct)
	if err != nil {
		return nil, errors.New("解密失败")
	}
	return pt, nil
}

// Runtime and session deliveries use independent info/AAD domains. All lengths
// are byte lengths (u16 BE); rejecting overflow avoids ambiguous encodings.
func runtimeAAD(releaseID string, k runtimeKeyIdent, reqID string) ([]byte, error) {
	return secrethpke.RuntimeAAD(releaseID, k.OwnerSub, k.BindingID, k.AuthSeq, k.ItemGeneration, k.MachineID, k.MachineEpoch, k.BootID, reqID)
}

func (m *secretKeyMaterial) openRuntimeRelease(suite, encB64, ctB64 string, aad []byte) ([]byte, error) {
	if suite != secretSuiteID {
		return nil, errors.New("runtime suite mismatch")
	}
	enc, err := unb64u(encB64)
	if err != nil || len(enc) != 32 {
		return nil, errors.New("runtime encapsulation invalid")
	}
	ct, err := unb64u(ctB64)
	if err != nil || len(ct) < 16 {
		return nil, errors.New("runtime ciphertext invalid")
	}
	recipient, err := secrethpke.Recipient(m.seed.Bytes(), enc, []byte(secrethpke.RuntimeInfo))
	if err != nil {
		return nil, err
	}
	pt, err := recipient.Open(aad, ct)
	if err != nil {
		return nil, errors.New("runtime opening failed")
	}
	return pt, nil
}
