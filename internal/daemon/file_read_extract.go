package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/internal/officetext"
	"github.com/lumenlanai/kite/wire"
)

func (l *RelayLink) extractFileRead(req wire.FileReadRequest, resp wire.FileReadResponse, abs string, limit int64) wire.FileReadResponse {
	f, err := os.Open(abs)
	if err != nil {
		resp.Error = l.fileReadError(err)
		return resp
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		resp.Error = l.fileReadError(err)
		return resp
	}
	resp.Size = fi.Size()
	if !fi.Mode().IsRegular() {
		resp.Error = l.fileReadError(fmt.Errorf("not a regular file"))
		return resp
	}
	if fi.Size() > limit {
		resp.Error = "file_transfer_too_large"
		return resp
	}
	if !wire.IsOfficePreviewKind(resp.Kind) {
		unsupported := false
		switch wire.FileFormatOf(resp.Name) {
		case wire.FileFormatWord, wire.FileFormatSlides, wire.FileFormatArchive, wire.FileFormatImage, wire.FileFormatPDF, wire.FileFormatAudio, wire.FileFormatVideo:
			unsupported = true
		case wire.FileFormatSheet:
			ext := strings.ToLower(filepath.Ext(resp.Name))
			unsupported = ext != ".csv" && ext != ".tsv"
		}
		if unsupported {
			resp.Status = wire.FileStatusOK
			resp.Binary = true
			return resp
		}
		if resp.Kind != "" && resp.Kind != wire.FilePreviewKindHTML {
			resp.Status = wire.FileStatusOK
			resp.Binary = true
			return resp
		}
		// Plain text retains the original byte stream and binary sniffing path.
		plain := req
		plain.Extract = false
		return l.handleFileRead(plain)
	}
	text, err := officetext.Extract(f, fi.Size(), resp.Kind)
	if err != nil {
		resp.Error = l.fileReadError(err)
		return resp
	}
	// E3：抽取出来的正文同样是上行文本，先遮后传。
	extracted, maskErr := secretUploadBytes(text.Text, "text/plain", resp.Name, secretExitUpload)
	if maskErr != nil {
		resp.Error = l.fileReadError(maskErr)
		return resp
	}
	// Extracted objects have a separate cache scope at relay, and text/plain metadata.
	ref, digest, err := l.uploadPresignedReusable(presignedUpload{
		putURL: req.PutURL, ref: req.Ref, contentType: presignedPutContentType(req.PutContentType), disposition: contentDisposition("inline", resp.Name),
		cacheScope: req.CacheScope, cacheTTLSeconds: req.CacheTTLSeconds, force: req.ForceUpload,
	}, resp.Name, bytes.NewReader(extracted), int64(len(extracted)))
	if err != nil {
		resp.Error = l.fileReadError(err)
		return resp
	}
	resp.Status, resp.Mode = wire.FileStatusOK, wire.FileModePresigned
	resp.Ref, resp.Digest = ref, digest
	resp.Extracted, resp.TextSize, resp.TextTruncated = true, int64(len(extracted)), text.Truncated
	resp.CacheHit = ref != "" && ref != req.Ref
	return resp
}
