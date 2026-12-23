package daemon

import (
	"bytes"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/wire"
)

// Shared ACP bounds and validation used by the DeepSeek carrier.
const (
	acpHandshakeTimeout   = 20 * time.Second
	acpAgentChunkMaxRunes = 64 << 10
	acpPermissionMax      = 64
)

type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

func chooseACPOption(options []acpPermissionOption, decision wire.Decision) string {
	want := "reject_once"
	switch decision {
	case wire.DecisionAllowOnce:
		want = "allow_once"
	case wire.DecisionAllowAlways:
		want = "allow_always"
	case wire.DecisionDenyAlways:
		want = "reject_always"
	}
	for _, option := range options {
		if option.Kind == want {
			return option.OptionID
		}
	}
	if decision.Allowed() {
		return ""
	}
	for _, option := range options {
		if strings.HasPrefix(option.Kind, "reject") {
			return option.OptionID
		}
	}
	return ""
}

func validACPPermissionKind(value string) bool {
	switch value {
	case "allow_once", "allow_always", "reject_once", "reject_always":
		return true
	default:
		return false
	}
}

func validACPToken(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && !strings.ContainsRune("._:-", r) {
			return false
		}
	}
	return true
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func truncateACPRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	// 先遮再截（E4）：值跨在切点上时，出口守卫只认完整的值，截下来的前半截会原样出去；
	// 不足 limits 的短文本也可能是整条值，所以无条件先过一遍守卫。
	value, _ = secretEgressGuard().String(value)
	runes := []rune(value)
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + "…"
}

func sanitizeACPText(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, value)
	return truncateACPRunes(value, limit)
}

// kiteACPMCPServers 生成 ACP session/new 的 mcpServers：会话密钥只放 server 的 env，绝不进 args（argv，ps 可见）。
func kiteACPMCPServers(socket, daemonBin, sessionID, sessionKey string, profiles ...string) []map[string]any {
	env := []map[string]string{}
	if sessionKey != "" {
		env = append(env, map[string]string{"name": mcpSessionKeyEnv, "value": sessionKey})
	}
	args := []string{"mcp-stdio", "--socket", socket, "--session", sessionID}
	if len(profiles) != 0 && profiles[0] != "" {
		args = append(args, "--profile", profiles[0])
	}
	return []map[string]any{{
		"name": mcpServerName, "command": daemonBin,
		"args": args,
		"env":  env,
	}}
}

func dshTitleFromPrompt(prompt string) string {
	for _, line := range strings.Split(prompt, "\n") {
		words := strings.Fields(line)
		for len(words) > 0 && strings.HasPrefix(words[0], "@") && len(words[0]) > 1 {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		title := strings.Join(words, " ")
		runes := []rune(title)
		if len(runes) <= 24 {
			return title
		}
		for i := 23; i >= 7; i-- {
			if strings.ContainsRune("。！？；，,.!?;:", runes[i]) {
				return string(runes[:i+1])
			}
		}
		return strings.TrimSpace(string(runes[:24])) + "…"
	}
	return ""
}

// fallBackToDefaultPermission 在智能体不接受所选权限档时退回默认档，并记下原因。
func (s *acpSession) fallBackToDefaultPermission(meta *sessionMeta) {
	meta.permissionMode = "default"
	meta.permissionSource = wire.RuntimePermissionFallback
	meta.permissionFallback = &wire.UnappliedDetail{Code: "permission", Reason: "not_supported"}
	s.mu.Lock()
	s.identity.PermissionMode = "default"
	s.saveStateLocked()
	s.mu.Unlock()
}
