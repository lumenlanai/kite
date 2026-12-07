package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// 系统 keyring 持久化 per-machine token + machineId（设备授权拿到后存，重启从此取直连）。
// 跨平台：Linux Secret Service (libsecret) / macOS Keychain / Windows 凭据管理器。
//
// headless 无 Secret Service（`org.freedesktop.secrets` 缺失）时 keyring 必败——
// 会自动回退到 conf 目录下权限为 0600 的凭证文件。
// 设 KITE_DAEMON_TOKEN_FILE_FALLBACK=0 可关闭。降级状态随 hello 回报。
// 读写语义：keyring 永远优先；keyring 写成功时清文件同名字段（不留新旧分叉）；文件仅作降级介质。

const (
	keyringService      = "kite-daemon"   // 旧版全局分桶；仅用于一次兼容读取
	keyringScopedPrefix = "kite-daemon/"  // 按安装 profile 隔离，避免临时 daemon 写入正式服务的凭据。
	keyTokenSuffix      = "/token"        // per-machine 接入 token
	keyMachineKey       = "machine-id"    // 入册分配的 machineId
	keyRefreshKey       = "refresh-token" // account device flow refresh token
	keyLegacyDisabled   = "legacy-fallback-disabled"
)

// keyring 原语注入点：生产直通 go-keyring；单测换成可控失败/内存 fake，
// 无 Secret Service 的回退路不依赖真 D-Bus 环境即可钉死。
var (
	keyringSet    = keyring.Set
	keyringGet    = keyring.Get
	keyringDelete = keyring.Delete
)

// errKeyringEmpty：keyring 里没有该项（首启 / 未授权）。
var (
	errKeyringEmpty       = errors.New("keyring 无凭证")
	errKeyringLocked      = errors.New(agenttext.T(agenttext.ZH, "keyring.locked", nil))
	errKeyringUnavailable = errors.New(agenttext.T(agenttext.ZH, "keyring.unavailable", nil))
)

type keyringClass int

const (
	keyringOK keyringClass = iota
	keyringNotFound
	keyringUnavailable
	keyringLocked
	keyringOther
)

var (
	keyringCallTimeout = 10 * time.Second
	keyringStuck       atomic.Bool
	keyringTimeoutMu   sync.Mutex
	keyringTimedOut    int // Guarded by keyringTimeoutMu; several in-flight calls may time out.
)

func keyringCall(fn func() error) error {
	if runtime.GOOS != "linux" {
		return fn()
	}
	if credStoreFileOnly() {
		return errKeyringUnavailable
	}
	if keyringStuck.Load() {
		return errKeyringLocked
	}
	if keyringProbe() != nil {
		return errKeyringUnavailable
	}
	if keyringStuck.Load() {
		return errKeyringLocked
	}
	done := make(chan error)
	timedOut := make(chan struct{})
	go func() {
		err := fn()
		select {
		case done <- err:
		case <-timedOut:
			keyringTimeoutMu.Lock()
			keyringTimedOut--
			keyringStuck.Store(keyringTimedOut > 0)
			keyringTimeoutMu.Unlock()
		}
	}()
	timer := time.NewTimer(keyringCallTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		keyringTimeoutMu.Lock()
		keyringTimedOut++
		keyringStuck.Store(true)
		keyringTimeoutMu.Unlock()
		close(timedOut)
		return errKeyringLocked
	}
}

// keyringStore 是凭证仓：系统 keyring 优先 + 文件回退。
//
// service 按「relay + 配置文件」派生安装 profile。旧版所有 daemon（正式服务、临时
// stage、不同 relay）都写同一个 `kite-daemon/token`，任一临时实例都能覆盖正式凭证：正式进程靠
// 内存旧 token 继续在线，自更新重启后才读到被污染值并永久 401。profile 隔离后不同安装互不读写；
// 旧全局槽只作一次兼容读取，且必须等 relay hello.ack 确认 machineID 后才迁入 scoped 槽。
type keyringStore struct {
	service string
}

// newKeyringStore 为当前 daemon 安装派生稳定凭证 profile。配置文件路径参与派生，使同一用户下
// 正式 launchd 与历史 stage/工作树实例即使连同一 relay 也绝不共享凭证；relay 参与派生，使测试
// relay 与生产天然隔离。只使用非机密元数据。
func newKeyringStore(cfg *Config) keyringStore {
	relayURL := ""
	if cfg != nil {
		relayURL = strings.TrimSpace(cfg.RelayURL)
	}
	conf := filepath.Clean(daemonConfPath())
	sum := sha256.Sum256([]byte(relayURL + "\n" + conf))
	return keyringStore{service: keyringScopedPrefix + hex.EncodeToString(sum[:8])}
}

func (s keyringStore) serviceName() string {
	if strings.TrimSpace(s.service) == "" {
		return keyringService
	}
	return s.service
}

func (s keyringStore) isScoped() bool { return s.serviceName() != keyringService }

// LoadToken 取存储的 per-machine token；keyring 无/不可用时回落凭证文件；都无 → errKeyringEmpty。
func (s keyringStore) LoadToken() (string, error) {
	return s.loadCred("token", func(c credFileContent) string { return c.Token })
}

// SaveToken 存 per-machine token（keyring 失败自动回退文件，见文件头）。
func (s keyringStore) SaveToken(token string) error {
	return s.saveCred("token", token, func(c *credFileContent, v string) { c.Token = v })
}

// LoadMachineID 取入册分配的 machineId。
func (s keyringStore) LoadMachineID() (string, error) {
	return s.loadCred(keyMachineKey, func(c credFileContent) string { return c.MachineID })
}

// SaveMachineID 存 machineId。
func (s keyringStore) SaveMachineID(id string) error {
	return s.saveCred(keyMachineKey, id, func(c *credFileContent, v string) { c.MachineID = v })
}

// LoadRefreshToken 取 account refresh token（静默续期材料）；无 → errKeyringEmpty。
func (s keyringStore) LoadRefreshToken() (string, error) {
	return s.loadCred(keyRefreshKey, func(c credFileContent) string { return c.Refresh })
}

// SaveRefreshToken 存 account refresh token（设备授权 / 续期成功后写，重启复用做静默续期）。
func (s keyringStore) SaveRefreshToken(v string) error {
	return s.saveCred(keyRefreshKey, v, func(c *credFileContent, value string) { c.Refresh = value })
}

// Clear 清空当前安装身份（注销 / 重装重新授权用）——token + machineId + refresh 全删
// （keyring + 回退文件）。scoped profile 另写一个非敏感 tombstone：保留全局 legacy 凭证供其它尚未
// 迁移的 profile 使用，但本 profile 不得在清空后又回退读到它、静默接回旧账号。
func (s keyringStore) Clear() error {
	service := s.serviceName()
	for _, key := range []string{"token", keyMachineKey, keyRefreshKey} {
		_ = keyringCall(func() error { return keyringDelete(service, key) })
	}
	if s.isScoped() {
		_ = keyringCall(func() error { return keyringSet(service, keyLegacyDisabled, "1") })
	}
	// scoped profile 永远不删除旧全局槽：迁移窗口内另一个（正式）profile 可能仍靠它首启。
	// tombstone 只禁止本 profile 回退；只有无法解析配置、明确落到 legacy store 的旧兼容调用才直接清旧槽。
	_ = mutateCredFile(func(c *credFileContent) { c.Token = ""; c.MachineID = ""; c.Refresh = "" })
	return nil
}

// ClearToken 只清 token、**保留 machine-id**。重装场景用它：只需清掉可能被 relay
// 标 removed 的旧毒化 token，machineId 保留 → 新进程仍报同一 id、relay 复用同条，不再换 id / 留僵尸。
// （即便 machineId 也丢了，稳定指纹派生 id 会兜底恒等；此处是纵深防御、最小惊讶。）
func (s keyringStore) ClearToken() error {
	_ = keyringCall(func() error { return keyringDelete(s.serviceName(), "token") })
	// 与 Clear 相同：profile 只能清自己的 token，不能删共享 legacy 兼容输入。
	_ = mutateCredFile(func(c *credFileContent) { c.Token = "" })
	return nil
}

// loadCred 读一项：scoped keyring 优先，其次是当前配置目录的凭证文件；二者都没有时才兼容读取
// 旧版的全局 keyring。兼容值只进本进程内存，绝不立即复制；必须等 relay hello.ack
// 确认 machineID 后由 PromoteLegacy 写入 scoped 槽，避免把已被临时实例污染的值固化。
func (s keyringStore) loadCred(key string, pick func(credFileContent) string) (string, error) {
	v, err := getKeyring(s.serviceName(), key)
	if err == nil {
		return v, nil
	}
	if credFallbackEnabled() {
		if fv := pick(readCredFile()); fv != "" {
			credFileDegraded.Store(true)
			return fv, nil
		}
	}
	if s.isScoped() && !errors.Is(err, errKeyringUnavailable) && !errors.Is(err, errKeyringLocked) {
		if _, disabledErr := getKeyring(s.serviceName(), keyLegacyDisabled); disabledErr == nil {
			return "", errKeyringEmpty
		}
		if legacy, legacyErr := getKeyring(keyringService, key); legacyErr == nil {
			return legacy, nil
		}
	}
	if errors.Is(err, errKeyringUnavailable) {
		return "", errKeyringEmpty
	}
	return "", err
}

// saveCred 写一项：scoped keyring 成功即清文件同名字段（不留分叉）；失败且回退开启时写文件（0600/0700）
// 并标降级；回退也失败 / 被禁用时把原始 keyring 错误如实抛回（调用方 WARN，行为与旧版一致）。
func (s keyringStore) saveCred(key, value string, set func(*credFileContent, string)) error {
	if err := keyringCall(func() error { return keyringSet(s.serviceName(), key, value) }); err != nil {
		if !credFallbackEnabled() {
			return err
		}
		if ferr := mutateCredFile(func(c *credFileContent) { set(c, value) }); ferr != nil {
			return errors.Join(err, ferr)
		}
		credFileDegraded.Store(true)
		return nil
	}
	// keyring 可用：best-effort 清掉降级文件里的同名字段（keyring 恢复后不留旧值分叉）。
	_ = mutateCredFile(func(c *credFileContent) { set(c, "") })
	return nil
}

// PromoteAccepted 在 relay 已接纳 hello 且回传的 machineID 与本进程一致后，把**本次连接实际出示
// 并被接纳的 token**写入当前 profile。绝不能在 ACK 后重读 legacy：旧 stage 可能在 dial 与 ACK
// 之间再次覆盖全局槽，重读会把未验证的新污染值固化。refresh token 没有参与本次认证，不在这里迁移；
// 它只有实际静默续期成功后才由 healAuth 写入 scoped profile。
//
// 认证失败、machineID 不一致或 token 为空时调用方/本方法均不迁移。因此 legacy 污染最多让
// 本轮连接得到 401，不会进入正式 profile。若 scoped token 已由显式 env/bootstrap 写入，本方法
// 仍要按 ACK 的精确值校正 token 并补齐 machineID，不能因 token 已存在而留下半个 profile。
func (s keyringStore) PromoteAccepted(machineID, acceptedToken string) error {
	if !s.isScoped() || strings.TrimSpace(machineID) == "" || strings.TrimSpace(acceptedToken) == "" {
		return nil
	}
	if token, err := getKeyring(s.serviceName(), "token"); err != nil || token != acceptedToken {
		if err := s.SaveToken(acceptedToken); err != nil {
			return err
		}
	}
	if storedMachineID, err := getKeyring(s.serviceName(), keyMachineKey); err != nil || storedMachineID != machineID {
		if err := s.SaveMachineID(machineID); err != nil {
			return err
		}
	}
	return nil
}

// getKeyring 取一项，并归一化未找到、不可用及锁定错误。
func getKeyring(service, key string) (string, error) {
	var v string
	get := keyringGet
	err := keyringCall(func() error {
		var err error
		v, err = get(service, key)
		return err
	})
	switch classifyKeyringErr(err) {
	case keyringNotFound:
		return "", errKeyringEmpty
	case keyringUnavailable:
		return "", errKeyringUnavailable
	case keyringLocked:
		return "", errKeyringLocked
	case keyringOther:
		return "", err
	}
	if v == "" {
		return "", errKeyringEmpty
	}
	return v, nil
}
