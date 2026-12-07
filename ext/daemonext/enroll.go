package daemonext

import (
	"context"
	"errors"
	"time"
)

type MachineCredential struct {
	MachineID    string
	Token        string
	RefreshToken string
}

type EnrollHost interface {
	Hostname() string
	Fingerprint() string
	Enrollment() AccountEnrollmentConfig
	NewAccountClient(baseURL, clientID, product string) AccountClient
	NewKeyringStore(cfg *Config) KeyringStore
	ClearDeviceAuthFile()
	DeviceAuthFilePath() string
	EnrollURLFromRelay(relayURL string) string
	JWTSubject(token string) string
	RelayHTTPURL(relayURL, path string) string
	ResetPending() bool
	WriteIdentityRetired() error
	OpenURL(url string) error
}

type Config struct {
	RelayURL   string
	Enrollment AccountEnrollmentConfig
}

type AccountEnrollmentConfig struct {
	AccountBaseURL string
	OAuthClientID  string
	OAuthScopes    []string
	AuthOrigins    []string
}

type KeyringStore interface {
	LoadRefreshToken() (string, error)
	SaveOwnerSub(sub string) error
}

type Enroller interface {
	Name() string
	Acquire(ctx context.Context, h EnrollHost) (MachineCredential, error)
}

var ErrEnrollNotApplicable = errors.New("enroller not applicable")

var (
	ErrDeviceDenied    = errors.New("device authorization denied")
	ErrIdentityRetired = errors.New("这台电脑的旧记录已停用，请重新安装或执行 --reset")
)

// DeviceFlowDeadline is the time available to complete device authorization.
const DeviceFlowDeadline time.Duration = 10 * time.Minute
