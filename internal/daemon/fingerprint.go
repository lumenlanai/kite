package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// fingerprint.go —— 本机稳定指纹（用户 2026-07-04 拍板「同一台机器机器码永不变，
// 无论生成多少次」）。指纹是 relay 确定性派生 machine_id 的**源**：relay 用 hash(owner+指纹) 铸 id，
// 故同一台机同一账号无论重装 / 卸载 / keyring 丢失多少次都恒得同一 machine_id，从源头消灭重复僵尸。
//
// 平台硬件 id 由各 fingerprint_<os>.go 提供（platformHardwareID）；本文件负责规范化 + 文件回落。

// stableMachineFingerprint 返回规范化本机指纹（64 位 hex，非 PII、字符集收敛以过 relay boundedString）。
// 取源优先级：
//  1. 平台硬件 id（Linux /etc/machine-id、macOS IOPlatformUUID、Windows MachineGuid）——OS 级，
//     daemon 重装 / 卸载都不动它，最稳。
//  2. 全失败 → conf 同目录持久 UUID 文件（machine-fingerprint，survive 重装：uninstall/logout 不删 conf）。
//  3. 连文件都落不了（极罕见）→ 空串（relay 回落随机 uuid，退化为旧行为、不崩）。
func stableMachineFingerprint() string {
	if hw := strings.TrimSpace(platformHardwareID()); hw != "" {
		return hashFingerprint("hw:" + hw)
	}
	if f := persistedFingerprintFallback(); f != "" {
		return hashFingerprint("file:" + f)
	}
	return ""
}

// hashFingerprint 把原始指纹规范化成 64 位 hex（稳定、非 PII、过 boundedString/字符集闸）。
func hashFingerprint(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// fingerprintFallbackPath 返回持久指纹文件路径——与 daemon.env 同目录的 `machine-fingerprint`
// （与 removed marker 同址解析，survive 重装）。取不到配置目录返回空。
func fingerprintFallbackPath() string {
	conf := daemonConfPath()
	if conf == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(conf), "machine-fingerprint")
}

// persistedFingerprintFallback 读（或首次生成）持久指纹随机串。仅在平台硬件 id 拿不到时用。
// 首次生成 16 字节随机数落盘（0600），之后每次读回同值——同一安装内稳定。
func persistedFingerprintFallback() string {
	p := fingerprintFallbackPath()
	if p == "" {
		return ""
	}
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	id := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return ""
	}
	if err := os.WriteFile(p, []byte(id+"\n"), 0o600); err != nil {
		return ""
	}
	return id
}
