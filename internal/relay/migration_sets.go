package relay

import (
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/ext"
)

// migrationSet 是一组迁移文件：核心一组，每个插件各一组。set 只用于归属与诊断，账本里的版本号就是文件名。
type migrationSet struct {
	set   string
	fsys  fs.FS
	after map[string]ext.MigrationCallback
}

// migrationFile 是合并后的一条迁移。
type migrationFile struct {
	set, name string
	fsys      fs.FS
	after     ext.MigrationCallback
}

// relayMigrationFiles 是本二进制真正会执行的迁移：核心集与编进二进制的全部插件集合并后按文件名全局排序。
// 公网与团队的迁移在各自插件内嵌的子目录里；个人版的迁移仍在核心内嵌目录里按名认领。
// 核心集是核心内嵌目录里没有被插件按名认领的那些；插件自己子目录里的文件不参与这一步过滤，
// 与核心同名时由合并器报重名。
func relayMigrationFiles() ([]migrationFile, error) {
	var sets []migrationSet
	claimed := make(map[string]bool)
	for _, p := range bundledRelayPlugins() {
		set, fsys := p.Migrations()
		var callbacks map[string]ext.MigrationCallback
		if provider, ok := p.(ext.MigrationCallbackProvider); ok {
			callbacks = provider.MigrationCallbacks()
		}
		if fsys == nil {
			if len(callbacks) != 0 {
				return nil, fmt.Errorf("relay plugin %s supplies callbacks without migrations", p.Name())
			}
			continue
		}
		names, err := migrationNames(fsys)
		if err != nil {
			return nil, fmt.Errorf("read %s migrations: %w", set, err)
		}
		if _, inCoreDir := fsys.(migrationView); inCoreDir {
			for _, name := range names {
				claimed[name] = true
			}
		}
		for name, callback := range callbacks {
			if !slices.Contains(names, name) || callback == nil {
				return nil, fmt.Errorf("relay plugin %s: invalid migration callback for %q", p.Name(), name)
			}
		}
		sets = append(sets, migrationSet{set: set, fsys: fsys, after: callbacks})
	}
	core := migrationSet{set: "core", fsys: embeddedMigrationView(func(name string) bool { return !claimed[name] })}
	return mergeMigrationSets(append([]migrationSet{core}, sets...))
}

// mergeMigrationSets 把各组迁移合成一条序列：按文件名全局排序（与单一目录时的 sort.Strings 同序），
// 不按组先后执行；同一个文件名出现在两组里即报错，启动因此失败。
func mergeMigrationSets(sets []migrationSet) ([]migrationFile, error) {
	owner := make(map[string]string)
	var files []migrationFile
	for _, s := range sets {
		names, err := migrationNames(s.fsys)
		if err != nil {
			return nil, fmt.Errorf("read migrations dir: %w", err)
		}
		for _, name := range names {
			if prev, dup := owner[name]; dup {
				return nil, fmt.Errorf("migration %s is in both %s and %s", name, prev, s.set)
			}
			owner[name] = s.set
			files = append(files, migrationFile{set: s.set, name: name, fsys: s.fsys, after: s.after[name]})
		}
	}
	slices.SortFunc(files, func(a, b migrationFile) int { return strings.Compare(a.name, b.name) })
	return files, nil
}

func migrationNames(fsys fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// embeddedMigrationSet 是内嵌迁移目录里指名的那几个文件；名单里的文件必须都在，写错名字启动即失败。
func embeddedMigrationSet(names []string) fs.FS {
	keep := make(map[string]bool, len(names))
	for _, name := range names {
		if _, err := fs.Stat(migrationFS, path.Join("migrations", name)); err != nil {
			panic("relay: unknown migration " + name)
		}
		keep[name] = true
	}
	return embeddedMigrationView(func(name string) bool { return keep[name] })
}

// embeddedMigrationView 是内嵌迁移目录按文件名筛出的只读视图。
func embeddedMigrationView(keep func(name string) bool) fs.FS {
	return migrationView{keep: keep}
}

type migrationView struct {
	keep func(name string) bool
}

func (v migrationView) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || (name != "." && (strings.Contains(name, "/") || !v.keep(name))) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return migrationFS.Open(path.Join("migrations", name))
}

func (v migrationView) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	kept := make([]fs.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if v.keep(entry.Name()) {
			kept = append(kept, entry)
		}
	}
	return kept, nil
}
