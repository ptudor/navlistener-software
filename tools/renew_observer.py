#!/usr/bin/env python3
"""Operate GPS certificate renewals through the authenticated NavControl API."""
import argparse
import http.client
import ipaddress
import json
import os
from pathlib import Path
import stat
import sys
from urllib.parse import urlsplit


def post(url, token_file, action, payload):
    target = urlsplit(url)
    if not target.hostname or target.username or target.password or target.path not in ("", "/") or target.query or target.fragment:
        raise ValueError("use a NavControl origin without credentials or a path")
    if target.scheme == "https":
        client = http.client.HTTPSConnection(target.hostname, target.port, timeout=15)
    elif target.scheme == "http" and ipaddress.ip_address(target.hostname).is_loopback:
        client = http.client.HTTPConnection(target.hostname, target.port, timeout=15)
    else:
        raise ValueError("use HTTPS or an HTTP loopback IP address")
    with Path(token_file).open("r", encoding="ascii") as secret:
        mode = os.fstat(secret.fileno()).st_mode
        if not stat.S_ISREG(mode) or mode & 0o077:
            raise ValueError("operator token file must be private (0600)")
        token = secret.read(4097).strip()
        if not 32 <= len(token) <= 4096 or not token.isascii() or not token.isprintable():
            raise ValueError("invalid operator token file")
    try:
        client.request("POST", "/v1/renewals/" + action, json.dumps(payload),
                       {"Authorization": "Bearer " + token, "Content-Type": "application/json"})
        response = client.getresponse()
        if response.status != 200:
            raise ValueError(f"NavControl returned {response.status}: {response.read(1024).decode(errors='replace').strip()}")
        return json.load(response)
    finally:
        client.close()


def certificate(path):
    data = path.read_text(encoding="ascii")
    if data.startswith("-----BEGIN CERTIFICATE-----"):
        return data
    receipt = json.loads(data)
    if receipt.get("ok") is not True:
        raise ValueError(f"unsuccessful signing receipt in {path}")
    return receipt["result"]["certificate_pem"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default=os.environ.get("NAVCONTROL_URL", "http://127.0.0.1:5581"))
    parser.add_argument("--token-file", default=os.environ.get("NAVCONTROL_TOKEN_FILE"))
    commands = parser.add_subparsers(dest="action", required=True)
    commands.add_parser("list", help="show outstanding requests and their states")
    commands.add_parser("due", help="include expiring GPS units that have not checked in")
    for action in ("start", "status", "approve", "cancel", "publish"):
        cmd = commands.add_parser(action)
        cmd.add_argument("observer")
        if action in ("approve", "cancel", "publish"):
            cmd.add_argument("id", help="exact renewal ID from the queue")
        if action in ("status", "approve"):
            cmd.add_argument("--csr-out", type=Path, help="save the verified CSR for both issuers")
        if action == "publish":
            cmd.add_argument("primary", type=Path, help="signed leaf PEM or cactl JSON receipt")
            cmd.add_argument("alternate", nargs="?", type=Path, help="second issuer's PEM or receipt")
    args = parser.parse_args()
    if not args.token_file:
        parser.error("set NAVCONTROL_TOKEN_FILE or supply --token-file")
    payload = {}
    if hasattr(args, "observer"):
        payload["observer_id"] = args.observer
    if hasattr(args, "id"):
        payload["id"] = args.id
    if args.action == "publish":
        payload["certificate_pem"] = certificate(args.primary)
        if args.alternate:
            payload["alternate_certificate_pem"] = certificate(args.alternate)
    result = post(args.url, args.token_file, args.action, payload)
    if isinstance(result, dict):
        csr = result.pop("csr_pem", None)
        if getattr(args, "csr_out", None):
            if not csr:
                raise ValueError("the GPS has not submitted its CSR yet")
            try:
                with args.csr_out.open("x", encoding="ascii") as out:
                    out.write(csr)
            except FileExistsError:
                if args.csr_out.read_text(encoding="ascii") != csr:
                    raise ValueError(f"existing file contains a different CSR: {args.csr_out}") from None
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, http.client.HTTPException) as exc:
        sys.exit(str(exc))
