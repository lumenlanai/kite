package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/lib/objectstore"
)

var errObjectStoreUnavailable = errors.New("object_store_unavailable")

type objectStorageConfig struct {
	localDir   string
	endpoint   string
	bucket     string
	region     string
	accessKey  string
	secret     string
	secretFile string
	pathStyle  bool
}

func newObjectStore(cfg *Config, plugins []ext.RelayPlugin, log *zap.Logger) (ext.ObjectStore, error) {
	for _, plugin := range plugins {
		if provider, ok := plugin.(ext.ObjectStoreProvider); ok {
			if open := provider.ObjectStore(); open != nil {
				env := coreEnv(cfg)
				store, err := open(&env, log)
				if err != nil || store == nil {
					return nil, errors.New("object store plugin failed to open")
				}
				return store, nil
			}
		}
	}
	settings := cfg.groupObjects
	if settings.endpoint == "" {
		dir := settings.localDir
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			dir = filepath.Join(home, "objects")
		}
		return objectstore.NewLocal(dir)
	}
	if (settings.secret == "") == (settings.secretFile == "") {
		return nil, errors.New("set exactly one of KITE_RELAY_OBJECT_S3_SECRET_ACCESS_KEY and KITE_RELAY_OBJECT_S3_SECRET_ACCESS_KEY_FILE")
	}
	if settings.secretFile != "" {
		raw, err := os.ReadFile(settings.secretFile)
		if err != nil {
			return nil, errors.New("cannot read KITE_RELAY_OBJECT_S3_SECRET_ACCESS_KEY_FILE")
		}
		settings.secret = strings.TrimSpace(string(raw))
	}
	return objectstore.NewS3(objectstore.S3Options{
		Endpoint: settings.endpoint, Bucket: settings.bucket, Region: settings.region,
		AccessKeyID: settings.accessKey, SecretAccessKey: settings.secret, PathStyle: settings.pathStyle, Secure: true,
	})
}

type objectStorage struct {
	store ext.ObjectStore
	key   string
	mu    sync.RWMutex
	view  objectStorageStatus
}

type objectStorageStatus struct {
	Backend   string    `json:"backend"`
	Bucket    string    `json:"bucket"`
	Healthy   bool      `json:"healthy"`
	CheckedAt time.Time `json:"checkedAt"`
	LastError string    `json:"lastError,omitempty"`
	UsedBytes int64     `json:"usedBytes"`
	stale     bool
}

func newObjectStorage(store ext.ObjectStore, bucket string) *objectStorage {
	s := &objectStorage{store: store, key: "kite/sys/health/" + rand.Text()}
	if store != nil {
		s.view.Backend = store.Backend()
		// 插件提供的对象存储可以自带桶名（可选接口）；非空才覆盖，空串回落到已配置的 S3 桶名。
		if named, ok := store.(interface{ Bucket() string }); ok {
			if b := strings.TrimSpace(named.Bucket()); b != "" {
				s.view.Bucket = b
			}
		}
		if s.view.Bucket == "" && s.view.Backend == "s3" {
			s.view.Bucket = bucket
		}
	}
	return s
}

// objectProbeError 只暴露安全错误码（Error() 即健康码），不把底层地址、证书或响应内容写进日志或探针。
type objectProbeError struct {
	code      string
	retryable bool
}

func (e *objectProbeError) Error() string { return e.code }

// probeObjectStorageAtStartup 做启动探测。ObjectStoreOptional 只容忍暂不可达类重试故障
// （超时、连接拒绝、5xx/暂不可用等）；权限拒绝、证书校验失败、读回不一致与打开存储本身的
// 配置错误仍必须拒绝启动。日志只记录安全错误码。
func (a *App) probeObjectStorageAtStartup(ctx context.Context, log *zap.Logger) error {
	if err := a.groupObjects.probe(ctx); err != nil {
		var probeErr *objectProbeError
		retryable := errors.As(err, &probeErr) && probeErr.retryable
		if !a.caps.ObjectStoreOptional || !retryable {
			return fmt.Errorf("object storage probe: %w", err)
		}
		if log != nil {
			log.Warn("kite-relay: 对象存储启动探测暂不可达，继续启动；恢复后由周期探测自动变为可用", zap.Error(err))
		}
	}
	return nil
}

func (s *objectStorage) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	code, retryable := s.runProbe(ctx)
	s.mu.Lock()
	s.view.Healthy, s.view.CheckedAt, s.view.LastError = code == "", time.Now().UTC(), code
	s.mu.Unlock()
	if code != "" {
		return &objectProbeError{code: code, retryable: retryable}
	}
	return nil
}

func (s *objectStorage) runProbe(ctx context.Context) (string, bool) {
	if s.store == nil {
		return "io", false
	}
	var secret [32]byte
	rand.Read(secret[:])
	if err := s.store.Put(ctx, s.key, secret[:], "application/octet-stream"); err != nil {
		return objectProbeFailure(err)
	}
	value, readErr := s.store.Get(ctx, s.key)
	deleteErr := s.store.Delete(ctx, s.key)
	code, retryable := "", true
	if readErr != nil {
		code, retryable = objectProbeFailure(readErr)
	} else if !bytes.Equal(secret[:], value) {
		code, retryable = "mismatch", false
	}
	if deleteErr != nil {
		deleteCode, deleteRetryable := objectProbeFailure(deleteErr)
		switch {
		case !retryable && code != "":
			// 读/读回已给出不可重试错误，保留该判定。
		case !deleteRetryable:
			code, retryable = deleteCode, false
		case code == "":
			code = deleteCode
		}
	}
	return code, retryable
}

func objectProbeFailure(err error) (code string, retryable bool) {
	if isTLSCertificateError(err) {
		return "tls", false
	}
	switch {
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return "denied", false
	case errors.Is(err, os.ErrNotExist), errors.Is(err, ext.ErrObjectNotFound):
		return "not_found", false
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout", true
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.ETIMEDOUT), errors.Is(err, syscall.EHOSTUNREACH),
		errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EPIPE),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "io", true
	}
	var resp minio.ErrorResponse
	var respPtr *minio.ErrorResponse
	switch {
	case errors.As(err, &resp):
	case errors.As(err, &respPtr) && respPtr != nil:
		resp = *respPtr
	default:
		resp = minio.ErrorResponse{}
	}
	if resp.StatusCode != 0 || resp.Code != "" {
		switch {
		case resp.StatusCode >= 500 || resp.StatusCode == 408 || resp.StatusCode == 429:
			return "io", true
		case resp.StatusCode == 401 || resp.StatusCode == 403 ||
			resp.Code == "AccessDenied" || resp.Code == "InvalidAccessKeyId" || resp.Code == "SignatureDoesNotMatch":
			return "denied", false
		case resp.Code == "NoSuchKey" || resp.Code == "NoSuchBucket":
			return "not_found", false
		default:
			return "io", false
		}
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "timeout", true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return "io", true
	}
	return "io", false
}

func isTLSCertificateError(err error) bool {
	var verify *tls.CertificateVerificationError
	if errors.As(err, &verify) {
		return true
	}
	var unknown x509.UnknownAuthorityError
	var unknownPtr *x509.UnknownAuthorityError
	if errors.As(err, &unknown) || errors.As(err, &unknownPtr) {
		return true
	}
	var hostname x509.HostnameError
	var hostnamePtr *x509.HostnameError
	if errors.As(err, &hostname) || errors.As(err, &hostnamePtr) {
		return true
	}
	var invalid x509.CertificateInvalidError
	var invalidPtr *x509.CertificateInvalidError
	if errors.As(err, &invalid) || errors.As(err, &invalidPtr) {
		return true
	}
	var roots x509.SystemRootsError
	var rootsPtr *x509.SystemRootsError
	if errors.As(err, &roots) || errors.As(err, &rootsPtr) {
		return true
	}
	var record tls.RecordHeaderError
	var recordPtr *tls.RecordHeaderError
	return errors.As(err, &record) || errors.As(err, &recordPtr)
}

func (s *objectStorage) status() objectStorageStatus {
	s.mu.RLock()
	out := s.view
	s.mu.RUnlock()
	out.stale = time.Since(out.CheckedAt) > 10*time.Minute
	out.Healthy = out.Healthy && !out.stale
	return out
}

func (s *objectStorage) healthCode() string {
	if s == nil {
		return "stale"
	}
	status := s.status()
	if status.stale {
		return "stale"
	}
	return status.LastError
}

func objectContentKey(owner, kind, id string, body []byte) (key, hash string) {
	sum := sha256.Sum256(body)
	hash = hex.EncodeToString(sum[:])
	return archivestore.UserKey(owner, kind, id, hash), hash
}

func (s *objectStorage) putMarkdown(ctx context.Context, key string, body []byte) error {
	if s.store == nil || s.store.Put(ctx, key, body, "text/markdown; charset=utf-8") != nil {
		return errObjectStoreUnavailable
	}
	return nil
}

func (s *objectStorage) readMarkdown(ctx context.Context, key, hash string) (string, error) {
	if s.store == nil {
		return "", errObjectStoreUnavailable
	}
	body, err := s.store.Get(ctx, key)
	if err != nil {
		return "", errObjectStoreUnavailable
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != hash {
		return "", errObjectStoreUnavailable
	}
	return string(body), nil
}
