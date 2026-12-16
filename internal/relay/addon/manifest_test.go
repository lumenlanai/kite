package addon_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

// C12 validates the construction-time rules and the exposed-name guard used by relay.
func TestManifestContract(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, prefix, extra, risk string
		err                                 error
		field                               string
	}{
		{name: "valid", extra: `,"risk":"read"`, risk: "read"},
		{name: "major", protocol: "2.0", err: addon.ErrProtocolUnsupported},
		{name: "minor", protocol: "1.1", err: addon.ErrProtocolUnsupported},
		{name: "default risk", risk: "unrated"},
		{name: "reserved prefix", prefix: "get", field: "toolPrefix"},
		{name: "registered name", prefix: "vellum", err: addon.ErrPrefixTaken},
		{name: "missing cost preview", extra: `,"risk":"cost"`, field: "tools.read.previewTool"},
		{name: "call deadline", extra: `,"timeoutSec":46`, field: "tools.read.timeoutSec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, protocol := tc.prefix, tc.protocol
			if prefix == "" {
				prefix = "mosaic"
			}
			if protocol == "" {
				protocol = "1.0"
			}
			plugin := fmt.Sprintf(`{
				"name":"mosaic","version":"1.0.0",
				"extensions":{"com.lumenlan.kite":{
					"protocol":%q,"toolPrefix":%q,"displayName":{"en":"Mosaic"},"category":"other",
					"tools":{"read":{"label":{"en":"Read"}%s}}
				}}
			}`, protocol, prefix, tc.extra)
			mcp := `{"mcpServers":{"mosaic":{"type":"stdio","command":"${PLUGIN_ROOT}/bin/server"}}}`
			manifest, err := addon.Parse([]byte(plugin), []byte(mcp))
			if err == nil {
				err = addon.CheckPrefix(manifest, func(s string) bool { return s == "vellum_read" },
					func(string) *addon.PrefixConflict { return nil })
			}
			if tc.field != "" {
				var invalid *addon.InputError
				if !errors.As(err, &invalid) || invalid.Field != tc.field {
					t.Fatalf("want invalid field %q, got %v", tc.field, err)
				}
				return
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("want %v, got %v", tc.err, err)
			}
			if err == nil {
				tool := manifest.Tools["read"]
				if tool.Risk != tc.risk || tool.TimeoutSec != addon.DefaultTimeoutSec {
					t.Fatalf("unexpected tool defaults: risk=%q timeoutSec=%d", tool.Risk, tool.TimeoutSec)
				}
			}
		})
	}
}
