"""Prepare or verify the two discovery sources used by the host board test."""

import hashlib
from pathlib import Path
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parents[1]
URL = "https://github.com/ptudor/esp32-hardware-discovery.git"
REV = "e701756bf22fdf4f5fb441e23362ca8d63ccf8bc"
SOURCES = {
    "include/esp_hardware_discovery.h": "9550f964da624c969727c2ac1afd8050e005964cd3d1bc0614d28157eab39145",
    "src/intsat_boards.c": "f00b8d4295a6c57a72e462cacf6ef14e1054c053fba2e08b8efca38f6b9cb813",
}


def verify(directory):
    for name, expected in SOURCES.items():
        path = directory / name
        if not path.is_file() or hashlib.sha256(path.read_bytes()).hexdigest() != expected:
            sys.exit(f"Missing or mismatched {path} for discovery {REV}. "
                     "Run make -C esp32 host-deps or set DISCOVERY_DIR to a matching component.")


def prepare():
    target = ROOT / "build/host-discovery"
    target.parent.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
        subprocess.run(["git", "init", "-q", tmp], check=True)
        subprocess.run(["git", "-C", tmp, "fetch", "--depth=1", URL, REV], check=True)
        subprocess.run(["git", "-C", tmp, "checkout", REV, "--", *SOURCES], check=True)
        verify(Path(tmp))
        for name in SOURCES:
            dest = target / name
            dest.parent.mkdir(parents=True, exist_ok=True)
            (Path(tmp) / name).replace(dest)


if __name__ == "__main__":
    if f"    version: {REV}" not in (ROOT / "main/idf_component.yml").read_text().splitlines():
        sys.exit("Update the host discovery revision and source hashes to match the firmware pin.")
    if sys.argv[1:] == ["--prepare"]:
        prepare()
    else:
        verify(Path(sys.argv[1]))
