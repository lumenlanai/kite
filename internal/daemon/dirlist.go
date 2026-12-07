package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// maxDirEntries 单次目录列表上限（防超大目录把帧撑爆 / 拖慢；超出截断并标注）。
const maxDirEntries = 500

// browseOpTimeout 是普通浏览（listDir / fileTree）单次 FS 操作上界：
// 比 git 扫描的 500ms 宽——浏览是单目录单次 ReadDir，容忍慢盘唤醒；超过即按「目录不可访问」诚实报错。
const browseOpTimeout = 3 * time.Second

// fsRequestHardCap 是单个 FS 请求（listDir / fileTree）的整体硬顶：
// 逐操作 deadline 之外的兜底——无论 handler 内部卡在哪（含 EvalSymlinks 等未逐一裹超时的路径），
// 响应必定在本上界内发出，协议无黑洞。
const fsRequestHardCap = 5 * time.Second

// errDirTimeout 是浏览超时的错因原文。**它只作为兜底**：界面优先按 ErrorCode 查自己语言的文案
// ——这句中文此前会原样出现在英文界面上，web 那边还拿它的子串判断超时。
const errDirTimeout = "读取目录超时：目标目录可能在等待系统授权（macOS 隐私与安全性）或磁盘无响应"

// 目录响应的稳定错因码。码给程序看、文案给人看，改文案不会让判断失效。
const (
	dirErrTimeout       = "dir_timeout"
	dirErrBadPath       = "bad_path"
	dirErrNotAuthorized = "not_authorized"
	dirErrReadFailed    = "read_failed"
)

// fsReadErrCode 给出与 fsReadErrMsg 配对的稳定码。
func fsReadErrCode(err error) string {
	if errors.Is(err, errFSOpTimeout) {
		return dirErrTimeout
	}
	return dirErrReadFailed
}

// fsReadErrMsg 把目录读错误映射成用户可读文案（listDir 与 fileTree 共用，措辞保持一致）。
func fsReadErrMsg(err error) string {
	if errors.Is(err, errFSOpTimeout) {
		return errDirTimeout
	}
	return "无法读取目录：" + err.Error()
}

// resolveDirPath 把请求路径解析为绝对路径（~ 展开 + Abs + Clean）。纯字符串 / env 操作、零 FS IO——
// 超时错误响应也能安全调用（不会在挂死 FS 上再挂一次）。
func resolveDirPath(reqPath string) (string, bool) {
	path := strings.TrimSpace(reqPath)
	home, _ := os.UserHomeDir()
	switch {
	case path == "", path == "~":
		path = home
	case strings.HasPrefix(path, "~/"):
		if home != "" {
			path = filepath.Join(home, path[2:])
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

// dirTimeoutResp 构造 listDir 整体硬顶超窗时的诚实错误响应。保留 ReqID 供 web 关联；**必须带
// Path**（零 FS IO 解析）——relay 按 ev.Path 做响应侧路径级 scope 过滤（filePathVisibleTo），空
// Path 会被 AllowsWorkspace 拒掉、收窄 grantee 永远收不到这条诚实错误。Parent 同带（web 给「上级」
// 逃生口）。Volumes 不带（Windows 盘符枚举本身是 FS IO，可能挂死）。
func dirTimeoutResp(req wire.DirListRequest) wire.DirListResponse {
	resp := wire.DirListResponse{
		ReqID: req.ReqID, Entries: []wire.DirEntry{},
		Error: errDirTimeout, ErrorCode: dirErrTimeout,
	}
	if abs, ok := resolveDirPath(req.Path); ok {
		resp.Path = abs
		if parent := filepath.Dir(abs); parent != abs {
			resp.Parent = parent
		}
	}
	return resp
}

// listDirGuarded 是读循环外的安全入口：整体硬顶兜底，超窗回诚实错误响应。
var listDirGuarded = guardedHandler(fsRequestHardCap, listDir, dirTimeoutResp)

// listDir 列出某目录的**子目录**（工作区目录浏览器）。
//
// 安全/语义边界（daemon 侧）：
//   - Path 空 → 家目录起点（os.UserHomeDir）；以 ~ 开头 → 展开家目录（与 config 一致）。
//   - 必须解析成绝对路径（filepath.Abs + Clean）才列；只回目录项（文件不进列表，这是文件夹选择器）。
//   - 跨租 / scope 越权由 relay 守门（ownsMachine + AllowsWorkspace），daemon 只做本机 FS 读。
//   - 读失败（不存在 / 无权限）回 Error，不泄露细节给非 owner（relay 已挡非 owner）。
//   - ReadDir 有单次操作截止时间。等待授权或挂载卡住超时后，按不可访问报错。
func listDir(req wire.DirListRequest) wire.DirListResponse {
	return listDirFS(req, guardedFS{inner: osFS{}, opTimeout: browseOpTimeout})
}

// listDirFS 是 listDir 的可注入实现（单测注入可控挂死 fs）。
func listDirFS(req wire.DirListRequest, fs fsOps) wire.DirListResponse {
	resp := wire.DirListResponse{ReqID: req.ReqID, Entries: []wire.DirEntry{}}
	// 盘符切换条数据：Windows 多盘符无公共父目录，每次响应都带全部盘符供 web 横向切换；Unix 恒 nil。
	resp.Volumes = volumesFn()

	abs, ok := resolveDirPath(req.Path)
	if !ok {
		resp.Error, resp.ErrorCode = "路径无效", dirErrBadPath
		return resp
	}
	if req.WorkspacePolicy != nil {
		var err error
		abs, err = canonicalWorkspaceWithinPolicy(abs, req.WorkspacePolicy)
		if err != nil {
			resp.Error, resp.ErrorCode = "路径未获 relay 工作区授权", dirErrNotAuthorized
			return resp
		}
	}
	resp.Path = abs
	if parent := filepath.Dir(abs); parent != abs {
		resp.Parent = parent
	}

	entries, err := fs.ReadDir(abs)
	if err != nil {
		resp.Error, resp.ErrorCode = fsReadErrMsg(err), fsReadErrCode(err)
		return resp
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue // 文件夹选择器：只列目录
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue // 跳过隐藏目录（.git/.cache 等），降噪
		}
		resp.Entries = append(resp.Entries, wire.DirEntry{Name: name, IsDir: true})
		if len(resp.Entries) >= maxDirEntries {
			break
		}
	}
	sort.Slice(resp.Entries, func(i, j int) bool { return resp.Entries[i].Name < resp.Entries[j].Name })
	return resp
}
