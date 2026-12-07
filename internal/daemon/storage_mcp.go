package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const storageLocalUploadMax int64 = 5_000_000_000

type storageLocalFileOpener interface {
	OpenLocalFileForStorage(string, string) (*os.File, error)
}

func (l *RelayLink) OpenLocalFileForStorage(session, path string) (*os.File, error) {
	root, ok := "", false
	if l.sup != nil {
		root, ok = l.sup.sessionWorkspace(session)
	}
	if !ok || root == "" {
		return nil, errors.New("storage_workspace_unavailable")
	}
	return openDossierLocalFile(root, path, storageLocalUploadMax)
}
func (s *mcpServer) callStorageLocalUpload(ctx context.Context, session string, args map[string]json.RawMessage) toolResult {
	fail := func(code string) toolResult { return textResult(code, true) }
	var path string
	if json.Unmarshal(args["localPath"], &path) != nil || path == "" {
		return fail("storage_invalid_request")
	}
	opener, ok := s.del.(storageLocalFileOpener)
	if !ok {
		return fail("storage_upload_unavailable")
	}
	f, err := opener.OpenLocalFileForStorage(session, path)
	if err != nil {
		return fail(err.Error())
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > storageLocalUploadMax {
		return fail("storage_upload_too_large")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, storageLocalUploadMax+1))
	if err != nil || n != before.Size() {
		return fail("storage_file_changed")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return fail("storage_upload_unavailable")
	}
	after, err := f.Stat()
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return fail("storage_file_changed")
	}
	name := filepath.Base(path)
	if raw, ok := args["name"]; ok {
		var provided string
		if json.Unmarshal(raw, &provided) == nil && strings.TrimSpace(provided) != "" {
			name = provided
		}
	}
	// E3：存储上传也是上行文本/文件。文本先遮后传；二进制或超大文件边传边扫，命中即中止。
	uploadBody := io.Reader(io.LimitReader(f, n))
	uploadBytes := n
	uploadDigest := hex.EncodeToString(h.Sum(nil))
	if isTextUpload("", name) && n <= maxSecretMaskUploadBytes {
		data, readErr := io.ReadAll(io.LimitReader(f, n+1))
		if readErr != nil || int64(len(data)) != n {
			return fail("storage_file_changed")
		}
		masked, maskErr := secretUploadBytes(data, "text/plain", name, secretExitUpload)
		if maskErr != nil {
			return fail(maskErr.Error())
		}
		sum := sha256.Sum256(masked)
		uploadBytes, uploadDigest = int64(len(masked)), hex.EncodeToString(sum[:])
		uploadBody = bytes.NewReader(masked)
	} else if secretEgressActive() {
		uploadBody = newSecretScanReader(f)
	}
	delete(args, "localPath")
	args["bytes"], _ = json.Marshal(uploadBytes)
	args["sha256"], _ = json.Marshal(uploadDigest)
	if args["name"] == nil {
		args["name"], _ = json.Marshal(name)
	}
	body, _ := json.Marshal(args)
	response, err := s.del.ActionCall(ctx, session, "begin_storage_upload", body)
	if err != nil {
		return fail("storage_usage_unavailable")
	}
	if response.Status != wire.ActionToolStatusOK {
		result := fail(response.ErrorCode)
		if len(response.Detail) > 0 {
			result.StructuredContent = json.RawMessage(response.Detail)
		}
		result.Meta = response.Meta
		return result
	}
	var upload struct {
		ID      string            `json:"id"`
		URL     string            `json:"uploadUrl"`
		State   string            `json:"state"`
		Headers map[string]string `json:"headers"`
		Error   string            `json:"error"`
	}
	if json.Unmarshal(response.Data, &upload) != nil {
		return fail("storage_upload_unavailable")
	}
	if upload.Error != "" {
		return toolResult{Content: []toolContent{{Type: "text", Text: string(response.Data)}}, StructuredContent: json.RawMessage(response.Data), IsError: true}
	}
	if upload.State == "committed" {
		return textResult(string(response.Data), false)
	}
	u, err := url.Parse(upload.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fail("storage_upload_unavailable")
	}
	transferCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(transferCtx, http.MethodPut, upload.URL, uploadBody)
	if err != nil {
		return fail("storage_upload_unavailable")
	}
	req.ContentLength = uploadBytes
	for key, value := range upload.Headers {
		req.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errSecretUploadBlocked) {
			return fail(errSecretUploadBlocked.Error())
		}
		return fail("storage_upload_incomplete")
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail("storage_upload_incomplete")
	}
	final, _ := json.Marshal(map[string]any{"id": upload.ID})
	return s.callActionTool(ctx, "finish_storage_upload", final)
}
