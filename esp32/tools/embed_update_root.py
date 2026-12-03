#!/usr/bin/env python3
"""Embed only an explicitly supplied public root, matching the selected profile."""
import argparse
import json
from pathlib import Path


def pairs(items):
    result = {}
    for key, value in items:
        if key in result:
            raise ValueError("duplicate metadata key")
        result[key] = value
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("root", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--profile", required=True, choices=("trusted", "open", "test"))
    parser.add_argument("--named", action="store_true", help="use this profile's own C symbol")
    args = parser.parse_args()
    data = args.root.read_bytes()
    if not 0 < len(data) <= 8192:
        raise ValueError("public root must fit the 8 KiB device limit")
    root = json.loads(data, object_pairs_hook=pairs)
    if root["signed"]["_type"] != "root" or root["signed"].get("x_navlisten_profile") != args.profile:
        raise ValueError(f"root does not carry the {args.profile} build profile marker")
    if b"PRIVATE KEY" in data or any("private" in key.get("keyval", {}) for key in root["signed"]["keys"].values()):
        raise ValueError("private material must never be embedded")
    # Byte literals avoid interpreting JSON escapes as C escapes.
    symbol = "nvf_update_root" + ("_" + args.profile if args.named else "")
    args.output.write_text(f"#include <stddef.h>\nconst char {symbol}[] = {{" +
        ",".join(str(byte) for byte in data) + f",0}};\nconst size_t {symbol}_length = sizeof {symbol} - 1;\n")


if __name__ == "__main__":
    main()
