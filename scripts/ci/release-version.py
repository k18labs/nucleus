#!/usr/bin/env python3
"""Validate stable nucleus release tags used in archive and OCI names."""

import re
import sys

STABLE_TAG = re.compile(r"^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")


def valid_release_tag(value: str) -> bool:
    return STABLE_TAG.fullmatch(value) is not None


def main(argv: list[str]) -> int:
    if len(argv) != 2 or not valid_release_tag(argv[1]):
        print("release tag must be stable vMAJOR.MINOR.PATCH without leading zeroes", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
