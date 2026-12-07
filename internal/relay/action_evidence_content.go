package relay

import (
	"bytes"
	"compress/gzip"
	"io"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/redact"
)

// inspectDossierBytes scans the entire source. A gzip UTF-8 log is also fully
// expanded and scanned; return its text so protected-document path rules cannot
// be hidden by compression. Persist the original bytes, never this projection.
func inspectDossierBytes(content []byte) ([]byte, error) {
	if bytes.HasPrefix(content, []byte{0x1f, 0x8b}) {
		return inspectGzipLog(content)
	}
	if redact.LooksCompressed(content) {
		return nil, errCompressedContent
	}
	if kind, found := redact.FindSecretForm(content); found {
		return nil, secretLikeError{Kind: kind}
	}
	return nil, scanDossierImageMetadata(content)
}

func inspectGzipLog(content []byte) ([]byte, error) {
	if kind, found := redact.FindSecretForm(content); found {
		return nil, secretLikeError{Kind: kind}
	}
	source := bytes.NewReader(content)
	var plain []byte
	for source.Len() > 0 {
		reader, err := gzip.NewReader(source)
		if err != nil {
			return nil, errCompressedContent
		}
		// Inspect each member separately as well as the combined stream: a preceding
		// member's final word must not suppress a secret's leading word boundary.
		reader.Multistream(false)
		member, readErr := io.ReadAll(io.LimitReader(reader, int64(actionDocMaxBytes-len(plain)+1)))
		closeErr := reader.Close()
		if len(plain)+len(member) > actionDocMaxBytes {
			return nil, errDocTooLarge
		}
		if readErr != nil || closeErr != nil {
			return nil, errCompressedContent
		}
		if kind, found := redact.FindSecretForm(member); found {
			return nil, secretLikeError{Kind: kind}
		}
		plain = append(plain, member...)
	}
	if kind, found := redact.FindSecretForm(plain); found {
		return nil, secretLikeError{Kind: kind}
	}
	// This is a log stream, not a tar/archive or a compressed binary container.
	if !utf8.Valid(plain) || bytes.IndexByte(plain, 0) >= 0 {
		return nil, errCompressedContent
	}
	return plain, nil
}
