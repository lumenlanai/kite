//go:build linux

package daemon

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Linux 上从 /proc 读进程组与监听端口，不依赖 ps / lsof（精简发行版与容器里常常没有）。
const procGroupSparingSupported = true

// listProcGroup 列出进程组 pgid 里的全部进程（含组长）。
func listProcGroup(pgid int) ([]procGroupMember, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []procGroupMember
	for _, entry := range entries {
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if readErr != nil {
			continue // 进程刚好退出
		}
		ppid, group, ok := parseProcStat(string(raw))
		if ok && group == pgid {
			members = append(members, procGroupMember{PID: pid, PPID: ppid})
		}
	}
	return members, nil
}

// parseProcStat 从 /proc/<pid>/stat 取 ppid 与 pgrp。comm 可以含空格与括号，所以从最后一个 ')' 之后切。
func parseProcStat(stat string) (ppid, pgrp int, ok bool) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(stat[end+1:])
	// fields[0]=state, [1]=ppid, [2]=pgrp
	if len(fields) < 3 {
		return 0, 0, false
	}
	var err error
	if ppid, err = strconv.Atoi(fields[1]); err != nil {
		return 0, 0, false
	}
	if pgrp, err = strconv.Atoi(fields[2]); err != nil {
		return 0, 0, false
	}
	return ppid, pgrp, true
}

// listeningPIDs 找出组员里正在监听这些端口的进程。
func listeningPIDs(ports []int, members []procGroupMember) ([]int, error) {
	wanted := make(map[int]bool, len(ports))
	for _, port := range ports {
		wanted[port] = true
	}
	inodes := map[string]bool{}
	readable := false
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		found, err := listeningSocketInodes(table, wanted)
		if err != nil {
			continue
		}
		readable = true
		for inode := range found {
			inodes[inode] = true
		}
	}
	if !readable {
		return nil, errors.New("无法读取本机监听端口表")
	}
	var pids []int
	for _, member := range members {
		dir := filepath.Join("/proc", strconv.Itoa(member.PID), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			if inodes[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] {
				pids = append(pids, member.PID)
				break
			}
		}
	}
	return pids, nil
}

// listeningSocketInodes 读一张 /proc/net/tcp* 表，取状态为 LISTEN、本地端口在 wanted 里的套接字 inode。
//
// 行形如 `   0: 0100007F:1435 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000  0 44717`：
// 本地地址是第一个「十六进制:十六进制」字段，状态在它之后第 2 列（0A = LISTEN），inode 在它之后第 8 列。
//
// 🔴 inode 不能取行尾：有的内核在 inode 之后还多出几列（本机实测多出 6 列），取行尾拿到的是别的数，
// 认不出监听者就会把要留的服务一并杀掉——而「不声明时整组照杀」那条对照照样是绿的。
func listeningSocketInodes(path string, wanted map[int]bool) (map[string]bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	out := map[string]bool{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		local := -1
		for i, field := range fields {
			if host, port, found := strings.Cut(field, ":"); found && len(host) >= 8 && isHex(host) && isHex(port) {
				local = i
				break
			}
		}
		if local < 0 || local+8 >= len(fields) || fields[local+2] != "0A" {
			continue
		}
		_, portHex, _ := strings.Cut(fields[local], ":")
		port, err := strconv.ParseInt(portHex, 16, 32)
		if err != nil || !wanted[int(port)] {
			continue
		}
		out[fields[local+8]] = true
	}
	return out, scanner.Err()
}

func isHex(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}
