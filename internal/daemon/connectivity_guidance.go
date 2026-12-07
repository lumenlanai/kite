package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.uber.org/zap"
)

// 连通性自助引导：daemon 多次 dial 连不上 relay（典型：整机靠系统/本地代理出网，
// account 设备授权 / enroll 走 http.Transport 认 *_PROXY 能成，但 relay 长连此前不认代理 → 机器授权了却
// 在网页里始终看不到）时，打一段可照做的引导（daemon.env 绝对路径 + HTTPS_PROXY 行 + opt-in 标志 +
// 按 OS 重启命令）落 stderr + 持久 guidance 文件，便于云端 / 用户都能看到、自助修。
//
// 文本生成是 OS 无关纯函数（便于表格单测）；落地（写文件 / 节流 stderr）由 RelayLink 方法承接。

// connFailGuidanceThreshold 是「连续 dial 连不上」累计达多少次才提示（避免单次网络抖动误报）。var 便于测试。
var connFailGuidanceThreshold = 3

// connFailGuidanceLogEvery 是达阈值后每隔多少次再 stderr 一次（节流，避免每轮重连刷屏；guidance 文件每次覆盖）。
var connFailGuidanceLogEvery = 10

// isConnectivityFailure 判一次断连是否「dial 阶段连不上」：没连上过（uptimeMs==0）且非
// 鉴权断（auth 走自愈/停服，非「连不上」）、非本地主动关、非正常关。dial 阶段失败 reason 形如 dial_refused/
// dial_timeout/read_timeout/dns/tls/conn_reset/abnormal_1006/eof/unknown——统一以「uptime==0 且非
// auth/normal/going_away/local_closed」收口，免逐个枚举遗漏。连上过再断（uptime>0）= 链路本通、非「连不上」。
func isConnectivityFailure(reason string, uptimeMs int64) bool {
	if uptimeMs > 0 {
		return false
	}
	switch reason {
	case "auth", "normal", "going_away", "local_closed":
		return false
	default:
		return true
	}
}

// daemonConfPath 返回 daemon 配置文件（daemon.env）的解析路径：优先显式 KITE_DAEMON_CONF_FILE
// （systemd / launchd / install 注入），否则回落 defaultConfFile()（按 OS 固定路径）。取不到回空。
func daemonConfPath() string {
	if p := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE")); p != "" {
		return p
	}
	return defaultConfFile()
}

// connectivityGuidancePath 返回连通性引导文件路径——与 daemon.env 同目录的 `connectivity-guidance.txt`。
// 取不到配置目录返回空（调用方降级为仅日志引导，不假装写成功）。
func connectivityGuidancePath() string {
	conf := daemonConfPath()
	if conf == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(conf), "connectivity-guidance.txt")
}

// writeConnectivityGuidance 把引导文本写到 guidance 文件（每次覆盖、幂等）。无法定位配置目录返回错误。
func writeConnectivityGuidance(text string) error {
	p := connectivityGuidancePath()
	if p == "" {
		return errors.New("无法定位配置目录，跳过写连通性引导文件")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(text), 0o600)
}

// restartCmdForOS 返回按 OS 重启 daemon 使 daemon.env 生效的命令（复用 web osCommands 同款范式）：
//   - windows：Stop-Process 让常驻 launcher 重拉（重读 daemon.env）；无 launcher 在跑则隐藏窗口拉起它；
//   - darwin ：launchctl kickstart -k；
//   - 其它（linux 等）：systemctl --user restart。
func restartCmdForOS(goos string) string {
	switch goos {
	case "windows":
		return `Stop-Process -Name kite-daemon -Force -ErrorAction SilentlyContinue; ` +
			`if (-not (Get-Process kite-launcher -ErrorAction SilentlyContinue)) { Start-Process "$env:LOCALAPPDATA\Kite\kite-launcher.exe" -WindowStyle Hidden }`
	case "darwin":
		return `launchctl kickstart -k gui/$(id -u)/kite-daemon`
	default:
		return `systemctl --user restart kite-daemon`
	}
}

// buildConnectivityGuidance 生成「连不上 relay 怎么自助」的可照做引导文本。
// 纯函数（confPath + goos 注入），便于表格单测。无感叹号 / 无 emoji（文案红线）。
func buildConnectivityGuidance(confPath, goos string) string {
	if strings.TrimSpace(confPath) == "" {
		confPath = "<daemon.env>（无法定位，请查 daemon 安装目录）"
	}
	var b strings.Builder
	b.WriteString("kite-daemon 多次连不上 relay。若本机整机靠代理出网（clash / sing-box 等），")
	b.WriteString("relay 长连可能没走代理——按以下任一方式让它走代理后重启 daemon。\n")
	b.WriteString("\n方式一：在 daemon.env 显式配代理\n")
	b.WriteString("  配置文件：" + confPath + "\n")
	b.WriteString("  加一行（把地址换成你的代理）：HTTPS_PROXY=http://127.0.0.1:7890\n")
	b.WriteString("\n方式二：让 daemon 自动探测系统代理\n")
	b.WriteString("  在上面的 daemon.env 加一行：KITE_DAEMON_USE_SYSTEM_PROXY=1\n")
	b.WriteString("\n改完后重启 daemon 使配置生效：\n")
	b.WriteString("  " + restartCmdForOS(goos) + "\n")
	return b.String()
}

// emitConnectivityGuidance 在 dial 连不上累计达阈值后落地引导：写 guidance 文件（每次覆盖、
// 幂等）+ 按节流打 stderr（首次达阈值 + 之后每 connFailGuidanceLogEvery 次）。仅 Run goroutine 串行调，无并发。
func (l *RelayLink) emitConnectivityGuidance(streak int) {
	if streak < connFailGuidanceThreshold {
		return
	}
	text := buildConnectivityGuidance(daemonConfPath(), runtime.GOOS)
	if err := writeConnectivityGuidance(text); err != nil {
		l.log.Warn("写连通性引导文件失败", zap.Error(err))
	}
	if streak == connFailGuidanceThreshold || (streak-connFailGuidanceThreshold)%connFailGuidanceLogEvery == 0 {
		l.log.Warn("多次连不上 relay，可能本机靠代理出网但 relay 长连未走代理；按以下引导自助：\n" + text)
	}
}
