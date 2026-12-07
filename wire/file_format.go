package wire

import "strings"

// 文件格式（ConvEmbed.Format / ConvAttachment.Format）。与网页 apps/kite-web/src/util/fileFormat.ts 是同一张表，
// TestFileFormatTableMatchesWeb 逐行比对，改一处要改两处。
const (
	FileFormatWord     = "word"
	FileFormatSheet    = "sheet"
	FileFormatSlides   = "slides"
	FileFormatPDF      = "pdf"
	FileFormatMarkdown = "markdown"
	FileFormatText     = "text"
	FileFormatArchive  = "archive"
	FileFormatCode     = "code"
	FileFormatImage    = "image"
	FileFormatVideo    = "video"
	FileFormatAudio    = "audio"
	FileFormatWeb      = "web"
	FileFormatFile     = "file"
)

// fileFormatTable：格式 → 扩展名（小写，不带点）。顺序即网页表的顺序。
var fileFormatTable = []struct {
	Format string
	Exts   []string
}{
	{FileFormatWord, []string{"doc", "docx", "odt", "rtf", "pages"}},
	{FileFormatSheet, []string{"xls", "xlsx", "xlsm", "ods", "csv", "tsv", "numbers"}},
	{FileFormatSlides, []string{"ppt", "pptx", "odp", "key"}},
	{FileFormatPDF, []string{"pdf"}},
	{FileFormatMarkdown, []string{"md", "markdown"}},
	{FileFormatText, []string{"txt", "log", "rst"}},
	{FileFormatArchive, []string{"zip", "tar", "gz", "tgz", "bz2", "xz", "7z", "rar"}},
	{FileFormatCode, []string{"sh", "bash", "zsh", "ts", "tsx", "js", "jsx", "mjs", "cjs", "vue", "go", "py", "rb", "rs", "java", "kt", "swift", "c", "h", "cc", "cpp", "hpp", "cs", "php", "json", "yaml", "yml", "toml", "ini", "xml", "css", "scss", "sql"}},
	{FileFormatImage, []string{"png", "jpg", "jpeg", "gif", "webp", "svg", "bmp", "heic", "tiff", "ico"}},
	{FileFormatVideo, []string{"mp4", "m4v", "mov", "webm", "ogv", "mkv", "avi", "wmv", "flv", "mpg", "mpeg", "3gp"}},
	{FileFormatAudio, []string{"mp3", "m4a", "aac", "wav", "flac", "ogg", "oga", "opus"}},
	{FileFormatWeb, []string{"html", "htm"}},
}

var fileFormatByExt = func() map[string]string {
	m := map[string]string{}
	for _, row := range fileFormatTable {
		for _, ext := range row.Exts {
			m[ext] = row.Format
		}
	}
	return m
}()

// FileFormatOf 按文件名的扩展名给出格式；认不出、没有扩展名都是 file。
func FileFormatOf(name string) string {
	if f := FileFormatOfExt(name); f != "" {
		return f
	}
	return FileFormatFile
}

// FileFormatOfExt 同 FileFormatOf，但认不出时回空（调用方还有别的线索可用）。
func FileFormatOfExt(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 || dot == len(name)-1 {
		return ""
	}
	return fileFormatByExt[strings.ToLower(name[dot+1:])]
}
