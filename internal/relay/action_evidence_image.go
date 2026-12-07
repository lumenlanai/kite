package relay

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
)

var errImageMetadataInvalid = errors.New("image_metadata_invalid")

// Byte scanning cannot recognize secrets painted into pixels. PNG text chunks can,
// however, contain compressed credentials: inspect those before accepting any bytes.
// Bound total expansion, and fail closed on malformed metadata rather than skip it.
func scanDossierImageMetadata(data []byte) error {
	if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return nil
	}
	remaining := actionDocMaxBytes
	for rest := data[8:]; len(rest) > 0; {
		if len(rest) < 12 {
			return errImageMetadataInvalid
		}
		n := int(binary.BigEndian.Uint32(rest[:4]))
		if n > len(rest)-12 {
			return errImageMetadataInvalid
		}
		kind, payload := string(rest[4:8]), rest[8:8+n]
		if crc32.ChecksumIEEE(rest[4:8+n]) != binary.BigEndian.Uint32(rest[8+n:12+n]) {
			return errImageMetadataInvalid
		}
		rest = rest[12+n:]
		text, compressed := payload, false
		switch kind {
		case "zTXt":
			sep := bytes.IndexByte(payload, 0)
			if sep < 1 || sep > 79 || sep+2 > len(payload) || payload[sep+1] != 0 {
				return errImageMetadataInvalid
			}
			text, compressed = payload[sep+2:], true
		case "iTXt":
			sep := bytes.IndexByte(payload, 0)
			if sep < 1 || sep > 79 || sep+3 > len(payload) || payload[sep+1] > 1 || payload[sep+2] != 0 {
				return errImageMetadataInvalid
			}
			compressed = payload[sep+1] == 1
			text = payload[sep+3:]
			for range 2 {
				pos := bytes.IndexByte(text, 0)
				if pos < 0 {
					return errImageMetadataInvalid
				}
				text = text[pos+1:]
			}
		case "tEXt":
		case "IEND":
			if n != 0 || len(rest) != 0 {
				return errImageMetadataInvalid
			}
			return nil
		default:
			continue
		}
		if compressed {
			r, err := zlib.NewReader(bytes.NewReader(text))
			if err != nil {
				return errImageMetadataInvalid
			}
			b, err := io.ReadAll(io.LimitReader(r, int64(remaining)+1))
			closeErr := r.Close()
			if err != nil || closeErr != nil || len(b) > remaining {
				return errImageMetadataInvalid
			}
			text = b
		}
		remaining -= len(text)
		if remaining < 0 {
			return errImageMetadataInvalid
		}
		if err := scanDossierText(string(text)); err != nil {
			return err
		}
	}
	return errImageMetadataInvalid
}
