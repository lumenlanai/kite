// Package selfupdate 定义 launcher 与 daemon 共用的自更新磁盘契约。
//
// 为什么单独成包：自更新的防变砖逻辑横跨两个二进制——会自更新的 daemon（payload）与**永不自更新**
// 的 launcher（supervisor entry）。两端必须对同一组磁盘文件（升级标记 / 崩溃尝试
// 计数 / 已知坏版本名单 / payload 目录）的**名字、格式、语义逐字一致**——任何一端理解漂移都可能让
// 「回滚」变成「假回滚真变砖」。把契约收进一个纯 stdlib 包、双方 import，杜绝复制粘贴漂移。
//
// 磁盘布局（全在 payload 目录，用户可写）：
//
//	kite-daemon[.exe]                  payload：真正干活的 daemon，**只有它自更新**
//	kite-daemon[.exe].old              回滚源：daemon 替换前把当前复制为此（launcher 回滚用）
//	kite-daemon.update-pending         升级标记：daemon 替换后写、连回 relay 健康后清；launcher 据它判回滚
//	kite-launcher.attempts             崩溃尝试计数：launcher 每次「带标记启动」自增，健康后清
//	kite-daemon.failed-versions        已知坏版本名单：launcher 回滚时追加坏版本，daemon 升级器据它拒装
//	kite-daemon.rollback-reasons       每个坏版本**为什么**进名单（崩溃循环 / 二进制被删），如实报给界面
package selfupdate

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// 磁盘契约文件名（launcher 与 daemon 共用）。
const (
	// MarkerName 是升级标记文件名：daemon 自更新替换后写、新版连回 relay 健康后清。
	MarkerName       = "kite-daemon.update-pending"
	LastDownloadName = "kite-daemon.last-download"
	// AttemptsName 是崩溃尝试计数文件名：launcher 每次「带标记启动」自增，daemon 健康后清。
	AttemptsName = "kite-launcher.attempts"
	// FailedName 是已知坏版本名单文件名：launcher 回滚时追加，daemon 升级器据它拒装（防回滚后被反复推同一坏版本）。
	FailedName = "kite-daemon.failed-versions"
	// ReasonName 记「这个版本为什么进了坏版本名单」。名单本身只有版本号，
	// 于是所有回滚在界面上都长成同一句「已回滚」，读起来像「这版代码有问题」——
	// 而 2026-09-07 那次真实原因是杀软把刚落盘的二进制隔离了，与代码无关。
	// 单独一个文件而不是改名单格式：名单被 daemon / relay 按行读，改格式会打破向后兼容。
	ReasonName = "kite-daemon.rollback-reasons"
	// DeferMarkerName 是「升级避让计时标记」文件名：daemon 首次因活跃会话
	// 避让某升级时写、落地 / 取消 / 目标族更替时清。daemon/systemd 反复重启会重置内存计时——不持久化则
	// 「避让上限（starvation cap）」永不触发（长命会话把机器钉在旧版含安全漏洞版）。启动时据它重新武装
	// cap 定时器（systemd 可能在避让途中重启）。daemon 独用（不像 update-pending 由 launcher 也读）。
	DeferMarkerName = "kite-daemon.upgrade-deferred"
	// OldSuffix 是回滚源后缀（payload 替换前的备份）。
	OldSuffix = ".old"
	// NewSuffix 是下载临时文件后缀（同目录、同 fs 保 rename 原子）。
	NewSuffix = ".new"
)

// 防变砖策略常量。
const (
	// MaxLaunchAttempts 是「带升级标记连续启动」的容忍上限：超过即判新版崩溃循环、launcher 回滚 .old。
	// 含义：第 1~N 次带标记启动都给新版机会（它可能正常起来并在健康窗口内清标记）；第 N+1 次仍见标记
	// = 新版起不来/起来就崩 N 次没清标记 → 回滚。配 systemd RestartSec=5，N=3 ≈ 崩后 ~15-20s 内回滚。
	MaxLaunchAttempts = 3
)

// Pending 是升级标记文件内容。
type Pending struct {
	RunID       string `json:"runId,omitempty"`
	FromVersion string `json:"fromVersion"` // 升级前版本（回滚目标）
	ToVersion   string `json:"toVersion"`   // 升级目标版本（连崩则进 failed-versions）
	UnixSeconds int64  `json:"unixSeconds"` // 升级发起时刻（诊断用；回滚判据走 attempts 计数，非时间）
}

// DaemonBinaryName 是 payload 二进制基名（Windows 带 .exe）。launcher 据此定位要 exec / 回滚的目标。
func DaemonBinaryName() string {
	if runtime.GOOS == "windows" {
		return "kite-daemon.exe"
	}
	return "kite-daemon"
}

// DaemonPath 是 payload 二进制完整路径。
func DaemonPath(dir string) string { return filepath.Join(dir, DaemonBinaryName()) }

// OldPath 是回滚源完整路径。
func OldPath(dir string) string { return DaemonPath(dir) + OldSuffix }

// MarkerPath 是升级标记完整路径。
func MarkerPath(dir string) string { return filepath.Join(dir, MarkerName) }

// ReadPending 读升级标记；present=false 表示无标记（正常稳态，非错误）。
func ReadPending(dir string) (p Pending, present bool, err error) {
	b, err := os.ReadFile(MarkerPath(dir))
	if os.IsNotExist(err) {
		return Pending{}, false, nil
	}
	if err != nil {
		return Pending{}, false, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		// 标记损坏：当作存在但内容不可信（launcher 仍据 attempts 计数兜底回滚）。
		return Pending{}, true, err
	}
	return p, true, nil
}

// WritePending 原子写升级标记（daemon 替换后调）。
func WritePending(dir string, p Pending) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return atomicWrite(MarkerPath(dir), b, 0o644)
}

// ClearPending 清升级标记 + 尝试计数（daemon 连回 relay 健康后调）。
// 幂等：文件不存在不报错。**不**清 failed-versions——坏版本要永久记住、防被反复推。
func ClearPending(dir string) error {
	if err := os.Remove(MarkerPath(dir)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return ResetAttempts(dir)
}

// ReadAttempts 读崩溃尝试计数（无文件 / 损坏均回 0）。
func ReadAttempts(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, AttemptsName))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// BumpAttempts 自增并持久化尝试计数，返回自增后的值（launcher 带标记启动时调）。
func BumpAttempts(dir string) (int, error) {
	n := ReadAttempts(dir) + 1
	return n, atomicWrite(filepath.Join(dir, AttemptsName), []byte(strconv.Itoa(n)), 0o644)
}

// ResetAttempts 清零尝试计数（幂等）。
func ResetAttempts(dir string) error {
	if err := os.Remove(filepath.Join(dir, AttemptsName)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ReadFailedVersions 读已知坏版本名单（每行一个版本号，空名单回 nil）。
func ReadFailedVersions(dir string) []string {
	f, err := os.Open(filepath.Join(dir, FailedName))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v := strings.TrimSpace(sc.Text()); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// IsFailedVersion 判某版本是否在已知坏版本名单（daemon 升级器据此拒装）。
func IsFailedVersion(dir, version string) bool {
	for _, v := range ReadFailedVersions(dir) {
		if v == version {
			return true
		}
	}
	return false
}

// AddFailedVersion 把坏版本追加进名单（launcher 回滚时调）；已在名单则空操作（幂等）。
func AddFailedVersion(dir, version string) error {
	version = strings.TrimSpace(version)
	if version == "" || IsFailedVersion(dir, version) {
		return nil
	}
	existing := ReadFailedVersions(dir)
	existing = append(existing, version)
	return atomicWrite(filepath.Join(dir, FailedName), []byte(strings.Join(existing, "\n")+"\n"), 0o644)
}

// RemoveFailedVersion clears a failed version after a healthy boot or an owner-confirmed retry.
func RemoveFailedVersion(dir, version string) error {
	versions := ReadFailedVersions(dir)
	for i, candidate := range versions {
		if candidate == version {
			versions = append(versions[:i], versions[i+1:]...)
			return atomicWrite(filepath.Join(dir, FailedName), []byte(strings.Join(versions, "\n")+"\n"), 0o644)
		}
	}
	return nil
}

// 回滚原因取值。只有这两种，且必须分得开——它们要用户做的事完全不同：
// 前者等修好的新版本，后者要用户去把安装目录加进杀软白名单。
const (
	// ReasonCrashLoop：新版真的反复起不来（带升级标记连续启动超过上限）。
	ReasonCrashLoop = "crash-loop"
	// ReasonPayloadVanished：新版落盘后**文件从磁盘上消失了**——它可能根本没崩，
	// 甚至已经正常连上过 relay。绝大多数是杀毒软件把新落盘的可执行文件隔离掉了。
	ReasonPayloadVanished = "payload-vanished"
)

// ReadRollbackReasons 读「版本 → 回滚原因」。文件不存在 / 读不动一律回空，
// 绝不因此阻断接入——原因是诊断信息，缺了不该让机器连不上。
func ReadRollbackReasons(dir string) map[string]string {
	raw, err := os.ReadFile(filepath.Join(dir, ReasonName))
	if err != nil {
		return nil
	}
	out := map[string]string{}
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RecordRollbackReason 记下某版本的回滚原因（launcher 回滚时与 AddFailedVersion 成对调用）。
// 幂等覆盖：同一版本若因不同原因回滚过两次，留最后一次——当下的事实比历史更有用。
func RecordRollbackReason(dir, version, reason string) error {
	version, reason = strings.TrimSpace(version), strings.TrimSpace(reason)
	if version == "" || reason == "" {
		return nil
	}
	all := ReadRollbackReasons(dir)
	if all == nil {
		all = map[string]string{}
	}
	if all[version] == reason {
		return nil
	}
	all[version] = reason
	buf, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, ReasonName), buf, 0o644)
}

// ── 升级避让计时标记────────────────────────────
//
// 为什么要持久化：避让上限（cap）由 wall-clock 定时器强制，而非「下次重连 / 会话关闭」事件驱动——
// daemon/systemd 可能在避让途中重启（RestartSec=5），只靠内存计时会被反复重置、cap 永不触发，长命会话
// 把机器永久钉在旧版（含安全漏洞版）。故首次避让即持久化「起始时刻」，启动时读回重新武装定时器。
//
// 失效 / 取消（C.2，修「target 变更计时继续」与「relay 停发即 reset」自相矛盾）：marker 带 Family
// （目标族 = 基线 SemVer）+ WrittenAt（max-age 判据）。campaign 回滚后陈旧 marker 若已过 cap，绝不能
// 让某个**无关**新升级首次下发就无宽限强杀——故换族即重置计时、超 max-age 即视作过期不 escalate，relay
// 亦可下发显式 Cancel 帧清 marker。

// DeferMarker 是升级避让计时标记文件内容。
type DeferMarker struct {
	RunID     string `json:"runId,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	// Target 当前避让的完整目标版本（诊断 + 重启后重试用；随下发最新 target 更新，同族不重置计时）。
	Target string `json:"target"`
	// Family 是目标的基线 SemVer。更换目标族会重置计时，
	// 不继承陈旧 marker 已耗的 cap（防瞬时无宽限强杀无关升级，C.2 critical）。
	Family string `json:"family"`
	// MaxDeferSeconds 本次避让的有效上限秒数（0 或缺省 = 用 daemon 侧默认 cap）：随下发 wire.MaxDeferSeconds
	// 落盘，重启后 re-arm 沿用同一 cap（否则重启后回落默认 cap、丢失调度层意图）。
	MaxDeferSeconds int `json:"maxDeferSeconds,omitempty"`
	// FirstDeferredAtUnix 首次避让时刻（cap 计时锚点，同族多次避让不更新）。
	FirstDeferredAtUnix int64 `json:"firstDeferredAtUnix"`
	// WrittenAtUnix 最近一次写标记时刻（max-age 判据：marker 本身太老 = 陈旧、视作过期，防久悬 marker 复活）。
	WrittenAtUnix int64 `json:"writtenAtUnix"`
}

// DeferMarkerPath 是避让标记完整路径。
func DeferMarkerPath(dir string) string { return filepath.Join(dir, DeferMarkerName) }

// ReadDeferMarker 读避让标记；present=false 表示无标记（未在避让，正常态）。损坏当作不存在（保守）。
func ReadDeferMarker(dir string) (m DeferMarker, present bool, err error) {
	b, err := os.ReadFile(DeferMarkerPath(dir))
	if os.IsNotExist(err) {
		return DeferMarker{}, false, nil
	}
	if err != nil {
		return DeferMarker{}, false, err
	}
	if e := json.Unmarshal(b, &m); e != nil {
		// 损坏标记：当作不存在（下次避让会重写；比「当存在但字段全零 → FirstDeferredAt=0 → 瞬时过 cap」安全）。
		return DeferMarker{}, false, e
	}
	return m, true, nil
}

// WriteDeferMarker 原子写入避让标记，在首次避让或同族更换目标时调用。
func WriteDeferMarker(dir string, m DeferMarker) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return atomicWrite(DeferMarkerPath(dir), b, 0o644)
}

// ClearDeferMarker 在升级落地、显式取消或目标族更替时清除标记。重复调用安全。
func ClearDeferMarker(dir string) error {
	if err := os.Remove(DeferMarkerPath(dir)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// atomicWrite 先在同目录写临时文件，再原子重命名，避免断电留下半截契约。
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// LastDownload records the actual network bytes used by the last update.
type LastDownload struct {
	Version string `json:"version"`
	Mode    string `json:"mode"`
	Bytes   int64  `json:"bytes"`
}

func WriteLastDownload(dir string, d LastDownload) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, LastDownloadName), b, 0o644)
}

func ReadLastDownload(dir string) (LastDownload, error) {
	var d LastDownload
	b, err := os.ReadFile(filepath.Join(dir, LastDownloadName))
	if err != nil {
		return d, err
	}
	err = json.Unmarshal(b, &d)
	return d, err
}
