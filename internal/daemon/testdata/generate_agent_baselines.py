"""Extract the original agent baselines from a Linux CI recording job log.

The original capture ran at 5a8d99f7b24867af221df0d005ea44e4e5c1c0ec
before the daemon tables moved, in CI run 47059431017.
When recapturing vendor_branch_baseline.json, remove internal/daemon/ entries.
"""

import base64
import gzip
import json
import re
import sys
from pathlib import Path


FIXTURES = ("agent_rows_golden.json", "vendor_branch_baseline.json", "agent_capabilities.json")
RECORD = re.compile(r"AGENT_BASELINE ([a-z_.]+) ([0-9]+) ([A-Za-z0-9+/=]+)$")


def decode_fixtures(lines):
    chunks = {name: {} for name in FIXTURES}
    for line in lines:
        match = RECORD.search(line.rstrip())
        if not match:
            continue
        name, position, data = match.groups()
        if name not in chunks:
            continue
        index = int(position)
        old = chunks[name].setdefault(index, data)
        if old != data:
            raise ValueError(f"{name}: conflicting data at offset {index}")

    fixtures = {}
    for name, parts in chunks.items():
        end = 0
        for start, data in sorted(parts.items()):
            if start != end:
                raise ValueError(f"{name}: missing chunk at offset {end}")
            end += len(data)
        if end == 0:
            continue
        encoded = "".join(data for _, data in sorted(parts.items()))
        body = gzip.decompress(base64.b64decode(encoded, validate=True))
        json.loads(body)
        fixtures[name] = body
    if not fixtures:
        raise ValueError("no capture found")
    return fixtures


if __name__ == "__main__":
    destination = Path(__file__).resolve().parent
    for fixture, content in decode_fixtures(sys.stdin).items():
        (destination / fixture).write_bytes(content)
