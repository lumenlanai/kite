package convproj

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// 条目里各类文本的上限（字节）。超出的部分截掉，不把整份工具输出搬进帧里。
const (
	maxItemText   = 200_000 // 用户 / 正文 / 思考
	maxCommand    = 4_000
	maxPreview    = 2_000 // 工具输出预览
	maxPromptText = 4_000
)

// MaxWaitDetail 是确认卡上完整内容的上限（字节）；超过的那一次电脑端不接，开卡时不会触发截断。
const MaxWaitDetail = 32 << 10

// cutText 按 UTF-8 边界截到 max 字节，截掉了就在末尾补「…」。
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// fitItemJSON cuts the item's long texts with cutText until its JSON fits in
// limit bytes, and returns the item with its encoding. References to stored
// bodies are kept. An item that cannot shrink further is returned as it is.
func fitItemJSON(item wire.ConvItem, limit int) (wire.ConvItem, []byte) {
	raw, err := json.Marshal(item)
	for try := 0; err == nil && len(raw) > limit && try < 8; try++ {
		ratio := float64(limit) / float64(len(raw)) * 0.9
		shrink := func(s string) string {
			if len(s) < 64 {
				return s
			}
			return cutText(s, int(float64(len(s))*ratio))
		}
		item.Text, item.Prompt, item.Detail, item.MentionText = shrink(item.Text), shrink(item.Prompt), shrink(item.Detail), shrink(item.MentionText)
		if item.Shell != nil {
			shell := *item.Shell
			shell.Stdout, shell.Stderr = shrink(shell.Stdout), shrink(shell.Stderr)
			item.Shell = &shell
		}
		raw, err = json.Marshal(item)
	}
	return item, raw
}

// parseMS 把 RFC3339 时间戳转成毫秒；空串或解析失败返回 0（缺失就是缺失，不拿现在时间补）。
func parseMS(ts string) int64 {
	if ts == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

var (
	imagePlaceholder = regexp.MustCompile(`\[Image #\d+\]`)
	// 上传附件的 token、暂存文件名、临时文件名和图片扩展名规则。
	uploadTokenPath  = regexp.MustCompile(`^(?:\.kite-uploads/[^/]+|/(?:\S*/)?\.kite-uploads/[^/]+)$`)
	uploadWholeLine  = regexp.MustCompile(`^(?:@|附件[:：]\s*)?(/(?:.*/)?\.kite-uploads/[^/]+)$`)
	uploadStagedName = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-(.+)$`)
	uploadTempName   = regexp.MustCompile(`^(.+)-[0-9]+(\.[^.]+)$`)
	uploadImageExt   = regexp.MustCompile(`(?i)\.(?:png|jpe?g|gif|webp)$`)
	// 云鸢拼在正文末尾的「附件：」路径行（每个文件一行绝对路径）。
	attachmentLine = regexp.MustCompile(`(?m)^\s*附件[:：].*$`)
	spaceRun       = regexp.MustCompile(`\s+`)
	// Claude Code 2.1.308 在「图片 + 多行粘贴」的记录里，把粘贴的正文包进
	// <pasted_content id="n">…</pasted_content id="n">（真机实录），标签不是用户写的字。
	pastedWrapper = regexp.MustCompile(`</?pasted_content[^>]*>`)
)

// extractUploads 从用户消息里提取 .kite-uploads/ 下的暂存文件作为附件。
// 逐行：先试整行规则（`@<绝对路径>` 或 `附件：<绝对路径>` 独占一行，末段是 <uuid>-<原名> 暂存命名，允许带空格），
// 不合再按空白切 token（去掉一个前导 @ 后整段是 .kite-uploads/ 下的一段）。图片照旧出 image，其余出 file。
// 代码围栏里的行不处理；整行被抽空的行连同换行一起删掉，其余文字与换行不动。
func extractUploads(text, cwd string) (string, []wire.ConvAttachment) {
	if !strings.Contains(text, ".kite-uploads/") {
		return text, nil
	}
	var atts []wire.ConvAttachment
	seen := make(map[string]bool)
	add := func(abs string) {
		if seen[abs] {
			return
		}
		seen[abs] = true
		name := uploadDisplayName(baseName(abs))
		kind := "file"
		if uploadImageExt.MatchString(abs) {
			kind = "image"
		}
		atts = append(atts, wire.ConvAttachment{Kind: kind, Path: abs, Name: name, Format: wire.FileFormatOf(name)})
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	fenceLen := 0
	var fenceChar byte
	for _, line := range lines {
		if ch, n, rest := fenceOpener(line); n > 0 {
			switch {
			case fenceLen == 0:
				fenceChar, fenceLen = ch, n
			case ch == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "":
				fenceLen = 0
			}
			kept = append(kept, line)
			continue
		}
		if fenceLen > 0 || !strings.Contains(line, ".kite-uploads/") {
			kept = append(kept, line)
			continue
		}
		if m := uploadWholeLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil && uploadStagedName.MatchString(baseName(m[1])) {
			add(m[1])
			continue
		}
		out, hit := extractUploadTokens(line, cwd, add)
		if hit && strings.TrimSpace(out) == "" {
			continue
		}
		kept = append(kept, out)
	}
	if len(atts) == 0 {
		return text, nil
	}
	return strings.Join(kept, "\n"), atts
}

// extractUploadTokens 是 token 规则：只移除命中的 token 与它两侧的空格，左右都有文字时留一个空格。
func extractUploadTokens(text, cwd string, add func(string)) (string, bool) {
	hit := false
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		start := i
		for i < len(text) {
			r, size = utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
		token := strings.TrimPrefix(text[start:i], "@")
		if !uploadTokenPath.MatchString(token) || (!path.IsAbs(token) && !path.IsAbs(cwd)) {
			continue
		}
		filename := token
		if !path.IsAbs(filename) {
			filename = path.Join(cwd, filename)
		}
		add(filename)
		hit = true
		left, right := start, i
		for left > 0 {
			r, size = utf8.DecodeLastRuneInString(text[:left])
			if !unicode.IsSpace(r) || r == '\n' || r == '\r' {
				break
			}
			left -= size
		}
		for right < len(text) {
			r, size = utf8.DecodeRuneInString(text[right:])
			if !unicode.IsSpace(r) || r == '\n' || r == '\r' {
				break
			}
			right += size
		}
		separator := ""
		if left > 0 && text[left-1] != '\n' && text[left-1] != '\r' && right < len(text) && text[right] != '\n' && text[right] != '\r' {
			separator = " "
		}
		text = text[:left] + separator + text[right:]
		i = left + len(separator)
	}
	return text, hit
}

// uploadDisplayName 把暂存名还原成用户上传时的名字：<uuid>-<原名> 取原名；<名字>-<纯数字>.<扩展名>（os.CreateTemp）取 <名字>.<扩展名>。
func uploadDisplayName(seg string) string {
	if m := uploadStagedName.FindStringSubmatch(seg); m != nil {
		return m[1]
	}
	if m := uploadTempName.FindStringSubmatch(seg); m != nil {
		return m[1] + m[2]
	}
	return seg
}

// mergeAttachments 合并送达记录里的附件与正文里抽出来的附件：按 Path 去重，送达记录的 Name/Mime/Size 优先，Format 都按 Name 补。
func mergeAttachments(delivered, extracted []wire.ConvAttachment) []wire.ConvAttachment {
	if len(delivered) == 0 && len(extracted) == 0 {
		return nil
	}
	out := make([]wire.ConvAttachment, 0, len(delivered)+len(extracted))
	at := map[string]int{}
	for _, a := range delivered {
		if a.Format == "" {
			name := a.Name
			if name == "" {
				name = baseName(a.Path)
			}
			a.Format = wire.FileFormatOf(name)
		}
		if a.Path != "" {
			at[a.Path] = len(out)
		}
		out = append(out, a)
	}
	for _, a := range extracted {
		if _, dup := at[a.Path]; dup {
			continue
		}
		at[a.Path] = len(out)
		out = append(out, a)
	}
	return out
}

// NormalizeUserText 是用户消息配对用的规范化：去掉图片占位和「附件：」路径行，合并空白。
func NormalizeUserText(s string) string {
	s = pastedWrapper.ReplaceAllString(s, "")
	s = imagePlaceholder.ReplaceAllString(s, "")
	s = attachmentLine.ReplaceAllString(s, "")
	s = strings.TrimSpace(spaceRun.ReplaceAllString(s, " "))
	if cmd, ok := wire.ShellCommandText(s); ok {
		// 用户命令：`! ls` 与 `!ls` 是同一条（终端里的 ! 后面带不带空格都一样）。
		return "!" + cmd
	}
	return s
}

// countImagePlaceholders 数文本里的 [Image #k] 占位个数。
func countImagePlaceholders(s string) int {
	return len(imagePlaceholder.FindAllString(s, -1))
}

// displayUserText 是终端里自己打的用户消息的显示文本：去掉图片占位与粘贴包装标签。
func displayUserText(s string) string {
	s = questionReplyText(s)
	s = pastedWrapper.ReplaceAllString(s, "")
	return strings.TrimSpace(imagePlaceholder.ReplaceAllString(s, ""))
}
