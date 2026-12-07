import tempfile
import unittest
from pathlib import Path

from scripts.guards import g_os1_core_isolation


def make_tree(base: Path, files: dict[str, str | bytes]) -> Path:
    for rel, content in files.items():
        path = base / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, bytes):
            path.write_bytes(content)
        else:
            path.write_text(content, encoding="utf-8")
    return base


class CoreIsolationTest(unittest.TestCase):
    def test_core_isolation_rejects_private_dependencies_and_daemon_relay_imports(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = make_tree(Path(directory), {
                "go.mod": (
                    "module github.com/lumenlanai/kite\n"
                    "require (\n github.com/lumenlanai/lumenlan-go v0.9.0\n)\n"
                    "replace github.com/example/lib => ../lib\n"
                ),
                "ext/identity.go": 'package ext\nimport "github.com/gin-gonic/gin"\n',
                "ext/daemonext/enroll.go": (
                    'package daemonext\nimport (\n g "github.com/gin-gonic/gin"\n'
                    ' "github.com/lumenlanai/kite/ext"\n)\n'
                ),
                "relay/localauth/key.go": (
                    'package localauth\nimport "github.com/lumenlanai/lumenlan-go/pkg/jwks"\n'
                    '// import "github.com/lumenlanai/kitecloud/internal/wire"\n'
                ),
                "kit/ids/ids.go": (
                    'package ids\nimport (\n "strings"\n "golang.org/x/time/rate"\n'
                    ' "github.com/lumenlanai/kite/kit/redact"\n "github.com/gin-gonic/gin"\n)\n'
                ),
                "ext/host.go": (
                    'package ext\nimport (\n "context"\n "github.com/gin-gonic/gin"\n'
                    ' n "github.com/lumenlanai/kite/notify"\n'
                    ' "github.com/lumenlanai/kite/journey"\n)\n'
                    'type Host interface {\n Web(c *gin.Context) context.Context\n Notify() n.Store\n}\n'
                    'func helper() journey.Event { return journey.Event{} }\n'
                    'func Ready(ctx context.Context) bool { _ = n.Store(nil); return true }\n'
                ),
                "wire/frame.go": 'package wire\nimport _ "github.com/lumenlanai/kite/ext"\n',
                "mcptools/ext.go": 'package sessiontools\nimport "github.com/lumenlanai/kite/ext/daemonext"\n',
                "kit/edition.go": (
                    'package kit\nfunc check(edition string) bool { return edition != "solo" }\n'
                    'func label() { switch cfg.Edition { case "team": } }\n'
                ),
                "internal/daemon/check.go": (
                    'package main\nfunc branch() { switch mode { case editionSolo, editionTeam: } }\n'
                    'func swapped() bool { return "solo" == configuredDaemonEdition() }\n'
                ),
                "internal/daemon/daemon_compose.go": 'package main\nfunc composeAccount() bool { return edition == editionTeam }\n',
                "internal/daemon/names.go": (
                    'package main\nfunc data(channel string) {\n'
                    '  _ = map[string]string{daemonEditionEnv: string(configuredDaemonEdition())}\n'
                    '  _ = channel == "team" // edition == editionTeam\n'
                    '  _ = "switch cfg.Edition {"\n'
                    '  _ = label(editionTeam) == "text"\n'
                    '}\n'
                ),
                "internal/daemon/edition_test.go": 'package main\nfunc probeEdition() bool { return edition == editionSolo }\n',
            })
            self.assertEqual(
                {v.key for v in g_os1_core_isolation.run(root)},
                {
                    "module-require::github.com/lumenlanai/lumenlan-go",
                    "module-replace",
                    "ext/daemonext/enroll.go::github.com/gin-gonic/gin",
                    "ext/daemonext/enroll.go::github.com/lumenlanai/kite/ext",
                    "relay/localauth/key.go::github.com/lumenlanai/lumenlan-go/pkg/jwks",
                    "kit/ids/ids.go::github.com/gin-gonic/gin",
                    "ext/host.go::signature::github.com/lumenlanai/kite/notify",
                    "wire/frame.go::github.com/lumenlanai/kite/ext",
                    "mcptools/ext.go::github.com/lumenlanai/kite/ext/daemonext",
                    "kit/edition.go::edition-branch", "kit/edition.go::edition-branch#2",
                    "internal/daemon/check.go::edition-branch", "internal/daemon/check.go::edition-branch#2",
                },
            )
