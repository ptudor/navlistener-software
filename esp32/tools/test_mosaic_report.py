import struct
import unittest
from mosaic_report import channels, summarize


def block(items):
    header = bytearray(12)
    header[6:9] = bytes([len(items), 12, 8])
    for sv, tracking, pvt in items:
        head = bytearray(12)
        head[0], head[9] = sv, 1
        header += head + struct.pack("<HHHH", 0, tracking, pvt, 0)
    return header


def row(key, body, session=1):
    return f"sample|{session}|{key}|{body.hex()}"


class MosaicReportTest(unittest.TestCase):
    def test_each_satellite_once(self):
        a = channels(block([(1, 15, 10), (2, 3, 1), (3, 3, 3), (4, 3, 0), (5, 2, 0)]))
        self.assertEqual(dict(a), dict(tracked=4, used=1, waiting=1, rejected=1, unused=1))
        self.assertEqual(channels(block([(1, 3, 2), (1, 3, 0)]))["used"], 1)

    def test_matches_and_version(self):
        pvt = row(4007, bytes(6) + bytes([1, 0, 1]))
        dop = bytes(6) + bytes([1, 0, 0, 0])
        status = row(4013, block([(1, 3, 2)]))
        setup = row(5902, b"1.1.0".ljust(20, b"\0") + b"mosaic-G5 P3".ljust(40, b"\0"))
        r = summarize([setup, pvt, row(4001, dop), status, pvt])
        self.assertEqual(r["valid_fixes"], 1)
        self.assertEqual(r["three_counts_agree"], 1)
        self.assertEqual(r["distinct_satellites_used"], 1)
        self.assertEqual(r["receiver_setup"][0]["firmware"], "1.1.0")
        self.assertEqual(summarize([pvt, row(4001, dop, 2), status])["matched_epochs"], 0)

    def test_truncation_and_conflicts(self):
        with self.assertRaises(ValueError):
            channels(block([(1, 3, 2)])[:-1])
        with self.assertRaises(ValueError):
            summarize([row(4013, block([])), row(4013, block([(2, 3, 2)]))])

    def test_version_change_and_missing_setup(self):
        def setup(version):
            return row(5902, version.ljust(20, b"\0") + b"mosaic-G5 P3".ljust(40, b"\0"))
        r = summarize([setup(b"1.0.0"), setup(b"1.0.0"), setup(b"1.1.0")])
        self.assertEqual([(v["firmware"], v["reports"]) for v in r["receiver_setup"]],
                         [("1.0.0", 2), ("1.1.0", 1)])
        self.assertEqual(summarize([])["receiver_setup"], [])
        with self.assertRaises(ValueError):
            summarize([setup(b"")])

    def test_no_fix_or_incomplete_epoch(self):
        for mode, error, sv in [(0, 0, 0), (1, 1, 3), (3, 0, 0), (1, 0, 255)]:
            r = summarize([row(4007, bytes(6) + bytes([mode, error, sv]))])
            self.assertEqual(r["valid_fixes"], 0)
        r = summarize([row(4007, bytes(6) + bytes([1, 0, 17]))])
        self.assertEqual(r["valid_fixes"], 1)
        self.assertEqual(r["matched_epochs"], 0)
        self.assertIsNone(r["channel_status"]["used"])

    def test_output_reset(self):
        def counters(n):
            header = bytes(6) + bytes([1, 16, 4, 0, 0, 0])
            return row(4091, header + struct.pack("<BBHIII", 2, 0, 11, n, n, 1))
        r = summarize([counters(200), counters(230), counters(4), counters(12)])
        self.assertEqual(r["com2"], dict(intervals=2, produced=38, sent=38))


if __name__ == "__main__":
    unittest.main()
