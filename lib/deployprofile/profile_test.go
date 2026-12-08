package deployprofile

import (
	"strings"
	"testing"
)

func TestProfileValidate(t *testing.T) {
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const global = `{"schema":1,"name":"global","region":"global","artifactForbid":["lumenlan.com"],"daemon":{"releaseBase":"https://dl.lumenlan.net/kite","releasePublicKey":"` + key + `"},"relay":{"sshEgressCidrs":["192.0.2.1/32"]},"web":{}}`
	const team = `{"schema":1,"name":"team","region":"private","artifactForbid":[],"daemon":{"releasePublicKey":"` + key + `"},"relay":{},"web":{}}`
	cases := []struct {
		name, input, field string
	}{
		{"global", global, ""},
		{"team key without base", team, ""},
		{"unknown", strings.Replace(global, `"schema":1`, `"schema":1,"unknown":true`, 1), "unknown"},
		{"http", strings.Replace(global, "https:", "http:", 1), "daemon.releaseBase"},
		{"missing key", strings.Replace(global, key, "", 1), "daemon.releasePublicKey"},
		{"unknown web key", strings.Replace(global, `"web":{}`, `"web":{"bad":1}`, 1), "web.bad"},
		{"forbidden domain", strings.Replace(global, "dl.lumenlan.net", "dl.lumenlan.com", 1), "artifactForbid"},
		{"forbidden mixed case", strings.Replace(global, "dl.lumenlan.net", "dl.LUMENLAN.COM", 1), "artifactForbid"},
	}
	for _, region := range []string{"cn", "global"} {
		for _, source := range []string{
			`[]`,
			`["192.0.2.1/32","192.0.2.2/32","192.0.2.3/32","192.0.2.4/32","192.0.2.5/32"]`,
			`["192.0.2.1"]`,
			`["2001:db8::/32"]`,
		} {
			input := strings.ReplaceAll(global, `"global"`, `"`+region+`"`)
			input = strings.Replace(input, `["192.0.2.1/32"]`, source, 1)
			cases = append(cases, struct{ name, input, field string }{region + "/" + source, input, "relay.sshEgressCidrs"})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.input))
			if tc.field == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("Parse error = %v, want %q", err, tc.field)
			}
		})
	}
}
