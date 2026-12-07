package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
)

func newManifest() *Manifest {
	return &Manifest{
		Version:    "v0.1.0-rc6",
		MinVersion: "v0.1.0-rc1",
		Artifacts: map[string]string{
			"kite-daemon-linux-amd64":  "aaaa",
			"kite-daemon-darwin-arm64": "bbbb",
		},
	}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	m := newManifest()
	raw, err := m.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	sig := SignBytes(priv, raw)
	if err := VerifyBytes(pub, raw, sig); err != nil {
		t.Fatalf("正常验签应通过，得 %v", err)
	}
}

func TestVerifyRejectsTamperedManifest(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	raw, _ := newManifest().MarshalCanonical()
	sig := SignBytes(priv, raw)

	// 篡改清单字节（如把某 sha256 换掉）→ 验签必失败。
	tampered := bytes.Replace(raw, []byte("aaaa"), []byte("dead"), 1)
	if !bytes.Equal(raw, tampered) { // 确认确实改了
		if err := VerifyBytes(pub, tampered, sig); err != ErrBadSignature {
			t.Fatalf("篡改清单应 ErrBadSignature，得 %v", err)
		}
	} else {
		t.Fatal("测试用例未真正篡改")
	}
}

func TestVerifyRejectsWrongKey(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader) // 不同的钥（模拟 relay 失陷换签名）
	raw, _ := newManifest().MarshalCanonical()
	sig := SignBytes(priv, raw)
	if err := VerifyBytes(otherPub, raw, sig); err != ErrBadSignature {
		t.Fatalf("错钥验签应 ErrBadSignature，得 %v", err)
	}
}

func TestVerifyRejectsTamperedSig(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	raw, _ := newManifest().MarshalCanonical()
	sig := SignBytes(priv, raw)
	sig[0] ^= 0xff
	if err := VerifyBytes(pub, raw, sig); err != ErrBadSignature {
		t.Fatalf("篡改签名应 ErrBadSignature，得 %v", err)
	}
}

func TestCanonicalDeterministic(t *testing.T) {
	// map key 顺序不影响序列化（encoding/json 按 key 字典序）。
	a, _ := newManifest().MarshalCanonical()
	m2 := &Manifest{
		Version:    "v0.1.0-rc6",
		MinVersion: "v0.1.0-rc1",
		Artifacts: map[string]string{
			"kite-daemon-darwin-arm64": "bbbb", // 反序插入
			"kite-daemon-linux-amd64":  "aaaa",
		},
	}
	b, _ := m2.MarshalCanonical()
	if !bytes.Equal(a, b) {
		t.Fatalf("规范序列化应确定性：\n%s\n%s", a, b)
	}
}

func TestVerifyArtifact(t *testing.T) {
	m := newManifest()
	if err := m.VerifyArtifact("kite-daemon-linux-amd64", "aaaa"); err != nil {
		t.Fatalf("sha256 相符应过，得 %v", err)
	}
	if err := m.VerifyArtifact("kite-daemon-linux-amd64", "AAAA"); err != nil {
		t.Fatalf("hex 大小写应无关，得 %v", err)
	}
	if err := m.VerifyArtifact("kite-daemon-linux-amd64", "ffff"); !errors.Is(err, ErrArtifactMismatch) {
		t.Fatalf("sha256 不符应 ErrArtifactMismatch，得 %v", err)
	}
	if err := m.VerifyArtifact("kite-daemon-windows-arm64.exe", "aaaa"); !errors.Is(err, ErrArtifactMissing) {
		t.Fatalf("缺资产应 ErrArtifactMissing，得 %v", err)
	}
}

func TestSHA256SUMSFormat(t *testing.T) {
	out := string(SHA256SUMS(map[string]string{
		"kite-daemon-linux-amd64":  "aaaa",
		"kite-daemon-darwin-arm64": "bbbb",
	}))
	// 字典序：darwin 在 linux 前；格式 `<sha>  <name>\n`。
	want := "bbbb  kite-daemon-darwin-arm64\naaaa  kite-daemon-linux-amd64\n"
	if out != want {
		t.Fatalf("SHA256SUMS 格式不符：\n得 %q\n期 %q", out, want)
	}
}

func TestParseManifestRejectsEmpty(t *testing.T) {
	if _, err := ParseManifest([]byte(`{"minVersion":"v0.1.0"}`)); err == nil {
		t.Fatal("缺 version 应报错")
	}
	if _, err := ParseManifest([]byte("not json")); err == nil {
		t.Fatal("非法 json 应报错")
	}
}

func TestSHA256Hex(t *testing.T) {
	got, err := SHA256Hex(strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	// echo -n hello | sha256sum
	want := "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if got != want {
		t.Fatalf("sha256(hello)=%s 期 %s", got, want)
	}
}
