package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kardianos/service"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// launcherPathEnv 是 launcher 二进制路径的环境变量覆盖键。install 脚本装好 launcher
// 后据此告诉 service install 把 supervisor ExecStart 指向 launcher（而非 daemon 自己）；缺省则回落
// 「直接 supervise daemon」（向后兼容旧 install，仅失去自动回滚兜底、不变砖）。
const launcherPathEnv = "KITE_LAUNCHER_PATH"

// resolveLauncherPath 解析 launcher 二进制路径：env 覆盖优先，再探常见安装位。
// 返回空串 = 本机未装 launcher → serviceConfig 回落直接 supervise daemon（向后兼容）。
func resolveLauncherPath() string {
	if p := os.Getenv(launcherPathEnv); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, cand := range []string{"/usr/local/bin/kite-launcher", "/usr/bin/kite-launcher"} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	// launcher 与 daemon 同目录的兜底（少数自定义 INSTALL_DIR）。
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "kite-launcher")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return ""
}

// kiteSystemdScript 是 kardianos 内置 systemd unit 模板的逐字拷贝，改三处：
//   - WantedBy: multi-user.target → default.target。kardianos 原模板对 `--user` 实例硬编码
//     multi-user.target，但用户级 systemd 的启动目标是 default.target，multi-user.target 在用户实例里
//     **永不激活**——enable 的软链挂在它下面，登录/开机都拉不起服务，daemon 一直离线（本机实测坐实）。
//   - RestartSec: 120 → 5（崩溃后 5s 拉起，原 120s 太慢；StartLimitInterval=5/Burst=10 下 5s 间隔不触发限流）。
//   - OOMPolicy=continue：子 Codex 被内核 OOM 时只结束该子进程，不按 systemd 默认策略停止整台 daemon；
//     若主进程自身死亡，既有 Restart 策略仍负责拉起。
//
// 其余字段（ExecStart / WorkingDirectory / Restart / EnvironmentFile / Environment 注入 KITE_DAEMON_CONF_FILE）
// 与原模板逐字一致——绝不能丢，否则服务找不到配置文件 / 丢重启策略。仅 Linux 注入（serviceConfig GOOS 守门）；
// macOS 走 launchd、忽略此 Option。
const kiteSystemdScript = `[Unit]
Description={{.Description}}
ConditionFileIsExecutable={{.Path|cmdEscape}}
{{range $i, $dep := .Dependencies}}
{{$dep}} {{end}}

[Service]
StartLimitInterval=5
StartLimitBurst=10
ExecStart={{.Path|cmdEscape}}{{range .Arguments}} {{.|cmd}}{{end}}
{{if .ChRoot}}RootDirectory={{.ChRoot|cmd}}{{end}}
{{if .WorkingDirectory}}WorkingDirectory={{.WorkingDirectory|cmdEscape}}{{end}}
{{if .UserName}}User={{.UserName}}{{end}}
{{if .ReloadSignal}}ExecReload=/bin/kill -{{.ReloadSignal}} "$MAINPID"{{end}}
{{if .PIDFile}}PIDFile={{.PIDFile|cmd}}{{end}}
{{if and .LogOutput .HasOutputFileSupport -}}
StandardOutput=file:{{.LogDirectory}}/{{.Name}}.out
StandardError=file:{{.LogDirectory}}/{{.Name}}.err
{{- end}}
{{if gt .LimitNOFILE -1 }}LimitNOFILE={{.LimitNOFILE}}{{end}}
{{if .Restart}}Restart={{.Restart}}{{end}}
{{if .SuccessExitStatus}}SuccessExitStatus={{.SuccessExitStatus}}{{end}}
RestartSec=5
OOMPolicy=continue
EnvironmentFile=-/etc/sysconfig/{{.Name}}

{{range $k, $v := .EnvVars -}}
Environment={{$k}}={{$v}}
{{end -}}

[Install]
WantedBy=default.target
`

const kiteLaunchdConfig = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Disabled</key>
	<false/>
	{{- if .EnvVars}}
	<key>EnvironmentVariables</key>
	<dict>
		{{- range $k, $v := .EnvVars}}
		<key>{{html $k}}</key>
		<string>{{html $v}}</string>
		{{- end}}
	</dict>
	{{- end}}
	<key>SoftResourceLimits</key>
	<dict><key>NumberOfFiles</key><integer>4096</integer></dict>
	<key>KeepAlive</key>
	<{{bool .KeepAlive}}/>
	<key>Label</key>
	<string>{{html .Name}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{html .Path}}</string>
		{{- if .Config.Arguments}}
		{{- range .Config.Arguments}}
		<string>{{html .}}</string>
		{{- end}}
	{{- end}}
	</array>
	{{- if .ChRoot}}
	<key>RootDirectory</key>
	<string>{{html .ChRoot}}</string>
	{{- end}}
	<key>RunAtLoad</key>
	<{{bool .RunAtLoad}}/>
	<key>SessionCreate</key>
	<{{bool .SessionCreate}}/>
	{{- if .StandardErrorPath}}
	<key>StandardErrorPath</key>
	<string>{{html .StandardErrorPath}}</string>
	{{- end}}
	{{- if .StandardOutPath}}
	<key>StandardOutPath</key>
	<string>{{html .StandardOutPath}}</string>
	{{- end}}
	{{- if .UserName}}
	<key>UserName</key>
	<string>{{html .UserName}}</string>
	{{- end}}
	{{- if .WorkingDirectory}}
	<key>WorkingDirectory</key>
	<string>{{html .WorkingDirectory}}</string>
	{{- end}}
</dict>
</plist>
`

// 跨平台 daemon 自启形态（WS-2 GAP-2，用户决定）：daemon 必须跑在**登录用户态**，
// 继承用户 PATH / profile / Credential Manager / 桌面，否则找不到 npm 全局的 claude、读不到
// ~/.claude 登录态、Credential Manager per-user 桶错位、session-0 无桌面弹不了浏览器。
//
//   - Linux / macOS：走 kardianos UserService → systemd `systemctl --user` unit /
//     launchd `~/Library/LaunchAgents` plist（见 serviceConfig 的 Option["UserService"]）。
//   - Windows：**旁路 kardianos**——kardianos 的 Windows 后端只有 SCM 服务（UserName 当
//     ServiceStartName 需密码），**无用户态模式**，装出来必是 LocalSystem（四重错配）。故 Windows
//     改用 `schtasks /SC ONLOGON`（当前登录用户、登录自启、继承用户环境，见 service_windows.go）。
//
//	kite-daemon service install    注册 + enable + start（幂等：已存在则覆盖重装）
//	kite-daemon service uninstall  stop + 卸载
//	kite-daemon service run        作为服务进程入口（SCM / systemd / schtasks 调，非人手）

// serviceConfig 构建跨平台服务定义（仅用于 Linux/macOS 的 kardianos 路径；Windows 旁路不读它）。
func serviceConfig() *service.Config {
	c := &service.Config{
		Name:        "kite-daemon",
		DisplayName: "云鸢 Kite Daemon",
		Description: "云鸢 daemon：对 relay 维持出站长连接，驱动本地编码 agent。",
		Arguments:   []string{"service", "run"},
		// UserService=true → kardianos 落用户态：Linux=systemd `systemctl --user`、
		// macOS=launchd `~/Library/LaunchAgents`（而非 system-wide），继承登录用户环境。
		Option: service.KeyValue{"UserService": true, "LaunchdConfig": kiteLaunchdConfig},
	}
	c.EnvVars = map[string]string{"KITE_DAEMON_MANAGED": "1"}
	// 工作目录设为用户主目录，避免用户态服务 cwd 落到 `/`（WS-4 默认工作区前置：home 才是真实用户的）。
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		c.WorkingDirectory = home
	}
	// 让服务进程能找到配置文件：把当前 KITE_DAEMON_CONF_FILE 传进服务环境。
	// KITE_DAEMON_SERVICE 语义（重定义）：标记「无桌面/非交互会话」，**不再**等同「是服务」。
	// 用户态登录自启下进程有桌面、应允许弹浏览器，故此处不再注入该标记（仅留 CONF_FILE）。
	if conf := os.Getenv("KITE_DAEMON_CONF_FILE"); conf != "" {
		c.EnvVars["KITE_DAEMON_CONF_FILE"] = conf
	}
	// 自更新防变砖：装了 launcher 则把 supervisor ExecStart 指向 **launcher**——
	// 它永不自更新、每次重启先做回滚决策再 exec daemon payload，是新版崩溃循环时的兜底。daemon payload
	// 落用户可写目录、只有它自更新。未装 launcher（旧 install）→ Executable 留空、回落直接 supervise
	// daemon（`service run`），向后兼容、仅失去自动回滚。
	if launcher := resolveLauncherPath(); launcher != "" {
		c.Executable = launcher
		c.Arguments = nil // launcher 无子命令：直接 supervise（exec payload daemon）
		if pd := os.Getenv(selfupdate.PayloadDirEnv); pd != "" {
			if c.EnvVars == nil {
				c.EnvVars = map[string]string{}
			}
			c.EnvVars[selfupdate.PayloadDirEnv] = pd // 让 launcher 与 install 用同一 payload 目录
		}
	}
	// Linux systemd：注入自定义 unit 模板修 WantedBy=default.target + RestartSec=5（修 #6，见 kiteSystemdScript
	// 注释）。kardianos key="SystemdScript"。macOS 走 launchd、忽略此 Option，故仅 Linux 注入。
	if runtime.GOOS == "linux" {
		c.Option["SystemdScript"] = kiteSystemdScript
	}
	return c
}

var lingerFlagPath = func(name string) string { return "/var/lib/systemd/linger/" + name }
var runEnableLinger = func(name string) ([]byte, error) {
	return newSysCmd(context.Background(), "loginctl", "enable-linger", name).CombinedOutput()
}

// enableLingerBestEffort 为当前用户开启 systemd linger（修 #6）：让用户级 systemd 实例在「开机但未图形登录」
// 时也启动，否则 enable 的 user 服务重启后不自起、daemon 一直离线。仅 Linux；多发行版允许用户给自己 enable-linger
// （polkit set-self-linger），失败（需 root/被拒）仅告警 + 手动指引，绝不致命中断安装。
func enableLingerBestEffort() {
	if runtime.GOOS != "linux" {
		return
	}
	u, err := user.Current()
	if err != nil || strings.TrimSpace(u.Username) == "" {
		return
	}
	if _, err := os.Stat(lingerFlagPath(u.Username)); err == nil {
		return
	}
	if _, err := runEnableLinger(u.Username); err != nil {
		fmt.Fprintln(os.Stderr, agenttext.T(agenttext.ZH, "install.linger_failed", agenttext.P{"user": u.Username}))
		return
	}
	fmt.Println("✓ 已开启 linger（开机即自启，无需图形登录）。")
}

// program 实现 service.Interface，承载服务进程的 daemon 主循环。
type program struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    *zap.Logger
}

func (p *program) Start(service.Service) error {
	p.ctx, p.cancel = context.WithCancel(context.Background())
	go p.run()
	return nil
}

func (p *program) run() {
	cfg, err := LoadConfig()
	if err != nil {
		p.log.Error("服务加载配置失败", zap.Error(err))
		return
	}
	if err := ensureCredentialsWithRetry(p.ctx, cfg, p.log); err != nil {
		if errors.Is(err, errMachineRemovedLocal) {
			writeEnrollmentHint(p.log, "enroll.removed_hint")
			return
		}
		p.log.Error("服务取凭证失败", zap.Error(err))
		return
	}
	NewRelayLink(p.ctx, cfg, p.log).Run(p.ctx)
}

func (p *program) Stop(service.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

// resetCredentialsForReinstall clears the local identity only for an explicitly confirmed reset.
func resetCredentialsForReinstall(configs ...*Config) {
	store := keyringStore{}
	if len(configs) > 0 && configs[0] != nil {
		store = newKeyringStore(configs[0])
	}
	_ = store.Clear()
	_ = clearRemovedMarker()
}

// Activate a staged code only after the old process has stopped. Installers
// never expose the new code to a daemon still using the previous identity.
func prepareServiceEnrollment(cfg *Config, reset bool, codeFile string, stop func() error) error {
	if codeFile != "" {
		code, err := readEnrollmentCode(codeFile)
		defer clear(code)
		if err != nil || strings.TrimSpace(string(code)) == "" {
			return errors.New(agenttext.T(agenttext.ZH, "enroll.code_file_invalid", nil))
		}
	}
	if reset {
		if err := resetIdentity(context.Background(), cfg, stop, os.Stderr); err != nil {
			return err
		}
	} else {
		if err := stop(); err != nil {
			return fmt.Errorf("%s: %w", agenttext.T(agenttext.ZH, "enroll.service_stop_failed", nil), err)
		}
		if err := clearCredentialsForEnrollment(newKeyringStore(cfg)); err != nil {
			return err
		}
		if err := clearRemovedMarker(); err != nil {
			return fmt.Errorf("%s: %w", agenttext.T(agenttext.ZH, "enroll.removed_clear_failed", nil), err)
		}
	}
	if codeFile == "" {
		return nil
	}
	if err := os.Rename(codeFile, enrollmentCodeFilePath()); err != nil {
		return fmt.Errorf("%s: %w", agenttext.T(agenttext.ZH, "enroll.code_activate_failed", nil), err)
	}
	clearEnrollCodeRejected()
	clearEnrollQuota()
	clearDeviceAuthFile()
	return nil
}

var newDaemonService = service.New
var refreshDaemonService = refreshRunningService
var enableLingerAfterInstall = enableLingerBestEffort

// runServiceCommand 处理 `kite-daemon service <action>`。
func runServiceCommand(args []string) int {
	action := "install"
	if len(args) > 0 {
		action = args[0]
	}

	var reset, yes bool
	var codeFile string
	if action == "install" {
		var options []string
		if len(args) > 1 {
			options = args[1:]
		}
		for len(options) > 0 {
			arg := options[0]
			options = options[1:]
			switch arg {
			case "--reset":
				reset = true
			case "--yes":
				yes = true
			case "--enroll-code-file":
				if len(options) == 0 || options[0] == "" || codeFile != "" {
					fmt.Fprintln(os.Stderr, agenttext.T(agenttext.ZH, "enroll.code_file_invalid", nil))
					return 2
				}
				codeFile, options = options[0], options[1:]
			default:
				fmt.Fprintln(os.Stderr, "未知安装选项:", arg)
				return 2
			}
		}
		if yes && !reset {
			fmt.Fprintln(os.Stderr, "--yes 仅用于重置")
			return 2
		}
		if reset {
			if err := confirmReset(yes, terminalInput(), os.Stdin, os.Stderr); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
		}
	}
	cfg, cfgErr := LoadConfig()
	if action == "install" && !reset && identityRetired() {
		fmt.Fprintln(os.Stderr, errIdentityRetired.Error())
		return 1
	}
	if action == "install" && cfgErr != nil {
		fmt.Fprintln(os.Stderr, "读取配置失败:", cfgErr)
		return 1
	}
	if codeFile != "" && cfg.Token != "" {
		fmt.Fprintln(os.Stderr, agenttext.T(agenttext.ZH, "enroll.manual_token", nil))
		return 1
	}
	if action == "install" && (reset || codeFile != "") && runtime.GOOS == "windows" {
		stop := func() error {
			if runWindowsServiceCommand("stop") != 0 {
				return errors.New("无法停止服务")
			}
			return nil
		}
		if err := prepareServiceEnrollment(cfg, reset, codeFile, stop); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if codeFile != "" {
			return runWindowsServiceCommand("install-enroll")
		}
	}

	// Windows 旁路 kardianos：用户态登录自启走 schtasks /SC ONLOGON（见 service_windows.go）。
	// schtasks 起的任务直接跑裸 exe（经 main() 的默认 daemon 循环 + 信号处理），不走 `service run`，
	// 故 install/uninstall/start/stop 全交 schtasks 实现；本分支只在 windows 编译时有实体。
	if runtime.GOOS == "windows" {
		if action == "install" && !reset {
			enrolled, _, statusErr := statusIdentity(cfg)
			if statusErr != nil {
				fmt.Fprintln(os.Stderr, "无法读取接入状态，请检查本机凭据存储。")
				return 1
			}
			if !enrolled && enrollmentCodePresent() {
				return runWindowsServiceCommand("install")
			}
			return runWindowsServiceCommand("install-preserve")
		}
		return runWindowsServiceCommand(action)
	}

	log := newLogger()
	prog := &program{log: log}
	serviceDef := serviceConfig()
	svc, err := newDaemonService(prog, serviceDef)
	if err != nil {
		fmt.Fprintln(os.Stderr, "构建服务定义失败:", err)
		return 1
	}

	switch action {
	case "run":
		// 服务进程入口（SCM / systemd 调）。kardianos 据平台接管生命周期。
		if err := svc.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "服务运行失败:", err)
			return 1
		}
		return 0

	case "install":
		if reset || codeFile != "" {
			stop := func() error {
				err := svc.Stop()
				if err == nil {
					return nil
				}
				state, se := svc.Status()
				if se == nil && state == service.StatusStopped || errors.Is(se, service.ErrNotInstalled) {
					return nil
				}
				return err
			}
			if err := prepareServiceEnrollment(cfg, reset, codeFile, stop); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		} else {
			enrolled, _, identityErr := statusIdentity(cfg)
			if identityErr != nil {
				fmt.Fprintln(os.Stderr, "无法读取接入状态，请检查本机凭据存储。")
				return 1
			}
			state, statusErr := svc.Status()
			if statusErr != nil && !errors.Is(statusErr, service.ErrNotInstalled) {
				fmt.Fprintln(os.Stderr, "无法确认服务状态:", statusErr)
				return 1
			}
			if state == service.StatusRunning && (enrolled || !enrollmentCodePresent()) {
				if err := refreshDaemonService(serviceDef); err != nil {
					fmt.Fprintln(os.Stderr, "更新服务定义失败:", err)
					return 1
				}
				if enrolled {
					fmt.Println("✓ 这台电脑已经接入云鸢。这次只更新程序，保留接入，不需要重新授权。")
				}
				fmt.Println("✓ 服务仍在运行，现有工作会保留。新版本已就位，会在云鸢下次重启时生效。")
				return 0
			}
		}
		// 幂等重装：**先 stop 在跑的旧实例**，再卸旧定义、装新、启新。
		// 不先 stop 会留坑：旧 daemon 进程仍占着原 unit 的 cgroup，Uninstall（systemd
		// disable + 删 unit + daemon-reload）并不杀进程，随后 Install 改写 unit、Start 因
		// systemd 仍视该 unit「已 active」而成空操作——旧二进制赖着不退、新版本永不生效，
		// systemd 报 `Current command vanished from the unit file, execution ... won't be
		// resumed`。这正是「重装后更新没生效、像要重来」的真因（per-machine token 在 keyring，
		// 重装从不需要重新授权）。Stop 在首装时无旧实例会报错，忽略即可。
		if !reset && codeFile == "" {
			_ = svc.Stop()
		}
		_ = svc.Uninstall()
		if err := svc.Install(); err != nil {
			fmt.Fprintln(os.Stderr, "安装服务失败:", err)
			return 1
		}
		if err := svc.Start(); err != nil {
			// 装上了但起失败（如缺配置）——不致命，提示用户。
			fmt.Fprintln(os.Stderr, "服务已安装但启动失败（检查配置后手动 start）:", err)
			return 1
		}
		enableLingerAfterInstall() // 开机自启需 linger（修 #6）；best-effort，失败仅提示手动命令
		fmt.Println("✓ kite-daemon 服务已安装并启动。")
		return 0

	case "uninstall":
		if err := svc.Stop(); err != nil {
			status, statusErr := svc.Status()
			if statusErr != nil || status != service.StatusStopped {
				fmt.Fprintln(os.Stderr, "install_failed")
				return 1
			}
		}
		if err := svc.Uninstall(); err != nil {
			fmt.Fprintln(os.Stderr, "卸载服务失败:", err)
			return 1
		}
		if err := uninstallManagedRuntime(); err != nil {
			fmt.Fprintln(os.Stderr, "install_failed")
			return 1
		}
		// 与 install（resetCredentialsForReinstall）对齐：卸载也清「已移除」标记。否则单独卸载会遗留标记，
		// 日后干净重装 / 手工前台起 daemon 时被陈旧标记拦住（启动门按机器码匹配即拒）。卸载 = 用户主动拆除
		// 本机，清标记安全、幂等。
		_ = clearRemovedMarker()
		fmt.Println("✓ kite-daemon 服务已卸载。")
		return 0

	case "start":
		if err := svc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "启动服务失败:", err)
			return 1
		}
		return 0

	case "stop":
		if err := svc.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "停止服务失败:", err)
			return 1
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "未知 service 动作：%s（支持 install/uninstall/start/stop/run）\n", action)
		return 2
	}
}
