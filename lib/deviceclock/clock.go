// Package deviceclock authenticates cold-boot UTC independently of TLS dates.
// It exposes no device identity, account authority, or model/agent execution.
package deviceclock

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/lib/devicechannel"
)

const Path = "/v1/device/time"
const MinUnix int64 = 1700000000
const MaxUnix int64 = 4102444800

var ErrUnavailable = errors.New("clock_unavailable")

// Source must supply independently verified UTC. nil always fails closed.
type Source func(context.Context) (time.Time, error)
type Reply struct {
	Version   int    `json:"v"`
	Authority string `json:"authority"`
	KeyID     string `json:"keyId"`
	Nonce     string `json:"nonce"`
	Unix      string `json:"unix"`
	Signature string `json:"sig"`
}

func ValidID(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
func Canonical(authority, keyID, nonce string, unix int64) (string, error) {
	if !ValidID(authority) || !ValidID(keyID) || unix < MinUnix || unix > MaxUnix {
		return "", devicechannel.ErrEncoding
	}
	if _, err := devicechannel.Decode(nonce, 16); err != nil {
		return "", err
	}
	return "lanlan-time-v1\n" + authority + "\n" + keyID + "\n" + nonce + "\n" + strconv.FormatInt(unix, 10), nil
}

type Signer struct {
	authority, keyID string
	key              *ecdsa.PrivateKey
	source           Source
	slots            chan struct{}
	mu               sync.Mutex
	window           time.Time
	count            int
}

func New(authority, keyID string, key *ecdsa.PrivateKey, source Source) (*Signer, error) {
	if !ValidID(authority) || !ValidID(keyID) || !validP256Key(key) {
		return nil, devicechannel.ErrEncoding
	}
	// Never reuse a device enrollment key. The caller provides a dedicated purpose key.
	return &Signer{authority: authority, keyID: keyID, key: key, source: source, slots: make(chan struct{}, 4)}, nil
}

// validP256Key round-trips the scalar through the Go 1.25+ encoding API instead
// of the raw fields deprecated in Go 1.26: 1 <= D < N, and the public point must
// be exactly D·G. Malformed keys may panic inside crypto; treat that as invalid.
func validP256Key(key *ecdsa.PrivateKey) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if key == nil || key.Curve != elliptic.P256() {
		return false
	}
	raw, err := key.Bytes()
	if err != nil {
		return false
	}
	parsed, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	return err == nil && parsed.Equal(key)
}

func (s *Signer) Reply(ctx context.Context, nonce string) (Reply, error) {
	if s == nil || s.source == nil {
		return Reply{}, ErrUnavailable
	}
	if _, err := Canonical(s.authority, s.keyID, nonce, MinUnix); err != nil {
		return Reply{}, err
	}
	utc, err := s.source(ctx)
	if err != nil {
		return Reply{}, ErrUnavailable
	}
	// Enrollment and websocket authentication still use relay UTC (120-second gate).
	// A source disagreement closes bootstrap instead of producing unusable signatures.
	delta := time.Since(utc)
	if delta < -2*time.Second || delta > 2*time.Second {
		return Reply{}, ErrUnavailable
	}
	canonical, err := Canonical(s.authority, s.keyID, nonce, utc.Unix())
	if err != nil {
		return Reply{}, ErrUnavailable
	}
	sig, err := devicechannel.Sign(s.key, canonical)
	if err != nil {
		return Reply{}, ErrUnavailable
	}
	return Reply{1, s.authority, s.keyID, nonce, strconv.FormatInt(utc.Unix(), 10), sig}, nil
}
func (s *Signer) admit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.window.IsZero() || time.Since(s.window) >= time.Second {
		s.window = time.Now()
		s.count = 0
	}
	if s.count >= 64 {
		return false
	}
	s.count++
	return true
}

// Handler is usable on an explicitly reviewed HTTP bootstrap listener. Only its
// signed public time reply is trusted; business routes remain HTTPS/WSS-only.
func (s *Signer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
	}
	if r.Method != http.MethodPost || r.URL.Path != Path || r.URL.RawQuery != "" {
		fail(400, "invalid_request")
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		fail(400, "invalid_request")
		return
	}
	var nonce string
	if !dec.More() {
		fail(400, "invalid_request")
		return
	}
	token, err = dec.Token()
	if err != nil || token != "nonce" || dec.Decode(&nonce) != nil || dec.More() {
		fail(400, "invalid_request")
		return
	}
	token, err = dec.Token()
	var extra any
	if err != nil || token != json.Delim('}') || dec.Decode(&extra) != io.EOF || strings.Contains(nonce, "\u0000") {
		fail(400, "invalid_request")
		return
	}
	if _, err = devicechannel.Decode(nonce, 16); err != nil {
		fail(400, "invalid_request")
		return
	}
	if s == nil {
		fail(503, "clock_unavailable")
		return
	}
	if !s.admit() {
		fail(429, "rate_limited")
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		fail(503, "clock_unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	reply, err := s.Reply(ctx, nonce)
	if err != nil {
		fail(503, "clock_unavailable")
		return
	}
	if ctx.Err() != nil {
		fail(503, "clock_unavailable")
		return
	}
	_ = json.NewEncoder(w).Encode(reply)
}
