package redact

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestJSONLinesPreservesMalformedLinesAndSeparators(t *testing.T) {
	raw := []byte("{\"password\":\"ordinary9876\",\"n\":12345678901234567890}\r\ninvalid password=abcd1234\n\n")
	out := JSONLines(raw)
	lines := bytes.Split(out, []byte("\n"))
	if len(lines) != 4 || !bytes.HasSuffix(lines[0], []byte("\r")) || !json.Valid(lines[0]) || !bytes.Contains(lines[0], []byte("12345678901234567890")) {
		t.Fatalf("structure: %q", out)
	}
	if bytes.Contains(out, []byte("ordinary9876")) || bytes.Contains(out, []byte("abcd1234")) || !bytes.HasPrefix(lines[1], []byte("invalid password=")) {
		t.Fatalf("redaction: %q", out)
	}
}
