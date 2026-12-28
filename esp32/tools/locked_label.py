#!/usr/bin/env python3
"""Inspect or label an attended locked observer. Opening USB can reset the board."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import time

from commission_report import MARKER, reports, unique_object
from provisioning_label import NAME, extract_label, render_qr

ALPHABET = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
SECURITY = "NVF-COMMISSION-SECURITY "
UPDATE = "NVF-UPDATE-STATUS "
SET_FLAGS = ("SECURE_BOOT_EN", "DIS_PAD_JTAG", "DIS_USB_JTAG", "DIS_DOWNLOAD_MANUAL_ENCRYPT",
             "DIS_DOWNLOAD_ICACHE", "DIS_DOWNLOAD_DCACHE", "DIS_DIRECT_BOOT",
             "ENABLE_SECURITY_DOWNLOAD", "WR_DIS_DIS_ICACHE")
CLEAR_FLAGS = ("DIS_USB_SERIAL_JTAG", "DIS_DOWNLOAD_MODE", "SECURE_BOOT_AGGRESSIVE_REVOKE")
MAX_REPLY = 8192


def settle(port):
    # A host can pulse reset when opening even with DTR and RTS requested
    # low. Drain startup diagnostics before querying the application.
    deadline = time.monotonic() + 6
    while time.monotonic() < deadline:
        port.read(4096)


def request(port, command, marker):
    # Never echo a raw device reply or a request into a log or exception.
    time.sleep(0.2)
    port.reset_input_buffer()
    data = (command + "\n").encode("ascii")
    if port.write(data) != len(data):
        raise RuntimeError("short USB write, reconcile before retry")
    deadline = time.monotonic() + 10
    pending = bytearray()
    while time.monotonic() < deadline:
        # Drain bursts promptly. Sealed reports span several kilobytes.
        # A timeout is never a terminator. Never resend a state change.
        size = min(MAX_REPLY - len(pending), max(1, port.in_waiting))
        pending.extend(port.read(size))
        while (end := pending.find(b"\n")) >= 0:
            line = pending[:end].decode("ascii", "replace").strip()
            del pending[:end + 1]
            if line.startswith(("NVF-COMMISSION-ERROR", "NVF-UPDATE-ERROR")):
                raise RuntimeError("device refused service")
            if line.startswith(marker):
                return line
        if len(pending) >= MAX_REPLY:
            raise RuntimeError("oversized USB reply, reconcile before retry")
    raise RuntimeError("USB reply timed out, reconcile before retry")


def check_path(path):
    parent = path.parent.resolve(strict=True)
    if path.is_symlink() or not parent.is_dir() or parent.stat().st_mode & 0o077:
        raise ValueError("use a private label directory with mode 0700")
    if any((p / ".git").exists() for p in (parent, *parent.parents)):
        raise ValueError("keep private labels outside source trees")


def saved(path, name, target):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "r", encoding="ascii") as f:
        info = os.fstat(f.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or info.st_size > 1024:
            raise ValueError("use a private regular label file")
        try:
            record = json.load(f, object_pairs_hook=unique_object)
            payload = record.pop("wifi")
            label = extract_label(payload)
        except (ValueError, AttributeError, KeyError, TypeError):
            raise ValueError("invalid saved label") from None
    if record != target or not payload.startswith("WIFI:") or payload != label.payload or name != label.name:
        raise ValueError("saved label does not match this target")
    return label


def prepare(path, name, target, reuse):
    if reuse:
        return saved(path, name, target)

    password = "".join(secrets.choice(ALPHABET) for _ in range(12))
    label = extract_label(f"WIFI:T:WPA;S:{name};P:{password};;")
    # The operator must still have the exact credential after loss of USB or
    # power between commit and acknowledgment. Never overwrite a capture.
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_EXCL | os.O_CREAT, 0o600), "w") as out:
        json.dump(dict(target, wifi=label.payload), out)
        out.write("\n")
        out.flush()
        os.fsync(out.fileno())
    parent = os.open(path.parent, os.O_RDONLY)
    try:
        os.fsync(parent)
    finally:
        os.close(parent)
    if saved(path, name, target) != label:
        raise RuntimeError("private label failed readback")
    return label


def check_security(efuse, report, boot_keys):
    sealed = report["security"] == 31
    if (efuse["mac"] != report["mcu_mac"] or efuse["SPI_BOOT_CRYPT_CNT"] != 7 or
            efuse["SOFT_DIS_JTAG"] != 7 or efuse["WR_DIS_RD_DIS"] is not sealed or
            report["rd_dis_sealed"] is not sealed or any(efuse[k] is not True for k in SET_FLAGS) or
            any(efuse[k] is not False for k in CLEAR_FLAGS)):
        raise ValueError("unexpected S3 protection settings")
    blocks = efuse["blocks"]
    used = {}
    for i, block in enumerate(blocks):
        if block["unused"] is True:
            continue
        purpose = block["purpose"]
        # S3 purposes 4 and 7 are XTS-AES-128 and Digital Signature HMAC.
        if (type(purpose) is not int or purpose in used or block["unused"] is not False or
                block["write_disabled"] is not True or block["purpose_locked"] is not True or
                block["read_disabled"] is not (purpose in (4, 7))):
            raise ValueError("unexpected S3 key protection")
        used[purpose] = i
    expected = {4, 9, 10, 11}
    if sealed:
        expected.add(7)
    if (len(blocks) != 6 or set(used) != expected or report["key_block"] != used.get(7, -1) or
            report["key_state"] != ("ready" if sealed else "absent")):
        raise ValueError("unexpected key blocks, reconcile before proceeding")
    slots = [blocks[used[i]] for i in (9, 10, 11)]
    if any(slot["revoked"] is not False or not re.fullmatch("[0-9a-f]{64}", slot["digest"]) for slot in slots):
        raise ValueError("missing or revoked Secure Boot key")
    digests = [bytes.fromhex(slot["digest"]) for slot in slots]
    if len(set(digests)) != 3 or hashlib.sha256(b"".join(digests)).hexdigest() != boot_keys:
        raise ValueError("individual Secure Boot digests differ from pin")


def inspect(port, mac, boot_keys):
    if not re.fullmatch("[0-9a-f]{12}", mac) or not re.fullmatch("[0-9a-f]{64}", boot_keys):
        raise ValueError("expected the full base MAC and ordered Secure Boot digest in lowercase hex")
    if boot_keys in ("0" * 64, "f" * 64):
        raise ValueError("missing Secure Boot digest")
    report, = reports(request(port, "commission report", MARKER))
    if (report["mcu_mac"] != mac or report["secure_boot_keys_sha256"] != boot_keys or
            report["security"] not in (15, 31) or report["trust_profile"] != "trusted"):
        raise ValueError("commissioning report differs from the selected locked unit or key set")
    reply = request(port, "commission security", SECURITY)
    try:
        efuse = json.loads(reply[len(SECURITY):], object_pairs_hook=unique_object)
        check_security(efuse, report, boot_keys)
    except (TypeError, KeyError, IndexError, AttributeError) as exc:
        raise ValueError("malformed eFuse report") from exc
    status = request(port, "update status", UPDATE)[len(UPDATE):].split()
    if ("storage_security=31" not in status or "layout=3" not in status or
            not any(s in status for s in ("slot=factory", "slot=ota_0", "slot=ota_1")) or
            (report["security"] == 15 and "slot=factory" not in status)):
        raise ValueError("encrypted storage, layout or application slot mismatch")
    return {"security": report["security"], "efuses": efuse, "update": status}


def install(port, mac, boot_keys, path, *, replace=False, reuse=False, svg=None, prepare_only=False):
    check_path(path)
    if svg:
        check_path(svg)
    inspect(port, mac, boot_keys)
    operation = "replace" if replace else "initial"
    prefix = f"NVF-COMMISSION-LABEL {operation} {mac} "
    reply = request(port, "commission label", "NVF-COMMISSION-LABEL ")
    name = reply.removeprefix(prefix)
    if not NAME.fullmatch(name):
        raise ValueError("wrong label operation, MAC, or setup network")
    label = prepare(path, name, {"mac": mac, "boot_keys": boot_keys, "operation": operation}, reuse)
    if svg:
        render_qr(label.payload, svg)
    if prepare_only:
        return name
    command = f"commission label {operation} {mac} {name} {label.password}"
    if request(port, command, "NVF-COMMISSION-OK ") != "NVF-COMMISSION-OK label":
        raise RuntimeError("unconfirmed label, reconcile before retry")
    return name


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", required=True)
    parser.add_argument("--mac", required=True)
    parser.add_argument("--boot-keys", required=True, help="independently verified ordered digest")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--inspect", action="store_true", help="only check and print nonsecret protection state")
    mode.add_argument("--label", type=Path, help="private JSON record including Wi-Fi QR payload")
    phase = parser.add_mutually_exclusive_group()
    phase.add_argument("--prepare-only", action="store_true", help="save a fresh label for backup without installing it")
    phase.add_argument("--reuse", action="store_true", help="install the saved private record for this target")
    parser.add_argument("--replace", action="store_true", help="replace a lost label in physical service mode")
    parser.add_argument("--qr-svg", type=Path, help="new private SVG, requires qrencode or macOS with Swift")
    args = parser.parse_args()
    if args.inspect and (args.prepare_only or args.reuse or args.replace or args.qr_svg):
        parser.error("inspection cannot install a label")
    import serial
    try:
        with serial.Serial(baudrate=115200, timeout=0.12, write_timeout=2, exclusive=True) as port:
            port.dtr = port.rts = False
            port.port = args.port
            port.open()
            settle(port)
            mac = args.mac.replace(":", "").lower()
            if args.inspect:
                print(json.dumps(inspect(port, mac, args.boot_keys), indent=2))
                return
            name = install(port, mac, args.boot_keys, args.label,
                           replace=args.replace, reuse=args.reuse, svg=args.qr_svg, prepare_only=args.prepare_only)
    except (OSError, RuntimeError, ValueError, subprocess.CalledProcessError) as exc:
        raise SystemExit(f"locked label failed: {exc}") from None
    if args.prepare_only:
        print(f"Label for {name} saved locally only. Verify the backup before installing with --reuse.")
    else:
        print(f"Label installed for {name}. Release BOOT, restart, and verify the saved label on the AP.")


if __name__ == "__main__":
    main()
