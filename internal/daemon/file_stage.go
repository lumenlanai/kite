package daemon

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type stagedFile struct {
	ref, digest, name string
	size              int64
	binary            bool
}

// One implementation opens, bounds, fingerprints and stages local files for
// download and every preview kind. There is no inline or relay-blob branch.
func (l *RelayLink) stageLocalFile(abs string, limit int64, text bool, upload presignedUpload) (stagedFile, error) {
	var out stagedFile
	if upload.putURL == "" {
		return out, fmt.Errorf("file_transfer_unavailable")
	}
	f, err := os.Open(abs)
	if err != nil {
		return out, err
	}
	defer f.Close()
	return l.stageOpenFile(f, filepath.Base(abs), limit, text, upload)
}

// Keep the validated image handle through upload; never reopen its pathname.
func (l *RelayLink) stageOpenFile(f *os.File, name string, limit int64, text bool, upload presignedUpload) (stagedFile, error) {
	var out stagedFile
	if upload.putURL == "" {
		return out, fmt.Errorf("file_transfer_unavailable")
	}
	fi, err := f.Stat()
	if err != nil {
		return out, err
	}
	if !fi.Mode().IsRegular() {
		return out, fmt.Errorf("file_download_unavailable")
	}
	if fi.Size() > limit {
		return out, fmt.Errorf("file_transfer_too_large")
	}
	out.name, out.size = name, fi.Size()
	if text {
		// E3：文本先遮后传。完整读进内存（文本预览上限 50 MB），再按遮过的字节算摘要上传。
		data, readErr := io.ReadAll(io.LimitReader(f, out.size+1))
		if readErr != nil {
			return out, readErr
		}
		if int64(len(data)) != out.size {
			return out, errFileChangedDuringTransfer
		}
		if looksBinary(data) {
			out.binary = true
			// 二进制命中已交付值时拒收，不把可能带值的字节发出去。
			if secretUploadBlocked(data, "application/octet-stream", name) {
				return out, errSecretUploadBlocked
			}
			return out, nil
		}
		masked, maskErr := secretUploadBytes(data, "text/plain", name, secretExitUpload)
		if maskErr != nil {
			return out, maskErr
		}
		out.size = int64(len(masked))
		out.ref, out.digest, err = l.uploadPresignedReusable(upload, out.name, bytes.NewReader(masked), out.size)
		return out, err
	}
	// 二进制/图片等富预览：没有可遮的表示，边传边扫，命中就让上传失败。
	out.ref, out.digest, err = l.uploadPresignedReusable(upload, out.name, newSecretScanReader(f), out.size)
	return out, err
}
