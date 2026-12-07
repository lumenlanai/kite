package relay

import "github.com/lumenlanai/kite/ext"

// useTestWebAuthn 给直接构造的 App 装上验票桩。
func useTestWebAuthn(a *App, w ext.Identity) {
	a.webAuthn = w
}

type identityStub struct{}

func (identityStub) MountAuth(ext.Router) {}
func (identityStub) Caps() ext.IdentityCaps {
	return ext.IdentityCaps{MultiUser: true, StepUp: true}
}
