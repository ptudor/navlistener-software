#!/usr/bin/env python3
"""Offline inspection of one S3 factory baseline. Never connects to a board or signs data."""
import argparse
import contextlib
import hashlib
import io
import json
from pathlib import Path

import espsecure
from esptool import FatalError
from esptool.bin_image import ESP32S3FirmwareImage

import production_profile

# Fully generated layout 3, including the IDF partition-table MD5 and padding.
TABLE_SHA256 = "8fcbbca16ea2f10e69fdfd4961438e4e1a87c643e638eaf0d015842985a69011"
BLOCK = 1216
SECTOR = 4096


def digest(data):
    return hashlib.sha256(data).hexdigest()


def check_build(build, root, expected_root):
    cfg = build / "sdkconfig"
    production_profile.verify(cfg)
    production_profile.check_defaults(cfg, Path(__file__).resolve().parents[1] / "sdkconfig.defaults.production")
    # Also check the actual second-stage subproject, which can be stale.
    boot = json.loads((build / "bootloader/config/sdkconfig.json").read_bytes())
    for symbol, value in production_profile.REQUIRED.items():
        if symbol.startswith(("CONFIG_SECURE_", "CONFIG_BOOTLOADER_", "CONFIG_PARTITION_TABLE_")):
            expected = True if value == "y" else json.loads(value) if value.startswith('"') else int(value, 0)
            actual = boot.get(symbol.removeprefix("CONFIG_"))
            if type(actual) is not type(expected) or actual != expected:
                raise ValueError(f"bootloader configuration mismatch: {symbol}")
    for symbol in production_profile.FORBIDDEN:
        if boot.get(symbol.removeprefix("CONFIG_")):
            raise ValueError(f"unsafe bootloader setting: {symbol}")

    table = (build / "partition_table/partition-table.bin").read_bytes()
    ota = (build / "ota_data_initial.bin").read_bytes()
    if digest(table) != TABLE_SHA256 or ota != b"\xff" * 8192:
        raise ValueError("unexpected layout or nonblank OTA selection")
    if not 0 < len(root) <= 8192 or digest(root) != expected_root:
        raise ValueError("field root differs from the independent pin")
    metadata = json.loads(root)["signed"]
    if metadata["_type"] != "root" or metadata["x_navlisten_profile"] != "field":
        raise ValueError("a public field root is required")
    loader = (build / "bootloader/bootloader.bin").read_bytes()
    app = (build / "navfeeder-esp.bin").read_bytes()
    if app[288:304] != b"NVFOTA1\x00\x02\x00\x01\x00\x03\x00\x00\x00" or app.count(root) != 1:
        raise ValueError("wrong universal application marker or embedded field root")
    for data, limit in ((loader, 0x10000), (app, 0x400000)):
        if not data or len(data) % SECTOR or len(data) + SECTOR > limit:
            raise ValueError("unsigned image size or padding")
        img = ESP32S3FirmwareImage(io.BytesIO(data))
        tail = data[img.data_length + 32:]
        if (img.chip_id != 9 or img.checksum != img.calculate_checksum() or not img.append_digest or
                img.calc_digest != img.stored_digest or len(tail) >= SECTOR or tail.strip(b"\xff")):
            raise ValueError("S3 image checksum, digest or trailing data")
    return loader, table, ota, app


def ordered_keys(public, pin):
    if len(public) != 3:
        raise ValueError("three public keys required")
    ids = []
    for path in public:
        pem = path.read_bytes()
        if not pem.startswith(b"-----BEGIN PUBLIC KEY-----"):
            raise ValueError("provide only public PEM files")
        # Use the same binary key representation as espsecure digest-sbv2-public-key.
        ids.append(espsecure._digest_sbv2_public_key(io.BytesIO(pem)))
    if len(set(ids)) != 3 or digest(b"".join(ids)) != pin:
        raise ValueError("duplicate key or wrong ordered Secure Boot digest")
    return ids


def check_signatures(unsigned, signed, public, ids):
    if len(signed) != len(unsigned) + SECTOR or signed[:-SECTOR] != unsigned:
        raise ValueError("signed payload differs from the checked build")
    sector = signed[-SECTOR:]
    if sector[3 * BLOCK:].strip(b"\xff"):
        raise ValueError("unexpected data after signatures")
    for i, (path, key_id) in enumerate(zip(public, ids, strict=True)):
        block = sector[i * BLOCK:(i + 1) * BLOCK]
        if (block[:4] != b"\xe7\x02\x00\x00" or hashlib.sha256(block[36:812]).digest() != key_id
                or block[1200:] != bytes(16)):
            raise ValueError(f"unexpected RSA signature block in slot {i}")
        # Verify each block in isolation. A verifier accepting any of the three
        # on the complete image could miss a bad recovery signature.
        with path.open("rb") as key, contextlib.redirect_stdout(io.StringIO()):
            espsecure.verify_signature_v2(False, None, key, io.BytesIO(unsigned + block.ljust(SECTOR, b"\xff")))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--build", required=True, type=Path)
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--root-sha256", required=True)
    parser.add_argument("--public", required=True, nargs=3, type=Path, metavar=("ACTIVE", "ROTATION", "RECOVERY"))
    parser.add_argument("--boot-keys", required=True, help="independently pinned SHA-256 of three ordered binary digests")
    parser.add_argument("--bootloader", type=Path, help="signed bootloader")
    parser.add_argument("--app", type=Path, help="signed factory app")
    parser.add_argument("--unsigned-review", action="store_true", help="only inspect inputs before external signing")
    args = parser.parse_args()
    if (args.unsigned_review and (args.app or args.bootloader)) or (
            not args.unsigned_review and not (args.app and args.bootloader)):
        parser.error("supply both signed files or explicitly request --unsigned-review")
    loader, table, ota, app = check_build(args.build, args.root.read_bytes(), args.root_sha256)
    ids = ordered_keys(args.public, args.boot_keys)
    if not args.unsigned_review:
        signed_loader, signed_app = args.bootloader.read_bytes(), args.app.read_bytes()
        check_signatures(loader, signed_loader, args.public, ids)
        check_signatures(app, signed_app, args.public, ids)
        loader, app = signed_loader, signed_app
    print(json.dumps({
        "inspection": "unsigned inputs only" if args.unsigned_review else "three signatures verified on each image",
        "secure_boot_keys_sha256": args.boot_keys, "key_digests": [item.hex() for item in ids],
        "field_root_sha256": args.root_sha256,
        "images": {name: {"size": len(data), "sha256": digest(data)}
                   for name, data in (("bootloader", loader), ("layout", table), ("otadata", ota), ("factory", app))},
    }, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (OSError, KeyError, ValueError, FatalError) as err:
        raise SystemExit(f"baseline rejected: {err}") from None
