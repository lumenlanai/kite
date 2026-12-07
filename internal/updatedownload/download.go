// Package updatedownload implements bounded, restart-safe daemon update downloads.
// The daemon serializes update attempts; reservations are persisted before any HTTP request.
package updatedownload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const StateName = "kite-daemon.download-attempts"
const maxAttempts = 6
const attemptWindow = 24 * time.Hour

var stateMu sync.Mutex
var retryDelays = [...]time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 80 * time.Minute}

type fileAttempts struct {
	Attempts []time.Time `json:"attempts"`
	Last     time.Time   `json:"last"`
	Step     int         `json:"step"`
	// PrevLast/PrevStep describe the record before its newest reservation, so Refund
	// can take back exactly that reservation and nothing else.
	PrevLast time.Time `json:"prevLast,omitempty"`
	PrevStep int       `json:"prevStep,omitempty"`
}

type retryState struct {
	Version int                     `json:"version"`
	Files   map[string]fileAttempts `json:"files"`
}

// Reasons Reserve refuses, kept apart so the caller can tell the user which one it is.
var (
	// ErrRetryWait: an earlier attempt is too recent; the next slot opens by itself.
	ErrRetryWait = errors.New("update download waiting for retry")
	// ErrDailyLimit: this file has used all its attempts in the rolling 24 hours.
	ErrDailyLimit = errors.New("update download daily attempt limit reached")
	// ErrStateUnusable: the local record cannot be read or written, so nothing can be
	// counted. The caller must not download without counting.
	ErrStateUnusable = errors.New("update download record unusable")
)

func stateID(key string) string {
	// Hex digests name bytes independent of casing. Legacy URL keys stay unchanged.
	if digest, err := hex.DecodeString(key); err == nil && len(digest) == sha256.Size {
		key = strings.ToLower(key)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

// Reserve charges one attempt to key. Runtime callers use the artifact SHA256,
// independently for Node and DeepSeek; legacy daemon updates retain their URL key.
// The same bytes therefore share a runtime budget across URLs and installs.
// Failures after the download keep their slot; only Refund takes one back. Switching
// targets cannot erase it. A crash after this write consumes a slot rather than
// permitting an uncounted request.
//
// A damaged record is moved aside and rebuilt as "all attempts used just now" with the
// slowest backoff: the file waits out a full day instead of being waved through uncounted.
// The returned error wraps one of ErrRetryWait, ErrDailyLimit, ErrStateUnusable.
func Reserve(dir, key string, now time.Time) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	path := filepath.Join(dir, StateName)
	id := stateID(key)
	state := retryState{Version: 1, Files: map[string]fileAttempts{}}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if jerr := json.Unmarshal(raw, &state); jerr != nil || state.Version != 1 || state.Files == nil {
			if qerr := os.Rename(path, path+".corrupt"); qerr != nil {
				return fmt.Errorf("%w: %v", ErrStateUnusable, qerr)
			}
			full := make([]time.Time, maxAttempts)
			for i := range full {
				full[i] = now
			}
			state = retryState{Version: 1, Files: map[string]fileAttempts{
				id: {Attempts: full, Last: now, Step: len(retryDelays)},
			}}
			if werr := writeState(dir, path, state); werr != nil {
				return werr
			}
			return ErrDailyLimit
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	// A clock that once ran ahead leaves timestamps in the future. They would hold the
	// file back until the real time catches up (possibly a year). Pull them to now:
	// they still count in full, they just start ageing from the corrected clock.
	clamped := false
	for k, record := range state.Files {
		for i, at := range record.Attempts {
			if at.After(now) {
				record.Attempts[i] = now
				clamped = true
			}
		}
		if record.Last.After(now) {
			record.Last = now
			clamped = true
		}
		if record.PrevLast.After(now) {
			record.PrevLast = now
		}
		state.Files[k] = record
	}
	// Only the rolling count expires. The backoff step survives a quiet day,
	// target switching and restarts, so an unchanged failing file never drops back
	// to short retry intervals merely because old attempts left the window.
	for k, record := range state.Files {
		kept := record.Attempts[:0]
		for _, at := range record.Attempts {
			if at.After(now.Add(-attemptWindow)) {
				kept = append(kept, at)
			}
		}
		record.Attempts = kept
		state.Files[k] = record
	}
	refuse := func(reason error) error {
		if clamped {
			if werr := writeState(dir, path, state); werr != nil {
				return werr
			}
		}
		return reason
	}
	record := state.Files[id]
	if len(record.Attempts) >= maxAttempts {
		return refuse(ErrDailyLimit)
	}
	if record.Step > 0 {
		delay := retryDelays[min(record.Step-1, len(retryDelays)-1)]
		if now.Before(record.Last.Add(delay)) {
			return refuse(ErrRetryWait)
		}
	}
	record.PrevLast, record.PrevStep = record.Last, record.Step
	record.Attempts = append(record.Attempts, now)
	record.Last = now
	record.Step = min(record.Step+1, len(retryDelays))
	state.Files[id] = record
	return writeState(dir, path, state)
}

// Refund takes back the reservation Reserve made at `at` for key: the download ran to
// the end and passed its checks, so nothing failed and the slot (and the step it
// raised) should not count against the file. A reservation that is no longer the newest
// one, or was already refunded, is left alone.
func Refund(dir, key string, at time.Time) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	path := filepath.Join(dir, StateName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	var state retryState
	if err := json.Unmarshal(raw, &state); err != nil || state.Version != 1 || state.Files == nil {
		return ErrStateUnusable
	}
	id := stateID(key)
	record, ok := state.Files[id]
	if !ok || !record.Last.Equal(at) {
		return nil
	}
	for i, t := range record.Attempts {
		if t.Equal(at) {
			record.Attempts = append(record.Attempts[:i], record.Attempts[i+1:]...)
			record.Last, record.Step = record.PrevLast, record.PrevStep
			record.PrevLast, record.PrevStep = time.Time{}, 0
			state.Files[id] = record
			return writeState(dir, path, state)
		}
	}
	return nil
}

// Reset clears only this file's persisted budget and backoff after an explicit retry.
// Other files retain their reservations. Callers serialize it with active downloads.
func Reset(dir, key string) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	state, err := readState(dir)
	if err != nil {
		return err
	}
	delete(state.Files, stateID(key))
	return writeState(dir, filepath.Join(dir, StateName), state)
}

// NextRetry returns the earliest eligible time, or zero when a file can start now.
// Both the rolling daily budget and the persistent backoff must have expired.
// now is injected, as in Reserve; reconnects must consult this without resetting it.
func NextRetry(dir, key string, now time.Time) (time.Time, error) {
	stateMu.Lock()
	defer stateMu.Unlock()
	state, err := readState(dir)
	if err != nil {
		return time.Time{}, err
	}
	id := stateID(key)
	record := state.Files[id]
	clamped := false
	var active []time.Time
	for i, at := range record.Attempts {
		if at.After(now) {
			at = now
			record.Attempts[i] = now
			clamped = true
		}
		if at.After(now.Add(-attemptWindow)) {
			active = append(active, at)
		}
	}
	if record.Last.After(now) {
		record.Last = now
		clamped = true
	}
	if record.PrevLast.After(now) {
		record.PrevLast = now
		clamped = true
	}
	if clamped {
		state.Files[id] = record
		if err := writeState(dir, filepath.Join(dir, StateName), state); err != nil {
			return time.Time{}, err
		}
	}
	var next time.Time
	if record.Step > 0 {
		next = record.Last.Add(retryDelays[min(record.Step-1, len(retryDelays)-1)])
	}
	if len(active) >= maxAttempts {
		slices.SortFunc(active, func(a, b time.Time) int { return a.Compare(b) })
		daily := active[len(active)-maxAttempts].Add(attemptWindow)
		if daily.After(next) {
			next = daily
		}
	}
	if !next.After(now) {
		return time.Time{}, nil
	}
	return next, nil
}

func readState(dir string) (retryState, error) {
	state := retryState{Version: 1, Files: map[string]fileAttempts{}}
	raw, err := os.ReadFile(filepath.Join(dir, StateName))
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	if err := json.Unmarshal(raw, &state); err != nil || state.Version != 1 || state.Files == nil {
		return state, ErrStateUnusable
	}
	return state, nil
}

// writeState replaces the record atomically: temp file in the same directory, fsync,
// rename, then fsync the directory so the rename itself survives a power cut.
func writeState(dir, path string, state retryState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	f, err := os.CreateTemp(dir, ".update-attempts-*")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("%w: %v", ErrStateUnusable, err)
	}
	// Best effort: Windows cannot open a directory for syncing, and the record's own
	// bytes were already synced above.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Fetch makes at most one HTTP request. A partial file belongs to one signed artifact
// (the caller keys its path by URL and digest). It survives interruption and restarts.
// A server ignoring Range may send 200: truncate and consume that very response, never
// issue an extra full GET. Such fallbacks still consume the caller's persisted budget.
func Fetch(client *http.Client, url, path string, limit int64, digest string) (int64, error) {
	var received int64
	var offset int64
	if f, err := os.Open(path); err == nil {
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return received, statErr
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return received, errors.New("update partial is not a regular file")
		}
		offset = info.Size()
		h := sha256.New()
		_, hashErr := io.Copy(h, io.LimitReader(f, limit+1))
		_ = f.Close()
		if hashErr != nil {
			return received, hashErr
		}
		// Manifests may carry upper-case hex; release.VerifyArtifact compares case-insensitively too.
		if offset <= limit && strings.EqualFold(fmt.Sprintf("%x", h.Sum(nil)), digest) {
			return received, nil
		}
		if offset >= limit {
			if err := os.Remove(path); err != nil {
				return received, err
			}
			offset = 0
		}
	} else if !os.IsNotExist(err) {
		return received, err
	}
	req, err := http.NewRequest(http.MethodGet, url, nil) //nolint:noctx // client timeout bounds the request
	if err != nil {
		return received, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return received, err
	}
	defer resp.Body.Close()
	expected := resp.ContentLength
	flags := os.O_CREATE | os.O_WRONLY
	switch resp.StatusCode {
	case http.StatusOK:
		offset = 0
		flags |= os.O_TRUNC
	case http.StatusPartialContent:
		start, end, total, err := parseRange(resp.Header.Get("Content-Range"))
		if err != nil || start != offset || end != total-1 || total > limit || (expected >= 0 && expected != total-start) {
			return received, errors.New("invalid update download range")
		}
		expected = total - start
		flags |= os.O_APPEND
	case http.StatusRequestedRangeNotSatisfiable:
		// Stale or corrupt partial: a future bounded attempt can start fresh.
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return received, err
		}
		return received, errors.New("update download range no longer available")
	default:
		return received, fmt.Errorf("update download HTTP %d", resp.StatusCode)
	}
	if expected > limit-offset {
		return received, errors.New("update download exceeds size limit")
	}
	out, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return received, err
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, limit-offset+1))
	received = n
	if syncErr := out.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if n > limit-offset {
		_ = os.Remove(path)
		return received, errors.New("update download exceeds size limit")
	}
	if err != nil {
		return received, err
	}
	if expected >= 0 && n != expected {
		return received, io.ErrUnexpectedEOF
	}
	return received, nil
}

func parseRange(value string) (start, end, total int64, err error) {
	if !strings.HasPrefix(value, "bytes ") {
		err = errors.New("missing byte range")
		return
	}
	bounds, size, ok := strings.Cut(strings.TrimPrefix(value, "bytes "), "/")
	first, last, rangeOK := strings.Cut(bounds, "-")
	if !ok || !rangeOK {
		err = errors.New("invalid byte range")
		return
	}
	start, err = strconv.ParseInt(first, 10, 64)
	if err != nil {
		return
	}
	end, err = strconv.ParseInt(last, 10, 64)
	if err != nil {
		return
	}
	total, err = strconv.ParseInt(size, 10, 64)
	if err != nil {
		return
	}
	if start < 0 || end < start || total <= end {
		err = errors.New("invalid byte range bounds")
	}
	return
}
