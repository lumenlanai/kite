package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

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
		// 插件提供的对象存储可以自带桶名（可选接口）；有就以它为准，供 kite_get_object_storage 展示。
		if named, ok := store.(interface{ Bucket() string }); ok {
			bucket = named.Bucket()
			s.view.Bucket = bucket
		} else if s.view.Backend == "s3" {
			s.view.Bucket = bucket
		}
	}
	return s
}

// probeObjectStorageAtStartup 做启动探测。ObjectStoreOptional 只容忍探测失败
// （存储暂不可达）：记警告后继续启动，gr.objects.probe 周期重试；打开存储本身的配置错误
// 已在 newObjectStore 返回，不在这里放行。
func (a *App) probeObjectStorageAtStartup(ctx context.Context, log *zap.Logger) error {
	if err := a.groupObjects.probe(ctx); err != nil {
		if !a.caps.ObjectStoreOptional {
			return fmt.Errorf("object storage probe: %w", err)
		}
		if log != nil {
			log.Warn("kite-relay: 对象存储启动探测失败，继续启动；恢复后由周期探测自动变为可用", zap.Error(err))
		}
	}
	return nil
}

func (s *objectStorage) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	code := s.runProbe(ctx)
	s.mu.Lock()
	s.view.Healthy, s.view.CheckedAt, s.view.LastError = code == "", time.Now().UTC(), code
	s.mu.Unlock()
	if code != "" {
		return errors.New(code)
	}
	return nil
}

func (s *objectStorage) runProbe(ctx context.Context) string {
	if s.store == nil {
		return "io"
	}
	var secret [32]byte
	rand.Read(secret[:])
	if err := s.store.Put(ctx, s.key, secret[:], "application/octet-stream"); err != nil {
		return objectHealthCode(err)
	}
	value, readErr := s.store.Get(ctx, s.key)
	deleteErr := s.store.Delete(ctx, s.key)
	if err := errors.Join(readErr, deleteErr); err != nil {
		return objectHealthCode(err)
	}
	if !bytes.Equal(secret[:], value) {
		return "mismatch"
	}
	return ""
}

func objectHealthCode(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, os.ErrPermission):
		return "denied"
	case errors.Is(err, ext.ErrObjectNotFound):
		return "not_found"
	default:
		return "io"
	}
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
