package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// 通用受管版本目录的完整性、按代提交与回收。
//
// 存活引用：每个从受管目录起的进程，在启动之前就在 <root>/.inuse/<目录名>/ 下写一份 pending 标记，
// 起来之后改名成 <pid>-<进程创建时间>，退出（Wait）时删掉。回收只删没有任何存活标记的目录；
// 提交与回收都持 <root>/.lock 排他锁，启动解析持同一把锁的共享锁——两者不会交错。

// vendorDirComplete 核对一个版本目录的完整标记：full 逐字节算摘要，否则只核文件在且大小对。
func vendorDirComplete(dir, digest string, full bool) bool {
	raw, err := os.ReadFile(filepath.Join(dir, ".kite-complete"))
	if err != nil {
		return false
	}
	var c runtimeComplete
	if json.Unmarshal(raw, &c) != nil || len(c.Files) == 0 || c.ArchiveSHA256 == "" {
		return false
	}
	if digest != "" && !strings.EqualFold(c.ArchiveSHA256, digest) {
		return false
	}
	for _, f := range c.Files {
		clean, err := runtimeSafePath(f.Path)
		if err != nil || clean == "" || clean != f.Path {
			return false
		}
		name := filepath.Join(dir, filepath.FromSlash(clean))
		st, err := os.Lstat(name)
		if err != nil || !st.Mode().IsRegular() || st.Size() != f.Size {
			return false
		}
		if full {
			got, _, err := runtimeHashFile(name)
			if err != nil || !strings.EqualFold(got, f.SHA256) {
				return false
			}
		}
	}
	return true
}

// commit 把装好的暂存目录提交成这个版本的新一代，并在同一把排他锁里回收无引用的旧目录。
// 已有的任何一代（在用的、损坏的）都不会被覆盖。
func (r *agentVendorRuntime) commit(ctx context.Context, stage, version string) (string, error) {
	lock, err := lockRuntimeFile(ctx, filepath.Join(r.root, ".lock"), true, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	final := r.nextDir(version)
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.Rename(stage, final); err == nil {
			r.gcLocked()
			return final, nil
		}
		if r.goos != "windows" {
			break
		}
		time.Sleep(200 * time.Millisecond) // poll-ok: 杀软刚扫过的目录偶尔短暂占用，rename 只有重试这一条路
	}
	return "", err
}

// collect 是不提交新版本时的回收入口（幂等快路径、进程退出之后的下一次安装）。
func (r *agentVendorRuntime) collect(ctx context.Context) {
	lock, err := lockRuntimeFile(ctx, filepath.Join(r.root, ".lock"), true, true)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	r.gcLocked()
}

// gcLocked 只留锁定版本最新的完整一代、紧随其后的一个可用旧版本，以及所有仍被进程引用的目录。
// 调用方持 <root>/.lock 排他锁。标记读不懂就整轮不删（宁可多留，不误删在用的）；
// 删不掉（Windows 上文件被占用）就留着，下一次再试——绝不能因为回收失败把安装判失败。
func (r *agentVendorRuntime) gcLocked() {
	markers, err := readVendorMarkers(r.root)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	var dead []string
	for _, m := range markers {
		live, err := m.Live(r.now(), runtimeProcessCTime)
		if err != nil {
			return
		}
		if live {
			keep[m.dir] = true
		} else {
			dead = append(dead, m.Path)
		}
	}
	if dir, ok := r.bestDir(r.lock.Version, r.expectedDigest(), false); ok {
		keep[filepath.Base(dir)] = true
	}
	for _, name := range r.versionDirs() {
		if vendorDirVersion(name) != r.lock.Version && vendorDirComplete(r.dirFor(name), "", false) {
			keep[name] = true // 紧随其后的一个可用旧版本，锁定版本出问题时还有退路
			break
		}
	}
	for _, path := range dead {
		_ = os.Remove(path)
	}
	for _, name := range r.versionDirs() {
		if !keep[name] {
			_ = os.RemoveAll(r.dirFor(name))
			_ = os.Remove(filepath.Join(r.root, ".inuse", name)) // 只在已经空了时删得掉
		}
	}
	_ = os.RemoveAll(filepath.Join(r.root, ".st"))
	(runtimeStore{root: filepath.Join(filepath.Dir(r.root), ".store")}).gc()
}

type vendorInUseRecord struct {
	Dir string `json:"dir"`
}

// writeVendorPending 在进程起来之前写下它要用的版本目录。调用方持 <root>/.lock 共享锁。
func writeVendorPending(root, dir string) (string, error) {
	name := filepath.Base(dir)
	if filepath.Dir(filepath.Clean(dir)) != filepath.Clean(root) || !runtimeRecordName(name) {
		return "", errors.New("vendor launch directory is not a version directory")
	}
	markers := filepath.Join(root, ".inuse", name)
	if err := os.MkdirAll(markers, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(markers, uuid.NewString()+".pending")
	raw, err := json.Marshal(vendorInUseRecord{Dir: filepath.Clean(dir)})
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(path))
	}
	return path, nil
}

// vendorMarker 是一份存活标记：它引用的版本目录名 + 与 DSH 共用的身份与存活判定。
type vendorMarker struct {
	dir string
	runtimeMarker
}

// readVendorMarkers 读全部存活标记；任何一份读不懂都整体报错（fail-closed）。
func readVendorMarkers(root string) ([]vendorMarker, error) {
	dirs, err := os.ReadDir(filepath.Join(root, ".inuse"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []vendorMarker
	for _, d := range dirs {
		if !d.IsDir() || !runtimeRecordName(d.Name()) {
			return nil, errors.New("invalid vendor marker directory")
		}
		entries, err := os.ReadDir(filepath.Join(root, ".inuse", d.Name()))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			m, err := readVendorMarker(root, filepath.Join(root, ".inuse", d.Name(), e.Name()))
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
	}
	return out, nil
}

func readVendorMarker(root, path string) (vendorMarker, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return vendorMarker{}, err
	}
	if !info.Mode().IsRegular() {
		return vendorMarker{}, errors.New("invalid vendor marker file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return vendorMarker{}, err
	}
	var rec vendorInUseRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return vendorMarker{}, err
	}
	dirName := filepath.Base(filepath.Dir(path))
	if filepath.Clean(rec.Dir) != filepath.Join(filepath.Clean(root), dirName) {
		return vendorMarker{}, errors.New("vendor marker snapshot does not match its directory")
	}
	name := filepath.Base(path)
	m := vendorMarker{dir: dirName, runtimeMarker: runtimeMarker{Path: path, Modified: info.ModTime(), Pending: strings.HasSuffix(name, ".pending")}}
	if !m.Pending {
		pid, stamp, ok := strings.Cut(name, "-")
		if !ok {
			return vendorMarker{}, errors.New("invalid vendor marker identity")
		}
		if m.PID, err = strconv.Atoi(pid); err != nil || m.PID <= 0 {
			return vendorMarker{}, errors.New("invalid vendor marker pid")
		}
		if m.CTime, err = strconv.ParseInt(stamp, 10, 64); err != nil || m.CTime <= 0 {
			return vendorMarker{}, errors.New("invalid vendor marker ctime")
		}
	}
	return m, nil
}
