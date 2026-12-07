package deviceclock

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/lib/devicechannel"
)

const nonce = "AAECAwQFBgcICQoLDA0ODw"

func testSigner(t *testing.T, source Source) (*Signer, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New("desk-home-r2", "boot-r2", key, source)
	if err != nil {
		t.Fatal(err)
	}
	return s, key
}
func localUTC(context.Context) (time.Time, error) { return time.Now(), nil }
func TestSignedRoundTrip(t *testing.T) {
	s, key := testSigner(t, localUTC)
	reply, err := s.Reply(context.Background(), nonce)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Version != 1 || reply.Nonce != nonce {
		t.Fatal("reply mismatch")
	}
	// Use the exact returned decimal, independent of a second boundary.
	var stamp int64
	_ = json.Unmarshal([]byte(reply.Unix), &stamp)
	canonical, err := Canonical(reply.Authority, reply.KeyID, nonce, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if devicechannel.Verify(devicechannel.PublicKey(&key.PublicKey), canonical, reply.Signature) != nil {
		t.Fatal("signature")
	}
	if devicechannel.Verify(devicechannel.PublicKey(&key.PublicKey), strings.Replace(canonical, "lanlan-time-v1", "kite-device-v1", 1), reply.Signature) == nil {
		t.Fatal("purpose confusion")
	}
	for _, altered := range []string{strings.Replace(canonical, nonce, "AAAAAAAAAAAAAAAAAAAAAA", 1), strings.Replace(canonical, "boot-r2", "boot-r3", 1), strings.Replace(canonical, "desk-home-r2", "evil", 1), canonical + "0"} {
		if devicechannel.Verify(devicechannel.PublicKey(&key.PublicKey), altered, reply.Signature) == nil {
			t.Fatal("tamper accepted")
		}
	}
	if out := os.Getenv("KITE_DEVICE_CLOCK_FIXTURE_OUT"); out != "" {
		b, _ := json.MarshalIndent(map[string]any{"publicKey": devicechannel.PublicKey(&key.PublicKey), "canonical": canonical, "reply": reply}, "", "  ")
		if err = os.WriteFile(out, append(b, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
