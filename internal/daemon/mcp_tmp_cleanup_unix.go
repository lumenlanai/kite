//go:build !windows

package daemon

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// mcp_tmp_cleanup_unix.go —— 清掉 daemon 异常退出时留下的临时 MCP 配置（kite-mcp-*.json）。
//
// 会话正常结束时调用方会删掉它；daemon 被杀、机器断电时就留在系统临时目录里，而文件里有那个会话的身份密钥
// （mcpServers.kite.env）。密钥只对签发它的 daemon 进程有效，但不该留在盘上。
// 只删同时满足三条的：本用户所有的普通文件；修改时间早于 minAge；kite 桥指向的 socket 已经连不上
// （同一用户另起的 daemon 正在用的不动）。

const mcpStaleConfigAge = 10 * time.Minute

func cleanStaleMCPConfigs(dir string, minAge time.Duration, now time.Time) int {
	// 会话注入配置与一次性调用注入配置同一形态、同一风险（里面有会话身份密钥），一并回收。
	paths, _ := filepath.Glob(filepath.Join(dir, "kite-mcp-*.json"))
	headless, _ := filepath.Glob(filepath.Join(dir, "kite-headless-mcp-*.json"))
	paths = append(paths, headless...)
	removed := 0
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < minAge {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Getuid() {
			continue
		}
		if sock := mcpConfigSocket(path); sock != "" && mcpSocketAlive(sock) {
			continue
		}
		if os.Remove(path) == nil {
			removed++
		}
	}
	return removed
}

// mcpConfigSocket 读出配置里 kite 桥的 --socket 参数（读不出返回空）。
func mcpConfigSocket(path string) string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 64<<10 {
		return ""
	}
	var cfg struct {
		MCPServers map[string]struct {
			Args []string `json:"args"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return ""
	}
	// 查找当前服务键和旧版兼容键，确保能回收升级前创建的会话套接字。
	for _, key := range []string{mcpServerName, legacyKiteMCPServerName, legacyMCPServerName} {
		args := cfg.MCPServers[key].Args
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--socket" {
				return args[i+1]
			}
		}
	}
	return ""
}

// dialUnixTimeout 单独成变量只为让单测能模拟拨号的各种错误。
var dialUnixTimeout = func(path string, d time.Duration) (net.Conn, error) {
	return net.DialTimeout("unix", path, d)
}

// mcpSocketAlive 报告 path 上的 socket 是否还有人在听。只有「文件不在」（ENOENT）和「没人听」
// （ECONNREFUSED）、路径不是 socket（ENOTSOCK）才算死。macOS 连接普通文件报 ENOTSOCK，
// Linux 则报 ECONNREFUSED；两者都明确没有监听者。超时、EAGAIN（对端 backlog 满）按存活处理——
// 否则忙的 daemon 的 socket 目录会在回收时被删掉。地址过长会先报 EINVAL；此时若 Stat
// 确认目标是普通文件，也可回收。Stat 跟随符号链接，指向活 socket 的长路径仍保守保留。
func mcpSocketAlive(path string) bool {
	c, err := dialUnixTimeout(path, 300*time.Millisecond)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOTSOCK) {
			return false
		}
		info, statErr := os.Stat(path)
		return statErr != nil || !info.Mode().IsRegular()
	}
	_ = c.Close()
	return true
}
