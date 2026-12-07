package daemon

import (
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// attachmentSpec 是各家把「附件」交给智能体的做法。新增一种交付方式就在这里加一项，不改送达事务。
//
// 实测（Claude Code 2.1.307 / Codex 0.163.0）：
//   - 可识别的图片：单独一次括号粘贴，内容只有绝对路径 → 输入框出现 `[Image #k]`，记录里该条用户消息带图片块；
//   - 其它文件（视频、zip、heic…）：不粘贴成附件，在正文末尾逐个追加一行「附件：<绝对路径>」，智能体用自己的读文件工具去读。
//     每行都以「附件：」打头，原生记录配对时按行整行去掉，不会把路径当成正文的一部分。
type attachmentSpec struct {
	imageExts map[string]bool
	lineLead  string
}

var imagePasteAttachmentSpec = attachmentSpec{
	imageExts: map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true},
	lineLead:  "附件：",
}

// attachmentSpecFor uses plain file path lines unless the row declares attachment handling.
func attachmentSpecFor(vendor string) attachmentSpec {
	if spec := ttySpecFor(vendor).attachment; spec.lineLead != "" {
		return spec
	}
	return attachmentSpec{lineLead: "附件："}
}

// split 把附件分成「按图片粘贴」与「按路径行交付」两组，保持原顺序。
func (s attachmentSpec) split(atts []wire.DeliverAttachment) (images, files []wire.DeliverAttachment) {
	for _, a := range atts {
		if s.imageExts[strings.ToLower(filepath.Ext(a.Path))] {
			images = append(images, a)
		} else {
			files = append(files, a)
		}
	}
	return images, files
}

// body 是括号粘贴进输入框的正文：原文 + 逐行的文件路径。没有文件时就是原文本身。
func (s attachmentSpec) body(text string, files []wire.DeliverAttachment) string {
	if len(files) == 0 {
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	for _, f := range files {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s.lineLead)
		b.WriteString(f.Path)
	}
	return b.String()
}

// attachmentsValid 校验随消息来的附件：个数、路径形态都由 relay 事先卡过，这里是 daemon 自己的底线。
func attachmentsValid(atts []wire.DeliverAttachment) bool {
	if len(atts) > wire.MaxDeliverAttachment {
		return false
	}
	for _, a := range atts {
		if !filepath.IsAbs(a.Path) || strings.ContainsAny(a.Path, "\x00\r\n\x1b") || len(a.Path) > 4096 {
			return false
		}
		if a.Size < 0 || a.Size > wire.MaxAttachmentBytes {
			return false
		}
	}
	return true
}
