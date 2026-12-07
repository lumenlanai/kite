package daemon

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

// All mutations and assembly hold the shared agents store's cross-process lock.
func (s runtimeStore) lock(ctx context.Context) (*runtimeLock, error) {
	return lockRuntimeFile(ctx, filepath.Join(s.root, ".lock"), true, true)
}

type runtimeStoreObject struct {
	Path, ID, Remote, Integrity, TreeDigest string
	Size, Budget                            int64
	MaxFiles                                int
	NPM                                     bool
}

func runtimeObjectDigest(files []runtimeStoreFile) (string, error) {
	entries := make([]runtimeStoreTreeEntry, 0, len(files))
	for _, f := range files {
		entries = append(entries, runtimeStoreTreeEntry(f))
	}
	return runtimeStoreTreeDigest(entries)
}
func (s runtimeStore) object(obj runtimeStoreObject) ([]runtimeStoreFile, error) {
	files, err := s.readObject(obj.ID)
	if err == nil && obj.TreeDigest != "" {
		digest, e := runtimeObjectDigest(files)
		if e != nil || digest != obj.TreeDigest {
			return nil, errors.New("stored object tree digest mismatch")
		}
	}
	return files, err
}

// ensureObjects admits only digest-verified downloads or previously checked seeds.
// The caller holds lock through assembly so GC cannot remove unlinked new files.
func (s runtimeStore) ensureObjects(ctx context.Context, objs []runtimeStoreObject, seeds map[string]string) (downloaded int64, err error) {
	ctx = runtimedl.WithByteObserver(ctx, func(n int64) { downloaded += n })
	for _, obj := range objs {
		if _, err := s.object(obj); err == nil {
			runtimeDownloadMode(ctx, wire.UpdateDownloadDelta)
			continue
		}
		scratch, err := os.MkdirTemp(s.root, ".object-")
		if err != nil {
			return downloaded, err
		}
		err = func() error {
			defer os.RemoveAll(scratch)
			archive := seeds[obj.ID]
			fetched := archive == ""
			downloadRoot := s.downloadRoot
			if downloadRoot == "" {
				downloadRoot = s.root
			}
			if fetched {
				if err := runtimeRemoteBlocked(); err != nil {
					return err
				}
				dl, err := s.newDownload(runtimedl.Options{Source: s.source, DownloadDir: filepath.Join(downloadRoot, ".dl"), AttemptStateDir: downloadRoot, AllowedHosts: s.allowedHosts, Now: s.now, OnProgress: func(runtimedl.Progress) {
					if s.notify != nil {
						s.notify()
					}
				}})
				if err != nil {
					return err
				}
				a := runtimedl.Artifact{Path: obj.Remote, Size: obj.Size, Integrity: obj.Integrity}
				if !obj.NPM {
					a.SHA256 = obj.ID
				}
				key := obj.ID
				if obj.NPM {
					h := sha256.Sum256([]byte(obj.Integrity))
					key = hex.EncodeToString(h[:])
				}
				if s.retry {
					if err := dl.Reset(key); err != nil {
						return err
					}
				}
				archive, err = dl.Download(ctx, a)
				if err != nil {
					if s.onFailure != nil {
						s.onFailure(err, dl, key)
					}
					return err
				}
			} else {
				if err := runtimeVerifyNPMSeed(archive, obj.Integrity); err != nil {
					return err
				}
				runtimeDownloadMode(ctx, wire.UpdateDownloadDelta)
			}
			unpack := filepath.Join(scratch, "tree")
			mode := runtimeUnpackAll
			if obj.NPM {
				mode = runtimeUnpackPackage
			}
			modes := make(map[string]uint32)
			if err := unpackRuntimeWithModes(archive, unpack, "", mode, runtimeFormatTarGz, obj.Budget, obj.MaxFiles, modes); err != nil {
				return dshFail(wire.AgentInstallReasonIntegrity, err)
			}
			// Verify a DSH object's tree before publishing its record.
			files, err := s.importTreeModes(obj.ID, unpack, modes)
			if err != nil {
				return err
			}
			if obj.TreeDigest != "" {
				digest, err := runtimeObjectDigest(files)
				if err != nil || digest != obj.TreeDigest {
					record, _ := s.objectPath(obj.ID)
					_ = os.Remove(record)
					return errors.New("downloaded object tree digest mismatch")
				}
			}
			if fetched && filepath.Dir(archive) == filepath.Join(downloadRoot, ".dl") {
				_ = os.Remove(archive)
				_ = os.Remove(archive + ".meta")
			}
			return nil
		}()
		if err != nil {
			return downloaded, err
		}
	}
	return downloaded, nil
}

func runtimeVerifyNPMSeed(name, integrity string) error {
	want, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(integrity, "sha512-"))
	if err != nil || len(want) != sha512.Size || !strings.HasPrefix(integrity, "sha512-") {
		return errors.New("invalid npm integrity")
	}
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("npm seed is not regular")
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha512.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != hex.EncodeToString(want) {
		return errors.New("npm seed integrity mismatch")
	}
	return nil
}
func runtimeNPMObjectID(integrity string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(integrity, "sha512-"))
	if err != nil || len(b) != sha512.Size || !strings.HasPrefix(integrity, "sha512-") {
		return "", errors.New("invalid npm integrity")
	}
	return hex.EncodeToString(b), nil
}
func (s runtimeStore) assembleObjects(stage string, objs []runtimeStoreObject) error {
	for _, obj := range objs {
		files, err := s.object(obj)
		if err != nil {
			return err
		}
		for i := range files {
			if obj.Path != "." {
				files[i].Path = obj.Path + "/" + files[i].Path
			}
		}
		if err := s.assemble(stage, files); err != nil {
			return err
		}
	}
	return nil
}

// seedPackage excludes nested node_modules: those are independent objects.
func (s runtimeStore) seedPackage(obj runtimeStoreObject, root string, files []runtimeManifestFile) error {
	digest, err := runtimeStoreSeedDigest(root, obj.Path, files)
	if err != nil || digest != obj.TreeDigest {
		return errors.New("seed package does not match index")
	}
	var record []runtimeStoreFile
	for _, f := range files {
		rel, ok := strings.CutPrefix(f.Path, obj.Path+"/")
		if !ok || strings.Contains("/"+rel, "/node_modules/") {
			continue
		}
		entry := runtimeStoreFile{Path: rel, SHA256: f.SHA256, Mode: f.Mode}
		if err := s.putFile(filepath.Join(root, filepath.FromSlash(f.Path)), entry); err != nil {
			return err
		}
		record = append(record, entry)
	}
	name, err := s.objectPath(obj.ID)
	if err != nil {
		return err
	}
	return runtimeAtomicJSON(name, record)
}
func (s runtimeStore) gc() {
	lock, err := s.lock(context.Background())
	if err != nil {
		return
	}
	defer lock.Close()
	entries, _ := os.ReadDir(filepath.Join(s.root, "files"))
	for _, e := range entries {
		name := filepath.Join(s.root, "files", e.Name())
		if n, err := linkCount(name); err == nil && n == 1 {
			_ = os.Remove(name)
		}
	}
	entries, _ = os.ReadDir(filepath.Join(s.root, "objects"))
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if _, err := s.readObject(strings.TrimSuffix(e.Name(), ".json")); err != nil {
			_ = os.Remove(filepath.Join(s.root, "objects", e.Name()))
		}
	}
}

func runtimeIndexObjects(idx runtimeIndex, budget int64, maxFiles int) []runtimeStoreObject {
	objs := make([]runtimeStoreObject, 0, len(idx.Objects))
	for _, obj := range idx.Objects {
		objs = append(objs, runtimeStoreObject{Path: obj.Path, ID: obj.SHA256, Remote: "objects/" + obj.SHA256 + ".tgz", Size: obj.Size, TreeDigest: obj.TreeDigest, Budget: budget, MaxFiles: maxFiles})
	}
	return objs
}

func readRuntimeComplete(dir string) (runtimeComplete, error) {
	var complete runtimeComplete
	raw, err := os.ReadFile(filepath.Join(dir, ".kite-complete"))
	if err == nil {
		err = json.Unmarshal(raw, &complete)
	}
	if err != nil {
		return complete, fmt.Errorf("seed record: %w", err)
	}
	return complete, nil
}
