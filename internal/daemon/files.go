package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

// 远程文件中转执行器：列树 / 上传 / 下载 / 整理。
//
// 安全分层（红线「relay 不得 RCE 全机」）：relay 侧已做 owner 守门 + scope.AllowsWorkspace(Root) + audit；
// daemon 侧本文件**只信 Root（relay 已 scope 校验过的 workspace 绝对路径）**，对 RelPath 一律过沙箱
// （resolveInWorkspace：拒 ..穿越 / 绝对路径 / symlink 逃逸），绝不让 RelPath 把读/写/删拖到 Root 外。

const (
	// maxFileBytes 是需要完整读取到内存的上传、编辑和跨机文件上限：与 relay、网页同读 wire.MaxAttachmentBytes。
	maxFileBytes = wire.MaxAttachmentBytes
	// maxFileTreeEntries 单次列树上限，防超大目录撑爆帧。
	maxFileTreeEntries = 1000
)

// skipDirInTree 列树时默认跳过的高敏目录：避免无意中把 .git/.ssh 暴露进文件抽屉。
// 仅影响**浏览展示**；整理/读写仍各自过沙箱（穿越/逃逸照拒）。
func skipDirInTree(name string) bool {
	switch name {
	case ".git", ".ssh", ".kite-uploads":
		return true
	}
	return false
}

// resolveInWorkspace 把 Root 内的相对路径 RelPath 解析成沙箱内安全绝对路径（最关键的闸）。
//
// 三道防护：
//  1. 显式拒 ..穿越 / 绝对路径注入：Clean(RelPath) 后若是绝对路径或以 ".." 开头一律拒（回明确错误，AC-6）。
//  2. symlink 逃逸：Join(realRoot, rel) 后解析最长已存在前缀的真实路径（EvalSymlinks），校验仍在 realRoot 下
//     （AC-7：workspace 内放指向 /etc 的 symlink，经它访问被拒）。
//  3. Root 自身先 EvalSymlinks 取真实根，避免 Root 本身含 symlink 导致前缀比对失准。
//
// allowMissing=true 时目标可不存在（上传/mkdir/move 目标），按「最长已存在前缀」解析其父真实路径。
func resolveInWorkspace(root, relPath string) (string, error) {
	return resolveInWorkspaceWithPolicy(root, relPath, nil)
}

func resolveInWorkspaceWithPolicy(root, relPath string, policy *wire.WorkspacePolicy) (string, error) {
	realRoot, err := canonicalWorkspaceForCommand(root, policy)
	if err != nil {
		return "", fmt.Errorf("workspace 根不可访问")
	}
	clean := filepath.Clean(relPath)
	if clean == "." || clean == "" {
		return realRoot, nil
	}
	// 防穿越：绝对路径 / 以 .. 起头（Clean 后仍能跳出的）一律显式拒。
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("非法路径：禁止穿越 / 绝对路径")
	}
	target := filepath.Join(realRoot, clean)
	// 防 symlink 逃逸：解析最长已存在前缀的真实路径，校验落在 realRoot 内。
	resolved, err := resolveLongestExisting(target)
	if err != nil {
		return "", fmt.Errorf("路径解析失败")
	}
	if !canonicalPathContained(realRoot, resolved) {
		return "", fmt.Errorf("非法路径：逃逸出 workspace")
	}
	return resolved, nil
}

// resolveLongestExisting 对 p 解析最长已存在前缀的真实路径（EvalSymlinks），拼回剩余不存在的尾段。
// 尾段（尚不存在的目标 / 待建目录）在检查时不是 symlink，故远端请求不能借预置链逃逸；所有调用方
// 必须只使用本函数返回的 resolved 路径做实际 I/O。唯一残余是同机已获 daemon UID 的进程在校验后并发
// 创建/换链；它本就可直接访问 daemon 可访问的文件，不属于远端 scope 隔离边界（跨平台无统一 openat2）。
// 全程到根都解析不了则报错。
func resolveLongestExisting(p string) (string, error) {
	cur := p
	var tail []string
	for {
		_, statErr := os.Lstat(cur)
		if statErr == nil {
			r, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				// The prefix exists but cannot be canonically resolved (for example a broken
				// symlink). Treating it as a missing tail would return the original spelling and
				// let a later I/O follow a different target, so every such error is fail-closed.
				return "", evalErr
			}
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return filepath.Clean(r), nil
		}
		if !os.IsNotExist(statErr) {
			// Permission, I/O and other lookup failures are not evidence that this component
			// is a safe missing tail. The caller must reject instead of weakening containment.
			return "", statErr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", os.ErrNotExist
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// fileTreeTimeoutResp 构造 fileTree 整体硬顶超窗时的诚实错误响应（保留关联字段供 web 归位）。
func fileTreeTimeoutResp(req wire.FileTreeRequest) wire.FileTreeResponse {
	return wire.FileTreeResponse{ReqID: req.ReqID, Root: req.Root, RelPath: req.RelPath,
		Entries: []wire.FileEntry{}, Error: errDirTimeout}
}

// handleFileTreeGuarded 是读循环外的安全入口：整体硬顶兜底（含 resolveInWorkspace
// 的 EvalSymlinks 逐段 lstat——那也是可挂死的 FS IO），超窗回诚实错误响应，协议无黑洞。
var handleFileTreeGuarded = guardedHandler(fsRequestHardCap, handleFileTree, fileTreeTimeoutResp)

// handleFileTree 列 Root/RelPath 下的目录与文件（含 size/mtime/isDir）。
func handleFileTree(req wire.FileTreeRequest) wire.FileTreeResponse {
	return handleFileTreeFS(req, guardedFS{inner: osFS{}, opTimeout: browseOpTimeout})
}

// handleFileTreeFS 是 handleFileTree 的可注入实现（单测注入可控挂死 fs）。
// 注：ReadDir 走逐操作 deadline；条目级 e.Info()（lstat 元数据）不逐一裹超时——目录已可读时它极少挂，
// 真挂由 handleFileTreeGuarded 的整体硬顶兜底。
func handleFileTreeFS(req wire.FileTreeRequest, fs fsOps) wire.FileTreeResponse {
	resp, _ := readFileTree(req, fs)
	if resp.Error == "" && req.Known != "" && req.Known == resp.Version {
		resp.Unchanged = true
		resp.Entries = []wire.FileEntry{}
	}
	return resp
}

func readFileTree(req wire.FileTreeRequest, fs fsOps) (wire.FileTreeResponse, string) {
	resp := wire.FileTreeResponse{ReqID: req.ReqID, Root: req.Root, RelPath: req.RelPath, Entries: []wire.FileEntry{}}
	abs, err := resolveInWorkspaceWithPolicy(req.Root, req.RelPath, req.WorkspacePolicy)
	if err != nil {
		resp.Error = err.Error()
		return resp, ""
	}
	entries, err := fs.ReadDir(abs)
	if err != nil {
		resp.Error = fsReadErrMsg(err)
		return resp, ""
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() && skipDirInTree(name) {
			continue
		}
		fi, ierr := e.Info()
		var size, mtime int64
		if ierr == nil {
			size = fi.Size()
			mtime = fi.ModTime().Unix()
		}
		resp.Entries = append(resp.Entries, wire.FileEntry{Name: name, Size: size, MTime: mtime, IsDir: e.IsDir()})
		if len(resp.Entries) >= maxFileTreeEntries {
			break
		}
	}
	// 目录在前、同类内自然序（裸 `<` 字节序把 13 排 1 后），文件抽屉浏览体验稳定。
	sort.Slice(resp.Entries, func(i, j int) bool {
		if resp.Entries[i].IsDir != resp.Entries[j].IsDir {
			return resp.Entries[i].IsDir
		}
		return naturalLess(resp.Entries[i].Name, resp.Entries[j].Name)
	})
	resp.Version = fileTreeVersion(resp.Entries)
	return resp, abs
}

// handleFilePut 落盘上传：从 OSS 预签名 GET拉字节 → 沙箱校验 → 原子写 workspace/RelPath。
func (l *RelayLink) handleFilePut(cmd wire.FilePutCommit) wire.FilePutResult {
	res := wire.FilePutResult{ReqID: cmd.ReqID, RelPath: cmd.RelPath, Status: wire.FileStatusError}
	abs, err := resolveInWorkspaceWithPolicy(cmd.Root, cmd.RelPath, cmd.WorkspacePolicy)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	// 覆盖确认（S6）：目标已存在且未 overwrite → 回 exists，不动原文件。
	if fi, statErr := os.Stat(abs); statErr == nil {
		if fi.IsDir() {
			res.Error = "目标是目录"
			return res
		}
		if !cmd.Overwrite {
			res.Status = wire.FileStatusExists
			return res
		}
	}
	var data []byte
	if cmd.Mode == wire.FileModeRelay {
		if !strings.HasPrefix(cmd.RelPath, ".kite-uploads/") || len(cmd.Digest) != 64 || len(cmd.ContentB64) > base64.StdEncoding.EncodedLen(wire.SmallAttachmentMaxBytes) {
			res.Error = "file_transfer_unavailable"
			return res
		}
		data, err = base64.StdEncoding.DecodeString(cmd.ContentB64)
		if len(data) > wire.SmallAttachmentMaxBytes {
			res.Error = "file_transfer_too_large"
			return res
		}
	} else {
		data, err = l.fetchFileBytes(cmd.Mode, cmd.GetURL, cmd.Ref)
	}
	if err != nil {
		res.Error = "拉取字节失败：" + err.Error()
		return res
	}
	if int64(len(data)) > maxFileBytes {
		res.Error = "文件超过上限"
		return res
	}
	// 到达即校 sha256 digest（复用自更新 release.SHA256Hex 口径）：不符拒落盘。
	// 空 digest = 旧 web / 降级 → 跳过校验（向后兼容，非「校验通过」）。
	if cmd.Digest != "" {
		got, derr := release.SHA256Hex(bytes.NewReader(data))
		if derr != nil || !strings.EqualFold(got, cmd.Digest) {
			res.Error = "完整性校验失败（sha256 不符），拒绝落盘"
			l.log.Warn("文件投喂完整性校验失败，拒落盘", zap.String("relPath", cmd.RelPath),
				zap.String("want", cmd.Digest), zap.String("got", got))
			return res
		}
	}
	if filepath.Base(filepath.Dir(abs)) == ".kite-uploads" {
		if err := prepareUploadDirectory(filepath.Dir(abs)); err != nil {
			res.Error = "附件目录不可用"
			return res
		}
	}
	if err := atomicWrite(abs, data); err != nil {
		res.Error = "写盘失败：" + err.Error()
		return res
	}
	res.Status = wire.FileStatusOK
	l.log.Info("文件投喂落盘", zap.String("path", abs), zap.Int("bytes", len(data)))
	return res
}

// handleFileGet 取走下载：沙箱校验 → 读文件 → PUT 到 OSS 预签名→ 回 ref/size 供 web 拉。
func (l *RelayLink) handleFileGet(req wire.FileGetRequest) wire.FileGetResponse {
	resp := wire.FileGetResponse{ReqID: req.ReqID, Status: wire.FileStatusError}
	abs, err := resolveInWorkspaceWithPolicy(req.Root, req.RelPath, req.WorkspacePolicy)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	if req.Mode != wire.FileModePresigned {
		resp.Error = "file_transfer_unavailable"
		return resp
	}
	staged, err := l.stageLocalFile(abs, maxPresignedFileBytes, false, presignedUpload{
		putURL: req.PutURL, ref: req.Ref, contentType: presignedPutContentType(""), disposition: contentDisposition("attachment", filepath.Base(abs)),
		cacheScope: req.CacheScope, cacheTTLSeconds: req.CacheTTLSeconds, force: req.ForceUpload})
	if err != nil {
		resp.Error = presignedUploadError("上传 OSS 失败：", err)
		return resp
	}
	resp.Status, resp.Mode = wire.FileStatusOK, wire.FileModePresigned
	resp.Ref, resp.Digest, resp.Name, resp.Size = staged.ref, staged.digest, staged.name, staged.size
	resp.CacheHit = staged.ref != req.Ref
	return resp
}

// filePreviewKind 按文件名后缀判富预览类型。表同样在 internal/wire（见 guessLang 上面那段）。
func filePreviewKind(name string) (kind, mime string) { return wire.PreviewKindOf(name) }

// handleFileRead stages all preview content through OSS, including small text.
func (l *RelayLink) handleFileRead(req wire.FileReadRequest) wire.FileReadResponse {
	resp := wire.FileReadResponse{ReqID: req.ReqID, Status: wire.FileStatusError}
	if req.SessionID != "" {
		f, mime, err := l.openConversationImage(req)
		if err != nil {
			resp.Error = l.fileReadError(err)
			return resp
		}
		defer f.Close()
		resp.Name, resp.Kind, resp.MimeType = filepath.Base(req.RelPath), wire.FilePreviewKindImage, mime
		limit := int64(wire.MaxMediaPreviewBytes)
		if req.MaxBytes > 0 && req.MaxBytes < limit {
			limit = req.MaxBytes
		}
		if req.Mode != wire.FileModePresigned {
			resp.Error = "file_transfer_unavailable"
			return resp
		}
		staged, err := l.stageOpenFile(f, resp.Name, limit, false, presignedUpload{
			putURL: req.PutURL, ref: req.Ref, contentType: presignedPutContentType(req.PutContentType), disposition: contentDisposition("inline", resp.Name),
			cacheScope: req.CacheScope, cacheTTLSeconds: req.CacheTTLSeconds, force: req.ForceUpload})
		if err != nil {
			resp.Error = l.fileReadError(err)
			return resp
		}
		resp.Status, resp.Mode = wire.FileStatusOK, wire.FileModePresigned
		resp.Ref, resp.Digest, resp.Size = staged.ref, staged.digest, staged.size
		resp.CacheHit = staged.ref != "" && staged.ref != req.Ref
		return resp
	}
	abs, err := resolveInWorkspaceWithPolicy(req.Root, req.RelPath, req.WorkspacePolicy)
	if err != nil {
		resp.Error = l.fileReadError(err)
		return resp
	}
	if req.Mode != wire.FileModePresigned {
		resp.Error = "file_transfer_unavailable"
		return resp
	}
	resp.Name = filepath.Base(abs)
	resp.Kind, resp.MimeType = filePreviewKind(resp.Name)
	if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() {
		resp.Size = info.Size()
	}
	limit := int64(maxFileBytes)
	if wire.IsMediaPreviewKind(resp.Kind) {
		limit = wire.MaxMediaPreviewBytes
	}
	rawMode := req.RawMaxBytes > 0 && resp.Kind == ""
	if rawMode {
		if req.RawMaxBytes > limit {
			req.RawMaxBytes = limit
		}
		limit = req.RawMaxBytes
	}
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}
	textMode := resp.Kind == "" && !rawMode
	staged, err := l.stageLocalFile(abs, limit, textMode, presignedUpload{
		putURL: req.PutURL, ref: req.Ref, contentType: presignedPutContentType(req.PutContentType), disposition: contentDisposition("inline", resp.Name),
		cacheScope: req.CacheScope, cacheTTLSeconds: req.CacheTTLSeconds, force: req.ForceUpload})
	if err != nil {
		resp.Error = l.fileReadError(err)
		return resp
	}
	resp.Status, resp.Mode = wire.FileStatusOK, wire.FileModePresigned
	resp.Ref, resp.Digest, resp.Size, resp.Binary = staged.ref, staged.digest, staged.size, staged.binary
	resp.CacheHit = staged.ref != "" && staged.ref != req.Ref
	if resp.Kind == "" {
		resp.Lang = guessLang(resp.Name)
	}
	return resp
}

// maxPresignedFileBytes 是流式下载的单件上限（5GB）；无 OSS 则传输不可用。
const maxPresignedFileBytes = 5 << 30

// newXferHTTPClient 造大件旁路专用的 HTTP client。
//
// 为什么不能用 l.http：那个 client 是 &http.Client{Timeout: 30s}，而 Timeout 罩的是**整个请求，
// 含 body 传输**——推一个 400MB 的包上去必然在半路被自己掐断，而且掐出来的错长得像网络故障，
// 排查时看不出是自家的闸。大件这条路要的是「握手/响应头别挂死」，不是「整体几秒内必须完事」，
// 所以闸下沉到 transport 层：连不上、TLS 谈不拢、PUT 完了对端迟迟不给响应头，各自有界；
// 真正在传的那段有多久传多久，由调用方的 context 与业务上限（maxPresignedFileBytes）负责。
var defaultXferHTTP = newXferHTTPClient()

func newXferHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 0, // 有意为之：整体超时会掐断正在传的大 body，见上
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute, // 字节推完后对端仍不给响应头 → 判它挂了
			ExpectContinueTimeout: 5 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// xferClient 取大件旁路 client；未初始化（老构造路径 / 测试里直接造的 RelayLink）时回落 l.http，
// 保证任何调用点都拿得到一个能用的 client，不 panic。
func (l *RelayLink) xferClient() *http.Client {
	if l.xferHTTP != nil {
		return l.xferHTTP
	}
	if l.http != nil {
		client := *l.http
		client.Timeout = 0
		return &client
	}
	return defaultXferHTTP
}

// contentDisposition 拼一个带原文件名的 Content-Disposition。
//
// 文件名同时给两份：ASCII 兜底的 filename= 与 RFC 5987 的 filename*=UTF-8”…，这样中文名在新浏览器上
// 是原名、在老浏览器上退成安全的 ASCII，不会因为一个中文字变成整头失效。
func contentDisposition(kind, name string) string {
	if name == "" {
		return kind
	}
	ascii := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || strings.ContainsRune(`"\/`, r) {
			return '_'
		}
		return r
	}, name)
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, kind, ascii, url.PathEscape(name))
}

// presignedPutContentType 取上传预签名位签名时所用的 Content-Type。
//
// Content-Type 必须与 relay 签名时所用的值完全一致，否则对象存储返回 SignatureDoesNotMatch(403)。
// 若旧 relay 省略该字段，使用 application/octet-stream。
func presignedPutContentType(fromRelay string) string {
	if fromRelay != "" {
		return fromRelay
	}
	return "application/octet-stream"
}

// handleFileWrite 编辑保存：把新内容原子写回 workspace 内某文件。
// 复用 handleFilePut 同款沙箱（resolveInWorkspace）+ 原子写（atomicWrite）。超 50MB 拒；拒写目录。
func (l *RelayLink) handleFileWrite(req wire.FileWriteRequest) wire.FileWriteResponse {
	if req.ContentB64 != "" {
		return wire.FileWriteResponse{ReqID: req.ReqID, RelPath: req.RelPath, Status: wire.FileStatusError, Error: "file_transfer_unavailable"}
	}
	result := l.handleFilePut(wire.FilePutCommit{ReqID: req.ReqID, Root: req.Root, RelPath: req.RelPath, Mode: req.Mode, Ref: req.Ref, GetURL: req.GetURL, Digest: req.Digest, Overwrite: true, WorkspacePolicy: req.WorkspacePolicy})
	return wire.FileWriteResponse{ReqID: result.ReqID, RelPath: result.RelPath, Status: result.Status, Error: result.Error}
}

// looksBinary 粗判内容是否二进制：首 8KB 含 NUL 字节即视为二进制（与常见编辑器同款启发，避免把乱码当文本）。
func looksBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// guessLang 按文件名后缀猜 highlight.js 语言标识。
// 表在 internal/wire：relay 给会话临时文件判类型时用的是同一份，
// 两处各留一份迟早会长出「机器文件里能预览、临时文件里说不支持」这种不一致。
func guessLang(name string) string { return wire.GuessLang(name) }

// handleFileOp 整理：mkdir / delete / rename / move，均过沙箱。
func (l *RelayLink) handleFileOp(req wire.FileOpRequest) wire.FileOpResult {
	res := wire.FileOpResult{ReqID: req.ReqID, Op: req.Op, Status: "error"}
	src, err := resolveInWorkspaceWithPolicy(req.Root, req.RelPath, req.WorkspacePolicy)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	switch req.Op {
	case "mkdir":
		if err := os.MkdirAll(src, 0o755); err != nil {
			res.Error = "新建目录失败：" + err.Error()
			return res
		}
	case "delete":
		if err := os.RemoveAll(src); err != nil {
			res.Error = "删除失败：" + err.Error()
			return res
		}
	case "rename", "move":
		dst, derr := resolveInWorkspaceWithPolicy(req.Root, req.DestPath, req.WorkspacePolicy)
		if derr != nil {
			res.Error = "目标路径非法：" + derr.Error()
			return res
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			res.Error = "建目标父目录失败：" + err.Error()
			return res
		}
		if err := os.Rename(src, dst); err != nil {
			res.Error = "移动/重命名失败：" + err.Error()
			return res
		}
	default:
		res.Error = "未知操作：" + req.Op
		return res
	}
	res.Status = "ok"
	l.log.Info("文件整理", zap.String("op", req.Op), zap.String("path", src))
	return res
}

// fetchFileBytes 只接受 OSS 预签名 GET，不允许 relay 字节回退。
func (l *RelayLink) fetchFileBytes(mode, getURL, ref string) ([]byte, error) {
	if mode != wire.FileModePresigned || getURL == "" {
		return nil, fmt.Errorf("file_transfer_unavailable")
	}
	return l.httpGetURL(getURL)
}

// httpGetURL 直连预签名 GET URL 拉字节（URL 自带签名鉴权，不加 Bearer）。
func (l *RelayLink) httpGetURL(url string) ([]byte, error) {
	return l.httpGetURLContext(context.Background(), url)
}

func (l *RelayLink) httpGetURLContext(ctx context.Context, url string) ([]byte, error) {
	if url == "" {
		return nil, fmt.Errorf("空预签名 URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, safeFileDownloadError(err)
	}
	resp, err := l.doFileTransfer(req)
	if err != nil {
		return nil, safeFileDownloadError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OSS GET %d", resp.StatusCode)
	}
	data, err := readTransferBytes(resp.Body, maxFileBytes)
	if err != nil {
		return nil, safeFileDownloadError(err)
	}
	return data, nil
}

// httpPutURL 直连预签名 PUT URL 上传字节（URL 自带签名鉴权）。
func (l *RelayLink) httpPutURL(url, contentType string, data []byte) error {
	return l.httpPutURLContext(context.Background(), url, contentType, data)
}
func (l *RelayLink) httpPutURLContext(ctx context.Context, url, contentType string, data []byte) error {
	// 密钥交付 ⑤：通用上行（图片、行动结果）只检测、告警。跨机文件与文件预览这类需要改写内容
	// 或带摘要的出口在调用方就地处理（E3，见 secret_upload.go），不在这里统一改写——
	// 调用方已经按原文算好 sha/大小，这里改写字节会让摘要对不上。
	secretEgressDetect("", data, secretExitUpload)
	return l.httpPutStreamContext(ctx, url, contentType, "", bytes.NewReader(data), int64(len(data)))
}

// httpPutStream 与 httpPutURL 同路，但字节从 io.Reader 按块流出，不要求先整份进内存
// （媒体在线播放走这条：一部几百 MB 的片子不该在用户自己的机器上先复制一份到堆里）。
// size 用作 Content-Length——预签名 PUT 需要确定长度，不能靠 chunked。
func (l *RelayLink) httpPutStream(url, contentType, contentDisposition string, body io.Reader, size int64) error {
	return l.httpPutStreamContext(context.Background(), url, contentType, contentDisposition, body, size)
}
func (l *RelayLink) httpPutStreamContext(ctx context.Context, url, contentType, contentDisposition string, body io.Reader, size int64) error {
	if url == "" {
		return &presignedPutError{code: "presigned_put_coordinate_unavailable", message: "预签名上传坐标不可用"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		return safePresignedPutError(err)
	}
	req.ContentLength = size
	if contentDisposition != "" {
		// OSS V1 签名只把 Content-MD5 / Content-Type / Date / x-oss-* 计进签名串，Content-Disposition
		// 不在其中——所以这里可以自由附加，OSS 会把它连同对象一起存下、GET 时原样吐回。
		// 下载路径靠它让浏览器直接另存成原文件名（否则存出来是中转位的随机 nonce）。
		req.Header.Set("Content-Disposition", contentDisposition)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := l.doFileTransfer(req)
	if err != nil {
		return safePresignedPutError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return safePresignedPutError(fmt.Errorf("OSS PUT %d %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}
	return nil
}

// atomicWrite 原子写：同目录临时文件 + rename，避免半截文件被 agent 读到。
func atomicWrite(dst string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".kite-xfer-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	closeErr := tmp.Close()
	if werr != nil {
		os.Remove(tmpName)
		return werr
	}
	if closeErr != nil {
		os.Remove(tmpName)
		return closeErr
	}
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// fileReadError keeps arbitrary filesystem and transport errors out of responses.
func (l *RelayLink) fileReadError(err error) string {
	if l.log != nil {
		l.log.Warn("file.read failed", zap.Error(err))
	}
	if errors.Is(err, os.ErrNotExist) {
		return wire.FileReadErrorNotFound
	}
	switch err.Error() {
	case "file_transfer_too_large", "file_transfer_unavailable", "file_changed_during_transfer":
		return err.Error()
	}
	return wire.FileReadErrorFailed
}
