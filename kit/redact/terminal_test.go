package redact

import (
	"bytes"
	"testing"
)

func TestTerminalMasksKnownSecretForms(t *testing.T) {
	secrets := map[string]string{
		"sk":       "sk-proj-CANARY0123456789abcdefghij",
		"ghp":      "ghp_CANARY0123456789abcdefghijklmnopqrstuv",
		"aws":      "AKIACANARY0123456789",
		"jwt":      "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJjYW5hcnkifQ.CANARYsignature0123",
		"password": "password=CANARYhunter2secret",
	}
	for name, secret := range secrets {
		screen := "\x1b[2J\x1b[H$ echo \x1b[32m" + secret + "\x1b[0m\r\nnext line\r\n"
		got := Terminal([]byte(screen))
		if bytes.Contains(got, []byte("CANARY")) {
			t.Errorf("%s: 屏幕里还有原文: %q", name, got)
		}
		if !bytes.HasPrefix(got, []byte("\x1b[2J\x1b[H$ echo ")) || !bytes.HasSuffix(got, []byte("\x1b[0m\r\nnext line\r\n")) {
			t.Errorf("%s: 转义序列被改动: %q", name, got)
		}
	}
}
