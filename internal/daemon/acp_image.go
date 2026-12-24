package daemon

import (
	"encoding/base64"
	"os"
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

func acpAttachmentPlan(atts []wire.DeliverAttachment, images bool, stat func(string) (os.FileInfo, error)) []string {
	if len(atts) == 0 {
		return nil
	}
	plan := make([]string, len(atts))
	for i, a := range atts {
		plan[i] = "as_file"
		if images && dshImageMime(a) != "" {
			if info, err := stat(a.Path); err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= wire.MaxAttachmentBytes {
				plan[i] = "image"
			}
		}
	}
	return plan
}

// promptBlocksWith returns the contents of session/prompt and the actual disposition of each attachment.
func promptBlocksWith(text string, atts []wire.DeliverAttachment, plan []string, read func(string) ([]byte, error)) (blocks []map[string]any, sent []string) {
	blocks = []map[string]any{}
	if len(atts) > 0 {
		sent = make([]string, len(atts))
	}
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for i, a := range atts {
		if i < len(plan) && plan[i] == "image" && read != nil {
			if raw, err := read(a.Path); err == nil && len(raw) > 0 && int64(len(raw)) <= wire.MaxAttachmentBytes {
				blocks = append(blocks, map[string]any{"type": "image", "mimeType": dshImageMime(a), "data": base64.StdEncoding.EncodeToString(raw)})
				sent[i] = "image"
				continue
			}
		}
		sent[i] = "as_file"
		b := map[string]any{"type": "resource_link", "uri": "file://" + a.Path, "name": a.Name}
		if b["name"] == "" {
			b["name"] = a.Path
		}
		if a.Mime != "" {
			b["mimeType"] = a.Mime
		}
		blocks = append(blocks, b)
	}
	return blocks, sent
}

func acpConvAttachments(sessionID string, atts []wire.DeliverAttachment, as []string) []wire.ConvAttachment {
	if len(atts) == 0 {
		return nil
	}
	out := make([]wire.ConvAttachment, 0, len(atts))
	for i, a := range atts {
		c := wire.ConvAttachment{Kind: "file", DeliveredAs: "as_file", Name: secretText(sessionID, a.Name), Path: secretText(sessionID, a.Path), Mime: a.Mime, Size: a.Size}
		if i < len(as) && as[i] == "image" {
			c.Kind, c.DeliveredAs = "image", "image"
		}
		out = append(out, c)
	}
	return out
}

// imageReadyLocked reports whether the current model can receive an image block.
func (s *acpSession) imageReadyLocked() bool {
	return s.imageAdvertised && (!s.isDSH() || s.modelNativeLocked() == s.imageModel)
}

func (s *acpSession) imageConn() *bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ready := s.imageReadyLocked()
	return &ready
}
