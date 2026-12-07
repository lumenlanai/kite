package relaytest

import (
	"regexp"
	"testing"
)

func SoloSetupCode(t *testing.T, output string) string {
	t.Helper()
	pattern := `^云鸢设置码：([0-9a-f]+)（首次打开网页设置管理员时填写，设置完成后失效）
Kite setup code: ([0-9a-f]+) \(enter it when you first open the web page to set up the admin; it stops working once setup is done\)
`
	match := regexp.MustCompile(pattern).FindStringSubmatch(output)
	if match == nil || match[1] != match[2] {
		t.Fatal("expected the same setup code in both startup messages")
	}
	return match[1]
}
