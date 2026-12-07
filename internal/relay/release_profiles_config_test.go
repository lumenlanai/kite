package relay

import (
	"strings"
	"testing"
)

func TestReleaseProfilesScriptSource(t *testing.T) {
	for _, tc := range []struct {
		name, fields, wantPath string
		invalid                bool
	}{
		{name: "path", fields: `,"scriptPath":"scripts/release-prod.sh"`, wantPath: "scripts/release-prod.sh"},
		{name: "omitted"},
		{name: "ignored_old_pin", fields: `,"scriptSha256":{"unexpected":"shape"}`},
		{name: "path_and_ignored_old_pin", fields: `,"scriptPath":"release.sh","scriptSha256":"invalid"`, wantPath: "release.sh"},
		{name: "parent_segment", fields: `,"scriptPath":"scripts/../release.sh"`, invalid: true},
		{name: "absolute", fields: `,"scriptPath":"/scripts/release.sh"`, invalid: true},
		{name: "query", fields: `,"scriptPath":"release.sh?ref=main"`, invalid: true},
		{name: "whitespace", fields: `,"scriptPath":" release.sh"`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KITE_RELAY_RELEASE_PROFILES", `[{"owner":"owner","product":"kite","machine":"m-release","entry":"kite"`+tc.fields+`}]`)
			settings, err := loadReleaseSettings()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), `"kite"`) {
					t.Fatalf("expected a path error naming the product, got %v", err)
				}
				return
			}
			if err != nil || len(settings.profiles) != 1 || settings.profiles[0].ScriptPath != tc.wantPath {
				t.Fatalf("expected a release profile with scriptPath %q: %v", tc.wantPath, err)
			}
		})
	}
}
