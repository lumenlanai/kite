package updatedelta

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"testing"
)

// The patch is recorded with zstd 1.5.7 --long=27 --patch-from.
func TestApplyZstdCLIPatch(t *testing.T) {
	var base []byte
	for i := uint32(0); i < 2048; i++ {
		var v [4]byte
		binary.LittleEndian.PutUint32(v[:], i)
		h := sha256.Sum256(v[:])
		base = append(base, h[:]...)
	}
	want := append([]byte{}, base[:32000]...)
	want = append(want, []byte("updatedelta release patch fixture")...)
	want = append(want, base[32032:]...)
	patch, err := os.ReadFile("testdata/cli-zstd-1.5.7.patch.zst")
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	n, err := ApplyPatch(base, bytes.NewReader(patch), &got, 128<<20)
	if err != nil || n != int64(len(want)) || !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("decoded length %d, error %v; want %d", n, err, len(want))
	}
	got.Reset()
	if _, err = ApplyPatch(base, bytes.NewReader(patch), &got, 100); err == nil {
		t.Fatal("accepted output beyond limit")
	}
}
