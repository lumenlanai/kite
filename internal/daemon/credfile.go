package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// ── 系统凭据仓不可用时的文件回退 ──
//
// headless Linux 常态无 Secret Service（gnome-keyring / D-Bus secrets），token 存 keyring 必败 →
// 此前 daemon 每次重启都要重新设备授权（可用性破损态）。回退策略：keyring 失败时自动把凭证落
// **0600 文件（目录 0700）**，与同目录 daemon.env 的既有敏感度一致，不引入新等级暴露面；降级
// **显式可观测**（日志 + hello 上报 → 网页机器详情标注），绝不静默。
//
// 安全边界：
//   - 文件仅在 keyring 真失败时才写（有 keyring 的机器零变化、不落盘）；keyring 恢复可用后，
//     成功写 keyring 的同时清掉文件同名字段（不留新旧分叉）。
//   - KITE_DAEMON_TOKEN_FILE_FALLBACK=0/false 显式禁用（高安部署可关，回到「重启重新授权」语义）。
//   - 路径固定在 conf 目录（KITE_DAEMON_CONF_FILE 同目录；无则 os.UserConfigDir()/kite），
//     不进临时目录（凭证要跨重启存活）、不受请求输入影响。

// credFileName 凭证回退文件名（conf 目录下；0600 user-owned）。
const credFileName = "credentials.json"

// credFileDegraded —— 本进程已发生「凭证走文件存储」（写回退成功 / 从文件读到凭证）。
// hello 据此上报 relay（credFileFallback），网页机器详情标注降级。进程级单值（一 daemon 一凭证仓）。
var credFileDegraded atomic.Bool

// credStorageDegraded 报告凭证存储是否已降级为文件（hello 上报用）。
func credStorageDegraded() bool { return credFileDegraded.Load() }

// credFallbackEnabled 控制文件回退，默认开启。设为 0 或 false 可关闭。
func credFallbackEnabled() bool {
	v := strings.TrimSpace(os.Getenv("KITE_DAEMON_TOKEN_FILE_FALLBACK"))
	return v != "0" && !strings.EqualFold(v, "false")
}

func credStoreFileOnly() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("KITE_DAEMON_CRED_STORE")), "file")
}

// credFilePath 凭证回退文件路径：conf 文件同目录优先（与 daemon.env / device-auth.txt 同处、
// 同敏感度）；无 conf env 时回落用户配置目录；两者都取不到回空（回退不可用）。
func credFilePath() string {
	if cf := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE")); cf != "" {
		return filepath.Join(filepath.Dir(cf), credFileName)
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "kite", credFileName)
	}
	return ""
}

// credFileContent 凭证文件结构（与 keyring 各键同构）。
// Refresh = account device flow 换来的 refresh token：per-machine token 被
// relay 判废（401/轮换）时，凭它静默换新 account JWT → re-enroll，免交互式设备授权（免人工点批准）。
type credFileContent struct {
	Token     string `json:"token,omitempty"`
	MachineID string `json:"machineId,omitempty"`
	Refresh   string `json:"refresh,omitempty"`
	// GuardKey 是密钥交付过滤指纹的 K_guard（KD-E）：钥匙串不可用时的降级存放，此时只有高熵值的指纹才落盘。
	GuardKey string `json:"guardKey,omitempty"`
	// OwnerSub 是本机登录身份所属的账号 id（非机密）：密钥交付的 AAD 用它，不取 relay 帧里的任何字段。
	OwnerSub string `json:"ownerSub,omitempty"`
}

// readCredFile 读凭证文件；不存在 / 解析失败按空内容处理（error 仅在读 IO 异常时返回）。
func readCredFile() credFileContent {
	var c credFileContent
	path := credFilePath()
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	_ = json.Unmarshal(data, &c) // 损坏文件按空处理（诚实：等价于凭证丢失，走重新授权）
	return c
}

// mutateCredFile 读-改-写凭证文件（临时文件 + rename 原子替换；目录 0700、文件 0600）。
// mutate 后内容为空（两字段都空）时直接删除文件（不留空壳）。
func mutateCredFile(mutate func(*credFileContent)) error {
	path := credFilePath()
	if path == "" {
		return os.ErrNotExist
	}
	c := readCredFile()
	mutate(&c)
	if c.Token == "" && c.MachineID == "" && c.Refresh == "" && c.GuardKey == "" && c.OwnerSub == "" {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
