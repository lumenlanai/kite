package daemonext

import (
	"context"

	"go.uber.org/zap"
)

// SilentReauth renews the machine's credentials without opening a browser.
type SilentReauth func(ctx context.Context) (token, machineID, refreshToken string, err error)

// AccountEnrollHost adds the live machine configuration used by account enrollment.
type AccountEnrollHost interface {
	EnrollHost
	MachineID() string
	RelayURL() string
	Agents() []string // Returns a copy.
}

// AccountEnrollment contributes the optional account enrollment stages for an edition.
type AccountEnrollment struct {
	LoadConfig   func(env func(key, fallback string) string) AccountEnrollmentConfig
	NewEnroller  func(h AccountEnrollHost, log *zap.Logger) Enroller
	SilentReauth func(h AccountEnrollHost, store KeyringStore, log *zap.Logger) SilentReauth
}
