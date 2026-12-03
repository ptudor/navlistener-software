import unittest
from unittest.mock import Mock
import struct
import zlib

from usb_update import ABORTED, ERASED, INVALID, NEW, PENDING, SECTOR, VALID, program, selection, trial_entry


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
