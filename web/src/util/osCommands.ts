// 按机器 OS 给「需到客户机本地执行的命令」的单一真相源。
//
// machine.os 来自 daemon hello 上报的 runtime.GOOS（[需求8 AC-19]）：'linux' | 'darwin' | 'windows'。
// 真机反馈的「删除弹窗给的是 Linux 命令」根因正是 web 此前不知机器 OS、文案写死一种；
// 有了 os 字段后，所有「展示给用户去客户机敲的命令」都按该机 OS 分流。
//
// 红线（CLAUDE.md / 需求12）：
//   - OS 空（旧 daemon 未上报）→ **回落「多平台全列」**，不臆测、不回归（让用户照自己系统挑）。
//   - 命令本身（kite-daemon service …）是产品自带 CLI 的静态文案，可内置；运行时配置（域名等）不在此。
//
// 供需求 12（删除/卸载命令）/ 需求 2（shell 授予）/ 需求 5（安装引导）/ 需求 7（离线重拉）共用，
// 避免各 UI 再各写一份 OS 判断而漂移。

import restartCommands from '../../shared/machine-restart-commands.json'

const restartCommand = (os: KnownOS): string => {
  const command = restartCommands.find((c) => c.os === os)
  if (!command) throw new Error(`Missing restart command for ${os}`)
  return command.cmd
}

export type MachineOS = string | undefined

export type KnownOS = 'linux' | 'darwin' | 'windows'

export interface OsCommand {
  os: KnownOS
  label: string // 展示用平台名（Linux / macOS / Windows）
  cmd: string
}

const PLATFORMS: ReadonlyArray<{ os: KnownOS; label: string }> = [
  { os: 'linux', label: 'Linux' },
  { os: 'darwin', label: 'macOS' },
  { os: 'windows', label: 'Windows' },
]

// 归一化 runtime.GOOS：仅三平台值有效，其余（空 / 未知 / 旧 daemon 未报）→ undefined（触发多平台回落）。
export function normalizeOS(os: MachineOS): KnownOS | undefined {
  if (os === 'linux' || os === 'darwin' || os === 'windows') return os
  return undefined
}

// daemon 可执行文件的**绝对安装路径**（按各 OS install 布局 PayloadDir）。
// 给用户的命令一律用它拼——`kite-daemon` **不在任何 PATH**（只有 launcher 在 /usr/local/bin），裸命令必
// `command not found`。使用完整路径使复制的命令可独立于 PATH 执行。
// 用户不可用命令]）。自定义 KITE_DAEMON_PAYLOAD_DIR 的极少数装法由 install 的 PATH symlink 兜底。
const DAEMON_PATH: Record<KnownOS, string> = {
  linux: '~/.local/share/kite/bin/kite-daemon',
  darwin: '~/Library/Application\\ Support/Kite/bin/kite-daemon',
  windows: '$env:LOCALAPPDATA\\Kite\\bin\\kite-daemon.exe',
}

// 拼「在客户机执行 daemon 子命令」的**可直接粘贴**命令：Windows 用 PowerShell 调用运算符 `&` 起带空格 /
// 环境变量的路径（裸引号路径 PowerShell 不执行）；类 Unix 直接跑全路径（~ 展开、`\ ` 转义空格 shell 认）。
function daemonExec(os: KnownOS, sub: string): string {
  return os === 'windows' ? `& "${DAEMON_PATH.windows}" ${sub}` : `${DAEMON_PATH[os]} ${sub}`
}

// 通用：把「按 OS 拼命令」的构造器按机器 OS 收敛成命令列表。
//   - 已知 OS → 单条该平台命令；
//   - 未知   → 全平台全列（回落，不臆测）。
function commandsFor(os: MachineOS, build: (o: KnownOS) => string): OsCommand[] {
  const all: OsCommand[] = PLATFORMS.map((p) => ({ os: p.os, label: p.label, cmd: build(p.os) }))
  const norm = normalizeOS(os)
  return norm ? all.filter((c) => c.os === norm) : all
}

// 卸载本机 daemon 服务的命令（删除/永久移除机器弹窗用）。
// relay 卸不了本机 daemon（零入站口 + 用户态服务只能本机命令卸），故引导用户到该机执行。
export function uninstallCommands(os: MachineOS): OsCommand[] {
  return commandsFor(os, (o) => daemonExec(o, 'service uninstall'))
}

// 把命令列表压成一行可读文案（用于弹窗分层后果等内联场景）：
//   - 单条 → 直接命令；
//   - 多条 → 「Linux：xxx；macOS：xxx；Windows：xxx」。
export function inlineCommands(cmds: OsCommand[]): string {
  if (cmds.length === 1) return cmds[0].cmd
  return cmds.map((c) => `${c.label}：${c.cmd}`).join('；')
}

// ── shell 授予完整开启步骤──
// 真机反馈：原 shell 授予提示太空泛（用户不知在哪设、要重启）。按该机 OS 给完整命令：
// daemon.env 配置文件路径 + 写入 KITE_DAEMON_ALLOW_SHELL=1 的命令 + 重启 daemon 命令。
// 配置真相核自 daemon config.go：defaultConfFile()（路径）+ envBool ALLOW_SHELL（开关）。
export interface ShellEnableSteps {
  os: KnownOS
  label: string
  confPath: string // daemon.env 路径（按 OS）
  enableCmd: string // 写入 ALLOW_SHELL=1 的命令（可复制粘贴）
  restartCmd: string // 重启 user 态 daemon 服务令配置生效
}

const SHELL_STEPS: Record<KnownOS, Omit<ShellEnableSteps, 'os' | 'label'>> = {
  linux: {
    confPath: '~/.config/kite/daemon.env',
    enableCmd:
      'mkdir -p ~/.config/kite && echo "KITE_DAEMON_ALLOW_SHELL=1" >> ~/.config/kite/daemon.env',
    restartCmd: restartCommand('linux'),
  },
  darwin: {
    // 路径含空格（"Application Support"）须转义——否则用户把这段 <code> 复制进命令（cat/open/编辑）时 zsh
    // 在空格处断开 → `no such file or directory: …/Library/Application`（真机反馈）。
    // 与下方 enableCmd 同款转义，保持一致、copy-safe。
    confPath: '~/Library/Application\\ Support/Kite/daemon.env',
    enableCmd:
      'mkdir -p ~/Library/Application\\ Support/Kite && echo "KITE_DAEMON_ALLOW_SHELL=1" >> ~/Library/Application\\ Support/Kite/daemon.env',
    restartCmd: restartCommand('darwin'),
  },
  windows: {
    confPath: '%LOCALAPPDATA%\\Kite\\daemon.env',
    // PowerShell 一行写入（比记事本手改更可复制；目录由 daemon 首启已建）。
    enableCmd: 'Add-Content "$env:LOCALAPPDATA\\Kite\\daemon.env" "KITE_DAEMON_ALLOW_SHELL=1"',
    // 重启 = 杀掉 daemon **并确保有人把它拉回来**，新 daemon 重读 daemon.env → ALLOW_SHELL 生效。
    // 真机教训（别再给「错误命令」）：装好后这一会话里 daemon 常是 install 直接拉起的**裸进程、没有 launcher 在 supervise**
    //（launcher 只注册到「下次登录自启」）。此时光 `Stop-Process kite-daemon` 没人重拉 → 客户机直接离线到下次登录。
    // 故：先停 daemon；若没有 launcher 在跑，就隐藏窗口拉起 launcher（它再 spawn→wait→respawn daemon，读新 env）。
    // 已有 launcher 在跑则它自己会重拉，不重复起。全程 PowerShell 原生 `;`（**不用 `&&`**，Win PowerShell 5.x 不认 `&&`）。
    restartCmd: restartCommand('windows'),
  },
}

// 任意平台兜底重启（上面平台专属命令不通时用这条）——按 OS 给**该平台 shell 能跑**的形式：
// 类 Unix 用 `&&`（bash 认）；Windows 用 PowerShell 原生 `;`（Win PowerShell 5.x 不认 `&&`，会报
//「标记"&&"不是此版本中的有效语句分隔符」——真机踩过）。Win 兜底直接重拉 launcher（不依赖 kite-daemon 在 PATH）。
export function shellRestartFallback(os: MachineOS): string {
  if (normalizeOS(os) === 'windows') {
    return 'Start-Process "$env:LOCALAPPDATA\\Kite\\kite-launcher.exe" -WindowStyle Hidden'
  }
  // 类 Unix：全路径（不依赖 kite-daemon 在 PATH）+ && 串联（bash 认）。未知 OS 回落 linux 路径。
  const p = DAEMON_PATH[normalizeOS(os) === 'darwin' ? 'darwin' : 'linux']
  return `${p} service stop && ${p} service start`
}

// 按机器 OS 返回 shell 开启步骤：已知 OS → 单条该平台；未知 → 三平台全列（让用户照自己系统挑）。
export function shellEnableSteps(os: MachineOS): ShellEnableSteps[] {
  const all: ShellEnableSteps[] = PLATFORMS.map((p) => ({
    os: p.os,
    label: p.label,
    ...SHELL_STEPS[p.os],
  }))
  const norm = normalizeOS(os)
  return norm ? all.filter((s) => s.os === norm) : all
}

// ── 离线机重新拉起 daemon 的命令──
// 机器离线时 web 不能让用户束手无策：按该机 OS 给「在客户机敲什么把 daemon 拉回来」。
// OS 未知 → 三平台全列 + 提示「按你的系统选」。常见问题文案按 OS 分流在 i18n（fleet.offline.issues.*）。
export interface RelaunchStep {
  os: KnownOS
  label: string
  cmd: string
}

// ── 双实例自助清理──
// 「疑似双实例」根因：同机注册了两套自启（Windows 历史版本可能计划任务 KiteDaemon + HKCU Run 值
// KiteDaemon 并存；类 Unix 为服务 + 手动进程并存），各拉一个 daemon 互相顶替。
// 清理两步（真相核自 daemon service_windows.go：官方 `service uninstall` 会**一并清掉两处 Windows
// 自启注册**，幂等）：① 官方卸载清全部自启注册 + 停掉残余进程；② `service install` 重新注册一套并拉起。
export interface DualInstanceCleanupSteps {
  os: KnownOS
  label: string
  stopCmd: string // ① 清全部自启注册 + 停残余进程
  reinstallCmd: string // ② 重新注册一套自启并拉起
}

// ── 工作区前缀示例（接入后按机器设置工作区，OS 感知目录格式）──
// 接入时 web 不知机器 OS，故 OnboardModal 不再给工作区输入（旧的盘符/正斜杠示例只能猜）。
// 接入后机器已上报真实 OS，「机器设置」按该 OS 给对的路径格式示例（Windows 盘符反斜杠 / 类 Unix 正斜杠）。
// OS 未知（旧 daemon 未报）→ 同时给两种形态，让用户照自己系统填，不臆测一种误导。
const WS_EXAMPLE: Record<KnownOS, string> = {
  linux: '/home/me/work\n/srv/repos',
  darwin: '/Users/me/work\n/Users/me/repos',
  windows: 'C:\\Users\\me\\work\nD:\\repos',
}

export function workspaceExample(os: MachineOS): string {
  const norm = normalizeOS(os)
  if (norm) return WS_EXAMPLE[norm]
  // 未知 OS：类 Unix + Windows 各给一行，覆盖两种目录格式。
  return '/home/me/work\nC:\\Users\\me\\work'
}

// ── 连通性自助：代理排查步骤──
// 整机靠代理出网（clash / sing-box 等）时 relay 长连可能连不上：给「在 daemon.env 配 HTTPS_PROXY 或开
// KITE_DAEMON_USE_SYSTEM_PROXY=1 后按 OS 重启」的步骤。confPath / restartCmd 复用 SHELL_STEPS 单一真相源，
// 命令不在组件硬编码；代理地址用占位示例（用户替换成自己的）。
export interface ProxyTroubleshootSteps {
  os: KnownOS
  label: string
  confPath: string // daemon.env 路径（按 OS）
  setProxyCmd: string // 在 daemon.env 加 HTTPS_PROXY 行
  useSystemProxyCmd: string // 在 daemon.env 加 KITE_DAEMON_USE_SYSTEM_PROXY=1
  restartCmd: string // 按 OS 重启 daemon 使配置生效
}

// 代理地址占位示例（clash / sing-box 常见本地 http 口）；用户替换成自己的实际代理。不是运行时配置、是文案示例。
const PROXY_PLACEHOLDER = 'http://127.0.0.1:7890'

// 各平台「往 daemon.env 追加配置行」的命令（confPath / restartCmd 复用 SHELL_STEPS，不重复维护）。
const PROXY_APPEND: Record<KnownOS, Pick<ProxyTroubleshootSteps, 'setProxyCmd' | 'useSystemProxyCmd'>> = {
  linux: {
    setProxyCmd: `mkdir -p ~/.config/kite && echo "HTTPS_PROXY=${PROXY_PLACEHOLDER}" >> ~/.config/kite/daemon.env`,
    useSystemProxyCmd:
      'mkdir -p ~/.config/kite && echo "KITE_DAEMON_USE_SYSTEM_PROXY=1" >> ~/.config/kite/daemon.env',
  },
  darwin: {
    setProxyCmd: `mkdir -p ~/Library/Application\\ Support/Kite && echo "HTTPS_PROXY=${PROXY_PLACEHOLDER}" >> ~/Library/Application\\ Support/Kite/daemon.env`,
    useSystemProxyCmd:
      'mkdir -p ~/Library/Application\\ Support/Kite && echo "KITE_DAEMON_USE_SYSTEM_PROXY=1" >> ~/Library/Application\\ Support/Kite/daemon.env',
  },
  windows: {
    setProxyCmd: `Add-Content "$env:LOCALAPPDATA\\Kite\\daemon.env" "HTTPS_PROXY=${PROXY_PLACEHOLDER}"`,
    useSystemProxyCmd: 'Add-Content "$env:LOCALAPPDATA\\Kite\\daemon.env" "KITE_DAEMON_USE_SYSTEM_PROXY=1"',
  },
}

// 按机器 OS 返回代理排查步骤：已知 OS → 单条该平台；未知 → 三平台全列（让用户照自己系统挑）。
export function proxyTroubleshootSteps(os: MachineOS): ProxyTroubleshootSteps[] {
  const all: ProxyTroubleshootSteps[] = PLATFORMS.map((p) => ({
    os: p.os,
    label: p.label,
    confPath: SHELL_STEPS[p.os].confPath,
    restartCmd: SHELL_STEPS[p.os].restartCmd,
    ...PROXY_APPEND[p.os],
  }))
  const norm = normalizeOS(os)
  return norm ? all.filter((s) => s.os === norm) : all
}
