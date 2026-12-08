package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
)

type rejectedEnrollmentCode struct{ digest [sha256.Size]byte }

func (e *rejectedEnrollmentCode) Error() string { return errEnrollCodeRejected.Error() }
func (e *rejectedEnrollmentCode) Unwrap() error { return errEnrollCodeRejected }

type codeEnroller struct {
	cfg *Config
	log *zap.Logger
}

func (codeEnroller) Name() string { return "code" }

func (e codeEnroller) Acquire(ctx context.Context, host daemonext.EnrollHost) (daemonext.MachineCredential, error) {
	codePath := enrollmentCodeFilePath()
	if e.cfg.Token != "" {
		return daemonext.MachineCredential{}, daemonext.ErrEnrollNotApplicable
	}
	if codePath == "" {
		return daemonext.MachineCredential{}, daemonext.ErrEnrollNotApplicable
	}
	codeBytes, err := readEnrollmentCode(codePath)
	if os.IsNotExist(err) {
		return daemonext.MachineCredential{}, daemonext.ErrEnrollNotApplicable
	}
	if err != nil && !errors.Is(err, errEnrollCodeRejected) {
		return daemonext.MachineCredential{}, err
	}
	defer clear(codeBytes)
	digest := sha256.Sum256(bytes.TrimSpace(codeBytes))
	var res *enrollResult
	if err == nil {
		res, err = enrollWithCode(ctx, e.cfg, host, strings.TrimSpace(string(codeBytes)))
	}
	if errors.Is(err, errEnrollCodeRejected) {
		// A new command may have arrived while the relay was responding.
		current, readErr := readEnrollmentCode(codePath)
		if readErr == nil && digest == sha256.Sum256(bytes.TrimSpace(current)) ||
			errors.Is(readErr, errEnrollCodeRejected) {
			cleanupEnrollmentCode(e.log)
		}
		clear(current)
		if markErr := markEnrollCodeRejected(); markErr != nil {
			e.log.Warn("接入码失效标记无法写入", zap.Error(markErr))
		}
		return daemonext.MachineCredential{}, &rejectedEnrollmentCode{digest: digest}
	}
	if err != nil {
		return daemonext.MachineCredential{}, err
	}
	store := newKeyringStore(e.cfg)
	if err := store.SaveMachineID(res.MachineID); err != nil {
		// The relay has consumed the code even though persistence failed.
		cleanupEnrollmentCode(e.log)
		return daemonext.MachineCredential{}, err
	}
	if err := store.SaveToken(res.Token); err != nil {
		cleanupEnrollmentCode(e.log)
		return daemonext.MachineCredential{}, err
	}
	cleanupEnrollmentCode(e.log)
	clearEnrollCodeRejected()
	clearEnrollQuota()
	clearDeviceAuthFile()
	return daemonext.MachineCredential{Token: res.Token, MachineID: res.MachineID}, nil
}
