package release

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
)

// ParsePublicKeyPEM 解析 PKIX/PEM 的 ed25519 公钥（daemon 解析编译进来的发布公钥、
// 签名工具 verify 子命令共用）。
func ParsePublicKeyPEM(pemBytes []byte) (ed25519.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("release: 公钥 PEM 解析失败")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("release: 公钥不是 ed25519（实为 %T）", key)
	}
	return pub, nil
}
