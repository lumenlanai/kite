package ext

import (
	"context"
	"fmt"
)

// Lookup 从 Host 值上按类型取一项能力：Host 实现了 T 就返回它。能力只有这一份契约——Host 值的方法集。
func Lookup[T any](h Host) (T, bool) {
	v, ok := any(h).(T)
	return v, ok
}

// Require 同 Lookup；取不到时返回写明插件与能力的错误，插件在首次使用之前返回它，核心据此让启动失败。
func Require[T any](h Host, plugin string) (T, error) {
	v, ok := Lookup[T](h)
	if !ok {
		return v, fmt.Errorf("plugin %q needs host capability %T", plugin, (*T)(nil))
	}
	return v, nil
}

// PromptEpisodes 是会话停在等待作答上的轮次：会话从不等待变为等待时加一，重复的等待、重连与重启不加。
// 读方按会话的通知对象与会话取当前轮次，会话没在等待时为 0。
type PromptEpisodes interface {
	PromptEpisode(ctx context.Context, owner, session string) (uint64, error)
}
