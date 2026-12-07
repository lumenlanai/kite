package daemon

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// secret_keys.go —— 密钥交付用到的两项本机身份材料：
// K_guard：过滤指纹的 HMAC 密钥。存进系统钥匙串，和 token 一样按安装 profile 隔离；
// 钥匙串不可用时退回凭证文件，此时只有高熵值的指纹才落盘。
//   - ownerSub：本机登录身份所属的账号 id。HPKE 的 AAD 用它，**不取 relay 帧里的任何字段**。
//     它不是机密，但要来自本机自己登录时拿到的账号凭证，而不是别人告诉 daemon 的。

const (
	keyGuardKey = "secret-guard-key" // 钥匙串里的项名；service 是按 profile 派生的 kite-daemon/<hash>
	keyOwnerSub = "owner-sub"
)

// loadGuardKey 取 K_guard：钥匙串优先；没有就生成一把存进去；钥匙串写不进去就退回凭证文件。
// degraded=true 表示 K_guard 落在凭证文件里（与指纹同处一个目录），调用方只为高熵值落盘指纹。
func (s keyringStore) loadGuardKey() (key []byte, degraded bool, err error) {
	if v, gerr := getKeyring(s.serviceName(), keyGuardKey); gerr == nil {
		if raw, derr := base64.RawStdEncoding.DecodeString(v); derr == nil && len(raw) == 32 {
			return raw, false, nil
		}
	}
	// 钥匙串里没有可用的：看凭证文件（降级介质）里有没有。
	if credFallbackEnabled() {
		if v := readCredFile().GuardKey; v != "" {
			if raw, derr := base64.RawStdEncoding.DecodeString(v); derr == nil && len(raw) == 32 {
				credFileDegraded.Store(true)
				return raw, true, nil
			}
		}
	}
	raw := make([]byte, 32)
	if _, rerr := rand.Read(raw); rerr != nil {
		return nil, false, fmt.Errorf("生成 K_guard 失败: %w", rerr)
	}
	enc := base64.RawStdEncoding.EncodeToString(raw)
	if serr := keyringCall(func() error { return keyringSet(s.serviceName(), keyGuardKey, enc) }); serr == nil {
		return raw, false, nil
	} else if !credFallbackEnabled() {
		return nil, false, serr
	}
	if ferr := mutateCredFile(func(c *credFileContent) { c.GuardKey = enc }); ferr != nil {
		return nil, false, errors.New("钥匙串和凭证文件都写不进 K_guard")
	}
	credFileDegraded.Store(true)
	return raw, true, nil
}

// loadOwnerSub 读本机记下的账号 id。
func (s keyringStore) loadOwnerSub() (string, error) {
	return s.loadCred(keyOwnerSub, func(c credFileContent) string { return c.OwnerSub })
}

// saveOwnerSub 记下账号 id。
func (s keyringStore) saveOwnerSub(sub string) error {
	return s.saveCred(keyOwnerSub, sub, func(c *credFileContent, v string) { c.OwnerSub = v })
}

// jwtSubject 从账号凭证（JWT）里取 sub，不验签：这份凭证是 daemon 刚从账号服务经 TLS 换到的，
// 这里只是读出账号 id 记下来，不拿它做任何授权判断。
func jwtSubject(jwt string) string {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return claims.Sub
}
