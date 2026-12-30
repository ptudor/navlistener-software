import copy
import hashlib
from datetime import datetime, timezone, timedelta
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from fixtures import PASSPHRASE_ENV, init_release_keys
from repository import CHANNELS, RENEWABLE, Repository, Signers, atomic, init_test_keys, encoded
from tuf.api.metadata import Metadata
from tuf.ngclient import Updater
from tuf.ngclient.fetcher import FetcherInterface
from tuf.api.exceptions import DownloadHTTPError

ROOT = Path(__file__).resolve().parents[2]
CLIENT = ROOT / "esp32/components/ota/test/build/update_tuf_test"
NOW = datetime.fromtimestamp(1800000000, timezone.utc)


class LocalFetcher(FetcherInterface):
    def __init__(self, directory):
        self.directory = directory

    def _fetch(self, url):
        from urllib.parse import urlparse
        path = self.directory / urlparse(url).path.lstrip("/")
        if not path.is_file():
            raise DownloadHTTPError("absent fixture", 404)
        yield path.read_bytes()


class RepositoryTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.workspace = tempfile.TemporaryDirectory(prefix="navlisten-tuf-")
        cls.base = Path(cls.workspace.name)
        cls.keys = init_test_keys(cls.base / "TEST-ONLY-keys")
        cls.signers = Signers(cls.keys, profile="test")

    @classmethod
    def tearDownClass(cls):
        cls.workspace.cleanup()

    def setUp(self):
        self.directory = Path(tempfile.mkdtemp(dir=self.base)) / "repo"
        self.repo = Repository(self.directory, self.signers, now=NOW)
        self.repo.bootstrap()
        self.repo.add_release(board_family="gnss-color-neo", sequence=31, version="0.1.0", revision="a" * 40,
            image=b"firmware fixture" * 50, boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"Test release\n")

    def client(self, expected=0, second=None, profile=None, family=None, now=None, second_now=None,
               second_trusted=False, third=None, first=None, revision=None, channel=None):
        self.repo.publish_local()
        command = [str(CLIENT), str(first or self.directory), str(expected)]
        if second:
            command += [str(second[0]), str(second[1])]
        if profile:
            command.append(f"--profile={profile}")
        if channel is not None:
            command.append(f"--channel={channel}")
        if family is not None:
            command.append(f"--family={family}")
        if revision is not None:
            command.append(f"--revision={revision}")
        if now is not None:
            command.append(f"--now={int(now.timestamp())}")
        if second_now is not None:
            command.append(f"--second-now={int(second_now.timestamp())}")
        if second_trusted:
            command.append("--second-trusted")
        if third is not None:
            command.append(f"--third={third}")
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout

    def test_device_client_checks_the_selected_channel_on_each_refresh(self):
        for generation, channel in enumerate(CHANNELS, 7):
            self.repo.set_channel(channel, 31, "releases/31.json", generation=generation)
        self.repo.online()
        self.repo.publish_local()
        first = shutil.copytree(self.directory, self.directory.parent / "first")
        self.repo.set_channel("stable", 31, "releases/31.json", generation=10)
        self.repo.online()
        for channel, generations in (("stable", [7, 10]), ("canary", [8, 8]), ("lab", [9, 9]), (None, [9, 9])):
            with self.subTest(channel=channel):
                output = self.client(first=first, second=(self.directory, 0), channel=channel)
                self.assertEqual([int(line.split("=")[1]) for line in output.splitlines()
                                  if line.startswith("generation=")], generations)
        for options in (["--channel="], ["--channel=preview"], ["--channel=lab", "--channel=stable"]):
            result = subprocess.run([str(CLIENT), str(first), "0", *options], capture_output=True)
            self.assertEqual(result.returncode, 2)

    def test_same_release_new_signed_generation(self):
        self.repo.set_channel("lab", 31, "releases/31.json", generation=7)
        self.repo.online()
        self.repo.publish_local()
        first = shutil.copytree(self.directory, self.directory.parent / "first")
        self.repo.set_channel("lab", 31, "releases/31.json", generation=8)
        self.repo.online()
        output = self.client(first=first, second=(self.directory, 0))
        self.assertIn("generation=7", output)
        self.assertIn("generation=8", output)

    def test_reference_and_device_accept_same_repository(self):
        self.assertIn("sequence=31", self.client())
        client = self.directory.parent / "reference-client"
        client.mkdir()
        shutil.copy(self.directory / "metadata/1.root.json", client / "root.json")
        updater = Updater(str(client), "https://fixture.invalid/metadata/", target_base_url="https://fixture.invalid/targets/",
                          fetcher=LocalFetcher(self.directory), bootstrap=(client / "root.json").read_bytes())
        updater.refresh()
        target = updater.get_targetinfo("releases/31.json")
        self.assertIsNotNone(target)
        updater.download_target(target, str(client / "manifest.json"))
        manifest = json.loads((client / "manifest.json").read_bytes())
        self.assertEqual(manifest["release_sequence"], 31)
        self.assertEqual(manifest["partition_layout_id"], 3)

    def test_a_release_names_a_known_board_family(self):
        for family in ("", "gnss-colour", "gnss-color-neo2"):
            with self.assertRaises(ValueError):
                self.repo.add_release(board_family=family, sequence=40, version="0.1.0", revision="a" * 40,
                    image=b"fixture", boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"Notes")

    def test_release_tracks_refuse_test_signers(self):
        for track in ("field",):
            with self.assertRaisesRegex(ValueError, "separate signer configuration"):
                Signers(self.keys, profile=track)
        with self.assertRaisesRegex(ValueError, "unknown trust profile"):
            Signers(self.keys, profile="production")

    def test_device_accepts_only_its_own_profile(self):
        # The fixture root and manifest are marked test; a trusted or open
        # build must reject the root itself, before any network metadata.
        self.assertIn("sequence=31", self.client(profile="test"))
        for profile in ("trusted", "open"):
            self.assertIn("initialize=2001", self.client(2001, profile=profile))

    def test_manifest_profile_must_match_even_under_a_valid_root(self):
        path = "releases/31.json"
        manifest = json.loads(self.repo.target_bytes("releases", path))
        self.assertEqual(manifest["profile"], "test")
        manifest["profile"] = "open"
        targets = self.repo.metadata["releases"].signed
        self.repo.add_target(targets, path, encoded(manifest))
        self.repo.metadata_for("releases", targets)
        self.repo.online()
        self.client(2001)

    def test_unmarked_root_belongs_to_no_profile(self):
        value = json.loads(self.repo.files["metadata/1.root.json"])
        del value["signed"]["x_navlisten_profile"]
        self.repo.files["metadata/1.root.json"] = self.signers.sign("root", Metadata.from_dict(value))
        for profile in ("field", "test"):
            self.assertIn("initialize=2001", self.client(2001, profile=profile))

    def test_json_exact_integers_and_unicode(self):
        for value in ["18446744073709551615", '{"z":9007199254740993,"a":"café\\nPEM"}', '{"a":"\\uD83D\\uDE80"}']:
            subprocess.run([str(CLIENT), "--json", value, "1"], check=True, capture_output=True)
        for value in ['{"a":1,"a":2}', '{"a":1,"\\u0061":2}', '18446744073709551616', '1.5', '1e3',
                      '{"a":"\\u0000"}', '{"a":"\\uD800"}', '01', '{"a":1,}', '[' * 17 + '0' + ']' * 17]:
            subprocess.run([str(CLIENT), "--json", value, "0"], check=True, capture_output=True)

    def test_bad_timestamp_signature(self):
        path = "metadata/timestamp.json"
        value = json.loads(self.repo.files[path])
        value["signatures"][0]["sig"] = "00" * 70
        self.repo.files[path] = encoded(value)
        self.client(2002)

    def test_oversized_unsigned_metadata_is_malformed_not_a_storage_fault(self):
        # Anyone who can answer for the origin can send this. A storage fault (5001)
        # would stop the device checking; malformed metadata (2001) is retried.
        path = "metadata/timestamp.json"
        value = json.loads(self.repo.files[path])
        for members in (128, 129):
            value["signed"]["meta"] = {f"{index}.json": {"version": 1} for index in range(members)}
            self.repo.files[path] = encoded(value)
            self.assertIn("refresh=%d" % (2002 if members == 128 else 2001), self.client(2002 if members == 128 else 2001))

    def test_duplicate_root_signatures_cannot_meet_threshold(self):
        path = "metadata/1.root.json"
        value = json.loads(self.repo.files[path])
        value["signatures"] = [value["signatures"][0]] * 3
        self.repo.files[path] = encoded(value)
        self.client(2002)

    def test_key_id_must_bind_public_material(self):
        value = json.loads(self.repo.files["metadata/1.root.json"])
        ids = value["signed"]["roles"]
        old = ids["timestamp"]["keyids"][0]
        value["signed"]["keys"][old] = copy.deepcopy(value["signed"]["keys"][ids["snapshot"]["keyids"][0]])
        self.repo.files["metadata/1.root.json"] = self.signers.sign("root", Metadata.from_dict(value))
        self.client(2001)

    def test_roles_cannot_share_authority(self):
        value = json.loads(self.repo.files["metadata/1.root.json"])
        value["signed"]["roles"]["timestamp"]["keyids"] = value["signed"]["roles"]["snapshot"]["keyids"]
        self.repo.files["metadata/1.root.json"] = self.signers.sign("root", Metadata.from_dict(value))
        self.client(2001)

    def test_renewing_root_does_not_reset_rollback_floors(self):
        self.repo.publish_local()
        old = self.directory.parent / "old"
        shutil.copytree(self.directory, old)
        self.repo.online()
        self.repo.publish_local()
        root = Metadata.from_bytes(self.repo.files["metadata/1.root.json"])
        root.signed.version = 2
        (old / "metadata/2.root.json").write_bytes(self.signers.sign("root", root))
        self.client(0, second=(old, 2004))

    def test_new_snapshot_keys_restart_the_floors_the_old_keys_ran_forward(self):
        # One channel key with the snapshot and timestamp keys can publish that
        # channel at the largest version and generation a device reads. Nothing
        # higher exists, so only a restart of those floors lets it follow again.
        self.repo.publish_local()
        self.repo.versions["lab"] = 2**64 - 2
        self.repo.set_channel("lab", 31, "releases/31.json", generation=2**64 - 1)
        self.repo.online()
        self.repo.publish_local()
        attacked = self.directory.parent / "attacked"
        shutil.copytree(self.directory, attacked)
        # The root hands the snapshot and timestamp roles to new keys and the
        # channel is published again at ordinary numbers.
        fresh = json.loads(init_test_keys(self.directory.parent / "TEST-ONLY-next").read_bytes())
        merged = copy.deepcopy(self.signers.config)
        for role in ("root", "targets", "snapshot", "timestamp"):
            merged["roles"][role] = fresh["roles"][role]
        path = self.directory.parent / "TEST-ONLY-next/handover.json"
        atomic(path, encoded(merged), private=True)
        self.repo.rotate_root(Signers(path, profile="test"))
        self.repo.versions["lab"] = 1000
        self.repo.set_channel("lab", 31, "releases/31.json", generation=7)
        self.repo.online()
        self.assertIn("sequence=31", self.client(0))
        # A device that fetched the run-forward metadata follows the new keys too.
        output = self.client(0, first=attacked, second=(self.directory, 0))
        self.assertIn("refresh=0 sequence=31", output)
        self.assertIn("second=0", output)

    def body(self, role):
        value = self.repo.metadata[role].signed.to_dict()
        return {key: value[key] for key in value if key not in ("version", "expires")}

    def refresh_online(self, now):
        """What release-refresh-online publishes: the online roles re-signed at the given time."""
        self.repo.now = now
        for channel in CHANNELS:
            self.repo.metadata_for(channel, copy.deepcopy(self.repo.metadata[channel].signed))
        self.repo.online()

    def test_offline_roles_renew_in_place_before_and_after_expiry(self):
        root = self.repo.files["metadata/1.root.json"]
        bodies = {role: self.body(role) for role in RENEWABLE}
        # A planned renewal, 300 days in: the bodies and keys stay, the expiry moves.
        self.repo.now = NOW + timedelta(days=300)
        self.repo.renew(RENEWABLE)
        self.repo.online()
        self.assertEqual((self.repo.versions["targets"], self.repo.versions["releases"]), (2, 3))
        self.assertEqual({role: self.body(role) for role in RENEWABLE}, bodies)
        # Past the original expiry, routinely refreshed online roles are enough.
        later = NOW + timedelta(days=400)
        self.refresh_online(later)
        self.assertIn("sequence=31", self.client(now=later))
        Repository(self.directory, self.signers, now=later).load(root)
        # Past the renewed expiry the device refuses the chain and only a renewing
        # load reads the repository; the renewal it signs restores both.
        lapsed = NOW + timedelta(days=700)
        self.refresh_online(lapsed)
        self.assertIn("refresh=2003", self.client(2003, now=lapsed))
        with self.assertRaisesRegex(ValueError, "offline targets expired"):
            Repository(self.directory, self.signers, now=lapsed).load(root)
        expired = Repository(self.directory, self.signers, now=lapsed)
        expired.load(root, renewing=True)
        self.assertEqual(expired.expired_offline(), ["targets", "releases"])
        with self.assertRaisesRegex(ValueError, "rotate-root renews root"):
            expired.renew(("root",))
        self.repo.now = lapsed
        self.repo.renew(RENEWABLE)
        self.repo.online()
        self.assertIn("sequence=31", self.client(now=lapsed))
        renewed = Repository(self.directory, self.signers, now=lapsed)
        renewed.load(root)
        self.assertEqual(renewed.expired_offline(), [])
        self.assertEqual({role: renewed.metadata[role].signed.version for role in RENEWABLE}, {"targets": 3, "releases": 4})

    def test_root_rotation_renews_or_hands_over_the_root_keys(self):
        root = self.repo.files["metadata/1.root.json"]
        # Two years on, root has expired: a renewing load still authenticates
        # the chain, and the same keys sign root 2 so the device walks to it.
        lapsed = NOW + timedelta(days=800)
        self.refresh_online(lapsed)
        self.assertIn("refresh=2003", self.client(2003, now=lapsed))
        with self.assertRaisesRegex(ValueError, "offline root expired"):
            Repository(self.directory, self.signers, now=lapsed).load(root)
        Repository(self.directory, self.signers, now=lapsed).load(root, renewing=True)
        self.repo.now = lapsed
        self.assertEqual(self.repo.rotate_root(), 2)
        self.assertIs(self.repo.signers, self.signers)
        self.repo.renew(RENEWABLE)
        self.repo.online()
        self.assertIn("sequence=31", self.client(now=lapsed))
        checked = Repository(self.directory, self.signers, now=lapsed)
        checked.load(root)
        self.assertEqual((checked.versions["root"], checked.versions["targets"]), (2, 2))
        # Handing over: root 3 names the next configuration's root, targets,
        # snapshot and timestamp keys and carries both thresholds; the targets
        # role is re-signed by its new keys, and the delegated keys cannot move.
        fresh = json.loads(init_test_keys(self.directory.parent / "TEST-ONLY-next").read_bytes())
        with self.assertRaisesRegex(ValueError, "delegated releases keys"):
            self.repo.rotate_root(Signers(self.directory.parent / "TEST-ONLY-next/signers.json", profile="test"))
        merged = copy.deepcopy(self.signers.config)
        for role in ("root", "targets", "snapshot", "timestamp"):
            merged["roles"][role] = fresh["roles"][role]
        path = self.directory.parent / "TEST-ONLY-next/handover.json"
        atomic(path, encoded(merged), private=True)
        replacement = Signers(path, profile="test")
        self.assertEqual(self.repo.rotate_root(replacement), 3)
        self.assertIs(self.repo.signers, replacement)
        self.assertEqual(self.repo.versions["targets"], 3)
        rotated = Metadata.from_bytes(self.repo.files["metadata/3.root.json"])
        expected = {key.keyid for keys in (self.signers.keys["root"], replacement.keys["root"]) for key in keys}
        self.assertEqual(set(rotated.signatures), expected)
        self.assertEqual(set(rotated.signed.roles["targets"].keyids), {key.keyid for key in replacement.keys["targets"]})
        self.repo.online()
        self.assertIn("sequence=31", self.client(now=lapsed))
        checked = Repository(self.directory, replacement, now=lapsed)
        checked.load(root)
        self.assertEqual((checked.versions["root"], checked.versions["targets"]), (3, 3))
        # The retired configuration can no longer rotate: root 3's threshold is not its own.
        retired = Repository(self.directory, self.signers, now=lapsed)
        retired.load(root)
        with self.assertRaisesRegex(ValueError, "current root's signing threshold"):
            retired.rotate_root()

    def test_repository_paths_cannot_escape_before_writing(self):
        self.repo.files["targets/../../escape.bin"] = b"escaped"
        with self.assertRaisesRegex(ValueError, "path"):
            self.repo.publish_local()
        self.assertFalse((self.directory.parent / "escape.bin").exists())

    def test_signed_expired_timestamp(self):
        md = self.repo.metadata["timestamp"]
        md.signed.expires = NOW - timedelta(seconds=1)
        self.repo.files["metadata/timestamp.json"] = self.signers.sign("timestamp", md)
        self.client(2003)

    def test_snapshot_hash_mismatch(self):
        path = f"metadata/{self.repo.versions['snapshot']}.snapshot.json"
        self.repo.files[path] += b" "
        self.client(4001)

    def test_universal_release_fits_every_board(self):
        # The initial release is NEO-only. An empty family means the manifest names no board.
        self.assertIn("sequence=31", self.client())
        others = ("gnss-color-zed-x20", "gnss-color-max", "gnss-color-mosaic-p3", "")
        for family in others:
            self.client(3002, family=family)
        self.repo.add_release(board_family="gnss-color", sequence=32, version="0.1.1", revision="b" * 40, image=b"image",
            boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"notes")
        for family in (None, "gnss-color-neo", *others):
            self.assertIn("sequence=32", self.client(family=family))

    def test_wrong_board_layout(self):
        self.repo.add_release(board_family="gnss-color-neo", sequence=32, version="0.1.1", revision="b" * 40, image=b"image", boot_key_id="ab" * 32,
            provenance=b"{}", licenses=b"[]", notes=b"notes", layout=1)
        self.client(3002)

    def test_universal_lab_candidate_respects_board_revision(self):
        self.repo.add_release(board_family="gnss-color", sequence=32, version="0.1.1", revision="b" * 40,
            image=b"image", boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"notes",
            hardware_min=2, hardware_max=2)
        self.assertIn("sequence=32", self.client(family="gnss-color-zed-x20", revision=2))
        self.client(3002, family="gnss-color-zed-x20", revision=1)
        self.client(3002, family="gnss-color-zed-x20", revision=3)

    def test_rollout_zero_and_withdrawal(self):
        self.repo.set_channel("lab", 31, "releases/31.json", percentage=0)
        self.repo.online()
        self.client(3003)

    def test_rollout_uses_complete_typed_128_bit_identity(self):
        salt = bytes(range(32))
        uid = bytes.fromhex("000310000102030405060708090a0b0c0d0e0f") + bytes(16)
        digest = hashlib.sha256(salt + uid + (31).to_bytes(8, "big")).digest()
        bucket = int.from_bytes(digest[:2], "big") % 100
        self.repo.set_channel("lab", 31, "releases/31.json", percentage=bucket, salt=salt.hex())
        self.repo.online()
        self.client(3003)
        self.repo.set_channel("lab", 31, "releases/31.json", percentage=bucket + 1, salt=salt.hex())
        self.repo.online()
        self.client()

    def test_withdrawal(self):
        self.repo.set_channel("lab", 31, "releases/31.json", withdrawn=[31])
        self.repo.online()
        self.client(3002)

    def test_downgrade_metadata_rejected(self):
        self.repo.publish_local()
        old = self.directory.parent / "old"
        shutil.copytree(self.directory, old)
        self.repo.set_channel("lab", 31, "releases/31.json", percentage=25)
        self.repo.online()
        # Cohort eligibility is independent of rollback protection; use 100%.
        self.repo.set_channel("lab", 31, "releases/31.json", percentage=100)
        self.repo.online()
        self.client(0, second=(old, 2004))

    def test_failed_refresh_retains_timestamp_after_restart(self):
        self.repo.publish_local()
        old = self.directory.parent / "old"
        shutil.copytree(self.directory, old)
        self.repo.online()
        path = f"metadata/{self.repo.versions['snapshot']}.snapshot.json"
        self.repo.files.pop(path)
        self.client(1002, second=(old, 2004))

    def test_failed_refresh_retains_snapshot_after_restart(self):
        self.repo.publish_local()
        old = self.directory.parent / "old"
        shutil.copytree(self.directory, old)
        self.repo.set_channel("lab", 31, "releases/31.json", percentage=100)
        self.repo.online()
        # Let an authorized newer timestamp point at the old snapshot. Its
        # signature is valid; the persisted snapshot version must reject it.
        timestamp = Metadata.from_bytes((old / "metadata/timestamp.json").read_bytes())
        timestamp.signed.version = self.repo.versions['timestamp'] + 1
        (old / "metadata/timestamp.json").write_bytes(self.signers.sign("timestamp", timestamp))
        path = f"metadata/{self.repo.versions['lab']}.lab.json"
        self.repo.files.pop(path)
        self.client(1002, second=(old, 2004))

    def test_wrong_ahead_clock_cannot_ratchet_trusted_time(self):
        # A refresh has persisted trusted time NOW. A later refresh whose SNTP clock reads
        # ten years ahead must be refused as a time failure before any role is evaluated, so
        # the persisted value stays put and a refresh at the correct time still succeeds.
        self.repo.publish_local()
        old = self.directory.parent / "old"
        shutil.copytree(self.directory, old)
        out = self.client(0, second=(old, 1003), second_now=NOW + timedelta(days=3653), third=0)
        self.assertIn("second=1003 trusted_time=1800000000\n", out)
        self.assertIn("third=0 trusted_time=1800000000\n", out)

    def test_board_qualified_clock_may_pass_the_window(self):
        # The same jump from the board's GNSS/RTC time is a device that was shelved, not a
        # spoofed clock: against metadata re-signed at that later date it refreshes and
        # ratchets the trusted time, while the SNTP-only clock is still refused.
        self.repo.publish_local()
        old = self.directory.parent / "old"
        shutil.copytree(self.directory, old)
        later = NOW + timedelta(days=500)
        self.repo.now = later
        self.repo.add_release(board_family="gnss-color-neo", sequence=32, version="0.2.0", revision="b" * 40,
            image=b"firmware fixture" * 50, boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"Later release\n")
        self.repo.set_channel("lab", 32, "releases/32.json", percentage=100)
        # The top-level targets role is only signed at bootstrap; renew it so nothing has expired.
        self.repo.metadata_for("targets", self.repo.metadata["targets"].signed)
        self.repo.online()
        out = self.client(0, first=old, second=(self.directory, 1003), second_now=later)
        self.assertIn("second=1003 trusted_time=1800000000\n", out)
        out = self.client(0, first=old, second=(self.directory, 0), second_now=later, second_trusted=True)
        self.assertIn(f"second=0 trusted_time={int(later.timestamp())}\n", out)

    def test_manifest_published_slightly_ahead_of_the_device_clock(self):
        # `published` is the publisher's wall clock at signing. A device that checks within
        # seconds of a publish, or whose SNTP clock lags a little, must not read the manifest
        # as malformed and back off for an hour; a stamp a day ahead is still malformed.
        self.repo.now = NOW + timedelta(seconds=60)
        self.repo.add_release(board_family="gnss-color-neo", sequence=32, version="0.1.1", revision="b" * 40,
            image=b"image", boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"notes")
        self.assertIn("sequence=32", self.client(now=NOW))
        self.repo.now = NOW + timedelta(days=1)
        self.repo.add_release(board_family="gnss-color-neo", sequence=33, version="0.1.2", revision="c" * 40,
            image=b"image", boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"notes")
        self.client(2001, now=NOW)

    def test_withdrawal_does_not_depend_on_manifest_download(self):
        self.repo.set_channel("lab", 31, "releases/31.json", withdrawn=[31])
        self.repo.online()
        for path in list(self.repo.files):
            if path.startswith("targets/releases/"):
                self.repo.files.pop(path)
        self.client(3002)

    def test_immutable_content_cannot_be_replaced(self):
        self.repo.publish_local()
        self.repo.files["metadata/1.root.json"] += b" "
        with self.assertRaisesRegex(ValueError, "immutable"):
            self.repo.publish_local()

    def test_release_numbers_are_immutable_and_index_preserves_selected_channels(self):
        self.repo.set_channel("stable",31,"releases/31.json")
        for sequence in range(32,42):
            self.repo.add_release(board_family="gnss-color-neo", sequence=sequence,version="0.1.0",revision="a"*40,image=b"fixture",boot_key_id="ab"*32,provenance=b"{}",licenses=b"[]",notes=b"Notes")
        targets=self.repo.metadata["releases"].signed.targets
        self.assertLessEqual(len(targets),32)
        self.assertIn("releases/31.json",targets)
        self.assertIn("releases/41.json",targets)
        with self.assertRaisesRegex(ValueError,"already exists"):
            self.repo.add_release(board_family="gnss-color-neo", sequence=41,version="0.1.0",revision="a"*40,image=b"other",boot_key_id="ab"*32,provenance=b"{}",licenses=b"[]",notes=b"Notes")


class FieldCatalogTests(unittest.TestCase):
    """The field catalog signs with real encrypted keys through the file adapter."""

    @classmethod
    def setUpClass(cls):
        cls.workspace = tempfile.TemporaryDirectory(prefix="navlisten-field-")
        cls.base = Path(cls.workspace.name)
        cls.keys, passphrase = init_release_keys(cls.base / "field-keys", "field")
        cls.environment = patch.dict(os.environ, {PASSPHRASE_ENV: passphrase})
        cls.environment.start()
        cls.signers = Signers(cls.keys, profile="field")
        cls.directory = cls.base / "repo"
        cls.repo = Repository(cls.directory, cls.signers, now=NOW)
        cls.repo.bootstrap()
        cls.repo.add_release(board_family="gnss-color-neo", sequence=31, version="0.1.0", revision="a" * 40,
            image=b"firmware fixture" * 50, boot_key_id="ab" * 32, provenance=b"{}", licenses=b"[]", notes=b"Field release\n")
        cls.repo.publish_local()

    @classmethod
    def tearDownClass(cls):
        cls.environment.stop()
        cls.workspace.cleanup()

    def client(self, expected, profile):
        result = subprocess.run([str(CLIENT), str(self.directory), str(expected), f"--profile={profile}"], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout

    def test_both_hardware_profiles_accept_the_field_root_and_manifest(self):
        root = json.loads((self.directory / "metadata/1.root.json").read_bytes())
        self.assertEqual(root["signed"]["x_navlisten_profile"], "field")
        self.assertEqual(json.loads(self.repo.target_bytes("releases", "releases/31.json"))["profile"], "field")
        for hardware in ("open", "trusted"):
            result = subprocess.run([str(CLIENT), str(self.directory), "0", "--hardware=" + hardware], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("sequence=31", result.stdout)
        self.assertIn("initialize=2001", self.client(2001, "test"))

    def test_field_signers_cannot_extend_the_test_catalog(self):
        with self.assertRaisesRegex(ValueError, "separate signer configuration"):
            Signers(self.keys, profile="test")

    def test_stored_field_repository_refuses_a_root_marked_for_another_track(self):
        value = json.loads((self.directory / "metadata/1.root.json").read_bytes())
        value["signed"]["x_navlisten_profile"] = "trusted"
        forged = self.signers.sign("root", Metadata.from_dict(value))
        with self.assertRaisesRegex(ValueError, "wrong trust profile"):
            Repository(self.directory, self.signers, now=NOW).load(forged)


if __name__ == "__main__":
    unittest.main()
