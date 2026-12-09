package ext

import (
	"context"
	"database/sql"
	"errors"
)

// DeviceCodeHost supplies the relay's shared code service. Without a database it returns nil.
type DeviceCodeHost interface {
	DeviceCodes() DeviceCodes
}

type IssuedDeviceCode struct {
	Code        string
	ExpiresAtMS int64
}

type DeviceCodeTarget struct {
	Owner, TargetID, Kind string
	CodeID                string `json:"-"`
	CodeExpiresAtMS       int64  `json:"-"`
}

type EnrollProgress struct {
	State           string
	MachineID       string
	ExpiresInSec    int64
	Reason          string `json:"reason,omitempty"`
	MaxMachines     int    `json:"maxMachines,omitempty"`
	CurrentMachines int    `json:"currentMachines,omitempty"`
}

type EnrollQuotaNote struct {
	Reason      string
	Max         int
	Current     int
	AtMS        int64
	ExpiresAtMS int64
}

var (
	ErrDeviceCodeRateLimited     = errors.New("server code rate limited")
	ErrCheckinCodeInvalid        = errors.New(ServerCheckinInvalid)
	ErrEnrollProgressNotFound    = errors.New("install_code_not_found")
	ErrEnrollProgressRateLimited = errors.New("rate_limited")
)

// DeviceCodes shares claims and source-address limits between installation and enrollment.
type DeviceCodes interface {
	Issue(ctx context.Context, id, owner, target, kind string) (IssuedDeviceCode, error)
	IssueFixed(ctx context.Context, id, owner, target, kind, code string) (IssuedDeviceCode, bool, error)
	IssueCheckinInTx(ctx context.Context, db *sql.DB, tx *sql.Tx, id, owner, target string, deadline int64) (IssuedDeviceCode, error)
	ExtendCheckinInTx(ctx context.Context, db *sql.DB, tx *sql.Tx, owner, target string) error
	Invalidate(ctx context.Context, owner, target, kind string) error
	InvalidateOwnerTargets(ctx context.Context, kind, targetPrefix string, nowMS int64) error
	PeekActive(ctx context.Context, code string) (DeviceCodeTarget, bool, error)
	Allowed(ip string) bool
	Fetch(ctx context.Context, ip, code string) error
	Claim(ctx context.Context, ip, code, kind string, matches func(*sql.Tx, DeviceCodeTarget) (bool, error)) (DeviceCodeTarget, error)
	Progress(ctx context.Context, owner, code string) (EnrollProgress, error)
}
