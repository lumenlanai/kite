// Package devicechannel implements the version 1 desktop device wire contract.
// It has no persistence or network side effects; firmware and host fixtures use
// the same byte-level validation as relay ingress.
package devicechannel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math/big"
	"strconv"
	"strings"
)

const Subprotocol = "kite.device.v1"
const Model = "waveshare-1.85c-box-v2"
const AudioSamples = 320
const AudioBlockBytes = 164
const AudioFrameBytes = 171
const PairAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

var ErrEncoding = errors.New("invalid_encoding")
var ErrSignature = errors.New("invalid_signature")
var ErrAudio = errors.New("invalid_audio")
var encoding = base64.RawURLEncoding.Strict()

// Decode requires one unpadded canonical base64url spelling, including zero pad bits.
func Decode(s string, size int) ([]byte, error) {
	b, err := encoding.DecodeString(s)
	if err != nil || len(b) != size || encoding.EncodeToString(b) != s {
		return nil, ErrEncoding
	}
	return b, nil
}

// PublicKey encodes the 65-byte SEC1 uncompressed point. An invalid key yields
// "", which every verifier rejects.
func PublicKey(key *ecdsa.PublicKey) string {
	b, err := key.Bytes()
	if err != nil || len(b) != 65 {
		return ""
	}
	return encoding.EncodeToString(b)
}
func ParsePublicKey(s string) (*ecdsa.PublicKey, error) {
	b, err := Decode(s, 65)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), b)
	if err != nil {
		return nil, ErrEncoding
	}
	return key, nil
}
func field(s string, max int) bool {
	return len(s) > 0 && len(s) <= max && !strings.ContainsAny(s, "\r\n\x00")
}

// ValidFirmwareVersion accepts the version spellings firmware reports in enroll and
// hello: MAJOR.MINOR.PATCH with an optional dot-separated pre-release, e.g. "0.2.2"
// or "0.2.0-runtime.1". The relay only records a reported version that passes this.
func ValidFirmwareVersion(v string) bool {
	if len(v) == 0 || len(v) > 64 {
		return false
	}
	core, pre, hasPre := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, n := range parts {
		if len(n) == 0 || len(n) > 6 || (len(n) > 1 && n[0] == '0') || strings.Trim(n, "0123456789") != "" {
			return false
		}
	}
	if !hasPre {
		return true
	}
	for _, id := range strings.Split(pre, ".") {
		if id == "" {
			return false
		}
		for _, r := range id {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-') {
				return false
			}
		}
	}
	return true
}

// EnrollCanonical signs parsed fields, never serialized JSON. No final LF.
func EnrollCanonical(model, fw, publicKey string, ts int64) (string, error) {
	if model != Model || !field(fw, 64) || ts <= 0 {
		return "", ErrEncoding
	}
	if _, err := ParsePublicKey(publicKey); err != nil {
		return "", err
	}
	return "kite-device-enroll-v1\nPOST\n/v1/devices/enroll\n" + model + "\n" + fw + "\n" + publicKey + "\n" + strconv.FormatInt(ts, 10), nil
}
func ConnectCanonical(ts int64, nonce string) (string, error) {
	if ts <= 0 {
		return "", ErrEncoding
	}
	if _, err := Decode(nonce, 16); err != nil {
		return "", err
	}
	return "kite-device-v1\nGET\n/v1/device/connect\n" + strconv.FormatInt(ts, 10) + "\n" + nonce, nil
}
func Sign(key *ecdsa.PrivateKey, canonical string) (string, error) {
	digest := sha256.Sum256([]byte(canonical))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	half := new(big.Int).Rsh(new(big.Int).Set(key.Params().N), 1)
	if s.Cmp(half) > 0 {
		s.Sub(key.Params().N, s)
	}
	b := make([]byte, 64)
	r.FillBytes(b[:32])
	s.FillBytes(b[32:])
	return encoding.EncodeToString(b), nil
}
func Verify(publicKey, canonical, signature string) error {
	key, err := ParsePublicKey(publicKey)
	if err != nil {
		return err
	}
	b, err := Decode(signature, 64)
	if err != nil {
		return err
	}
	r, s := new(big.Int).SetBytes(b[:32]), new(big.Int).SetBytes(b[32:])
	half := new(big.Int).Rsh(new(big.Int).Set(key.Params().N), 1)
	if r.Sign() <= 0 || s.Sign() <= 0 || s.Cmp(half) > 0 {
		return ErrSignature
	}
	digest := sha256.Sum256([]byte(canonical))
	if !ecdsa.Verify(key, digest[:], r, s) {
		return ErrSignature
	}
	return nil
}

// AudioFrame includes its initial predictor sample: 1 + 319 deltas = 320.
// The unused last high nibble must be zero, never a 321st sample.
type AudioFrame struct {
	TurnID uint32
	Seq    uint16
	Block  [AudioBlockBytes]byte
}

// Uplink frame limits: a reply sentence is 15 s; an ask turn adds up to 1.5 s
// of audio recorded before the wake word (75 frames).
const (
	ReplyAudioFrames = 750
	AskAudioFrames   = 825
)

// ParseAudioLimit parses an uplink frame whose seq must be below limit.
func ParseAudioLimit(b []byte, limit int) (AudioFrame, error) {
	var f AudioFrame
	if len(b) != AudioFrameBytes || b[0] != 1 || b[9] > 88 || b[10] != 0 || b[170]&0xf0 != 0 {
		return f, ErrAudio
	}
	f.TurnID = binary.LittleEndian.Uint32(b[1:5])
	f.Seq = binary.LittleEndian.Uint16(b[5:7])
	if f.TurnID == 0 || int(f.Seq) >= limit {
		return AudioFrame{}, ErrAudio
	}
	copy(f.Block[:], b[7:])
	return f, nil
}

// ParseAudio parses an uplink frame within the reply-turn limit.
func ParseAudio(b []byte) (AudioFrame, error) {
	return ParseAudioLimit(b, ReplyAudioFrames)
}
func (f AudioFrame) Bytes() []byte {
	b := make([]byte, AudioFrameBytes)
	b[0] = 1
	binary.LittleEndian.PutUint32(b[1:5], f.TurnID)
	binary.LittleEndian.PutUint16(b[5:7], f.Seq)
	copy(b[7:], f.Block[:])
	return b
}
