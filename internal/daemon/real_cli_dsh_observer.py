#!/usr/bin/python3
"""External test-only stdout observer: forward exact bytes, retain counts/lengths.

argv: locked-dsh absolute-output-json [native arguments...]
Credentials stay in inherited env. Neither env nor argv nor message bodies are logged.
"""
import collections
import json
import os
from pathlib import Path
import subprocess
import sys


def main():
    native, destination, *args = sys.argv[1:]
    output = Path(destination)
    if not output.is_absolute() or not os.path.isabs(native):
        return 2
    output.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    summary = {"json_lines": 0, "blank_lines": 0, "non_object_json_lines": 0,
               "non_json_nonblank_lines": 0, "non_json_lengths": [],
               "length_includes_line_ending": True, "stream_finished": False}
    lengths = collections.Counter()
    temporary = output.with_name(output.name + ".tmp-" + str(os.getpid()))

    def persist():
        summary["non_json_lengths"] = [
            {"bytes": size, "chars": chars, "count": count}
            for (size, chars), count in sorted(lengths.items())]
        fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as target:
            json.dump(summary, target, indent=2)
            target.write("\n")
        os.replace(temporary, output)

    persist()
    child = subprocess.Popen([native] + args, stdin=sys.stdin.buffer,
                             stdout=subprocess.PIPE, stderr=sys.stderr.buffer)
    for line in child.stdout:
        if not line.strip():
            summary["blank_lines"] += 1
        else:
            try:
                parsed = json.loads(line)
                summary["json_lines"] += 1
                if not isinstance(parsed, dict):
                    summary["non_object_json_lines"] += 1
            except (ValueError, UnicodeDecodeError):
                summary["non_json_nonblank_lines"] += 1
                lengths[(len(line), len(line.decode("utf-8", "replace")))] += 1
        persist()
        try:
            sys.stdout.buffer.write(line)
            sys.stdout.buffer.flush()
        except (BrokenPipeError, OSError):
            break
    result = child.wait()
    summary["stream_finished"] = True
    summary["exit_code"] = result
    persist()
    return result


if __name__ == "__main__":
    sys.exit(main())
