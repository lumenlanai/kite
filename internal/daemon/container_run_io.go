package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

func containerRelativePath(name string) bool {
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || part == "" {
			return false
		}
	}
	return true
}
func containerInputClient() *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ip, err := netip.ParseAddrPort(address)
		if err != nil || !dialpolicy.Allowed(ip.Addr(), nil) {
			return errors.New("input_blocked")
		}
		return nil
	}}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	transport.Proxy = nil
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func fetchInputs(ctx context.Context, workspace string, inputs []wire.HostedRunInput) error {
	if len(inputs) > 20 {
		return errors.New("input_failed")
	}
	total := int64(0)
	for _, input := range inputs {
		if !containerRelativePath(input.Path) || input.Bytes < 0 || input.Bytes > 50*1024*1024-total || len(input.SHA256) != 64 {
			return errors.New("input_failed")
		}
		total += input.Bytes
	}
	directory := filepath.Join(workspace, "in")
	if containerPathHasLink(directory) {
		return errors.New("input_failed")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	client := containerInputClient()
	defer client.CloseIdleConnections()
	for _, input := range inputs {
		if containerPathHasLink(filepath.Join(directory, input.Path)) {
			return errors.New("input_failed")
		}
		request, err := containerSignedRequest(ctx, http.MethodGet, input.URL, nil, nil)
		if err != nil {
			return errors.New("input_failed")
		}
		response, err := client.Do(request)
		if err != nil {
			if strings.Contains(err.Error(), "input_blocked") {
				return errors.New("input_blocked")
			}
			return errors.New("input_failed")
		}
		err = writeContainerInput(ctx, root, input, response)
		_ = response.Body.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
func writeContainerInput(ctx context.Context, root *os.Root, input wire.HostedRunInput, response *http.Response) error {
	if response.StatusCode != http.StatusOK {
		return errors.New("input_failed")
	}
	if err := root.MkdirAll(filepath.Dir(input.Path), 0700); err != nil {
		return err
	}
	// One use name is created in the same root and only renamed after validation.
	temporary := input.Path + ".kite-download-" + newBootID()
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(temporary) }()
	digest := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(file, digest), io.LimitReader(&containerContextReader{ctx, response.Body}, input.Bytes+1))
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || n != input.Bytes || hex.EncodeToString(digest.Sum(nil)) != input.SHA256 {
		return errors.New("input_failed")
	}
	return root.Rename(temporary, input.Path)
}
func listOutputs(ctx context.Context, workspace string) ([]wire.HostedRunOutput, error) {
	directory := filepath.Join(workspace, "out")
	if containerPathHasLink(directory) {
		return nil, errors.New("output_upload_failed")
	}
	root, err := os.OpenRoot(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return []wire.HostedRunOutput{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	outputs := []wire.HostedRunOutput{}
	total := int64(0)
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || containerHardlinked(info) {
			return nil
		}
		if len(outputs) >= 500 || info.Size() > 100*1024*1024-total {
			return errors.New("output_too_large")
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		actual, err := file.Stat()
		if err != nil || !os.SameFile(info, actual) || !actual.Mode().IsRegular() || containerHardlinked(actual) {
			return errors.New("output_upload_failed")
		}
		digest := sha256.New()
		n, err := io.Copy(digest, io.LimitReader(&containerContextReader{ctx, file}, info.Size()+1))
		if err != nil {
			return err
		}
		if n != info.Size() {
			return errors.New("output_upload_failed")
		}
		total += n
		outputs = append(outputs, wire.HostedRunOutput{Path: name, Bytes: n, SHA256: hex.EncodeToString(digest.Sum(nil))})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return outputs, nil
}
func (a *containerArchive) uploadOutputs(ctx context.Context, workspace string, uploads []wire.HostedRunUpload) ([]wire.HostedRunOutput, error) {
	if len(uploads) > 500 {
		return nil, errors.New("output_too_large")
	}
	directory := filepath.Join(workspace, "out")
	if containerPathHasLink(directory) {
		return nil, errors.New("output_upload_failed")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	result := make([]wire.HostedRunOutput, 0, len(uploads))
	failed := false
	for _, upload := range uploads {
		if !containerRelativePath(upload.Path) || containerPathHasLink(filepath.Join(directory, upload.Path)) {
			return nil, errors.New("output_upload_failed")
		}
		output := wire.HostedRunOutput{Path: upload.Path}
		err := func() error {
			file, err := root.Open(upload.Path)
			if err != nil {
				return err
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() || containerHardlinked(info) {
				return errors.New("output_upload_failed")
			}
			output.Bytes = info.Size()
			request, err := containerSignedRequest(ctx, http.MethodPut, upload.URL, file, upload.Headers)
			if err != nil {
				return err
			}
			request.ContentLength = info.Size()
			response, err := a.httpClient().Do(request)
			if err != nil {
				return err
			}
			defer response.Body.Close()
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				return errors.New("output_upload_failed")
			}
			output.Uploaded = true
			return nil
		}()
		if err != nil {
			failed = true
		}
		result = append(result, output)
	}
	if failed {
		return result, errors.New("output_upload_failed")
	}
	return result, nil
}
func (l *RelayLink) handleContainerRunIO(req wire.ContainerRunIORequest) {
	if !l.cfg.ContainerMode || l.cfg.ContainerPurpose != "run" || req.ContainerID != l.cfg.ContainerID {
		l.log.Warn("ignored container management frame")
		return
	}
	if l.containerFiles == nil {
		return
	}
	a := l.containerFiles
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Minute)
	defer cancel()
	result := wire.ContainerRunIOResult{ReqID: req.ReqID, ContainerID: req.ContainerID, RunID: req.RunID, Op: req.Op, Status: "error"}
	var err error
	switch req.Op {
	case "fetch_inputs":
		err = fetchInputs(ctx, l.cfg.Workspace, req.Inputs)
	case "list_outputs":
		result.Outputs, err = listOutputs(ctx, l.cfg.Workspace)
	case "upload_outputs":
		result.Outputs, err = a.uploadOutputs(ctx, l.cfg.Workspace, req.Uploads)
	default:
		return
	}
	if err == nil {
		result.Status = "ok"
	} else {
		result.Code = err.Error()
		switch result.Code {
		case "input_blocked", "input_failed", "output_too_large", "output_upload_failed":
		default:
			if req.Op == "fetch_inputs" {
				result.Code = "input_failed"
			} else {
				result.Code = "output_upload_failed"
			}
		}
	}
	if frame, frameErr := wire.NewFrame(wire.TypeContainerRunIOResult, result); frameErr == nil {
		l.emit(frame)
	}
}

func (l *RelayLink) reportContainerRunStarted(request wire.RemoteAgentRequest) {
	if !l.cfg.ContainerMode || l.cfg.ContainerPurpose != "run" {
		return
	}
	run, ok := strings.CutPrefix(request.ReqID, "hosted:")
	if !ok || run == "" {
		return
	}
	frame, err := wire.NewFrame(wire.TypeContainerRunStarted, wire.ContainerRunStarted{RunID: run, ReqID: request.ReqID, At: time.Now().UnixMilli()})
	if err == nil {
		l.emit(frame)
	}
}
