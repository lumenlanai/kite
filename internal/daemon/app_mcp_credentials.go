package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
)

// app_mcp_credentials.go —— 生态连接的凭据**不再经过 agent 进程**。
//
// 🔴 为什么必须换掉「环境变量」这条路：
//
// 原本 daemon 把 token 注入 agent 的进程环境，指望 agent 起 MCP server 子进程时把环境传下去。
// claude 传，**codex 不传**——2026-08-26 同一个桥、同一份配置、同一个端点实测：
// claude 拿到了验收应用的工具，codex 答「没有」。
//
// codex 那条链于是全程静默：桥读不到 token → 静默退出（活不过 0.1 秒）→
// codex 见 server 启动即退、丢弃它、不报错 → 领队工具池为空、界面无提示。
// 一整场行动因此读不到真源，而没有任何一处留下痕迹。
//
// 换成从 daemon 的本机 unix socket 取：
//   · 不依赖 agent 传不传环境——按家差异这一格直接消失；
//   · 凭据不进 argv、不进临时配置文件、不进 agent 进程环境，比原来还窄；
//   · 与 kite 自己那条桥同一条通道（已由真机门证明在 codex 下可用）。

// appMCPCredential 是一条生态连接在**这一次调用**里的凭据。
type appMCPCredential struct {
	Endpoint string
	Token    string
}

// appMCPCredentialStore 按「哪一次调用 → 哪个 server」存凭据。
//
// 生命周期与那次调用同长：起 agent 前登记、调用结束注销。留下的窗口只够
// 桥在启动那一刻取一次——桥取完就断开，不长期持有这条连接。
type appMCPCredentialStore struct {
	mu     sync.RWMutex
	byCall map[string]map[string]appMCPCredential
}

var appMCPCredentials = &appMCPCredentialStore{byCall: map[string]map[string]appMCPCredential{}}

// register 登记这一次调用可用的全部生态连接凭据。callID 为空则不登记——
// 没有归属的凭据谁都能来取，那正是这条通道要避免的事。
func (s *appMCPCredentialStore) register(callID string, servers []appMCPServerCredential) {
	callID = strings.TrimSpace(callID)
	if callID == "" || len(servers) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := make(map[string]appMCPCredential, len(servers))
	for _, server := range servers {
		name := strings.TrimSpace(server.Name)
		if name == "" || server.Token == "" || server.Endpoint == "" {
			continue
		}
		entry[name] = appMCPCredential{Endpoint: server.Endpoint, Token: server.Token}
	}
	if len(entry) == 0 {
		return
	}
	s.byCall[callID] = entry
}

// release 注销这一次调用的全部凭据。调用一结束就该没人再取得到。
func (s *appMCPCredentialStore) release(callID string) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byCall, callID)
}

// lookup 取某次调用里某个 server 的凭据。取不到就是取不到——
// 不回退到环境变量、不猜别的调用，含糊的归属比拿不到更坏。
func (s *appMCPCredentialStore) lookup(callID, server string) (appMCPCredential, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byCall[strings.TrimSpace(callID)]
	if !ok {
		return appMCPCredential{}, false
	}
	credential, ok := entry[strings.TrimSpace(server)]
	return credential, ok
}

// appMCPServerCredential 是登记时的一条输入。
type appMCPServerCredential struct {
	Name     string
	Endpoint string
	Token    string
}

// appMCPCredentialAsk 是取凭据请求的全部内容。key 是这次一次性调用的身份密钥（牵线 SEC-MCPID）：
// 调用号 `hl_…` 在 agent 的 argv 里 `ps` 可见，不能当凭证用，必须同时出示 daemon 起这次调用时签发的密钥。
type appMCPCredentialAsk struct {
	call, server, key string
	refresh           bool
}

func parseAppMCPCredentialAsk(line []byte) (appMCPCredentialAsk, bool) {
	var payload struct {
		Ask *struct {
			Call    string `json:"call"`
			Server  string `json:"server"`
			Key     string `json:"key"`
			Refresh bool   `json:"refresh,omitempty"`
		} `json:"kiteAppMCPCredential"`
	}
	if err := json.Unmarshal(line, &payload); err != nil || payload.Ask == nil {
		return appMCPCredentialAsk{}, false
	}
	return appMCPCredentialAsk{
		call:    strings.TrimSpace(payload.Ask.Call),
		server:  strings.TrimSpace(payload.Ask.Server),
		key:     strings.TrimSpace(payload.Ask.Key),
		refresh: payload.Ask.Refresh,
	}, true
}

// encodeAppMCPCredentialReply 编一条凭据应答。取不到时如实回 found=false，
// **不回一个空 token 让桥去撞墙**——那又是一次静默。
func encodeAppMCPCredentialReply(credential appMCPCredential, found bool) []byte {
	body, err := json.Marshal(map[string]any{
		"kiteAppMCPCredential": map[string]any{
			"found": found, "endpoint": credential.Endpoint, "token": credential.Token,
		},
	})
	if err != nil {
		return []byte(`{"kiteAppMCPCredential":{"found":false}}`)
	}
	return body
}

// Replace under the lifecycle lock: a late refresh cannot resurrect an ended call.
func (s *appMCPCredentialStore) replace(callID, server string, old, fresh appMCPCredential) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.byCall[callID]
	current, ok := entry[server]
	if !ok || current != old {
		return false
	}
	entry[server] = fresh
	return true
}
func (s *appMCPCredentialStore) removeServer(callID, server string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byCall[callID], server)
}

type appMCPCredentialRefresher interface {
	refreshAppMCPCredential(context.Context, string, string) (appMCPCredential, bool)
}
