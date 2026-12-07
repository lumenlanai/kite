package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/ext"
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

func (s *containerStorageService) save(ctx context.Context, v ext.ContainerRecord) (ext.ContainerSnapshot, error) {
	if s == nil || s.producer == nil || s.signer == nil || s.snapshot == nil || !s.producer.Available() {
		return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
	}
	seq := v.SavedSeq + 1
	packed, err := s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "pack", Seq: seq})
	if err != nil || packed.Bytes <= 0 || len(packed.SHA256) != 64 {
		return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
	}
	key := containerSnapshotKey(v, seq)
	until := time.Now().Add(15 * time.Minute)
	request := map[string]any{"accountId": v.Owner, "registryId": containerWorkspaceRegistry, "object": ext.StorageObject{Bucket: s.producer.Bucket(), Key: key}, "idempotencyKey": "dshw:" + v.ID + ":" + strconv.FormatInt(seq, 10), "bytes": packed.Bytes, "writableUntil": until}
	body, _ := json.Marshal(request)
	failure, raw, err := s.producer.Reserve(ctx, body)
	if err != nil {
		return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
	}
	if failure != "" {
		if failure == "storage_quota_exceeded" {
			if _, discardErr := s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "discard", Seq: seq}); discardErr != nil {
				return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
			}
			return ext.ContainerSnapshot{}, errors.New(ext.ContainerQuotaExceeded)
		}
		return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
	}
	var receipt struct {
		ID            string    `json:"id"`
		WritableUntil time.Time `json:"writableUntil"`
	}
	if json.Unmarshal(storagePlatformData(raw), &receipt) != nil || receipt.ID == "" {
		return ext.ContainerSnapshot{}, errors.New(ext.ContainerSaveFailed)
	}
	if !receipt.WritableUntil.IsZero() {
		until = receipt.WritableUntil
	}
	target, headers, err := s.signer.SignPut(ctx, key, packed.Bytes, packed.SHA256, until)
	if err != nil {
		return ext.ContainerSnapshot{}, err
	}
	if _, err = s.snapshot(ctx, v, wire.ContainerSnapshotRequest{Op: "upload", Seq: seq, URL: target, Headers: headers, ExpiresAt: until.UnixMilli()}); err != nil {
		return ext.ContainerSnapshot{}, err
	}
	event, err := storageEventForKey(s.producer.Bucket(), key)
	if err != nil {
		return ext.ContainerSnapshot{}, err
	}
	event.Bytes = packed.Bytes
	event.ETag = packed.SHA256
	event.ReservationID = receipt.ID
	event.ResourceRef = "container:" + v.ID
	if err = s.producer.Record(ctx, event); err != nil {
		return ext.ContainerSnapshot{}, err
	}
	return ext.ContainerSnapshot{Seq: seq, Bytes: packed.Bytes, SHA256: packed.SHA256, AtMS: time.Now().UnixMilli()}, nil
}

func (s *containerStorageService) deletePrevious(ctx context.Context, v ext.ContainerRecord) error {
	return s.deleteSnapshot(ctx, v, v.SavedSeq-1)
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
