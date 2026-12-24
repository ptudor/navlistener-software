#!/usr/bin/env python3
"""Summarize a single station's private SBF capture without printing raw records."""
import argparse
from collections import Counter, defaultdict
import json
from statistics import median
import struct
import sys

# Only retain identity fields needed for comparison. Exclude coordinates,
# receiver serial numbers, board identifiers and credentials from the export.
QUERY = """BEGIN READ ONLY;
SET LOCAL TIME ZONE 'UTC';
SET LOCAL statement_timeout = '20s';
WITH sample AS (
  SELECT received_at, source_session, msg_type AS block,
    CASE WHEN msg_type=5902 THEN substring(raw from 189 for 20) || substring(raw from 321 for 40)
         WHEN msg_type=4007 THEN substring(raw from 1 for 8) || substring(raw from 67 for 1)
         ELSE raw END AS body
  FROM nav_frames
  WHERE source_id=:'observer' AND ts >= :'start'::timestamptz AND ts < :'stop'::timestamptz
    AND (msg_type IN (5902,4013,4001,4091) OR
         (msg_type=4007 AND octet_length(sbf_header)=8 AND (get_byte(sbf_header,5)>>5)=3
          AND octet_length(raw)>=88))
  UNION ALL
  SELECT received_at, source_session, 4007,
         substring(raw from 9 for 8) || substring(raw from 75 for 1)
  FROM rf_samples
  WHERE source_id=:'observer' AND ts >= :'start'::timestamptz AND ts < :'stop'::timestamptz
    AND kind='solution' AND octet_length(raw)>=88
    AND substring(raw from 1 for 2)=decode('2440','hex')
    AND ((get_byte(raw,4)+256*get_byte(raw,5)) & 8191) = 4007
    AND (get_byte(raw,5)>>5) <= 3
)
SELECT received_at, dense_rank() OVER (ORDER BY source_session), block, encode(body,'hex')
FROM sample WHERE source_session IS NOT NULL ORDER BY received_at;
ROLLBACK;"""


def subblocks(body, first, second, count_offset):
    """Read the common two-level structure, allowing extensions and word padding."""
    pos = 12
    if len(body) < pos:
        raise ValueError("short SBF block header")
    count, width, extra = body[6:9]
    if count and width < first:
        raise ValueError("invalid primary block size")
    for _ in range(count):
        end = pos + width
        head = body[pos:end]
        if len(head) < width:
            raise ValueError("short primary block")
        n = head[count_offset]
        pos = end + n * extra
        if (n and extra < second) or pos > len(body):
            raise ValueError("invalid secondary block size")
        yield head, [body[k:k + extra] for k in range(end, pos, extra)] if n else []
    if len(body) - pos > 3:
        raise ValueError("unexpected trailing data")


def channels(body, contributors=None):
    # A satellite may have several signals. An unused second frequency on
    # a used satellite must never count as a second, unused satellite.
    groups = defaultdict(set)
    for head, states in subblocks(body, 12, 8, 9):
        sv = head[0] or int.from_bytes(head[2:4], "little")
        if not sv:
            continue
        for state in states:
            if state[0] != 0:
                continue
            track, usage = struct.unpack_from("<HH", state, 2)
            for shift in range(0, 16, 2):
                if (track >> shift) & 3 == 3:
                    groups[sv].add((usage >> shift) & 3)
    outcome = Counter()
    for sv, flags in groups.items():
        if 2 in flags:
            outcome["used"] += 1
            if contributors is not None:
                contributors.add(sv)
        elif 3 in flags:
            outcome["rejected"] += 1
        elif 1 in flags:
            outcome["waiting"] += 1
        else:
            outcome["unused"] += 1
    outcome["tracked"] = len(groups)
    return outcome


def stats(values):
    return {"min": min(values), "median": median(values), "max": max(values)} if values else None


def summarize(rows):
    epochs = defaultdict(dict)
    versions = {}
    previous = {}
    produced = sent = intervals = 0
    first = last = None
    for line in rows:
        when, session, number, raw = line.rstrip("\n").split("|")
        body = bytes.fromhex(raw)
        block = int(number)
        first = first or when
        last = when
        if block == 5902:
            if len(body) != 60:
                raise ValueError("missing ReceiverSetup product or firmware")
            version, product = (field.split(b"\0")[0].decode("ascii").strip()
                                for field in (body[:20], body[20:]))
            if not product or not version:
                raise ValueError("empty ReceiverSetup product or firmware")
            info = versions.setdefault((session, product, version), {
                "product": product, "firmware": version, "first": when, "reports": 0})
            info["last"] = when
            info["reports"] += 1
        elif block == 4091:
            for head, _ in subblocks(body, 12, 4, 1):
                if head[0] != 2:
                    continue
                new = struct.unpack_from("<II", head, 4)
                old = previous.get(session)
                if old and new[0] >= old[0] and new[1] >= old[1]:
                    produced += new[0] - old[0]
                    sent += new[1] - old[1]
                    intervals += 1
                previous[session] = new
        elif block in (4007, 4013, 4001):
            if len(body) < 9:
                raise ValueError("short SBF data")
            tow, week = struct.unpack_from("<IH", body)
            if tow >= 604800000 or week == 65535:
                continue
            epoch = epochs[session, week, tow]
            if block in epoch and epoch[block] != body:
                raise ValueError("conflicting data for one epoch")
            epoch[block] = body
        else:
            raise ValueError("unexpected block")
    counts = Counter()
    matches = valid = 0
    samples = []
    contributors = set()
    for pairs in epochs.values():
        pvt = pairs.get(4007)
        # Exclude missing solutions, fixed coordinates and reserved PVT modes.
        if not pvt or pvt[7] or pvt[8] == 255 or (pvt[6] & 15) not in (1, 2, 4, 5, 6, 7, 8, 10):
            continue
        valid += 1
        if 4001 not in pairs or 4013 not in pairs:
            continue
        selection = channels(pairs[4013], contributors)
        counts[pvt[8]] += 1
        matches += int(pvt[8] == selection["used"] == pairs[4001][6])
        samples.append(selection)
    return {"first_utc": first, "last_utc": last, "receiver_setup": list(versions.values()),
            "valid_fixes": valid, "matched_epochs": len(samples), "three_counts_agree": matches,
            "distinct_satellites_used": len(contributors),
            "satellites_used_histogram": dict(sorted(counts.items())),
            "channel_status": {key: stats([row[key] for row in samples])
                               for key in ("tracked", "used", "waiting", "rejected", "unused")},
            "com2": {"intervals": intervals, "produced": produced, "sent": sent}}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sql", action="store_true", help="print the read-only psql query")
    args = parser.parse_args()
    if args.sql:
        print(QUERY)
    else:
        try:
            print(json.dumps(summarize(sys.stdin), indent=2))
        except (ValueError, struct.error) as exc:
            sys.exit(f"Invalid mosaic capture ({exc})")
