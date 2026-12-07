package daemon

import (
	"encoding/base64"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// DeepSeek 对话里的图片：随消息附的图片以 ACP 的 image 内容块送给 DSH，让支持图片的模型真的看到它；
// 其余附件仍按文件链接送。
//
// DSH 接受的图片类型（与 DSH 校验同一张表）。
var dshImageMimes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif",
}

// dshImageMime 返回附件应按哪种图片类型送；不是 DSH 接受的图片类型返回空。
func dshImageMime(a wire.DeliverAttachment) string {
	switch m := strings.ToLower(strings.TrimSpace(a.Mime)); m {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return m
	case "":
		return dshImageMimes[strings.ToLower(filepath.Ext(a.Path))]
	}
	return ""
}

// promptBlocksWith 组装 session/prompt 的内容块。images 为真且读得到文件时，图片附件走 image 块；
// 读不到（或不是 DSH 接受的图片类型）的退回文件链接，行为与不支持图片时一致。
func promptBlocksWith(text string, atts []wire.DeliverAttachment, images bool, read func(string) ([]byte, error)) []map[string]any {
	blocks := []map[string]any{}
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for _, a := range atts {
		if images && read != nil {
			if mime := dshImageMime(a); mime != "" {
				if raw, err := read(a.Path); err == nil && len(raw) > 0 && int64(len(raw)) <= wire.MaxAttachmentBytes {
					blocks = append(blocks, map[string]any{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(raw)})
					continue
				}
			}
		}
		b := map[string]any{"type": "resource_link", "uri": "file://" + a.Path, "name": a.Name}
		if b["name"] == "" {
			b["name"] = a.Path
		}
		if a.Mime != "" {
			b["mimeType"] = a.Mime
		}
		blocks = append(blocks, b)
	}
	return blocks
}

// imageReadyLocked reports whether the current model can receive an image block.
func (s *acpSession) imageReadyLocked() bool {
	return s.imageAdvertised && (!s.isDSH() || s.modelRawLocked() == s.imageModel)
}

func (s *acpSession) imageConn() *bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ready := s.imageReadyLocked()
	return &ready
}
