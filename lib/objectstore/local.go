// Package objectstore provides the built-in storage backends for groups and plans.
package objectstore

import (
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
)

var errObjectKey = errors.New("invalid object key")

type Local struct {
	dir string
}

func NewLocal(dir string) (*Local, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	cutoff := time.Now().Add(-time.Hour)
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ".put-") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(cutoff) {
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Local{dir: abs}, nil
}

func validObjectKey(key string) bool {
	if key == "" || !fs.ValidPath(key) || strings.Contains(key, "..") {
		return false
	}
	for _, ch := range key {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("/_.-", ch)) {
			return false
		}
	}
	for part := range strings.SplitSeq(key, "/") {
		if part == "." || strings.HasPrefix(part, ".put-") {
			return false
		}
	}
	return true
}

func validObjectList(prefix, after string, limit int) bool {
	return (prefix == "" || validObjectKey(strings.TrimSuffix(prefix, "/"))) &&
		(after == "" || validObjectKey(after)) && limit >= 1 && limit <= 1000
}

func (s *Local) open(ctx context.Context, key string) (*os.Root, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validObjectKey(key) {
		return nil, errObjectKey
	}
	return os.OpenRoot(s.dir)
}

func (s *Local) Backend() string { return "local" }

func (s *Local) Put(ctx context.Context, key string, data []byte, _ string) error {
	root, err := s.open(ctx, key)
	if err != nil {
		return err
	}
	defer root.Close()
	dir := path.Dir(key)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := path.Join(dir, ".put-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close(), ctx.Err()); err != nil {
		return err
	}
	if err := root.Rename(tmp, key); err != nil {
		return err
	}
	folder, err := root.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(folder.Sync(), folder.Close())
}

func (s *Local) Get(ctx context.Context, key string) ([]byte, error) {
	root, err := s.open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile(key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ext.ErrObjectNotFound
	}
	return data, err
}

func (s *Local) Delete(ctx context.Context, key string) error {
	root, err := s.open(ctx, key)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Local) List(ctx context.Context, prefix, after string, limit int) ([]ext.ObjectInfo, string, error) {
	if !validObjectList(prefix, after, limit) {
		return nil, "", errObjectKey
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	dir := path.Dir(prefix)
	items := make([]ext.ObjectInfo, 0)
	err = fs.WalkDir(root.FS(), dir, func(key string, entry fs.DirEntry, err error) error {
		if key == dir && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !entry.Type().IsRegular() || key <= after || !strings.HasPrefix(key, prefix) || !validObjectKey(key) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		items = append(items, ext.ObjectInfo{Key: key, Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	slices.SortFunc(items, func(a, b ext.ObjectInfo) int { return strings.Compare(a.Key, b.Key) })
	return objectPage(items, limit)
}

func objectPage(items []ext.ObjectInfo, limit int) ([]ext.ObjectInfo, string, error) {
	if len(items) > limit {
		return items[:limit], items[limit-1].Key, nil
	}
	return items, "", nil
}
