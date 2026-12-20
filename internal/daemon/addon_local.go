package daemon

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

const (
	addonLocalMaxPackage = 20 << 20
	addonLocalMaxTotal   = 100 << 20
	addonLocalMaxFiles   = 10000
	addonLocalKeepRecent = 10
)

type localPackFile struct {
	path string
	body []byte
	mode os.FileMode
}

type localPackResult struct {
	zip        []byte
	sha        string
	pluginJSON string
	mcpJSON    string
	skill      string
	icons      map[string]string
	views      []wire.AddonPackedView
}

type localPackProblem struct{ code string }

func (e localPackProblem) Error() string { return e.code }

func localViewDecls(pluginJSON []byte) []string {
	var doc struct {
		Extensions map[string]json.RawMessage `json:"extensions"`
	}
	if json.Unmarshal(pluginJSON, &doc) != nil {
		return nil
	}
	raw := doc.Extensions["com.lumenlan.kite"]
	if len(raw) == 0 {
		return nil
	}
	var ext struct {
		App *struct {
			Views []struct {
				File string `json:"file"`
			} `json:"views"`
		} `json:"app"`
	}
	if json.Unmarshal(raw, &ext) != nil || ext.App == nil {
		return nil
	}
	out := make([]string, 0, len(ext.App.Views))
	for _, view := range ext.App.Views {
		out = append(out, view.File)
	}
	return out
}

func localViewMetadata(declared []string, files map[string][]byte) ([]wire.AddonPackedView, error) {
	views := make([]wire.AddonPackedView, 0, len(declared))
	for _, file := range declared {
		body, ok := files[file]
		if !ok || addon.CheckView(body) != nil {
			return nil, localPackProblem{code: "view_invalid"}
		}
		sum := sha256.Sum256(body)
		views = append(views, wire.AddonPackedView{File: file, Sha256: hex.EncodeToString(sum[:]), Bytes: len(body)})
	}
	return views, nil
}

func (l *RelayLink) runAddonPack(h *daemonAddonHost, gen uint64, req wire.AddonPack) {
	result, err := packLocalFolderOrZip(req.Path)
	if err != nil {
		var problem localPackProblem
		code := "unreadable"
		if errors.As(err, &problem) && problem.code != "" {
			code = problem.code
		}
		l.replyAddonPacked(gen, wire.AddonPacked{ReqID: req.ReqID, Code: code})
		return
	}
	if err := h.saveLocalPackage(result.sha, result.zip); err != nil {
		l.replyAddonPacked(gen, wire.AddonPacked{ReqID: req.ReqID, Code: "unreadable"})
		return
	}
	packed := wire.AddonPacked{
		ReqID: req.ReqID, Sha256: result.sha, Size: int64(len(result.zip)),
		PluginJSON: result.pluginJSON, MCPJSON: result.mcpJSON, Skill: result.skill,
		Icons: result.icons, Views: result.views,
	}
	l.replyAddonPacked(gen, packed)
}

func packLocalFolderOrZip(rawPath string) (localPackResult, error) {
	if !filepath.IsAbs(rawPath) {
		return localPackResult{}, localPackProblem{code: "unreadable"}
	}
	clean := filepath.Clean(rawPath)
	if len(clean) > 400 {
		return localPackResult{}, localPackProblem{code: "unreadable"}
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return localPackResult{}, localPackProblem{code: "not_found"}
		}
		return localPackResult{}, localPackProblem{code: "unreadable"}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return localPackResult{}, localPackProblem{code: "unreadable"}
	}
	if info.Mode().IsRegular() && strings.HasSuffix(strings.ToLower(clean), ".zip") {
		if info.Size() > addonLocalMaxPackage {
			return localPackResult{}, localPackProblem{code: "too_large"}
		}
		body, err := os.ReadFile(clean)
		if err != nil {
			return localPackResult{}, localPackProblem{code: "unreadable"}
		}
		if len(body) > addonLocalMaxPackage {
			return localPackResult{}, localPackProblem{code: "too_large"}
		}
		return packLocalZip(body)
	}
	if !info.IsDir() {
		return localPackResult{}, localPackProblem{code: "not_plugin"}
	}
	files, err := readLocalFolder(clean)
	if err != nil {
		return localPackResult{}, err
	}
	return packLocalFiles(files)
}

func readLocalFolder(root string) ([]localPackFile, error) {
	rootPlugin := filepath.Join(root, "plugin.json")
	rootInfo, err := os.Lstat(rootPlugin)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, localPackProblem{code: "not_plugin"}
		}
		return nil, localPackProblem{code: "unreadable"}
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, localPackProblem{code: "unreadable"}
	}
	if !rootInfo.Mode().IsRegular() {
		return nil, localPackProblem{code: "not_plugin"}
	}
	var files []localPackFile
	total := int64(0)
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return localPackProblem{code: "unreadable"}
		}
		for _, entry := range entries {
			name := entry.Name()
			full := filepath.Join(dir, name)
			info, err := entry.Info()
			if err != nil {
				return localPackProblem{code: "unreadable"}
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return localPackProblem{code: "unreadable"}
			}
			if info.IsDir() {
				if name == ".git" {
					continue
				}
				nextRel := name
				if rel != "" {
					nextRel = rel + "/" + name
				}
				if err := walk(full, nextRel); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				return localPackProblem{code: "unreadable"}
			}
			if len(files) >= addonLocalMaxFiles {
				return localPackProblem{code: "too_large"}
			}
			body, err := os.ReadFile(full)
			if err != nil {
				return localPackProblem{code: "unreadable"}
			}
			total += int64(len(body))
			if total > addonLocalMaxTotal {
				return localPackProblem{code: "too_large"}
			}
			fileRel := name
			if rel != "" {
				fileRel = rel + "/" + name
			}
			files = append(files, localPackFile{path: fileRel, body: body, mode: info.Mode()})
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return files, nil
}

func packLocalFiles(files []localPackFile) (localPackResult, error) {
	byPath := make(map[string][]byte, len(files))
	for _, file := range files {
		byPath[file.path] = file.body
	}
	pluginJSON, ok := byPath["plugin.json"]
	if !ok {
		return localPackResult{}, localPackProblem{code: "not_plugin"}
	}
	if len(pluginJSON) > 256<<10 {
		return localPackResult{}, localPackProblem{code: "too_large"}
	}
	mcpJSON := byPath["mcp.json"]
	if len(mcpJSON) > 64<<10 {
		return localPackResult{}, localPackProblem{code: "too_large"}
	}
	views, err := localViewMetadata(localViewDecls(pluginJSON), byPath)
	if err != nil {
		return localPackResult{}, err
	}
	var archive bytes.Buffer
	zipper := zip.NewWriter(&archive)
	for _, file := range files {
		header := &zip.FileHeader{Name: file.path, Method: zip.Deflate}
		header.Modified = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
		mode := os.FileMode(0644)
		if file.mode&0111 != 0 {
			mode = 0755
		}
		header.SetMode(mode)
		writer, err := zipper.CreateHeader(header)
		if err != nil {
			return localPackResult{}, localPackProblem{code: "unreadable"}
		}
		if _, err := writer.Write(file.body); err != nil {
			return localPackResult{}, localPackProblem{code: "unreadable"}
		}
		if archive.Len() > addonLocalMaxPackage {
			return localPackResult{}, localPackProblem{code: "too_large"}
		}
	}
	if err := zipper.Close(); err != nil {
		return localPackResult{}, localPackProblem{code: "unreadable"}
	}
	if archive.Len() > addonLocalMaxPackage {
		return localPackResult{}, localPackProblem{code: "too_large"}
	}
	result := localPackResult{
		zip: archive.Bytes(), pluginJSON: string(pluginJSON), mcpJSON: string(mcpJSON), views: views,
	}
	result.sha = sha256Hex(result.zip)
	result.skill, result.icons = localSmallFiles(byPath)
	return result, nil
}

func packLocalZip(data []byte) (localPackResult, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return localPackResult{}, localPackProblem{code: "unreadable"}
	}
	byPath := make(map[string][]byte)
	var declaredOrder []string
	seenRoot := false
	for _, entry := range reader.File {
		name := entry.Name
		if entry.FileInfo().IsDir() {
			continue
		}
		if name == "plugin.json" {
			seenRoot = true
		}
		if name != "plugin.json" && name != "mcp.json" && !strings.HasPrefix(name, "com.lumenlan.kite/ui/") &&
			name != "assets/icon.svg" && name != "assets/icon.png" && !strings.HasPrefix(name, "skills/") {
			continue
		}
		reader, err := entry.Open()
		if err != nil {
			return localPackResult{}, localPackProblem{code: "unreadable"}
		}
		limit := int64(addon.MaxViewBytes + 1)
		if !strings.HasPrefix(name, "com.lumenlan.kite/ui/") {
			limit = 2<<20 + 1
		}
		body, err := io.ReadAll(io.LimitReader(reader, limit))
		_ = reader.Close()
		if err != nil {
			return localPackResult{}, localPackProblem{code: "unreadable"}
		}
		if !strings.HasPrefix(name, "com.lumenlan.kite/ui/") && len(body) > 2<<20 {
			return localPackResult{}, localPackProblem{code: "too_large"}
		}
		if _, duplicate := byPath[name]; duplicate {
			return localPackResult{}, localPackProblem{code: "unreadable"}
		}
		byPath[name] = body
		if strings.HasPrefix(name, "com.lumenlan.kite/ui/") && strings.HasSuffix(name, ".html") {
			declaredOrder = append(declaredOrder, name)
		}
	}
	if !seenRoot {
		return localPackResult{}, localPackProblem{code: "not_plugin"}
	}
	pluginJSON := byPath["plugin.json"]
	if len(pluginJSON) > 256<<10 {
		return localPackResult{}, localPackProblem{code: "too_large"}
	}
	mcpJSON := byPath["mcp.json"]
	if len(mcpJSON) > 64<<10 {
		return localPackResult{}, localPackProblem{code: "too_large"}
	}
	declared := localViewDecls(pluginJSON)
	if len(declared) == 0 {
		declared = declaredOrder
	}
	views, err := localViewMetadata(declared, byPath)
	if err != nil {
		return localPackResult{}, err
	}
	result := localPackResult{
		zip: data, sha: sha256Hex(data), pluginJSON: string(pluginJSON), mcpJSON: string(mcpJSON), views: views,
	}
	result.skill, result.icons = localSmallFiles(byPath)
	return result, nil
}

func localSmallFiles(files map[string][]byte) (string, map[string]string) {
	skill := ""
	skillPaths := make([]string, 0)
	for name := range files {
		if strings.HasPrefix(name, "skills/") && strings.HasSuffix(name, "/SKILL.md") && strings.Count(name, "/") == 2 {
			skillPaths = append(skillPaths, name)
		}
	}
	sort.Strings(skillPaths)
	for _, name := range skillPaths {
		if body := files[name]; len(body) > 0 && len(body) <= 1<<20 {
			skill = string(body)
			break
		}
	}
	icons := make(map[string]string)
	for _, name := range []string{"assets/icon.svg", "assets/icon.png"} {
		if body := files[name]; len(body) > 0 && len(body) <= addon.MaxIconBytes {
			icons[name] = base64.StdEncoding.EncodeToString(body)
		}
	}
	if len(icons) == 0 {
		icons = nil
	}
	return skill, icons
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (h *daemonAddonHost) localDir() string { return filepath.Join(h.dir, "local") }

func (h *daemonAddonHost) saveLocalPackage(digest string, data []byte) error {
	dir := h.localDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pack-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	target := filepath.Join(dir, strings.ToLower(digest)+".zip")
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	h.pruneLocalPackages()
	return nil
}

func (h *daemonAddonHost) readLocalKeep() map[string]bool {
	out := make(map[string]bool)
	raw, err := os.ReadFile(filepath.Join(h.localDir(), "keep.json"))
	if err != nil {
		return out
	}
	var keep wire.AddonLocalKeep
	if json.Unmarshal(raw, &keep) == nil {
		for _, digest := range keep.Packages {
			if addonCoordinate(digest) || len(digest) == 64 {
				out[digest] = true
			}
		}
		return out
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		for _, digest := range list {
			out[digest] = true
		}
	}
	return out
}

func (h *daemonAddonHost) writeLocalKeep(keep wire.AddonLocalKeep) {
	dir := h.localDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	if keep.Packages == nil {
		keep.Packages = []string{}
	}
	for i, digest := range keep.Packages {
		keep.Packages[i] = strings.ToLower(digest)
	}
	body, err := json.Marshal(keep)
	if err == nil {
		tmp, err := os.CreateTemp(dir, ".keep-*")
		if err == nil {
			name := tmp.Name()
			_, writeErr := tmp.Write(body)
			closeErr := tmp.Close()
			if writeErr == nil && closeErr == nil {
				_ = os.Rename(name, filepath.Join(dir, "keep.json"))
			} else {
				_ = os.Remove(name)
			}
		}
	}
	h.pruneLocalPackages()
}

func (h *daemonAddonHost) pruneLocalPackages() {
	dir := h.localDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keep := h.readLocalKeep()
	type candidate struct {
		name    string
		modTime time.Time
	}
	var files []candidate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".zip") || entry.Name() == "keep.json" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		digest := strings.TrimSuffix(entry.Name(), ".zip")
		if keep[digest] {
			continue
		}
		files = append(files, candidate{name: entry.Name(), modTime: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].modTime.Equal(files[j].modTime) {
			return files[i].name > files[j].name
		}
		return files[i].modTime.After(files[j].modTime)
	})
	if len(files) <= addonLocalKeepRecent {
		return
	}
	for _, file := range files[addonLocalKeepRecent:] {
		_ = os.Remove(filepath.Join(dir, file.name))
	}
}

func (l *RelayLink) runAddonView(h *daemonAddonHost, gen uint64, req wire.AddonViewGet) {
	dir := h.localDir()
	archive, err := os.ReadFile(filepath.Join(dir, strings.ToLower(req.PkgSha256)+".zip"))
	if err != nil {
		l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "package_missing"})
		return
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "package_missing"})
		return
	}
	var body []byte
	found := false
	for _, entry := range reader.File {
		if entry.Name != req.File || entry.FileInfo().IsDir() {
			continue
		}
		if !entry.Mode().IsRegular() || entry.UncompressedSize64 > addon.MaxViewBytes {
			l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "file_missing"})
			return
		}
		found = true
		handle, err := entry.Open()
		if err != nil {
			l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "file_missing"})
			return
		}
		body, err = io.ReadAll(io.LimitReader(handle, addon.MaxViewBytes+1))
		_ = handle.Close()
		if err != nil || len(body) > addon.MaxViewBytes {
			l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "file_missing"})
			return
		}
		break
	}
	if !found {
		l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "file_missing"})
		return
	}
	if sha256Hex(body) != strings.ToLower(req.Sha256) || addon.CheckView(body) != nil {
		l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Code: "digest_mismatch"})
		return
	}
	l.replyAddonView(gen, wire.AddonView{ReqID: req.ReqID, Ok: true, BodyB64: base64.StdEncoding.EncodeToString(body)})
}
