package teambackup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type Integrity struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

var (
	ErrPack           = errors.New("workspace pack failed")
	ErrVolumeNotEmpty = errors.New("workspace volumes are not empty")
	ErrRestoreUnsafe  = errors.New("workspace archive could not be restored")
)

func request(ctx context.Context, method, endpoint, token string, body io.Reader) (*http.Request, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || token == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("invalid workspace backup transfer destination")
	}
	r, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	return r, nil
}

func doTransfer(client *http.Client, request *http.Request) (*http.Response, error) {
	if client == nil {
		client = http.DefaultClient
	}
	options := *client
	options.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return options.Do(request)
}

func Upload(ctx context.Context, client *http.Client, endpoint, token string, roots Roots) (Integrity, error) {
	reader, writer := io.Pipe()
	defer reader.Close()
	req, err := request(ctx, http.MethodPut, endpoint, token, reader)
	if err != nil {
		return Integrity{}, err
	}
	req.Header.Set("Content-Type", "application/zstd")
	hash := sha256.New()
	counter := &transferCounter{}
	packed := make(chan error, 1)
	go func() {
		err := Pack(io.MultiWriter(writer, hash, counter), roots)
		_ = writer.CloseWithError(err)
		packed <- err
	}()
	response, err := doTransfer(client, req)
	_ = reader.CloseWithError(err)
	if err != nil {
		if packErr := <-packed; packErr != nil && !errors.Is(packErr, io.ErrClosedPipe) && ctx.Err() == nil {
			return Integrity{}, errors.Join(ErrPack, packErr)
		}
		return Integrity{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Integrity{}, errors.New("workspace backup upload rejected")
	}
	if err := <-packed; err != nil {
		return Integrity{}, errors.Join(ErrPack, err)
	}
	var receipt Integrity
	if err := json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&receipt); err != nil {
		return Integrity{}, errors.New("invalid workspace backup receipt")
	}
	if receipt.Bytes != counter.bytes || receipt.SHA256 != hex.EncodeToString(hash.Sum(nil)) {
		return Integrity{}, errors.New("workspace backup receipt does not match uploaded contents")
	}
	return receipt, nil
}

type transferCounter struct{ bytes int64 }

func (c *transferCounter) Write(data []byte) (int, error) {
	c.bytes += int64(len(data))
	return len(data), nil
}

func DownloadAndRestore(ctx context.Context, client *http.Client, endpoint, token string, expected Integrity, roots Roots) error {
	req, err := request(ctx, http.MethodGet, endpoint, token, nil)
	if err != nil {
		return err
	}
	response, err := doTransfer(client, req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength >= 0 && response.ContentLength != expected.Bytes {
		return errors.New("workspace backup download rejected")
	}
	return Restore(response.Body, expected, roots)
}

// Restore stages the download and validates byte count and digest before opening
// the destination files. A digest mismatch leaves the workspace untouched.
func Restore(r io.Reader, expected Integrity, roots Roots) error {
	digest, err := hex.DecodeString(expected.SHA256)
	if err != nil || expected.Bytes <= 0 || expected.Bytes == math.MaxInt64 || len(digest) != sha256.Size {
		return errors.New("invalid workspace backup integrity fields")
	}
	for _, root := range []string{roots.Workspace, roots.Home} {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != "lost+found" || !entry.IsDir() {
				return ErrVolumeNotEmpty
			}
		}
	}
	file, err := os.CreateTemp(roots.Workspace, ".kite-restore-*.zst")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(r, expected.Bytes+1))
	if err != nil {
		return err
	}
	if written != expected.Bytes || hex.EncodeToString(hash.Sum(nil)) != strings.ToLower(expected.SHA256) {
		return errors.New("workspace backup byte count or checksum mismatch")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := Unpack(file, roots); err != nil {
		return errors.Join(ErrRestoreUnsafe, err, emptyRoots(roots, file.Name()))
	}
	return nil
}

// emptyRoots puts both volume roots back to the state Restore checked before
// unpacking, holding only lost+found, so a failed restore never leaves part of
// an archive behind. Removal goes through os.Root and does not follow links;
// staged is the download being read and is removed by its owner.
func emptyRoots(roots Roots, staged string) error {
	var failures []error
	for _, dir := range []string{roots.Workspace, roots.Home} {
		root, err := os.OpenRoot(dir)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			failures = append(failures, err)
		}
		for _, entry := range entries {
			if entry.Name() == "lost+found" && entry.IsDir() || filepath.Join(dir, entry.Name()) == staged {
				continue
			}
			if err := root.RemoveAll(entry.Name()); err != nil {
				failures = append(failures, err)
			}
		}
		failures = append(failures, root.Close())
	}
	return errors.Join(failures...)
}
