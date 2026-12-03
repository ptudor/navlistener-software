#!/usr/bin/env python3
"""Install an authorized common application on an Open layout-3 receiver over USB."""
import argparse
import hashlib
import io
import os
from pathlib import Path
import re
import struct
import sys
import zlib

SECTOR = 4096
ERASED = 0xffffffff
NEW, PENDING, VALID, INVALID, ABORTED = range(5)
TABLE_OFFSET = 0x10000


def selection(data):
    """Return the active OTA slot, next sequence and inactive selector sector."""
    candidates = []
    for index in (0, 1):
        entry = data[index * SECTOR:index * SECTOR + 32]
        if entry == b"\xff" * 32:
            continue
        seq, state, crc = struct.unpack("<I20xII", entry)
        if not 0 < seq < ERASED or crc != zlib.crc32(entry[:4], ERASED):
            raise ValueError("damaged OTA selection; inspect the boot state before flashing")
        if state in (INVALID, ABORTED):
            continue
        if state not in (NEW, PENDING, VALID, ERASED):
            raise ValueError("unrecognized OTA state")
        candidates.append((seq, index, state))
    if not candidates:
        return "factory", 1, 0
    seq, index, state = max(candidates)
    if state in (NEW, PENDING):
        raise ValueError("the existing OTA trial must finish before a USB update")
    if seq >= ERASED - 1 or (len(candidates) == 2 and candidates[0][0] == candidates[1][0]):
        raise ValueError("ambiguous or exhausted OTA sequence")
    return f"ota_{(seq - 1) % 2}", seq + 1, 1 - index


def trial_entry(seq):
    sector = bytearray(b"\xff" * SECTOR)
    struct.pack_into("<I", sector, 0, seq)
    struct.pack_into("<II", sector, 24, NEW, zlib.crc32(sector[:4], ERASED))
    return bytes(sector)


def descriptor(data):
    if (len(data) < 304 or data[0] != 0xe9 or data[12:14] != b"\x09\0" or
            data[32:36] != bytes.fromhex("3254cdab") or data[80:112].split(b"\0", 1)[0] != b"navfeeder-esp"):
        raise ValueError("the selected partition does not contain a NavListen ESP32-S3 application")
    return data[48:80].split(b"\0", 1)[0].decode("ascii")


def read_back(chip, address, length):
    chunk = 64 * 1024
    return b"".join(chip.read_flash(address + offset, min(chunk, length - offset))
                    for offset in range(0, length, chunk))


def program(chip, address, data, *, existing=None):
    if address % SECTOR or not data or len(data) % SECTOR:
        raise ValueError("USB writes must consist of whole flash sectors")

    def write(start, payload):
        packed = zlib.compress(payload)
        chip.flash_defl_begin(len(payload), len(packed), start)
        block = chip.FLASH_WRITE_SIZE
        for offset in range(0, len(packed), block):
            chip.flash_defl_block(packed[offset:offset + block], offset // block, timeout=30)
        chip.flash_defl_finish(reboot=False, timeout=30)

    if existing is None:
        write(address, data)
        actual = read_back(chip, address, len(data))
    else:
        actual = existing
    if actual == data:
        return
    if len(actual) == len(data):
        # A partially programmed sector can survive an otherwise successful USB
        # transfer. Repair each affected sector once, then compare the entire slot.
        for offset in range(0, len(data), SECTOR):
            expected = data[offset:offset + SECTOR]
            if actual[offset:offset + SECTOR] != expected:
                chip.erase_region(address + offset, SECTOR)
                write(address + offset, expected)
        if read_back(chip, address, len(data)) == data:
            return
    raise ValueError(f"USB flash readback failed at {address:#x}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", required=True)
    parser.add_argument("--mac", required=True, help="ESP32 base MAC from the unit's commissioning report")
    parser.add_argument("--image", required=True, type=Path)
    parser.add_argument("--public-key", required=True, type=Path, help="approved common firmware RSA public key")
    parser.add_argument("--sha256", required=True, help="application SHA-256 in the authorized release manifest")
    args = parser.parse_args()
    mac = args.mac.replace(":", "").lower()
    if not re.fullmatch(r"[0-9a-f]{12}", mac):
        raise ValueError("expected a 6-byte ESP32 base MAC")
    image = args.image.read_bytes()
    if hashlib.sha256(image).hexdigest() != args.sha256.lower():
        raise ValueError("application SHA-256 differs from the authorized release")
    version = descriptor(image)
    if (len(image) > 0x400000 or len(image) % 65536 != SECTOR or
            image[288:304] != b"NVFOTA1\0\x02\x00\x01\x00\x03\0\0\0" or
            image[-SECTOR:-SECTOR + 4] != b"\xe7\x02\0\0" or
            image[-SECTOR + 1216:] != b"\xff" * (SECTOR - 1216)):
        raise ValueError("expected a universal field application with one Secure Boot v2 RSA signature")
    import espsecure
    import esptool
    with args.public_key.open("rb") as key:
        espsecure.verify_signature_v2(argparse.Namespace(hsm=False, keyfile=key, datafile=io.BytesIO(image)))

    sys.path.insert(0, str(Path(os.environ["IDF_PATH"]) / "components/partition_table"))
    import gen_esp32part as gen
    gen.offset_part_table = TABLE_OFFSET
    table = gen.PartitionTable.from_csv((Path(__file__).resolve().parents[1] / "partitions-s3.csv").read_text())
    expected_table = table.to_binary()
    rom = esptool.detect_chip(args.port, 115200)
    try:
        if rom.CHIP_NAME != "ESP32-S3" or bytes(rom.read_mac()).hex() != mac:
            raise ValueError("USB chip identity differs from the selected receiver")
        if rom.get_secure_boot_enabled() or rom.get_flash_encryption_enabled():
            raise ValueError("USB installation requires Open hardware with Secure Boot and flash encryption off")
        chip = rom.run_stub()
        chip.change_baud(460800)
        chip.flash_spi_attach(0)
        detected = esptool.detect_flash_size(chip)
        if not detected or esptool.flash_size_bytes(detected) < 16 * 1024 * 1024:
            raise ValueError("layout-3 USB installation requires at least 16 MiB of flash")
        chip.flash_set_parameters(esptool.flash_size_bytes(detected))
        if chip.read_flash(TABLE_OFFSET, len(expected_table)) != expected_table:
            raise ValueError("the receiver does not have the supported layout-3 partition table")
        otadata = table["otadata"]
        original = chip.read_flash(otadata.offset, otadata.size)
        active, seq, selector = selection(original)
        header = chip.read_flash(table[active].offset, 320)
        running = descriptor(header)
        if header == image[:320] and chip.read_flash(table[active].offset, len(image)) == image:
            print(f"{version} already verified in {active}.")
            return
        dest = table[f"ota_{(seq - 1) % 2}"]
        if len(image) > dest.size or dest.name == active:
            raise ValueError("the signed image does not fit an inactive slot")
        print(f"Installing {version} in {dest.name}. Current application {running} in {active}.", flush=True)
        existing = None
        if chip.read_flash(dest.offset, 320) == image[:320]:
            # Resume an interrupted installation of this exact build. Each
            # byte is still checked before writing the trial selector.
            existing = read_back(chip, dest.offset, len(image))
        program(chip, dest.offset, image, existing=existing)
        sector = trial_entry(seq)
        program(chip, otadata.offset + selector * SECTOR, sector)
        print("Application verified and selected for a trial boot. Check the reported version and confirmation after reboot.")
    finally:
        rom.hard_reset()
        rom._port.close()


if __name__ == "__main__":
    try:
        main()
    except (ImportError, KeyError, OSError, ValueError) as exc:
        raise SystemExit(str(exc)) from None
