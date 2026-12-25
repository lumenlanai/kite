package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// releaseEntriesFile 是本机的发布入口登记文件（名字 → 绝对路径的 JSON 对象），与 conf 放在同一目录。
// 只由这台电脑的使用者手工编辑：网页和工具都没有写它的入口。
const releaseEntriesFile = "release-entries.json"

func releaseEntriesPath() string {
	confPath := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE"))
	if confPath == "" {
		confPath = defaultConfFile()
	}
	if confPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(confPath), releaseEntriesFile)
}

// loadReleaseEntriesFile 读登记文件。没有这个文件返回空；任何一项不合格就整份不用。
// 文件本身须是本人私有的常规文件（不接受符号链接）；入口与环境变量走同一个 parseReleaseEntries，
// 此外入口不得是符号链接，也不得经父目录链接绕出专用发布目录。
func loadReleaseEntriesFile(path, checkoutRoot string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := readPrivateReleaseFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var listed map[string]string
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, fmt.Errorf("want a JSON object of name to absolute path: %w", err)
	}
	if checkoutRoot == "" {
		return nil, errors.New("no release checkout directory")
	}
	root := checkoutRoot
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	out := map[string]string{}
	for name, entry := range listed {
		// 逗号是环境变量写法的分隔符，名字与路径里都不许有。
		if !wire.ValidJobEntryName(name) || strings.Contains(entry, ",") {
			return nil, fmt.Errorf("entry %q has an invalid name or path", name)
		}
		parsed, err := parseReleaseEntries(name+"="+entry, checkoutRoot)
		if err != nil {
			return nil, err
		}
		if fi, err := os.Lstat(parsed[name]); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("entry %q is a symlink", name)
		}
		if real, err := filepath.EvalSymlinks(parsed[name]); err == nil && !pathWithin(root, real) {
			return nil, fmt.Errorf("entry %q resolves outside the release checkout directory", name)
		}
		out[name] = parsed[name]
	}
	return out, nil
}

// reloadReleaseEntries 重读登记文件并与环境变量合并（同名以环境变量为准）。每次连接 relay 前调用。
func (l *RelayLink) reloadReleaseEntries() {
	if l.jobs == nil {
		return
	}
	path := releaseEntriesPath()
	listed, err := loadReleaseEntriesFile(path, l.cfg.ReleaseCheckoutRoot)
	if err != nil {
		l.log.Warn("发布任务：登记文件没有生效", zap.String("file", path), zap.Error(err))
	}
	entries := map[string]string{}
	maps.Copy(entries, listed)
	maps.Copy(entries, l.cfg.ReleaseEntries)
	l.jobs.setEntries(entries)
}
