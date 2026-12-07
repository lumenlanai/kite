package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const LauncherStatusName = "kite-launcher.status"
const (
	ReasonSteadyPayloadVanished = "payload_vanished"
	ReasonPayloadMissing        = "payload_missing"
	EvidenceSHA256              = "sha256"
	EvidenceVersionCheck        = "version_check"
)

type LauncherStatus struct {
	CurrentVersion  string `json:"currentVersion,omitempty"`
	OldVersion      string `json:"oldVersion,omitempty"`
	OldSHA256       string `json:"oldSha256,omitempty"`
	Reason          string `json:"reason,omitempty"`
	VanishedVersion string `json:"vanishedVersion,omitempty"`
	Evidence        string `json:"evidence,omitempty"`
}

func ReadLauncherStatus(dir string) (s LauncherStatus, err error) {
	b, err := os.ReadFile(filepath.Join(dir, LauncherStatusName))
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(b, &s)
	return
}
func WriteLauncherStatus(dir string, s LauncherStatus) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, LauncherStatusName), b, 0644)
}
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("invalid backup file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyBackup uses a recorded digest when available; a mismatch never falls back.
func VerifyBackup(path string, s LauncherStatus) (string, error) {
	sum, err := FileSHA256(path)
	if err != nil {
		return "", err
	}
	if s.OldSHA256 != "" {
		if !strings.EqualFold(sum, s.OldSHA256) {
			return "", fmt.Errorf("backup digest mismatch")
		}
		return EvidenceSHA256, nil
	}
	if s.CurrentVersion != "" || s.OldVersion != "" {
		return "", fmt.Errorf("backup digest unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return EvidenceVersionCheck, nil
}

// RecordRecoveryForLegacyDaemon uses the existing reason map, which older daemons
// already carry in hello. The reserved key records a recovery of unknown version.
const UnknownVanishedVersion = "__unknown_payload_version__"
const RecoveryEvidenceKey = "__launcher_recovery_evidence__"

func RecordRecoveryForLegacyDaemon(dir, version, evidence string) error {
	all := ReadRollbackReasons(dir)
	if all == nil {
		all = map[string]string{}
	}
	for k, v := range all {
		if v == ReasonSteadyPayloadVanished {
			delete(all, k)
		}
	}
	if version == "" {
		version = UnknownVanishedVersion
	}
	all[version] = ReasonSteadyPayloadVanished
	all[RecoveryEvidenceKey] = evidence
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, ReasonName), b, 0644)
}
func ClearLegacyRecoveryReason(dir string) error {
	all := ReadRollbackReasons(dir)
	changed := false
	for k, v := range all {
		if v == ReasonSteadyPayloadVanished {
			delete(all, k)
			changed = true
		}
	}
	if _, ok := all[RecoveryEvidenceKey]; ok {
		delete(all, RecoveryEvidenceKey)
		changed = true
	}
	if !changed {
		return nil
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, ReasonName), b, 0644)
}
