package wire

import (
	"path/filepath"
	"strings"
)

// ── 文件预览类型与语言：一份表，两处用─────────────────────
//
// 🔴 这张表此前只长在 daemon 里（`apps/kite-daemon/files.go` 的 filePreviewKind / guessLang），
// 因为只有 daemon 那条路会读文件。而**会话临时文件是另一条路**：字节在对象存储上、
// relay 只铸一个短时效地址，没有任何一处判得出「这是个什么文件」——
// 于是网页那侧只好自己认一个 image，其余一律「这种文件暂时不能在这里打开」，
// 明明是一份纯文本的 .py 也打不开（用户 2026-08-24 实机反馈）。
//
// 表挪到这里之后 daemon 与 relay 共用同一份：**新增一种类型只改这一处**，
// 不会出现「机器文件里能预览、临时文件里说不支持」这种两处不一致。
// 媒体那一段本来就已经在 media_preview.go 共用了，此处沿用它，不另起一张表。

// PreviewKindOf 按文件名后缀判富预览类型（未知回空 → 调用方走纯文本 / 代码 / 二进制路径）。
// svg 归图片：网页当 <img> 加载渲染、不作为脚本执行。
// Office 类型由调用方按 FileReadRequest.OfficeKinds / office=1 决定是否启用。
func PreviewKindOf(name string) (kind, mime string) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return FilePreviewKindImage, "image/png"
	case ".jpg", ".jpeg":
		return FilePreviewKindImage, "image/jpeg"
	case ".gif":
		return FilePreviewKindImage, "image/gif"
	case ".webp":
		return FilePreviewKindImage, "image/webp"
	case ".svg":
		return FilePreviewKindImage, "image/svg+xml"
	case ".bmp":
		return FilePreviewKindImage, "image/bmp"
	case ".ico":
		return FilePreviewKindImage, "image/x-icon"
	case ".pdf":
		return FilePreviewKindPDF, "application/pdf"
	case ".html", ".htm":
		return FilePreviewKindHTML, "text/html"
	case ".docx":
		return FilePreviewKindDocx, "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xlsx":
		return FilePreviewKindXlsx, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".pptx":
		return FilePreviewKindPptx, "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	default:
		// 媒体判定与 MIME 走同一份共享表：relay 要按它铸预签名 PUT 的 Content-Type，
		// 两边差一个字就是 403，所以那张表只能有一份。
		return MediaPreviewMIME(name)
	}
}

// IsOfficePreviewKind identifies the formats gated by OfficeKinds for old clients.
func IsOfficePreviewKind(kind string) bool {
	return kind == FilePreviewKindDocx || kind == FilePreviewKindXlsx || kind == FilePreviewKindPptx
}

// GuessLang 按文件名后缀猜 highlight.js 语言标识（未知回空 → 网页回落纯文本）。
//
// 🔴 这张表是从 daemon 原样搬来的，**一个映射都没动**：搬家顺手「改进」映射
// 就是在悄悄改机器文件预览的现有行为，而那件事没人要求过、也不会有任何一门发现。
func GuessLang(name string) string {
	lower := strings.ToLower(name)
	if lower == "dockerfile" || strings.HasSuffix(lower, ".dockerfile") {
		return "dockerfile"
	}
	if lower == "makefile" {
		return "makefile"
	}
	ext := filepath.Ext(lower)
	switch ext {
	case ".md", ".markdown":
		return "markdown"
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".vue":
		return "xml" // vue SFC 近似按 html/xml 高亮
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp":
		return "cpp"
	case ".rb":
		return "ruby"
	case ".php":
		return "php"
	case ".sh", ".bash", ".zsh":
		return "bash"
	case ".json":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".xml", ".html", ".htm", ".svg":
		return "xml"
	case ".css":
		return "css"
	case ".scss", ".sass":
		return "scss"
	case ".sql":
		return "sql"
	case ".ini", ".conf", ".cfg":
		return "ini"
	default:
		return ""
	}
}

// CapFileReadExtract opts into machine-side Office text extraction.
const CapFileReadExtract = "file_read_extract"
