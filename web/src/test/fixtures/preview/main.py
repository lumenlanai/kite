import sys


def main() -> int:
    for name in sys.argv[1:]:
        print(name)
    return 0
