package ext

import (
	"strconv"
	"strings"
)

func DebugTrafficKey(machineID string, port uint16) string {
	if machineID == "" || port == 0 {
		return ""
	}
	return DebugTrafficKeyPrefix + machineID + ":" + strconv.Itoa(int(port))
}

// ParseDebugTrafficKey 拆回机器与端口。非调试页的键（会话 id）返回 ok=false。
//
// machineID 自身不含 `:`（它是 `m_` + uuid/hex），所以从右边找最后一个冒号切端口即可。
func ParseDebugTrafficKey(key string) (machineID string, port int, ok bool) {
	if !strings.HasPrefix(key, DebugTrafficKeyPrefix) {
		return "", 0, false
	}
	rest := strings.TrimPrefix(key, DebugTrafficKeyPrefix)
	i := strings.LastIndex(rest, ":")
	if i <= 0 || i == len(rest)-1 {
		return "", 0, false
	}
	p, err := strconv.Atoi(rest[i+1:])
	if err != nil || p <= 0 || p > 65535 {
		return "", 0, false
	}
	return rest[:i], p, true
}
