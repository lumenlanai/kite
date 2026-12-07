// Package updatedelta decodes release compression and dictionary patches.
package updatedelta

import (
	"errors"
	"io"

	"github.com/klauspost/compress/zstd"
)

const MaxWindow = 1 << 27

func Decompress(r io.Reader, w io.Writer, limit int64) (int64, error) {
	return decode(r, w, limit, nil)
}

func ApplyPatch(base []byte, patch io.Reader, w io.Writer, limit int64) (int64, error) {
	return decode(patch, w, limit, base)
}

func decode(r io.Reader, w io.Writer, limit int64, base []byte) (int64, error) {
	if limit <= 0 {
		return 0, errors.New("invalid output limit")
	}
	opts := []zstd.DOption{zstd.WithDecoderMaxWindow(MaxWindow), zstd.WithDecoderMaxMemory(uint64(limit))}
	if base != nil {
		opts = append(opts, zstd.WithDecoderDictRaw(0, base))
	}
	dec, err := zstd.NewReader(r, opts...)
	if err != nil {
		return 0, err
	}
	defer dec.Close()
	n, err := io.Copy(w, io.LimitReader(dec, limit+1))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, errors.New("decoded output exceeds limit")
	}
	return n, nil
}
