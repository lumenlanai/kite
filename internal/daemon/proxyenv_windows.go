//go:build windows

package daemon

import "golang.org/x/sys/windows/registry"

// detectSystemProxy 在 Windows 上读用户级 WinINET 系统代理设置（控制面板「Internet 选项」/ clash 等代理
// 工具「系统代理」写入处）：HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings 下的
//   - ProxyEnable (DWORD)：!=1 → 视为未启用系统代理；
//   - ProxyServer (REG_SZ)：原始值（"host:port" 或 "http=…;https=…;socks=…"），经 parseWinProxyServer 规整；
//   - ProxyOverride (REG_SZ)：绕行列表（"<local>;..."），原样塞进 Bypass 交 winBypassToNoProxy 转换。
//
// 任一缺失 / ProxyEnable!=1 / Server 解析为空 → 返回零值（无代理）。只读注册表、不写。
// 注意：TUN 模式 / 透明劫持的代理工具可能不写这里（系统代理 bypass 直连）——那种场景探测不到，
// 由用户在 daemon.env 显式设 HTTPS_PROXY 兜底（loadEnvFileFiltered 注入、mergeProxyEnv 尊重不覆盖）。
func detectSystemProxy() systemProxy {
	k, err := registry.OpenKey(
		registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`,
		registry.QUERY_VALUE,
	)
	if err != nil {
		return systemProxy{}
	}
	defer k.Close()

	if enable, _, err := k.GetIntegerValue("ProxyEnable"); err != nil || enable != 1 {
		return systemProxy{}
	}

	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil {
		return systemProxy{}
	}
	parsed := parseWinProxyServer(server)
	if parsed == "" {
		return systemProxy{}
	}

	override, _, _ := k.GetStringValue("ProxyOverride") // 缺失=无绕行列表，留空即可

	return systemProxy{Server: parsed, Bypass: override}
}
