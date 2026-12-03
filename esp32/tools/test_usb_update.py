import unittest
from unittest.mock import Mock, patch
import hashlib
import struct
import sys
from types import SimpleNamespace
import zlib

from usb_update import (ABORTED, ERASED, INVALID, NEW, PENDING, SECTOR, VALID,
                        FlashReadbackError, install, program, selection, trial_entry, write_erase_first)


class USBUpdateTests(unittest.TestCase):
    def entry(self, seq, state):
        entry = bytearray(trial_entry(seq))
        struct.pack_into("<I", entry, 24, state)
        return entry

    def test_factory_and_alternating_slots_retain_the_last_confirmed_entry(self):
        blank = b"\xff" * SECTOR
        self.assertEqual(selection(blank * 2), ("factory", 1, 0))
        self.assertEqual(selection(self.entry(1, VALID) + blank), ("ota_0", 2, 1))
        self.assertEqual(selection(self.entry(1, VALID) + self.entry(2, VALID)), ("ota_1", 3, 0))
        self.assertEqual(selection(self.entry(3, ERASED) + self.entry(2, VALID)), ("ota_0", 4, 1))
        for rejected in (ABORTED, INVALID):
            self.assertEqual(selection(self.entry(1, VALID) + self.entry(2, rejected)), ("ota_0", 2, 1))

    def test_rom_erases_the_whole_range_before_any_data_and_checks_the_result(self):
        data = bytes(range(256)) * (2 * SECTOR // 256)
        rom = Mock(IS_STUB=False, FLASH_WRITE_SIZE=1024)
        rom.flash_md5sum.return_value = hashlib.md5(data).hexdigest()
        write_erase_first(rom, 0x820000, data)
        rom.flash_begin.assert_called_once_with(len(data), 0x820000)
        self.assertEqual(rom.method_calls[0][0], "flash_begin")
        self.assertEqual(b"".join(c.args[0] for c in rom.flash_block.call_args_list), data)
        self.assertEqual([c.args[1] for c in rom.flash_block.call_args_list], list(range(8)))
        rom.flash_md5sum.return_value = "0" * 32
        with self.assertRaises(FlashReadbackError):
            write_erase_first(rom, 0x820000, data)

    def test_recovery_checks_boot_selection_and_every_byte_before_selecting(self):
        selector = bytes(trial_entry(1))
        valid = bytearray(selector)
        struct.pack_into("<I", valid, 24, VALID)
        original = bytes(valid) + b"\xff" * SECTOR
        entries = {
            "otadata": SimpleNamespace(name="otadata", offset=0x18000, size=2 * SECTOR),
            "ota_0": SimpleNamespace(name="ota_0", offset=0x420000, size=0x400000),
            "ota_1": SimpleNamespace(name="ota_1", offset=0x820000, size=0x400000),
        }
        table = Mock()
        table.to_binary.return_value = b"layout"
        table.__getitem__ = Mock(side_effect=entries.__getitem__)
        rom = Mock(CHIP_NAME="ESP32-S3")
        rom.read_mac.return_value = bytes.fromhex("010203040506")
        rom.get_secure_boot_enabled.return_value = rom.get_flash_encryption_enabled.return_value = False
        chip = rom.run_stub.return_value
        chip.read_flash.side_effect = [b"layout", original, b"active"]
        tool = Mock()
        tool.detect_chip.return_value = rom
        tool.detect_flash_size.return_value = "16MB"
        tool.flash_size_bytes.return_value = 16 * 1024 * 1024
        image = b"x" * SECTOR
        with patch.dict(sys.modules, esptool=tool), patch("usb_update.descriptor", return_value="active"), \
                patch("usb_update.read_back", return_value=b"y" * SECTOR), patch("usb_update.program") as write:
            with self.assertRaisesRegex(FlashReadbackError, "after ROM recovery"):
                install("port", "010203040506", image, "next", table, retry_selector=original)
            write.assert_not_called()
            chip.read_flash.side_effect = [b"layout", original]
            with self.assertRaisesRegex(ValueError, "boot selection changed"):
                install("port", "010203040506", image, "next", table, retry_selector=b"changed")
            write.assert_not_called()

    def test_unconfirmed_or_corrupted_boot_state_refuses_another_update(self):
        blank = b"\xff" * SECTOR
        for state in (NEW, PENDING):
            with self.assertRaisesRegex(ValueError, "existing OTA trial"):
                selection(self.entry(1, state) + blank)
        bad = self.entry(1, VALID)
        bad[28] ^= 1
        with self.assertRaisesRegex(ValueError, "damaged"):
            selection(bad + blank)
        with self.assertRaisesRegex(ValueError, "ambiguous"):
            selection(self.entry(1, VALID) * 2)

    def test_flash_size_and_readback_cover_exactly_one_selector_sector(self):
        chip = Mock(FLASH_WRITE_SIZE=128)
        expected = trial_entry(2)
        chip.read_flash.return_value = expected
        program(chip, 0x19000, expected)
        packed = b"".join(call.args[0] for call in chip.flash_defl_block.call_args_list)
        self.assertEqual(zlib.decompress(packed), expected)
        chip.flash_defl_begin.assert_called_once_with(SECTOR, len(packed), 0x19000)
        chip.read_flash.assert_called_once_with(0x19000, SECTOR)
        chip.read_flash.return_value = bytes(SECTOR)
        with self.assertRaisesRegex(ValueError, "readback failed"):
            program(chip, 0x19000, expected)
        chip.erase_region.assert_called_once_with(0x19000, SECTOR)

    def test_partial_sector_is_repaired_once_and_the_whole_image_is_rechecked(self):
        chip = Mock(FLASH_WRITE_SIZE=128)
        expected = b"A" * SECTOR + b"B" * SECTOR + b"C" * SECTOR
        chip.read_flash.side_effect = [expected[:SECTOR] + bytes(SECTOR) + expected[2*SECTOR:], expected]
        program(chip, 0x820000, expected)
        chip.erase_region.assert_called_once_with(0x821000, SECTOR)
        self.assertEqual(chip.flash_defl_begin.call_count, 2)
        self.assertEqual(chip.read_flash.call_count, 2)
        for call in chip.read_flash.call_args_list:
            self.assertEqual(call.args, (0x820000, len(expected)))

    def test_interrupted_install_resumes_without_rewriting_matching_sectors(self):
        chip = Mock(FLASH_WRITE_SIZE=128)
        expected = b"A" * SECTOR + b"B" * SECTOR
        chip.read_flash.return_value = expected
        program(chip, 0x820000, expected, existing=expected[:SECTOR] + bytes(SECTOR))
        chip.erase_region.assert_called_once_with(0x821000, SECTOR)
        self.assertEqual(chip.flash_defl_begin.call_count, 1)
        chip.read_flash.assert_called_once_with(0x820000, len(expected))


if __name__ == "__main__":
    unittest.main()
