#!/usr/bin/env python3
"""Generate collector display profiles from board-bound GNSS bench evidence."""

import argparse
import json
import re
from pathlib import Path

from bench_check import PROFILES, validate_report


def station_profile(report, country, sensors):
    validate_report(report)
    observer = report["board"]["observer_id"]
    if not re.fullmatch(r"board-[0-9a-f]{4}-[0-9a-f]{32}", observer or ""):
        raise ValueError("the report has no physical board identity")
    if not re.fullmatch(r"[A-Z]{2}", country):
        raise ValueError("use a two-letter uppercase country code")
    checks = {c["name"]: c["detail"] for c in report["checks"] if c["result"] == "pass"}
    manifest = checks.get("manifest", "").partition(",")[0]
    profile = next((p for p in PROFILES.values() if p.manifest == manifest), None)
    confirmed = checks.get("receiver.model")
    if not profile or not confirmed:
        raise ValueError(f"{observer}: missing verified manifest or receiver model")
    if profile.receiver == "sbf" and confirmed == "ReceiverSetup names mosaic-G5 P3":
        model = "Septentrio mosaic-G5 P3"
    elif profile.receiver != "sbf" and confirmed == f"MON-VER confirms {profile.receiver}":
        model = f"u-blox {profile.receiver}"
    else:
        raise ValueError(f"{observer}: the receiver does not confirm the manifest model")
    return observer, {
        "receiver_model": model, "country_code": country, "sensors": sensors,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--country", required=True)
    parser.add_argument("--sensors", action="store_true", help="opt into public environmental and rail readings")
    parser.add_argument("reports", type=Path, nargs="+")
    args = parser.parse_args()
    profiles = {}
    try:
        for path in args.reports:
            observer, values = station_profile(json.loads(path.read_text()), args.country, args.sensors)
            if observer in profiles:
                raise ValueError(f"duplicate report for {observer}")
            profiles[observer] = values
    except (OSError, ValueError, KeyError, TypeError) as exc:
        parser.exit(1, f"{exc}\n")
    for observer, values in profiles.items():
        print(f"[serve.public_station.{json.dumps(observer)}]")
        for key, value in values.items():
            print(f"{key} = {json.dumps(value)}")
        print()


if __name__ == "__main__":
    main()
