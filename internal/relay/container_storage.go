package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/wire"
)

const containerWorkspaceRegistry = ext.ContainerWorkspaceRegistry

type containerStorageService struct {
	producer *ext.ContainerWorkspaceAccess
	signer   containerObjectSigner
	endpoint string
	snapshot func(context.Context, containerRecord, wire.ContainerSnapshotRequest) (wire.ContainerSnapshotResult, error)
	warn     func()
	log      *zap.Logger
	now      func() time.Time
	// pause waits between two attempts at a save; nil waits for real.
	pause func(context.Context, time.Duration) error
}

func (s *containerStorageService) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *containerStorageService) wait(ctx context.Context, d time.Duration) error {
	if s.pause != nil {
		return s.pause(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *containerStorageService) selfCheck(ctx context.Context) error {
	if s.producer == nil {
		return errors.New("feature_unavailable")
	}
	if s.signer == nil || s.endpoint == "" {
		s.producer.SetReady(false)
		if s.warn != nil {
			s.warn()
		}
		return errors.New("feature_unavailable")
	}
	if !s.producer.Available() {
		return errors.New("feature_unavailable")
	}
	status, body, err := s.producer.Prefixes(ctx)
	if err != nil || status != http.StatusOK {
		return errors.New("storage_usage_unavailable")
	}
	var prefixes []struct {
		ID       string `json:"id"`
		Category string `json:"category"`
		Suffix   string `json:"suffix"`
		Service  string `json:"service"`
		Product  string `json:"product"`
	}
	if json.Unmarshal(storagePlatformData(body), &prefixes) != nil {
		return errors.New("storage_usage_unavailable")
	}
	ready := false
	for _, prefix := range prefixes {
		if prefix.ID == containerWorkspaceRegistry && prefix.Category == "custom" && prefix.Suffix == "dsh-workspace/" && prefix.Service == "kite-relay" && prefix.Product == "kite" {
			ready = true
		}
	}
	s.producer.SetReady(ready)
	if !ready && s.warn != nil {
		s.warn()
	}
	if !ready {
		return errors.New("feature_unavailable")
	}
	return nil
}
func containerSnapshotKey(v containerRecord, seq int64) string {
	return archivestore.UserKey(archiveUserID(v.Owner), "dsh-workspace", v.ID, strconv.FormatInt(seq, 10))
}
func (s *containerStorageService) restore(ctx context.Context, v containerRecord) error {
	if v.SavedSeq == 0 {
		return nil
	}
	if s == nil || s.signer == nil || s.snapshot == nil {
		return errors.New(ext.ContainerStartFailed)
	}
	until := time.Now().Add(15 * time.Minute)
	target, err := s.signer.SignGet(ctx, containerSnapshotKey(v, v.SavedSeq), until)
	if err != nil {
		return err
	}
	_, err = s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "restore", Seq: v.SavedSeq, URL: target, Bytes: v.SavedBytes, SHA256: v.SavedSHA256, ExpiresAt: until.UnixMilli()})
	return err
}

// containerSavePauses gives a computer that lost its connection, usually because
// the relay restarted, time to come back before the next attempt.
var containerSavePauses = [...]time.Duration{30 * time.Second, 90 * time.Second}

const (
	containerSaveAttempts = len(containerSavePauses) + 1
	// A save this old starts nothing new, so it ends with a result before the
	// caller's 65 minutes run out.
	containerSaveLimit = 40 * time.Minute
	// containerSaveSkips bounds how many refused sequence numbers one save passes over.
	containerSaveSkips = 8
	// The platform rejects a window longer than 15 minutes by its own clock.
	containerSaveWindow = 14 * time.Minute
	// An upload is not started with less time than this left on its reservation.
	containerUploadMargin = 2 * time.Minute
)

var (
	errContainerQuota = errors.New(ext.ContainerQuotaExceeded)
	// errContainerSequenceRefused means this sequence number cannot be used again.
	errContainerSequenceRefused = errors.New("sequence number refused")
	containerLogAddress         = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"']+`)
)

// containerSave is one package on its way to storage. A retry continues with the
// step that failed, so the package and its reservation stay the same.
type containerSave struct {
	seq         int64
	packed      wire.ContainerSnapshotResult
	request     []byte // sent again unchanged when the answer was lost
	reservation string
	reserved    int64
	until       time.Time
	uploaded    bool
}

func (s *containerStorageService) save(ctx context.Context, v ext.ContainerRecord) (ext.ContainerSnapshot, error) {
	if s == nil || s.producer == nil || s.signer == nil || s.snapshot == nil || !s.producer.Available() {
		return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
	}
	started, work := s.clock(), &containerSave{seq: v.SavedSeq + 1}
	for attempt := 1; ; {
		step, err := s.saveStep(ctx, v, work)
		if err == nil {
			return ext.ContainerSnapshot{Seq: work.seq, Bytes: work.packed.Bytes, SHA256: work.packed.SHA256, AtMS: s.clock().UnixMilli()}, nil
		}
		if s.log != nil {
			s.log.Warn("container save failed", zap.String("container", v.ID), zap.Int64("seq", work.seq), zap.String("step", step), zap.Int("attempt", attempt), zap.String("reason", containerLogReason(err.Error())))
		}
		var pause time.Duration
		refused := errors.Is(err, errContainerSequenceRefused)
		switch {
		case errors.Is(err, errContainerQuota):
			return ext.ContainerSnapshot{}, errContainerQuota
		case refused && work.seq <= v.SavedSeq+containerSaveSkips:
			// The computer keeps its package under one number, so the next one is packed again.
			work = &containerSave{seq: work.seq + 1}
		case refused || ctx.Err() != nil || attempt == containerSaveAttempts:
			return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
		default:
			if step == "upload" && attempt == containerSaveAttempts-1 {
				work.packed = wire.ContainerSnapshotResult{} // the computer may have lost it
			}
			pause = containerSavePauses[attempt-1]
			attempt++
		}
		if s.clock().Add(pause).Sub(started) >= containerSaveLimit || pause > 0 && s.wait(ctx, pause) != nil {
			return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
		}
	}
}

// saveStep carries the package as far as it gets and names the step that failed.
func (s *containerStorageService) saveStep(ctx context.Context, v ext.ContainerRecord, work *containerSave) (string, error) {
	if work.packed.Bytes == 0 {
		packed, err := s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "pack", Seq: work.seq})
		if err != nil {
			return "pack", containerSnapshotFailure(packed, err)
		}
		if packed.Bytes <= 0 || len(packed.SHA256) != 64 {
			return "pack", errors.New("invalid package")
		}
		if packed.Bytes != work.reserved {
			work.request, work.reservation = nil, ""
		}
		work.packed = packed
	}
	key := containerSnapshotKey(v, work.seq)
	if !work.uploaded {
		if err := s.reserve(ctx, v, key, work); err != nil {
			return "reserve", err
		}
		target, headers, err := s.signer.SignPut(ctx, key, work.packed.Bytes, work.packed.SHA256, work.until)
		if err != nil {
			return "upload", err
		}
		result, err := s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "upload", Seq: work.seq, URL: target, Headers: headers, ExpiresAt: work.until.UnixMilli()})
		if err != nil {
			return "upload", containerSnapshotFailure(result, err)
		}
		work.uploaded = true
	}
	event, err := storageEventForKey(s.producer.Bucket(), key)
	if err != nil {
		return "record", err
	}
	event.Bytes = work.packed.Bytes
	event.ETag = work.packed.SHA256
	event.ReservationID = work.reservation
	event.ResourceRef = "container:" + v.ID
	return "record", s.producer.Record(ctx, event)
}

func (s *containerStorageService) reserve(ctx context.Context, v ext.ContainerRecord, key string, work *containerSave) error {
	if work.reservation == "" {
		if work.request == nil {
			work.reserved, work.until = work.packed.Bytes, time.Now().Add(containerSaveWindow).UTC().Truncate(time.Microsecond)
			// The platform accepts only lowercase letters, digits, "_" and "-" in the key.
			work.request, _ = json.Marshal(map[string]any{"accountId": v.Owner, "registryId": containerWorkspaceRegistry, "object": ext.StorageObject{Bucket: s.producer.Bucket(), Key: key}, "idempotencyKey": "dshw-" + v.ID + "-" + strconv.FormatInt(work.seq, 10), "bytes": work.reserved, "writableUntil": work.until})
		}
		failure, raw, err := s.producer.Reserve(ctx, work.request)
		if err != nil {
			return err
		}
		if failure == "storage_quota_exceeded" {
			if result, err := s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "discard", Seq: work.seq}); err != nil {
				return containerSnapshotFailure(result, err)
			}
			return errContainerQuota
		}
		if failure != "" {
			code := orDefault(containerPlatformCode(raw), failure)
			if raw == nil || code == "storage_idempotency_conflict" {
				return fmt.Errorf("%w: %s", errContainerSequenceRefused, code)
			}
			return errors.New(code)
		}
		var receipt struct {
			ID            string    `json:"id"`
			WritableUntil time.Time `json:"writableUntil"`
		}
		if json.Unmarshal(storagePlatformData(raw), &receipt) != nil || receipt.ID == "" {
			return errors.New("invalid reservation")
		}
		work.reservation = receipt.ID
		if !receipt.WritableUntil.IsZero() {
			work.until = receipt.WritableUntil
		}
	}
	if time.Until(work.until) < containerUploadMargin {
		return fmt.Errorf("%w: reservation is ending", errContainerSequenceRefused)
	}
	return nil
}

// containerSnapshotFailure joins what the computer reported about a failed step.
func containerSnapshotFailure(result wire.ContainerSnapshotResult, err error) error {
	if result.Code == "" {
		return err
	}
	reason := strings.TrimSuffix(result.Code+": "+result.Detail, ": ")
	if result.Code == wire.ContainerSnapshotUploadExists {
		return fmt.Errorf("%w: %s", errContainerSequenceRefused, reason)
	}
	return errors.New(reason)
}

// containerLogReason keeps signed addresses and credentials out of the log.
func containerLogReason(text string) string {
	return redact.SafeRequestError(errors.New(containerLogAddress.ReplaceAllString(text, "[address]")))
}

// containerPlatformCode reads the platform's own refusal code, or "" when there is none.
func containerPlatformCode(raw []byte) string {
	var answer struct {
		Code  any `json:"code"` // a number in the platform's success envelope
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &answer)
	flat, _ := answer.Code.(string)
	return orDefault(answer.Error.Code, flat)
}

// deletePrevious removes the snapshots from first up to the saved one. A save that
// passed over refused numbers may have left objects under them.
func (s *containerStorageService) deletePrevious(ctx context.Context, v ext.ContainerRecord, first int64) error {
	for seq := max(first, 1); seq < v.SavedSeq; seq++ {
		if err := s.deleteSnapshot(ctx, v, seq); err != nil {
			return err
		}
	}
	return nil
}

func (s *containerStorageService) export(ctx context.Context, v ext.ContainerRecord) (string, error) {
	if v.SavedSeq == 0 {
		return "", errors.New("not_found")
	}
	if s == nil || s.producer == nil {
		return "", errors.New("feature_unavailable")
	}
	return s.producer.URL(ctx, containerSnapshotKey(v, v.SavedSeq))
}

func (a *App) snapshotReady() bool { return a.containerStorage.ready() }

func (a *App) signOutputUpload(ctx context.Context, key string, bytes int64, digest string, until time.Time) (string, map[string]string, error) {
	return a.containerStorage.signer.SignPut(ctx, key, bytes, digest, until)
}

func (a *App) removeSnapshot(ctx context.Context, v ext.ContainerRecord) error {
	return a.containerStorage.remove(ctx, v)
}

func (s *containerStorageService) deleteSnapshot(ctx context.Context, v ext.ContainerRecord, seq int64) error {
	if seq <= 0 {
		return nil
	}
	if s == nil || s.producer == nil {
		return errors.New(ext.ContainerSaveFailed)
	}
	key := containerSnapshotKey(v, seq)
	if err := s.producer.Delete(ctx, key); err != nil {
		return err
	}
	event, err := storageEventForKey(s.producer.Bucket(), key)
	if err != nil {
		return err
	}
	event.Present = false
	return s.producer.Record(ctx, event)
}

func (s *containerStorageService) ready() bool {
	return s != nil && s.producer != nil && s.producer.Ready()
}

func (s *containerStorageService) remove(ctx context.Context, v ext.ContainerRecord) error {
	return s.deleteSnapshot(ctx, v, v.SavedSeq)
}
