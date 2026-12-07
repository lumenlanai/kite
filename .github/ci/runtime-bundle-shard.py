import argparse
from pathlib import Path

from tools.dshbundle import runtime


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--platform", required=True)
    parser.add_argument("--job-total", type=int, required=True)
    parser.add_argument("--lock", type=Path, required=True)
    parser.add_argument("--work", type=Path, required=True)
    parser.add_argument("--node-root", type=Path, required=True)
    parser.add_argument("--cache", type=Path, required=True)
    parser.add_argument("--write", action="store_true")
    args = parser.parse_args()

    lock = runtime.read_json(args.lock)
    platforms = set(runtime.PLATFORMS)
    if (
        len(platforms) != args.job_total
        or set(lock["bundle"]["platforms"]) != platforms
        or set(lock["bundleIndex"]) != platforms
    ):
        raise ValueError("bundle lock and CI matrix must cover all runtime platforms")

    tree = runtime.read_json(runtime.ROOT / "lib/agents/dsh.package-lock.json")
    platform = args.platform
    # The shared builder iterates its platform map. Run only this job's platform.
    runtime.PLATFORMS = {platform: runtime.PLATFORMS[platform]}
    generated = runtime.build(lock, tree, args.work, args.node_root, args.cache, args.write)

    if args.write:
        lock["bundle"]["platforms"].update(generated)
        runtime.write_json(args.lock, lock)
    elif generated != {platform: lock["bundle"]["platforms"][platform]}:
        raise ValueError(f"{platform} generated metadata differs from the lock")

    runtime.write_json(args.work / "bundle-metadata.json", generated)


if __name__ == "__main__":
    main()
