#!/usr/bin/env python3
"""Validate P5g go test -json evidence; an ordinary offline PASS is not a gate.

Usage: python3 internal/daemon/real_cli_dsh_gate.py run.jsonl --stage first|full
Only test infrastructure: no credentials, CLI execution, or product state writes.
"""
import argparse
import json
import sys
from pathlib import Path

PREFIX = "TestRealCLI_DSH_"
FIRST = {PREFIX + name for name in (
    "Version", "Handshake", "Prompt", "Cancel", "Resume", "ApprovalReject", "Headless"
)}
FULL = FIRST | {PREFIX + name for name in ("ModelDepth", "MCP", "SwitchModel")}
PACKAGE = "github.com/lumenlanai/kite/internal/daemon"


def validate(lines, stage):
    required = {"first": FIRST, "full": FULL}[stage]
    seen, final, elapsed, reasons = set(), {}, {}, []
    package_pass = False
    for number, line in enumerate(lines, 1):
        try:
            row = json.loads(line)
        except (ValueError, TypeError):
            reasons.append(f"line {number}: invalid go test JSON")
            continue
        if row.get("Package") != PACKAGE:
            continue
        name, action = row.get("Test", ""), row.get("Action")
        if not name:
            if action in ("pass", "fail"):
                package_pass = action == "pass"
            continue
        if not name.startswith(PREFIX):
            continue
        if "DSH real gate disabled" in row.get("Output", ""):
            reasons.append("gate was disabled: offline package PASS is not evidence")
        if action == "run":
            if name in seen:
                reasons.append(f"{name}: duplicate run (use -count=1)")
            seen.add(name)
        if action in ("pass", "fail", "skip"):
            final[name] = action
            elapsed[name] = row.get("Elapsed")
            if action != "pass":
                reasons.append(f"{name}: {action}")
    for name in sorted(required):
        if name not in seen:
            reasons.append(f"{name}: did not run")
        elif final.get(name) != "pass":
            reasons.append(f"{name}: no pass terminal event")
        elif not isinstance(elapsed.get(name), (float, int)):
            reasons.append(f"{name}: missing elapsed time")
    if not package_pass:
        reasons.append("daemon package has no successful terminal event")
    return {
        "passed": not reasons,
        "stage": stage,
        "required": len(required),
        "cases": [{"name": name, "status": final.get(name, "missing"),
                   "elapsed": elapsed.get(name)} for name in sorted(required)],
        "reasons": sorted(set(reasons)),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("jsonl", help="go test -json file, or - for stdin")
    parser.add_argument("--stage", choices=("first", "full"), default="full")
    args = parser.parse_args()
    try:
        if args.jsonl == "-":
            result = validate(sys.stdin, args.stage)
        else:
            with Path(args.jsonl).open(encoding="utf-8") as source:
                result = validate(source, args.stage)
    except OSError as exc:
        parser.exit(1, f"cannot read evidence: {exc}\n")
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0 if result["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
