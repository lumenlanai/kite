package daemonext

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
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

type EnrollQuotaError struct {
	Reason  string `json:"reason"`
	Max     int    `json:"max"`
	Current int    `json:"current"`
}

func (*EnrollQuotaError) Error() string {
	return agenttext.T(agenttext.ZH, "enroll.quota_full", nil)
}

func EnrollQuotaFromResponse(status int, body []byte) *EnrollQuotaError {
	if status != http.StatusPaymentRequired {
		return nil
	}
	var reply struct {
		Upgrade struct {
			Reason  string `json:"reason"`
			Max     int    `json:"maxMachines"`
			Current int    `json:"currentMachines"`
		} `json:"upgrade"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return nil
	}
	u := reply.Upgrade
	switch u.Reason {
	case "machine_quota_exceeded", "subscription_expired":
		return &EnrollQuotaError{Reason: u.Reason, Max: u.Max, Current: u.Current}
	}
	return nil
}

func EnrollmentOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "linux", "windows":
		return runtime.GOOS
	default:
		return ""
	}
}
