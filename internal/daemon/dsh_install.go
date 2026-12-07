package daemon

import (
	"errors"

	"github.com/lumenlanai/kite/wire"
)

// 安装失败的稳定原因码（界面按码查文案，不直接显示）统一定义在 wire，这里只做别名。
// DSH 只有一条安装路径：锁定的 Node + bundle 配对（dsh_runtime_install.go）。
const (
	dshReasonIntegrity    = wire.AgentInstallReasonIntegrity
	dshReasonInstall      = wire.AgentInstallReasonInstall
	dshReasonSelfCheck    = wire.AgentInstallReasonSelfCheck
	dshReasonSwitchFailed = wire.AgentInstallReasonSwitch
)

// dshInstallError 带着原因码，供状态上报使用。
type dshInstallError struct {
	reason string
	err    error
}

func (e *dshInstallError) Error() string { return e.err.Error() }
func (e *dshInstallError) Unwrap() error { return e.err }

func dshFail(reason string, err error) error { return &dshInstallError{reason: reason, err: err} }

// State 返回当前安装状态与失败原因码。
func (m *dshManager) State() (state, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, m.reason
}

func (m *dshManager) setOnChange(fn func()) {
	m.mu.Lock()
	m.onChange = fn
	m.mu.Unlock()
}

func (m *dshManager) notify() {
	m.mu.Lock()
	fn := m.onChange
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func dshInstallReasonOf(err error) string {
	var ie *dshInstallError
	if errors.As(err, &ie) {
		return ie.reason
	}
	return dshReasonInstall
}
