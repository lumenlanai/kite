package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// errMachineRemovedLocal 是本地哨兵错误：本机已被用户从 web **永久移除**（存在与本机机器码匹配的持久
// 移除标记），此刻又没有任何有效凭证 → ensureCredentials 拒绝自动重新设备授权，由 main / service 静默停止
// 启动。这是「移除机器后又弹授权页」的根治：handleRemoved 只能阻止**当前进程**重连，但进程被服务管理器
// （systemd --user Restart=always / 计划任务登录自启）重启后会重跑 ensureCredentials→无 token→设备
// 授权弹浏览器。持久标记让「已移除」跨进程重启存活，重启后据它拒绝 enroll、不再弹授权。
var errMachineRemovedLocal = errors.New("kite-daemon: 本机已被永久移除（本地移除标记匹配本机机器码），不自动重新接入")

// removedMarkerPath 返回「本机已被永久移除」标记文件路径——与 daemon.env 配置文件同目录的 `removed`。
// 与配置同目录保证前台运行与服务态（KITE_DAEMON_CONF_FILE 注入）解析到同一处。取不到配置路径返回空。
func removedMarkerPath() string {
	confPath := daemonConfPath() // 与连通性引导同一解析（KITE_DAEMON_CONF_FILE 优先 → defaultConfFile）
	if confPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(confPath), "removed")
}

// writeRemovedMarker 落「已移除」标记（移除信号到达时写），标记内容 = 被移除的**机器码**（machineID）。
//
// 为何绑机器码（[fix 2026-07-05]）：裸标记（无机器码）作用范围太广——多实例共用一个 `~/.config/kite/`
// 时，某个实例 / 某条重复 registry 条目被删就写下裸标记，会连坐同目录里机器码不同的正牌 daemon（实测：
// 影子进程被删写下裸标记 → 正牌 daemon 下次重启被焊死）。绑机器码后，启动门只在「标记机器码 == 本机机器码」
// 时才拦，不同机器码互不连坐。machineID 空则写空内容（removedMarkerMatches 对空机器码恒不匹配、不误拦）。
// 无法定位配置目录时返回错误（调用方降级为仅日志引导——不假装成功）。
func writeRemovedMarker(machineID string) error {
	p := removedMarkerPath()
	if p == "" {
		return errors.New("无法定位配置目录，跳过写移除标记")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(strings.TrimSpace(machineID)+"\n"), 0o600)
}

// removedMarkerExists 判断「已移除」标记文件是否存在（不看内容）。仅内部 / 测试用；启动门的判定走
// removedMarkerMatches（按机器码收窄）。
func removedMarkerExists() bool {
	p := removedMarkerPath()
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// removedMarkerMachineID 读出标记记录的机器码（去空白）；标记不存在 / 读失败返回 ("", false)。
func removedMarkerMachineID() (string, bool) {
	p := removedMarkerPath()
	if p == "" {
		return "", false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

// removedMarkerMatches 报告「已移除」标记是否**匹配给定机器码**——即标记存在且记录的机器码 == machineID。
// 收窄作用域的核心：机器码不同（被删的是另一台 / 某个重复条目）→ 不匹配 → 不连坐本机。machineID 为空
// （从未入册、拿不到机器码）→ 恒不匹配（宁可不拦也不误焊：拿不到机器码时无从判定「就是这一台被删」）。
// 升级前遗留的裸标记（内容非真实机器码，如旧版写的 "removed"）对任何真实机器码都不匹配 → 自然失效。
func removedMarkerMatches(machineID string) bool {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return false
	}
	got, ok := removedMarkerMachineID()
	return ok && got == machineID
}

// clearRemovedMarker 清除「已移除」标记（用户重新接入本机时调用：logout / 重装 / 卸载 / 设备授权成功 /
// 成功连上 relay 被 relay 接纳）。标记不存在视为成功（幂等）。
func clearRemovedMarker() error {
	p := removedMarkerPath()
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
