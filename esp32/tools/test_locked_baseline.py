"""Run with the pinned IDF Python. The three ephemeral keys never leave memory."""
import contextlib
import hashlib
import io
from pathlib import Path
import tempfile
import unittest
import zlib

import espsecure
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from esptool import FatalError

import locked_baseline as check


class BaselineTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        directory = tempfile.TemporaryDirectory()
        cls.addClassCleanup(directory.cleanup)
        cls.data = b"test only".ljust(check.SECTOR, b"\xff")
        cls.public = []
        private = []
        for i in range(3):
            key = rsa.generate_private_key(65537, 3072)
            path = Path(directory.name) / f"test-{i}.pub"
            path.write_bytes(key.public_key().public_bytes(serialization.Encoding.PEM,
                                                           serialization.PublicFormat.SubjectPublicKeyInfo))
            cls.public.append(path)
            private.append(io.BytesIO(key.private_bytes(serialization.Encoding.PEM,
                serialization.PrivateFormat.PKCS8, serialization.NoEncryption())))
        cls.ids = [espsecure._digest_sbv2_public_key(io.BytesIO(p.read_bytes())) for p in cls.public]
        cls.pin = hashlib.sha256(b"".join(cls.ids)).hexdigest()
        blocks = espsecure.generate_signature_block_using_private_key(private, cls.data)
        cls.signed = cls.data + blocks.ljust(check.SECTOR, b"\xff")

    def verify(self, image):
        with contextlib.redirect_stderr(io.StringIO()):
            check.check_signatures(self.data, image, self.public, self.ids)

    def test_order_and_all_slots(self):
        self.assertEqual(check.ordered_keys(self.public, self.pin), self.ids)
        self.verify(self.signed)
        with self.assertRaises(ValueError):
            check.ordered_keys(self.public[::-1], self.pin)
        with self.assertRaises(ValueError):
            check.ordered_keys(self.public[:2] + self.public[:1], self.pin)

    def test_unknown_bytes_missing_slot_and_changed_payload(self):
        for data in (self.signed[:-1] + b"x", b"x" + self.signed[1:],
                     self.signed[:check.SECTOR + check.BLOCK].ljust(len(self.signed), b"\xff")):
            with self.assertRaises(ValueError):
                self.verify(data)

    def test_bad_signature_even_with_correct_crc_and_two_other_good_keys(self):
        for i in range(3):
            image = bytearray(self.signed)
            start = check.SECTOR + i * check.BLOCK
            image[start + 812] ^= 1
            crc = zlib.crc32(image[start:start + 1196])
            image[start + 1196:start + 1200] = crc.to_bytes(4, "little")
            with self.assertRaises(FatalError):
                self.verify(bytes(image))


if __name__ == "__main__":
    unittest.main()
