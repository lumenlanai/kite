import json
import tempfile
import unittest
from pathlib import Path

from scripts.guards import g_ar1_agent_names as guard


VENDORS = """package wire
var SupportedVendors = []VendorSpec{
    {Name: "claude", Vendor: "claude-code", Aliases: []string{"claude", "claude-code"}, Bins: []string{"claude"}},
    {Name: "codex", Vendor: "codex", Aliases: []string{"codex"}, Bins: []string{"codex"}},
    {Name: "opencode", Vendor: "opencode", Aliases: []string{"opencode"}, Bins: []string{"opencode"}},
    {Name: "command-code", Vendor: "command-code", Aliases: []string{"cmd"}, Bins: []string{"cmd"}},
}
const ConvTokenBasisClaude = "claude"
"""
REGISTRY = """package daemon
const legacyDefaultAgent = "claude"
const acpProjectionVendor = convproj.VendorClaude
"""


class AgentNamesTest(unittest.TestCase):
    def check_tree(self, overrides):
        sources = {
            guard.ALLOW: json.dumps({"words": {"cmd": "shell"}, "constExclude": {"wire.ConvTokenBasisClaude": "metering"}, "sites": []}),
            "wire/vendors.go": VENDORS,
            "internal/convproj/proj.go": 'package convproj\nconst VendorClaude = "claude-code"\n',
            guard.REGISTRY: REGISTRY,
            "internal/daemon/codex_x.go": 'package daemon\nvar own = "codex"\n',
            "internal/daemon/public.go": "package daemon\n",
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for relative, source in {**sources, **overrides}.items():
                path = root / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(source, encoding="utf-8")
            return guard.run(root)

    def test_public_literals_constants_and_lists(self):
        hits = self.check_tree({"internal/daemon/sub/public.go": """package daemon
if vendor == "codex" {}
var conv = convproj.VendorClaude
var names = "claude,codex"
"""})
        self.assertEqual(len(hits), 3)

    def test_ignores_own_registry_tests_comments_and_exclusions(self):
        hits = self.check_tree({
            "internal/daemon/x_test.go": 'package daemon\nvar a = "codex"\n',
            "internal/daemon/public.go": 'package daemon\n// "codex" convproj.VendorClaude\nvar a = "cmd"\nvar b = wire.ConvTokenBasisClaude\n',
        })
        self.assertEqual(hits, [])

    def test_cross_family_literal_and_daemon_constant(self):
        hits = self.check_tree({
            "internal/daemon/codex_x.go": 'package daemon\nconst own = "codex"\ncase "opencode":\n',
            "internal/daemon/public.go": "package daemon\nvar value = own\n",
        })
        self.assertEqual(len(hits), 2)
        self.assertIn('case "opencode":', hits[0].key)
        self.assertIn("var value = own", hits[1].key)

    def test_registry_names_are_only_rejected_in_comparisons(self):
        hits = self.check_tree({"internal/daemon/public.go": """package daemon
if a == legacyDefaultAgent {}
agent = legacyDefaultAgent
"""})
        self.assertEqual(len(hits), 1)
        self.assertIn("if a == legacyDefaultAgent", hits[0].key)

    def test_empty_token_set_fails_closed(self):
        hits = self.check_tree({"wire/vendors.go": "package wire\n"})
        self.assertEqual([v.key for v in hits], ["g-ar1-empty"])
