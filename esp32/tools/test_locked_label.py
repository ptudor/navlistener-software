"""Simulate the locked setup exchange. No serial hardware or secrets required."""
import contextlib
import hashlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import locked_label as tool
from test_commission_report import line, report

MAC = "348518010203"
DIGEST = hashlib.sha256(b"".join(bytes([i]) * 32 for i in (9, 10, 11))).hexdigest()
NAME = "navfeeder-010204"


def efuses(sealed=True):
    values = {k: True for k in tool.SET_FLAGS}
    values.update({k: False for k in tool.CLEAR_FLAGS})
    blocks = []
    for purpose in (4, 9, 10, 11, 7 if sealed else 0, 0):
        block = dict(purpose=purpose, unused=not purpose, read_disabled=purpose in (4, 7),
                     write_disabled=bool(purpose), purpose_locked=bool(purpose))
        if purpose >= 9:
            block.update(revoked=False, digest=(bytes([purpose]) * 32).hex())
        blocks.append(block)
    return dict(values, blocks=blocks, mac=MAC, SPI_BOOT_CRYPT_CNT=7, SOFT_DIS_JTAG=7, WR_DIS_RD_DIS=sealed)


class USB:
    in_waiting = 4096

    def __init__(self, operation="initial", name=NAME, error=False, chip=None, storage=31, **changes):
        self.writes = []
        changes.setdefault("secure_boot_keys_sha256", DIGEST)
        self.replies = iter([line(report(**changes)),
                             tool.SECURITY + json.dumps(chip or efuses()),
                             tool.UPDATE + f"layout=3 storage_security={storage} slot=factory",
                             f"NVF-COMMISSION-LABEL {operation} {MAC} {name}",
                             "NVF-COMMISSION-ERROR rejected" if error else "NVF-COMMISSION-OK label"])

    def reset_input_buffer(self):
        pass

    def write(self, data):
        self.writes.append(data.decode().strip())
        return len(data)

    def read(self, size):
        return (next(self.replies) + "\r\n").encode()


class LockedLabelTests(unittest.TestCase):
    def setUp(self):
        pause = patch.object(tool.time, "sleep")
        self.addCleanup(pause.stop)
        pause.start()
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "private.json"

    def run_tool(self, usb, **options):
        return tool.install(usb, MAC, DIGEST, self.path, **options)

    def test_waits_for_newline_across_short_reads_without_repeating_command(self):
        usb = USB()
        payload = line(report()).encode("ascii")
        fragments = [b"diag", b"nostic\n", payload[:575], b"", payload[575:], b"\r", b"\n"]
        with patch.object(usb, "read", side_effect=fragments) as read:
            self.assertEqual(tool.request(usb, "commission report", tool.MARKER), payload.decode())
        self.assertEqual(read.call_count, len(fragments))
        self.assertEqual(usb.writes, ["commission report"])

    def test_unterminated_acknowledgment_is_never_success(self):
        usb = USB()
        ack = b"NVF-COMMISSION-OK label"
        with patch.object(usb, "read", return_value=ack), \
                patch.object(tool.time, "monotonic", side_effect=[0, 1, 11]):
            with self.assertRaisesRegex(RuntimeError, "timed out"):
                tool.request(usb, "test", "NVF-COMMISSION-OK ")
        self.assertEqual(usb.writes, ["test"])
        with patch.object(usb, "read", side_effect=[ack.ljust(4096), b" " * 4096]):
            with self.assertRaisesRegex(RuntimeError, "oversized"):
                tool.request(usb, "test", "NVF-COMMISSION-OK ")

    def test_startup_is_drained_and_bursts_keep_line_boundaries(self):
        usb = USB()
        ack = b"NVF-COMMISSION-OK label"
        with patch.object(usb, "read", side_effect=[b"startup\n", b"", b"log\n" + ack + b"\r\nmore\n"]), \
                patch.object(tool.time, "monotonic", side_effect=[0, 1, 5, 6, 7, 8]):
            tool.settle(usb)
            self.assertEqual(usb.writes, [])
            self.assertEqual(tool.request(usb, "test", "NVF-COMMISSION-OK "), ack.decode())
        self.assertEqual(usb.writes, ["test"])

    def test_error_preceding_ack_in_same_burst_wins(self):
        usb = USB()
        with patch.object(usb, "read", return_value=b"NVF-COMMISSION-ERROR denied\nNVF-COMMISSION-OK label\n"):
            with self.assertRaisesRegex(RuntimeError, "refused"):
                tool.request(usb, "test", "NVF-COMMISSION-OK ")
        self.assertEqual(usb.writes, ["test"])

    def test_private_capture_precedes_uncertain_write_and_can_be_reused(self):
        usb = USB(error=True)
        console = io.StringIO()
        with contextlib.redirect_stdout(console), contextlib.redirect_stderr(console):
            with self.assertRaises(RuntimeError) as error:
                self.run_tool(usb)
        self.assertEqual(self.path.stat().st_mode & 0o777, 0o600)
        data = json.loads(self.path.read_text())
        password = tool.extract_label(data["wifi"]).password
        self.assertNotIn(password, str(error.exception) + console.getvalue())
        self.assertEqual(usb.writes[-1], f"commission label initial {MAC} {NAME} {password}")
        with self.assertRaises(FileExistsError):
            self.run_tool(USB())
        retry = USB()
        self.assertEqual(self.run_tool(retry, reuse=True), NAME)
        self.assertEqual(usb.writes, retry.writes)
        for key in ("mac", "boot_keys", "operation", "wifi"):
            self.path.write_text(json.dumps(dict(data, **{key: "invalid"})))
            with self.assertRaises(ValueError):
                self.run_tool(USB(), reuse=True)

    def test_wrong_board_keys_and_mode_never_send_a_password(self):
        for usb in (USB(mcu_mac="348518999999"), USB(secure_boot_keys_sha256="ac" * 32),
                    USB(trust_profile="open"), USB(operation="replace"), USB(name="bad"),
                    USB(security=0, secure_boot_keys_sha256=None)):
            with self.assertRaises(ValueError):
                self.run_tool(usb)
            self.assertFalse(self.path.exists())
            self.assertLessEqual(len(usb.writes), 4)

    def test_prepare_only_then_recheck_target_before_install(self):
        first = USB()
        svg = self.path.with_suffix(".svg")
        with patch.object(tool, "render_qr") as qr:
            self.assertEqual(self.run_tool(first, prepare_only=True, svg=svg), NAME)
        record = self.path.read_bytes()
        label = tool.extract_label(json.loads(record)["wifi"])
        qr.assert_called_once_with(label.payload, svg)
        self.assertEqual(first.writes, ["commission report", "commission security", "update status", "commission label"])
        wrong = USB(name="navfeeder-000001")
        with self.assertRaises(ValueError):
            self.run_tool(wrong, reuse=True)
        self.assertEqual(wrong.writes, first.writes)
        second = USB()
        self.assertEqual(self.run_tool(second, reuse=True), NAME)
        self.assertEqual(second.writes[:-1], first.writes)
        self.assertEqual(second.writes[-1], f"commission label initial {MAC} {NAME} {label.password}")
        self.assertEqual(self.path.read_bytes(), record)

    def test_before_keygen_and_after_seal(self):
        usb = USB(chip=efuses(False), security=15, rd_dis_sealed=False, key_state="absent",
                  mcu_key_alg=0, mcu_public_key_der="", ds_context="", mcu_key_sha256=None, key_block=-1)
        self.assertEqual(tool.inspect(usb, MAC, DIGEST)["security"], 15)
        self.assertEqual(usb.writes, ["commission report", "commission security", "update status"])
        self.assertEqual(tool.inspect(USB(), MAC, DIGEST)["security"], 31)

    def test_rejects_partial_protection_and_wrong_storage(self):
        for flag in (*tool.SET_FLAGS, *tool.CLEAR_FLAGS, "WR_DIS_RD_DIS", "SPI_BOOT_CRYPT_CNT", "SOFT_DIS_JTAG"):
            chip = efuses()
            chip[flag] = not chip[flag]
            with self.assertRaises(ValueError):
                self.run_tool(USB(chip=chip))
        for i, field in ((1, "revoked"), (3, "purpose_locked"), (0, "read_disabled"), (4, "write_disabled"),
                         (5, "unused")):
            chip = efuses()
            chip["blocks"][i][field] = not chip["blocks"][i][field]
            with self.assertRaises(ValueError):
                self.run_tool(USB(chip=chip))
        chip = efuses()
        chip["blocks"][2]["digest"] = "12" * 32
        with self.assertRaises(ValueError):
            self.run_tool(USB(chip=chip))
        with self.assertRaises(ValueError):
            self.run_tool(USB(storage=19))
        self.assertFalse(self.path.exists())

    def test_physical_replacement_uses_its_own_mode_and_qr(self):
        usb = USB("replace")
        svg = self.path.with_suffix(".svg")
        with patch.object(tool, "render_qr") as qr:
            self.run_tool(usb, replace=True, svg=svg)
        qr.assert_called_once_with(json.loads(self.path.read_text())["wifi"], svg)
        self.assertTrue(usb.writes[-1].startswith(f"commission label replace {MAC} {NAME} "))

    def test_rejects_shared_files_symlinks_and_git(self):
        self.run_tool(USB())
        self.path.chmod(0o644)
        with self.assertRaises(ValueError):
            self.run_tool(USB(), reuse=True)
        link = self.path.with_suffix(".link")
        link.symlink_to(self.path)
        with self.assertRaises(ValueError):
            tool.check_path(link)
        (self.path.parent / ".git").mkdir()
        with self.assertRaises(ValueError):
            tool.check_path(self.path)


if __name__ == "__main__":
    unittest.main()
