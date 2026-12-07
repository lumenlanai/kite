package daemon

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// agent_config_guard.go —— 看住用户的智能体配置，改了就原样还原。
//
// 两处用到：
//   - codex 模型清单探针：codex 的 `/model` 选择器一确认（探针若多按了一次回车，或 CLI 版本变了行为），就会把所选
//     模型与思考深度写回 `~/.codex/config.toml`——悄悄改掉用户的默认模型。探前拍快照，探后比对，有变化就原样写回
//     （新建的文件删掉），并在结果里报告（code = config_restored），绝不让一次「读清单」留下配置副作用。
//   - 对话中途换模型（term_switch_model.go）：只对本对话生效的那条路径（按 `s`）不改任何配置；回显表明被存成了
//     默认设置时，整文件还原并如实告知（persistedReverted）。
//
// 按家看不同的文件：
//   - codex：`$CODEX_HOME` 下的配置类文件（config.* 与 *.toml，如 config.toml / requirements.toml），不碰 auth.json
//     （令牌刷新是正当写入，还原它反而会坏登录）、缓存、会话与历史；
//   - claude：`$CLAUDE_CONFIG_DIR/settings.json`（`/model` 存成默认时写的就是它），不碰凭据、缓存、会话与历史。
//
// 备份必须完整才敢往下走（评审必改 2）：快照时分别记下「原先存在的配置类文件」和「已备份成功的文件」。只要有原先
// 存在却没备份成的（超过大小上限、读不出来、目录读不了、悬空的符号链接），调用方就必须停手、一个键都不按（complete()）；
// restore 只删「快照时不存在、事务期间新出现」的文件，原先存在的文件无论备份成没成都绝不删除。
// 符号链接指向普通文件时按目标备份，还原时写回目标本身，链接原样保留。
//
// 已知局限：若用户恰好在这十几秒里自己改了这些文件，也会被还原成事务前的样子。

const codexConfigRestoredCode = "config_restored"

type agentConfigGuard struct {
	dir  string
	like func(name string) bool
	// files：文件名 → 事务前内容（备份成功的）。
	files map[string]agentConfigFile
	// existed：快照时已经在目录里的配置类文件名（不论备份成没成）。restore 绝不删它们。
	existed map[string]bool
	// unprotected：原先存在却没能备份的文件名。非空 = 备份不完整。
	unprotected []string
	// unreadable：配置目录存在却读不了，不知道里面有什么。
	unreadable bool
}

type agentConfigFile struct {
	body []byte
	mode os.FileMode
	// path 是还原时真正写的位置：普通文件就是它自己，符号链接是链接指向的文件。
	path string
}

func codexConfigLike(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || name == "auth.json" {
		return false
	}
	return strings.HasPrefix(name, "config.") || strings.HasSuffix(name, ".toml")
}

func claudeConfigLike(name string) bool { return name == "settings.json" }

const agentConfigMaxBytes = 1 << 20

// snapshotAgentConfig 拍下这一家配置目录里配置类文件的内容。这一家不在表里、或配置目录根本不存在，返回什么都不管的守卫
// （complete() 为真：没有任何原先存在的文件需要保护）。目录存在却读不了、或有原先存在的文件没备份成，complete() 为假。
func snapshotAgentConfig(vendor string) *agentConfigGuard {
	g := &agentConfigGuard{files: map[string]agentConfigFile{}, existed: map[string]bool{}}
	form := agentRows[wire.VendorOf(vendor)].userConfig
	if form == nil {
		return g
	}
	g.dir, g.like = form.dir(homeDir()), form.like
	if g.dir == "" {
		return g
	}
	entries, err := os.ReadDir(g.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			g.unreadable = true
		}
		return g
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !g.like(name) {
			continue
		}
		g.existed[name] = true
		path := filepath.Join(g.dir, name)
		target := path
		if entry.Type()&fs.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				g.unprotected = append(g.unprotected, name)
				continue
			}
			target = resolved
		} else if !entry.Type().IsRegular() {
			g.unprotected = append(g.unprotected, name)
			continue
		}
		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() || info.Size() > agentConfigMaxBytes {
			g.unprotected = append(g.unprotected, name)
			continue
		}
		body, err := os.ReadFile(target)
		if err != nil {
			g.unprotected = append(g.unprotected, name)
			continue
		}
		g.files[name] = agentConfigFile{body: body, mode: info.Mode().Perm(), path: target}
	}
	return g
}

// complete 说明备份是否完整：不完整时调用方必须停手（不按任何键），否则一次误存就可能让原先的配置无法还原。
func (g *agentConfigGuard) complete() bool {
	return g == nil || !g.unreadable && len(g.unprotected) == 0
}

// restore 把事务后有变化的配置原样写回，返回是否真的还原过。没变化的文件一个字节都不碰。
// 只删快照时不存在、事务期间新出现的文件；原先存在的文件（含没备份成的）一律不删。
func (g *agentConfigGuard) restore() bool {
	if g == nil || g.dir == "" || g.unreadable {
		return false
	}
	changed := false
	for _, original := range g.files {
		current, err := os.ReadFile(original.path)
		if err == nil && bytes.Equal(current, original.body) {
			continue
		}
		tmp := original.path + ".kite-restore"
		if os.WriteFile(tmp, original.body, original.mode) == nil && os.Rename(tmp, original.path) == nil {
			changed = true
		} else {
			_ = os.Remove(tmp)
		}
	}
	if entries, err := os.ReadDir(g.dir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if g.existed[name] || !entry.Type().IsRegular() || !g.like(name) {
				continue
			}
			if os.Remove(filepath.Join(g.dir, name)) == nil {
				changed = true
			}
		}
	}
	return changed
}
