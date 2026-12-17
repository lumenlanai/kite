"""Keep the SDK manifest rules in sync and enforce relay's plugin boundary."""

from pathlib import Path

from scripts.guards.core import Gate, Violation, tracked_files
from scripts.guards.g_os1_core_isolation import imports, under

CORE_RULES = "internal/relay/addon/manifest_rules.go"
SDK_RULES = "pluginsdk/manifest/rules.go"
SDK_SERVER = "github.com/lumenlanai/kite/pluginsdk/server"


def run(root: Path) -> list[Violation]:
    findings = []
    core, sdk = root / CORE_RULES, root / SDK_RULES
    if not core.is_file() or not sdk.is_file():
        findings.append(Violation(SDK_RULES, "Core and SDK manifest rules must both exist"))
    else:
        core_package, _, core_body = core.read_bytes().partition(b"\n")
        sdk_package, _, sdk_body = sdk.read_bytes().partition(b"\n")
        if core_package != b"package addon" or sdk_package != b"package manifest" or core_body != sdk_body:
            findings.append(Violation(SDK_RULES, "Core and SDK manifest rules differ"))

    for file in tracked_files(root):
        if not file.startswith("internal/relay/") or not file.endswith(".go"):
            continue
        path = root / file
        if not path.is_file():
            continue
        source = path.read_text(encoding="utf-8")
        if not file.endswith("_test.go") and "vellumcloud" in source:
            findings.append(Violation(file, "Fixture plugin name appears in relay production code"))
        for imported, line in imports(source):
            if under(imported, SDK_SERVER):
                findings.append(Violation(file, f"{file}:{line} imports the plugin SDK server"))
                break
    return findings


GATE = Gate(
    "G-ADDON", "插件清单副本与 relay 导入边界",
    ("internal/relay/*", SDK_RULES),
    run, baseline=False,
)
