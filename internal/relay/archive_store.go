package relay

import (
	"context"
	"crypto/md5" // OSS ETag parity for local objects.
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/archivestore"
)

type archiveStore = archivestore.Store

type archiveStreamStore interface {
	Open(ctx context.Context, key string, span ...archiveByteRange) (io.ReadCloser, error)
}

type archiveByteRange = archivestore.ByteRange
type storageHead = archivestore.Head

// Use deployment storage first, then an installed OSS adapter, local disk or noop.
func newArchiveStore(cfg *Config, log *zap.Logger, openOSS ext.ArchiveOpener) (archiveStore, error) {
	if cfg.deployment != nil && cfg.deployment.ArchiveConfigured() {
		return cfg.deployment.OpenArchive()
	}
	if openOSS != nil && cfg.OSSEndpoint != "" && cfg.OSSBucket != "" && cfg.OSSAccessKeyID != "" && cfg.OSSAccessSecret != "" {
		env := coreEnv(cfg)
		env.OSSArchive = ext.OSSArchiveConfig{
			ObjectSignerConfig: ext.ObjectSignerConfig{
				Endpoint: cfg.OSSEndpoint, Bucket: cfg.OSSBucket,
				AccessKeyID: cfg.OSSAccessKeyID, AccessKeySecret: cfg.OSSAccessSecret,
			},
			CustomDomain: cfg.OSSCustomDomain,
		}
		return openOSS(&env, log)
	}
	if cfg.SessionArchiveLocalDir != "" {
		if err := os.MkdirAll(cfg.SessionArchiveLocalDir, 0o755); err != nil {
			return nil, fmt.Errorf("创建本地归档目录失败: %w", err)
		}
		log.Info("kite-relay: 会话归档后端 = 本地文件（自验用）", zap.String("dir", cfg.SessionArchiveLocalDir))
		return &localArchiveStore{base: cfg.SessionArchiveLocalDir}, nil
	}
	log.Info("kite-relay: 会话归档后端 = Noop（未配 OSS/本地，链路通但不持久）")
	return &noopArchiveStore{}, nil
}

// archiveKey 保留既有会话归档对象名。
// 形态：kite/u/{userId}/sessions/{machineId}/{sessionId}.{jsonl,md,meta.json}。
func archiveKey(userID, machineID, sessionID, ext string) string {
	return archivestore.UserKey(userID, "sessions", machineID, sessionID+"."+ext)
}

// ── 本地文件后端（自验用）──

type localArchiveStore struct {
	base string
}

// pathFor 把 OSS Key 映射成本地文件路径（base/<key>）；净化掉 .. 防穿越。
func (s *localArchiveStore) pathFor(key string) string {
	clean := filepath.Clean("/" + key) // 强制绝对再剥前导，吃掉 ..
	return filepath.Join(s.base, clean)
}

func (s *localArchiveStore) Head(_ context.Context, key string) (storageHead, error) {
	f, err := os.Open(s.pathFor(key))
	if os.IsNotExist(err) {
		return storageHead{}, nil
	}
	if err != nil {
		return storageHead{}, err
	}
	defer f.Close()
	h := md5.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return storageHead{}, err
	}
	return storageHead{Bytes: n, ETag: hex.EncodeToString(h.Sum(nil)), Present: true}, nil
}

func (s *localArchiveStore) ListStorageKeys(ctx context.Context, prefix, after string) ([]string, string, error) {
	var keys []string
	err := filepath.WalkDir(s.pathFor(prefix), func(path string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.IsDir() {
			rel, e := filepath.Rel(s.base, path)
			if e != nil {
				return e
			}
			key := filepath.ToSlash(rel)
			if strings.HasPrefix(key, prefix) && key > after {
				keys = append(keys, key)
			}
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	sort.Strings(keys)
	next := ""
	if len(keys) > 250 {
		keys = keys[:250]
		next = keys[249]
	}
	return keys, next, nil
}

func (s *localArchiveStore) Put(_ context.Context, key string, data []byte, _ string) error {
	p := s.pathFor(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

func (s *localArchiveStore) Get(_ context.Context, key string) ([]byte, error) {
	return os.ReadFile(s.pathFor(key))
}

func (s *localArchiveStore) Open(_ context.Context, key string, span ...archiveByteRange) (io.ReadCloser, error) {
	file, err := os.Open(s.pathFor(key))
	if err != nil || len(span) == 0 {
		return file, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(file, span[0].First, span[0].Last-span[0].First+1), file}, nil
}

func (s *localArchiveStore) URL(_ context.Context, _ string) (string, error) {
	return "", nil // 本地后端无签名直链，web 回放走 relay 拉回
}

func (s *localArchiveStore) Delete(_ context.Context, key string) error {
	err := os.Remove(s.pathFor(key))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (s *localArchiveStore) SignPut(context.Context, string, string, bool) (string, error) {
	return "", nil // 本地后端无预签名，调用方回退 relay blob 中转
}

func (s *localArchiveStore) Backend() string { return "local" }

// ── Noop 后端 ──

type noopArchiveStore struct{}

func (s *noopArchiveStore) Put(context.Context, string, []byte, string) error { return nil }
func (s *noopArchiveStore) Get(context.Context, string) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (s *noopArchiveStore) Open(context.Context, string, ...archiveByteRange) (io.ReadCloser, error) {
	return nil, os.ErrNotExist
}
func (s *noopArchiveStore) URL(context.Context, string) (string, error) { return "", nil }
func (s *noopArchiveStore) Delete(context.Context, string) error        { return nil }
func (s *noopArchiveStore) SignPut(context.Context, string, string, bool) (string, error) {
	return "", nil
}
func (s *noopArchiveStore) Backend() string { return "noop" }

// keyExt 工具：从扩展名常量集中取，避免散落字符串。
const (
	archiveExtJSONL = "jsonl"
	archiveExtMD    = "md"
	archiveExtMeta  = "meta.json"
)

// trimKeyExt 仅用于日志/调试：截出 key 末段。
func keyTail(key string) string {
	if i := strings.LastIndexByte(key, '/'); i >= 0 {
		return key[i+1:]
	}
	return key
}
