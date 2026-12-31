#!/usr/bin/env python3
"""Pair through the setup AP and manage authenticated firmware updates."""
import argparse
import datetime
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import secrets
import time
import urllib.error
import urllib.parse
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise ValueError("device redirects are refused")


def device_url(device):
    parsed = urllib.parse.urlsplit("http://" + device)
    if not parsed.hostname or parsed.username or parsed.password or parsed.path or parsed.query or parsed.fragment:
        raise ValueError("device must be a hostname or IP address, optionally followed by :port")
    return "http://" + device


def exchange(device, path, data=None, headers=None, *, method=None, timeout=10):
    request = urllib.request.Request(device_url(device) + path, data=data, headers=headers or {}, method=method)
    # Pairing credentials must go directly to the protected AP, never a proxy
    # selected by a workstation environment variable or an HTTP redirect.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with opener.open(request, timeout=timeout) as response:
        body = response.read(8193)
        if len(body) > 8192:
            raise ValueError("oversized device response")
        return body


def read_key(path, create=False):
    path = Path(path)
    if create and not path.exists():
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w") as out:
            out.write(secrets.token_hex(32) + "\n")
    if os.name != "nt" and path.stat().st_mode & 0o077:
        raise ValueError("key file must be private (chmod 600)")
    text = path.read_text().strip()
    if not re.fullmatch(r"[0-9a-f]{64}", text):
        raise ValueError("key file must contain 64 lowercase hexadecimal characters")
    return bytes.fromhex(text)


def update_body(image, url):
    if not url.startswith("https://") or len(url) >= 768 or any(
        ord(c) <= 32 or ord(c) >= 127 or c in "@#\\" for c in url
    ):
        raise ValueError("firmware URL must be HTTPS without credentials, fragments or whitespace")
    parsed = urllib.parse.urlsplit(url)
    if not parsed.hostname:
        raise ValueError("firmware URL has no hostname")
    data = Path(image).read_bytes()
    if not 304 <= len(data) <= 0x400000 or data[0] != 0xe9 or data[12:14] != b"\x09\x00":
        raise ValueError("expected an ESP32-S3 app binary fitting the 4 MiB OTA slot")
    # Byte 297 names the board: 0 the universal image, or a CAT_INTSAT ID (1 NEO, 2 ZED/X20,
    # 3 MAX) for a test image. A device refuses another board's image; the universal image
    # fits every board.
    marker = data[288:304]
    if marker[:9] != b"NVFOTA1\0\x02" or marker[9] not in (0, 1, 2, 3) or marker[10:] != b"\x01\x00\x03\x00\x00\x00":
        raise ValueError("image lacks the board/rollback marker or enables manufacturing writes")
    return (hashlib.sha256(data).hexdigest() + "\n" + url).encode("ascii")


def authorization(key, nonce, body, domain=b"navfeeder-ota-v1\n"):
    if not isinstance(nonce, str) or not re.fullmatch(r"[0-9a-f]{64}", nonce):
        raise ValueError("invalid device challenge")
    message = domain + nonce.encode("ascii") + b"\n" + body
    return hmac.new(key, message, hashlib.sha256).hexdigest()


def device_object(body, what):
    """Decode a device reply that must be a JSON object. The device is untrusted input (another
    unit, a captive portal on the setup AP, a partial firmware), so its shape is checked once
    here and a surprise is a message, not a traceback."""
    try:
        value = json.loads(body)
    except ValueError:
        raise ValueError(f"{what}: the device reply is not JSON") from None
    if not isinstance(value, dict):
        raise ValueError(f"{what}: the device reply is not a JSON object")
    return value


# The fields print_journal reads from every row, and the extra ones per event.
JOURNAL_FIELDS = ("utc", "event", "time_source", "boot", "uptime_ms", "firmware", "reset_reason", "flags", "dropped")
RECEPTION_FIELDS = ("alarm_mask", "valid_mask", "observed", "expected", "expectation_id")
POWER_FIELDS = ("joint_alarm_mask", "local_alarm_mask", "remote_alarm_mask", "model_conflict_mask", "expectation_id")


def journal_row(row):
    if not isinstance(row, dict):
        raise ValueError("invalid journal page: a record is not a JSON object")
    event = row.get("event")
    extra = RECEPTION_FIELDS if event == 9 else POWER_FIELDS if event == 10 else ()
    missing = [key for key in JOURNAL_FIELDS + extra if key not in row]
    if missing:
        raise ValueError("invalid journal page: a record lacks " + ", ".join(missing))
    if "boot_id" in row or "fault_streak" in row:
        boot_id, streak = row.get("boot_id"), row.get("fault_streak")
        if (event != 1 or not isinstance(boot_id, str) or not re.fullmatch(r"[0-9a-f]{32}", boot_id)
                or type(streak) is not int or not 0 <= streak <= 255):
            raise ValueError("invalid journal boot evidence")
    if event == 13:
        row = dict(row, network=network_summary(row.get("network_summary")))
    return row


def network_summary(value):
    """Decode the bounded, reboot-surviving network journal summary."""
    if not isinstance(value, str) or len(value) != 224:
        raise ValueError("invalid network summary")
    try:
        b = bytes.fromhex(value)
    except ValueError as exc:
        raise ValueError("invalid network summary") from exc
    if len(b) != 112 or b[0] != 1:
        raise ValueError("unsupported network summary")
    names = ("wifi_disconnects", "wifi_associations", "ethernet_link_ups", "ethernet_link_downs",
             "wifi_address_events", "ethernet_address_events", "ip_losses", "connect_attempts",
             "collector_connections", "collector_disconnects", "dns_failures", "tcp_failures",
             "tls_failures", "handshake_failures", "ack_stalls", "read_failures", "write_failures")
    number = lambda start, size, signed=False: int.from_bytes(b[start:start+size], "big", signed=signed)
    valid = number(108, 2)
    return {"flags": b[1], "default_interface": b[2], "socket_interface": b[3],
            "rssi_dbm": number(4, 1, True) if valid & 1 else None,
            "minimum_rssi_dbm": number(5, 1, True) if valid & 2 else None,
            "channel": b[6] if valid & 1 else None,
            "speed_mbps": number(8, 2) or None, "duplex": ("unknown", "half", "full")[min(b[10], 2)],
            "autonegotiation": None if not b[11] else b[11] == 2,
            "counters": {name: number(12+4*i, 4) for i, name in enumerate(names)},
            "wifi_disconnect_reason": number(80, 2), "event_total": number(84, 4),
            "last_error_kind": b[88], "last_error_interface": b[89],
            "last_error_code": number(92, 4, True), "last_error_detail": number(96, 4, True),
            "last_error_uptime_ms": number(100, 8)}


def read_journal(device, key, lane, limit):
    rows, before = [], 0
    while len(rows) < limit:
        status = device_object(exchange(device, "/ota"), "pairing status")
        body = f"{lane}\n{before}".encode("ascii")
        signature = authorization(key, status.get("nonce"), body, b"navfeeder-journal-v1\n")
        page = device_object(exchange(device, "/journal", body, {
            "Content-Type": "text/plain", "X-OTA-Nonce": status["nonce"],
            "X-OTA-Authorization": signature,
        }), "journal page")
        if not isinstance(page.get("records"), list) or len(page["records"]) > 8 or "next" not in page:
            raise ValueError("invalid journal page")
        rows.extend(journal_row(row) for row in page["records"])
        next_cursor = int(page["next"])
        if not next_cursor:
            break
        if next_cursor < 0 or (before and next_cursor >= before):
            raise ValueError("journal cursor did not advance")
        before = next_cursor
    return rows[:limit]


HARDWARE_TRUST = {0: "none", 1: "open", 2: "test", 3: "trusted", 0x10: "unreported", 0x20: "withheld"}
EVIDENCE_REASONS = {1: "unconfigured", 2: "malformed", 3: "signature", 4: "identity", 5: "unlisted",
                    6: "revoked", 7: "superseded", 8: "proof_missing", 9: "proof", 10: "product",
                    0x0f: "other", 0x20: "no-keying-material", 0x21: "key-not-ready", 0x22: "sign-failed"}
COMMISSION_OPERATIONS = {1: "keygen", 2: "install", 3: "restore", 4: "seal"}


def journal_detail(event, code):
    """Decode the `error` field of the hardware-trust and commissioning events."""
    code = int(code) & 0xffffffff
    if event == 7:
        verdict = HARDWARE_TRUST.get(code & 0xff, "?")
        reason = (code >> 8) & 0xff
        return f"{verdict}/{EVIDENCE_REASONS.get(reason, '?')}" if reason else verdict
    if event == 8:
        result = "failed" if (code >> 8) & 0xff else "ok"
        return f"{COMMISSION_OPERATIONS.get(code & 0xff, '?')} {result}"
    if event == 12:
        return {0: "pending", 1: "verified", 2: "bad-reference", 3: "read-failed",
                4: "audit-failed", 5: "write-failed", 6: "OSF-stuck", 7: "no-device", 8: "verify-failed"}.get(code, "?")
    return ""


def print_journal(rows):
    events = {1: "boot", 2: "time-anchor", 3: "confirmed", 4: "OTA-ready",
              5: "OTA-failed", 6: "checkpoint", 7: "hw-trust", 8: "commission", 9: "reception",
              10: "power", 11: "clock-change", 12: "RTC-service", 13: "network"}
    sources = {0: "unknown", 1: "RTC", 2: "GNSS"}
    print("UTC                  SOURCE  BOOT   UPTIME(s) EVENT        FIRMWARE                         RESET FLAGS DROP DETAIL")
    for row in rows:
        utc = int(row["utc"])
        detail = journal_detail(row["event"], row.get("error", 0))
        if row["event"] == 1 and row.get("boot_id"):
            detail = f"boot_id={row['boot_id']} fault_streak={row.get('fault_streak', '?')}"
        elif row["event"] == 9:
            detail = (f"alarm=0x{row['alarm_mask']:02x} coverage=0x{row['valid_mask']:02x} "
                      f"GPS={row['observed'][0]}/{row['expected'][0]} forecast={row['expectation_id']}")
        elif row["event"] == 10:
            detail = (f"joint=0x{row['joint_alarm_mask']:02x} local=0x{row['local_alarm_mask']:02x} "
                      f"remote=0x{row['remote_alarm_mask']:02x} conflict=0x{row['model_conflict_mask']:02x} "
                      f"forecast={row['expectation_id']}")
        elif row["event"] == 11:
            origin = {0: "unknown", 1: "RTC-continuity", 2: "GNSS-qualified", 3: "network", 4: "factory"}
            detail = (f"{origin.get(row.get('clock_source'), '?')} "
                      f"{row.get('clock_old_ns', '?')} -> {row.get('clock_new_ns', '?')} ns "
                      f"uncertainty={row.get('clock_uncertainty_ns')} ns")
        elif row["event"] == 13:
            n = row.get("network") or network_summary(row.get("network_summary"))
            detail = (f"RSSI={n['rssi_dbm']} min={n['minimum_rssi_dbm']} dBm "
                      f"Ethernet={n['speed_mbps']}Mbps/{n['duplex']} "
                      f"Wi-Fi drops={n['counters']['wifi_disconnects']} reason={n['wifi_disconnect_reason']} "
                      f"connects={n['counters']['collector_connections']} ACK stalls={n['counters']['ack_stalls']} "
                      f"error={n['last_error_kind']}:{n['last_error_code']}/{n['last_error_detail']}")
        date = datetime.datetime.fromtimestamp(utc, datetime.timezone.utc).strftime("%Y-%m-%d %H:%M:%S") if utc else "unknown"
        print(f"{date:20} {sources.get(row['time_source'], '?'):7} {row['boot']:6} "
              f"{int(row['uptime_ms']) // 1000:9} {events.get(row['event'], '?'):12} "
              f"{row['firmware']:32} {row['reset_reason']:5} {row['flags']:02x} {row['dropped']} "
              f"{detail}".rstrip())


def api_authorization(key, nonce, method, path, body):
    if method not in ("POST", "PUT") or path not in (
        "/ota/v1/check", "/ota/v1/download", "/ota/v1/install", "/ota/v1/cancel", "/ota/v1/policy", "/ota/v1/mirror", "/ota/v1/postpone"
    ):
        raise ValueError("unsupported update request")
    binding = method.encode("ascii") + b"\n" + path.encode("ascii") + b"\n" + body
    return authorization(key, nonce, binding, b"navfeeder-ota-api-v1\n")


def api_status(device):
    return device_object(exchange(device, "/ota/v1/status"), "update status")


def api_mutation(device, key, command, value, *, previous=None):
    path = "/ota/v1/" + command
    method = "PUT" if command in ("policy", "mirror") else "POST"
    body = json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    status = api_status(device)
    if previous is not None and (status.get("operation_id") != previous or
            status.get("operation_result") != "success" or status.get("busy") is not False or status.get("error") != "OK"):
        raise ValueError("device operation changed before the next request")
    signature = api_authorization(key, status.get("nonce"), method, path, body)
    return device_object(exchange(device, path, body, {
        "Content-Type": "application/json", "X-OTA-Nonce": status["nonce"],
        "X-OTA-Authorization": signature,
    }, method=method, timeout=75 if value.get("discard_backlog") else 10), command)


def wait_for(device, receipt, predicate, *, timeout=600):
    operation = receipt.get("operation_id")
    if receipt.get("accepted") is not True or not isinstance(operation, str) or not re.fullmatch(r"[1-9][0-9]{0,19}", operation):
        raise ValueError("device lacks operation tracking. Inspect status and use standalone update commands")
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        time.sleep(1)
        status = api_status(device)
        if status.get("operation_id") != operation:
            raise ValueError("device restarted or another operation superseded this request")
        result = status.get("operation_result")
        if result == "pending":
            continue
        if result != "success" or status.get("error") != "OK":
            raise ValueError(f"{status.get('state')}: {status.get('error')}. {status.get('next_action', '')}")
        if status.get("busy") is False and predicate(status):
            return status
        if status.get("busy") is not True:
            raise ValueError("completed operation does not match the requested release or state")
    raise ValueError("update is still pending. Inspect status before issuing another request")


def sequence(value):
    if not re.fullmatch(r"0|[1-9][0-9]*", value) or int(value) >= 2**64:
        raise ValueError("release sequence must be an unsigned 64-bit decimal number")
    return value


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--device", required=True, help="device IP/hostname, optionally :port")
    commands = parser.add_subparsers(dest="command", required=True)
    pair = commands.add_parser("pair", help="join the password-protected setup AP first")
    pair.add_argument("--key-file", required=True, help="private pairing file; created if absent")
    commands.add_parser("status")
    mirror = commands.add_parser("set-mirror", help="select the signed repository's HTTPS hostname")
    mirror.add_argument("--key-file", required=True)
    location = mirror.add_mutually_exclusive_group(required=True)
    location.add_argument("--host", help="dedicated mirror hostname")
    location.add_argument("--public", action="store_true", help="restore the two public firmware hostnames")
    journal = commands.add_parser("journal", help="read the persistent diagnostic FIFO")
    journal.add_argument("--key-file", required=True)
    journal.add_argument("--lane", choices=("life", "health", "reception", "network"), default="life")
    journal.add_argument("--limit", type=int, default=256)
    journal.add_argument("--json", action="store_true")
    for name in ("check", "download", "install", "update", "cancel", "postpone", "set-policy"):
        command = commands.add_parser(name)
        command.add_argument("--key-file", required=True)
        if name in ("download", "install", "cancel"):
            command.add_argument("--release", type=sequence, help="defaults to the available/staged release; cancel defaults to current")
        if name == "install":
            command.add_argument("--discard-backlog", action="store_true", help="attended emergency: allow loss of queued observations")
        if name == "set-policy":
            command.add_argument("--mode", required=True, choices=("manual", "download", "install"))
            command.add_argument("--channel", required=True, choices=("stable", "canary", "lab"))
    recovery = commands.add_parser("service-recovery", help="attended direct-image recovery; use normal update for signed repository releases")
    recovery.add_argument("--key-file", required=True)
    recovery.add_argument("--image", required=True)
    recovery.add_argument("--url", required=True)
    recovery.add_argument("--acknowledge-reboot-and-backlog-loss", action="store_true", required=True)
    args = parser.parse_args(argv)
    if args.command == "pair":
        key = read_key(args.key_file, create=True)
        print(exchange(args.device, "/ota/pair", key.hex().encode("ascii"), {"Content-Type": "text/plain"}).decode().strip())
    elif args.command == "status":
        status = api_status(args.device)
        status.pop("nonce", None)
        print(json.dumps(status, indent=2))
    elif args.command == "journal":
        if not 1 <= args.limit <= 1024:
            raise ValueError("limit must be between 1 and 1024")
        rows = read_journal(args.device, read_key(args.key_file), args.lane, args.limit)
        print(json.dumps(rows, indent=2)) if args.json else print_journal(rows)
    elif args.command == "service-recovery":
        body = update_body(args.image, args.url)
        key = read_key(args.key_file)
        status = device_object(exchange(args.device, "/ota"), "pairing status")
        if not status.get("confirmed"):
            raise ValueError("running firmware has not passed its startup checks")
        signature = authorization(key, status.get("nonce"), body)
        print(exchange(args.device, "/ota", body, {"Content-Type": "text/plain", "X-OTA-Nonce": status["nonce"],
            "X-OTA-Authorization": signature}).decode().strip())
    else:
        key = read_key(args.key_file)
        if args.command == "set-policy":
            result = api_mutation(args.device, key, "policy", {"mode": args.mode, "channel": args.channel})
        elif args.command == "set-mirror":
            result = api_mutation(args.device, key, "mirror", {"host": args.host or ""})
        elif args.command in ("check", "postpone"):
            result = api_mutation(args.device, key, args.command, {})
        elif args.command == "update":
            receipt = api_mutation(args.device, key, "check", {})
            status = wait_for(args.device, receipt, lambda s: s.get("state") in ("idle", "available", "staged"))
            release = sequence(status.get("available_release", "0"))
            if int(release) <= int(status.get("running_release", "0")):
                print("The selected channel has no newer eligible release.")
                return
            receipt = api_mutation(args.device, key, "download", {"release_sequence": release},
                                   previous=status["operation_id"])
            status = wait_for(args.device, receipt, lambda s: s.get("staged_release") == release and s.get("state") == "staged")
            result = api_mutation(args.device, key, "install", {"release_sequence": release, "discard_backlog": False},
                                  previous=status["operation_id"])
        else:
            status = api_status(args.device)
            default = "0" if args.command == "cancel" else status.get("staged_release" if args.command == "install" else "available_release", "0")
            release = sequence(args.release or default)
            if args.command != "cancel" and release == "0":
                raise ValueError("no matching release; run check and inspect status first")
            value = {"release_sequence": release}
            if args.command == "install":
                value["discard_backlog"] = args.discard_backlog
            result = api_mutation(args.device, key, args.command, value)
        print(json.dumps(result, indent=2))
        print("Request accepted. Device status reports the actual result.")


def run(argv=None):
    """main with every failure an operator can act on turned into a message. KeyError and
    TypeError are the backstop for a device reply whose shape the checks above did not
    anticipate: still a message naming the surprise, never a traceback."""
    try:
        main(argv)
    except (OSError, ValueError, urllib.error.URLError) as error:
        raise SystemExit(str(error)) from None
    except (KeyError, TypeError) as error:
        raise SystemExit(f"unexpected device response: {error!r}") from None


if __name__ == "__main__":
    run()
