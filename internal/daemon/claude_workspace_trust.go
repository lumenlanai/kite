package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// 默认信任会话的工作目录（用户 11-04 定：在云鸢里给会话选了这个目录，就算信任了它）。
//
// Codex 用启动参数登记（codexWorkspaceTrustArgs）；Claude 没有对应参数，信任记在它的全局状态文件里：
// projects[<目录>].hasTrustDialogAccepted。2026-11-04 真机核实（Claude Code 2.1.318，隔离 CLAUDE_CONFIG_DIR）：
// 有这条记录首屏不再弹目录信任，没有就弹。
//
// 范围与 Codex 同一条规矩：只登记这一个确切目录，不扩到家目录、根目录或上级；严格档不登记。
// 这个目录或 Claude 会认的上级已信任时不写（在 git 仓库里上级只算到仓库根，同日真机核实）。
// 写法与 Claude 自己一致（同目录临时文件再改名），只动这一个字段，其它内容原样保留。
// Claude 同时也在写这个文件时可能覆盖掉这条记录——那就照旧弹出、照旧提醒用户，不会卡死。
// Windows 上 Claude 记录目录的写法没核实过，不登记（照旧弹出提醒）。

// claudeGlobalStatePath 是 Claude 的全局状态文件：设了 CLAUDE_CONFIG_DIR 是 <dir>/.claude.json，
// 否则是 <home>/.claude.json（不在 ~/.claude 目录里）。
func claudeGlobalStatePath(home string) string {
	if dir := claudeConfigDirOverride(); dir != "" {
		return filepath.Join(dir, ".claude.json")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".claude.json")
}

// claudeTrustKeys 返回要登记的目录写法：绝对路径，以及解开符号链接后的路径（两者不同时都登记）。
// 不符合登记条件返回空。
func claudeTrustKeys(workspace, home string) []string {
	if workspace == "" || runtime.GOOS == "windows" {
		return nil
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil || resolved == filepath.Dir(resolved) {
		return nil
	}
	if home == "" {
		return nil
	}
	if h, err := filepath.EvalSymlinks(home); err != nil || resolved == h {
		return nil
	}
	if abs == resolved {
		return []string{resolved}
	}
	return []string{abs, resolved}
}

var errClaudeStateMissing = errors.New("claude state file missing")

// ensureClaudeWorkspaceTrust 登记工作目录为已信任。已登记就不写。状态文件不存在（Claude 还没在这台
// 机器上用过）不新建——那时首屏本来就要先走登录与初始设置。
func ensureClaudeWorkspaceTrust(statePath string, keys []string) (changed bool, err error) {
	if statePath == "" || len(keys) == 0 {
		return false, nil
	}
	raw, err := os.ReadFile(statePath)
	if os.IsNotExist(err) {
		return false, errClaudeStateMissing
	}
	if err != nil {
		return false, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return false, err
	}
	projects := map[string]map[string]json.RawMessage{}
	if p, ok := top["projects"]; ok && !bytes.Equal(bytes.TrimSpace(p), []byte("null")) {
		if err := json.Unmarshal(p, &projects); err != nil {
			return false, err
		}
	}
	for _, key := range keys {
		// 这个目录或 Claude 会认的上级已信任：Claude 自己就不弹，不再写。
		if claudeTrustCovered(projects, key) {
			continue
		}
		entry := projects[key]
		if entry == nil {
			entry = map[string]json.RawMessage{}
		}
		entry["hasTrustDialogAccepted"] = json.RawMessage("true")
		projects[key] = entry
		changed = true
	}
	if !changed {
		return false, nil
	}
	encoded, err := json.Marshal(projects)
	if err != nil {
		return false, err
	}
	top["projects"] = encoded
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return false, err
	}
	info, err := os.Stat(statePath)
	if err != nil {
		return false, err
	}
	f, err := os.CreateTemp(filepath.Dir(statePath), filepath.Base(statePath)+".tmp.kite.*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	if _, err = f.Write(out); err == nil {
		err = f.Chmod(info.Mode().Perm())
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, statePath)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// claudeTrustCovered：key 本身或它的上级在状态文件里已标为信任，且 Claude 会认这条。
// Claude 2.1.318 往上找信任时，在 git 仓库里只找到仓库根为止（仓库外的上级信任不算），
// 不在仓库里才一路找到根（2026-11-04 隔离配置真机核实七种情形）。
func claudeTrustCovered(projects map[string]map[string]json.RawMessage, key string) bool {
	for dir := key; ; dir = filepath.Dir(dir) {
		var accepted bool
		if v, ok := projects[dir]["hasTrustDialogAccepted"]; ok && json.Unmarshal(v, &accepted) == nil && accepted {
			return true
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil || dir == filepath.Dir(dir) {
			return false
		}
	}
}
