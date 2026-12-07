package deviceclock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HTTPSDateSource is a deployment-selected source, not a default public time
// service. Normal CA, hostname and certificate-date verification is mandatory.
// The server already has UTC; this checks its source before attesting to devices.
// Attest the same relay clock used for enroll/pair deadlines, within five seconds
// of this independent source. Never set or adjust the operating system clock.
func HTTPSDateSource(raw string) (Source, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "\r\n\t ") {
		return nil, errors.New("explicit reviewed HTTPS UTC source required")
	}
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return dateSource(raw, client), nil
}
func dateSource(raw string, client *http.Client) Source {
	var mu sync.Mutex
	var anchor, received time.Time
	return func(ctx context.Context) (time.Time, error) {
		mu.Lock()
		defer mu.Unlock()
		if !received.IsZero() && time.Since(received) < 30*time.Second {
			expected := anchor.Add(time.Since(received))
			delta := time.Since(expected)
			if delta < -5*time.Second || delta > 5*time.Second {
				return time.Time{}, ErrUnavailable
			}
			return time.Now(), nil
		}
		// An expired/failed source does not fall back to local time or a prior lease.
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, raw, nil)
		if err != nil {
			return time.Time{}, ErrUnavailable
		}
		var nonce [16]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			return time.Time{}, ErrUnavailable
		}
		query := req.URL.Query()
		query.Set("lanlan_time_probe", hex.EncodeToString(nonce[:]))
		req.URL.RawQuery = query.Encode()
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Set("Pragma", "no-cache")
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return time.Time{}, ErrUnavailable
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || time.Since(start) > 2*time.Second || len(resp.Header.Values("Date")) != 1 {
			return time.Time{}, fmt.Errorf("%w: status=%d elapsed_ms=%d date_count=%d", ErrUnavailable, resp.StatusCode, time.Since(start).Milliseconds(), len(resp.Header.Values("Date")))
		}
		if age := resp.Header.Get("Age"); age != "" {
			n, e := strconv.ParseUint(age, 10, 32)
			if e != nil || n != 0 {
				return time.Time{}, ErrUnavailable
			}
		}
		stamp, err := http.ParseTime(resp.Header.Get("Date"))
		delta := time.Since(stamp)
		if err != nil || delta < -5*time.Second || delta > 5*time.Second || stamp.Unix() < MinUnix || stamp.Unix() > MaxUnix {
			return time.Time{}, fmt.Errorf("%w: parsed_date=%t skew_ms=%d", ErrUnavailable, err == nil, delta.Milliseconds())
		}
		anchor = stamp
		received = time.Now()
		return time.Now(), nil
	}
}
