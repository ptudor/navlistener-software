import base64
import contextlib
import copy
from datetime import datetime, timedelta, timezone
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
import urllib.error

import build_idf
from fixtures import PASSPHRASE_ENV, init_release_keys
import origin
import publisher
import release
import repository as repository_module
from firmware_signing import board_family, keys, sign_image, verify_image
from repository import Repository, Signers, digest, encoded, init_test_keys

class BuildAdapterTests(unittest.TestCase):
    def test_build_pass_discards_work_and_resumes_from_small_receipts(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary).resolve()
            source, transaction, scratch = base / "project", base / "transaction", base / "scratch"
            (source / "go").mkdir(parents=True)
            (source / "go/Makefile").write_text("check:\n\t@true\n")
            release.git("init", "-q", cwd=source)
            release.git("add", ".", cwd=source)
            release.git("-c", "user.name=Test", "-c", "user.email=test@example.invalid",
                        "commit", "-qm", "Fixture", cwd=source)
            tx = {"revision": release.git("rev-parse", "HEAD", cwd=source), "phase": "reserved"}
            adapter = base / "build.py"
            adapter.write_text(
                "from pathlib import Path\nimport json,sys\n"
                "request=json.load(sys.stdin)\nbuild=Path(request['build'])\nbuild.mkdir()\n"
                "(build/'intermediate.o').write_bytes(b'compiler work')\n"
                "with Path(sys.argv[1]).open('a') as log: print(build,file=log)\n"
                "if Path(sys.argv[2]).exists(): sys.exit(1)\n"
                "outputs={name:str(build/name) for name in ('elf','image','licenses','provenance')}\n"
                "for name,path in outputs.items(): Path(path).write_text(name)\n"
                "print(json.dumps(outputs))\n")
            calls, fail = base / "calls", base / "fail"
            config = {"track": "open", "root": "fixture", "build_scratch_dir": str(scratch),
                      "build_command": [sys.executable, str(adapter), str(calls), str(fail)]}
            with patch.object(release, "SOURCE", source):
                first = release.build_pass(transaction, tx, config, 1)
                self.assertEqual(list(scratch.iterdir()), [])
                self.assertEqual(set(p.name for p in (transaction / "build-inputs").iterdir()),
                                 {"image", "licenses", "provenance"})
                self.assertEqual(first["elf"], {"sha256": digest(b"elf")})
                fail.touch()
                with self.assertRaises(subprocess.CalledProcessError):
                    release.build_pass(transaction, tx, config, 2)
                self.assertEqual(list(scratch.iterdir()), [])
                self.assertFalse((transaction / "build-2.json").exists())
                self.assertEqual(release.build_pass(transaction, tx, config, 1), first)
                fail.unlink()
                second = release.build_pass(transaction, tx, config, 2)
                self.assertEqual(second, {key: {"sha256": item["sha256"]} for key, item in first.items()})
                paths = calls.read_text().splitlines()
                self.assertEqual(len(paths), 3)
                self.assertNotEqual(paths[0], paths[1])
                self.assertEqual(paths[1], paths[2])
                self.assertEqual(list(scratch.iterdir()), [])
                Path(first["image"]["path"]).write_bytes(b"changed")
                with self.assertRaisesRegex(ValueError, "output changed"):
                    release.build_pass(transaction, tx, config, 1)

    def test_license_inventory_ignores_synthetic_component_and_keeps_public_paths(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary).resolve()
            source, idf = base / "source", base / "idf"
            component = source / "esp32/components/example"
            component.mkdir(parents=True)
            idf.mkdir()
            (source / "LICENSE").write_text("Project license\n")
            (idf / "LICENSE").write_text("SDK license\n")
            (component / "NOTICE").write_text("Component notice\n")
            notices = build_idf.license_inventory(source, idf, {
                "build_component_paths": [str(component), ""]})
            self.assertEqual([n["path"] for n in notices], [
                "LICENSE", "esp-idf/LICENSE", "esp32/components/example/NOTICE"])
            self.assertNotIn(str(base), json.dumps(notices))

    def test_dirty_flag_is_kept_and_may_only_mean_the_regenerated_lock(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = Path(temporary).resolve()
            git = lambda *args: subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t.invalid", "-C", str(source), *args], check=True, capture_output=True)
            git("init", "-q")
            (source / "esp32").mkdir()
            (source / "esp32/dependencies.lock").write_text("a\n")
            (source / "esp32/main.c").write_text("int main;\n")
            git("add", "."); git("commit", "-q", "-m", "fixture")
            build_idf.check_dirty(source, {"project_dirty": False})
            with self.assertRaisesRegex(ValueError, "could not establish"):
                build_idf.check_dirty(source, {"project_dirty": None})
            (source / "esp32/dependencies.lock").write_text("b\n")
            build_idf.check_dirty(source, {"project_dirty": True})
            (source / "esp32/main.c").write_text("int main = 1;\n")
            with self.assertRaisesRegex(ValueError, "beyond esp32/dependencies.lock"):
                build_idf.check_dirty(source, {"project_dirty": True})
            git("checkout", "--", "esp32/main.c")
            (source / "esp32/extra.c").write_text("\n")
            with self.assertRaisesRegex(ValueError, "beyond esp32/dependencies.lock"):
                build_idf.check_dirty(source, {"project_dirty": True})

    def test_license_inventory_refuses_external_notice_symlink(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary).resolve()
            source, idf = base / "source", base / "idf"
            source.mkdir()
            idf.mkdir()
            outside = base / "outside"
            outside.write_text("Unpinned notice\n")
            (source / "NOTICE").symlink_to(outside)
            with self.assertRaisesRegex(ValueError, "outside the pinned"):
                build_idf.license_inventory(source, idf, {"build_component_paths": []})

class AdapterTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.workspace = tempfile.TemporaryDirectory(prefix="navlisten-adapters-")
        cls.base = Path(cls.workspace.name)
        cls.signers = Signers(init_test_keys(cls.base / "TEST-ONLY-keys"), profile="test")
        cls.open_keys, passphrase = init_release_keys(cls.base / "open-keys", "open")
        cls.environment = patch.dict(os.environ, {PASSPHRASE_ENV: passphrase})
        cls.environment.start()
        cls.open = Signers(cls.open_keys, profile="open")

    @classmethod
    def tearDownClass(cls):
        cls.environment.stop()
        cls.workspace.cleanup()

    def image(self, length=700):
        data = bytearray(length)
        data[0] = 0xe9; data[1] = 1; data[12] = 9
        data[288:304] = b"NVFOTA1\0\x02\x01\x01\x00\x03\x00\x00\x00"
        return bytes(data)

    def test_firmware_signature_binds_image_key_and_four_mib_limit(self):
        public, active = keys(self.signers.config, False)
        image, _ = sign_image(self.image(0x200001), self.signers.config, False)
        verify_image(image, public[active])
        for at in (0, -4096, -4050, -2900):
            corrupt = bytearray(image); corrupt[at] ^= 1
            with self.assertRaises(Exception): verify_image(bytes(corrupt), public[active])
        with self.assertRaises(Exception): verify_image(image, public[1])
        with self.assertRaises(ValueError): sign_image(self.image(0x400001), self.signers.config, False)
        old = bytearray(self.image()); old[296] = 1
        with self.assertRaises(ValueError): sign_image(bytes(old), self.signers.config, False)
        # Byte 297 names the board; a release follows it, and an unknown board is refused.
        for board, family in ((0, "gnss-color"), (1, "gnss-color-neo"), (2, "gnss-color-zed-x20"), (3, "gnss-color-max"),
                              (5, "gnss-color-mosaic-p3")):
            marked = bytearray(self.image()); marked[297] = board
            self.assertEqual(board_family(bytes(marked)), family)
        # 4 is the ArduSimple carrier, which has no image of its own.
        for board in (4, 6, 255):
            marked = bytearray(self.image()); marked[297] = board
            with self.assertRaises(ValueError): sign_image(bytes(marked), self.signers.config, False)
        with self.assertRaises(ValueError): keys(self.signers.config, True)

    def test_file_adapter_refuses_accidental_production_test_key(self):
        private = self.signers.config["roles"]["timestamp"][0]["test_key"]
        adapter = str(Path(__file__).with_name("file_signer.py"))
        result = subprocess.run([sys.executable, adapter, "--key", private], input=b"payload", capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"encrypted external release key", result.stderr)
        result = subprocess.run([sys.executable, adapter, "--key", private, "--test-only"], input=b"payload", capture_output=True, check=True)
        from securesystemslib.signer import Signature
        signature = Signature.from_dict(json.loads(result.stdout))
        self.signers.keys["timestamp"][0].verify_signature(signature, b"payload")

    def header(self, path, data, previous=None, track="open"):
        return {"track": track, "path": path, "length": len(data), "sha256": digest(data), "previous_timestamp": previous}

    def test_origin_reads_require_the_verification_identity_and_an_official_hostname(self):
        from unittest.mock import Mock
        origin = publisher.ORIGINS["open"][0]
        path = "metadata/timestamp.json"
        with self.assertRaisesRegex(ValueError, "authenticated client"):
            publisher.fetch(origin, path)
        with self.assertRaisesRegex(ValueError, "origin_client"):
            publisher.OriginReader(None)(origin, path)
        reader = publisher.OriginReader({"certificate": "/secure/client.crt", "key": "/secure/client.key"})
        context = Mock()
        with patch.object(publisher.ssl, "create_default_context", return_value=context), \
             patch.object(publisher.urllib.request, "build_opener") as opener, \
             patch.object(publisher, "fetch", return_value=b"verified") as fetch:
            with self.assertRaisesRegex(ValueError, "restricted"):
                reader("https://other.example.invalid/", path)
            self.assertEqual(reader(origin, path), b"verified")
            self.assertEqual(reader(publisher.ORIGINS["open"][1], path), b"verified")
            context.load_cert_chain.assert_called_once_with(Path("/secure/client.crt"), Path("/secure/client.key"))
            self.assertEqual(opener.call_count, 1)
            self.assertIs(fetch.call_args.kwargs["opener"], opener.return_value)

    def test_origin_immutable_retries_timestamp_compare_and_swap(self):
        root = Path(tempfile.mkdtemp(dir=self.base))
        data = b"image"
        header = self.header("targets/image.bin", data)
        self.assertFalse(origin.write(root, "open", header, data)["already_present"])
        self.assertTrue(origin.write(root, "open", header, data)["already_present"])
        with self.assertRaisesRegex(ValueError, "immutable"):
            origin.write(root, "open", self.header("targets/image.bin", b"replacement"), b"replacement")
        old = encoded({"signed": {"version": 1}}); new = encoded({"signed": {"version": 2}})
        origin.write(root, "open", self.header("metadata/timestamp.json", old), old)
        with self.assertRaisesRegex(ValueError, "changed"):
            origin.write(root, "open", self.header("metadata/timestamp.json", new), new)
        origin.write(root, "open", self.header("metadata/timestamp.json", new, digest(old)), new)
        self.assertTrue(origin.write(root, "open", self.header("metadata/timestamp.json", new, digest(old)), new)["already_present"])
        with self.assertRaisesRegex(ValueError, "increase"):
            origin.write(root, "open", self.header("metadata/timestamp.json", old, digest(new)), old)

    def test_origin_refuses_another_tracks_upload_and_root_before_writing(self):
        root = Path(tempfile.mkdtemp(dir=self.base))
        data = b"image"
        for track, header in (("trusted", self.header("targets/image.bin", data)),
                              ("open", {k: v for k, v in self.header("targets/image.bin", data).items() if k != "track"}),
                              ("test", self.header("targets/image.bin", data, track="test"))):
            with self.assertRaisesRegex(ValueError, "different release track"):
                origin.write(root, track, header, data)
        repository = Repository(root / "candidate", self.open); repository.bootstrap()
        bootstrap = repository.files["metadata/1.root.json"]
        with self.assertRaisesRegex(ValueError, "different trust profile"):
            origin.write(root, "trusted", self.header("metadata/1.root.json", bootstrap, track="trusted"), bootstrap)
        self.assertEqual([p for p in root.iterdir() if p.name != "candidate"], [])
        self.assertFalse(origin.write(root, "open", self.header("metadata/1.root.json", bootstrap), bootstrap)["already_present"])

    def test_origin_rejects_traversal_and_symlinks_before_creating_directories(self):
        root = Path(tempfile.mkdtemp(dir=self.base)); outside = Path(tempfile.mkdtemp(dir=self.base))
        (root / "targets").symlink_to(outside, target_is_directory=True)
        for path in ("targets/new-directory/escape.bin", "targets/../../escape.bin", "/metadata/root.json"):
            with self.assertRaises(ValueError): origin.write(root, "open", self.header(path, b"x"), b"x")
        self.assertFalse((outside / "new-directory").exists())

    def test_publication_waits_for_both_origins_and_resumes_lost_timestamp_receipt(self):
        root = Path(tempfile.mkdtemp(dir=self.base))
        repository = Repository(root / "candidate", self.open); repository.bootstrap()
        image, key = sign_image(self.image(), self.open.config, True)
        repository.add_release(sequence=31, version="0.1.0", revision="a" * 40, image=image, board_family=board_family(image), boot_key_id=key,
            provenance=b"{}", licenses=b"[]", notes=b"Open release\n")
        remote = root / "origin"; remote.mkdir(); fetches=[]; origins=publisher.ORIGINS["open"]
        def upload(command, track, path, data, previous=None):
            origin.write(remote, "open", self.header(path, data, previous, track), data)
        def fetch(base, path, expected=None):
            fetches.append((base, path))
            if not (remote / path).exists(): raise urllib.error.HTTPError(base + path, 404, "absent", {}, None)
            data = (remote / path).read_bytes()
            if expected is not None: self.assertEqual(data, expected)
            return data
        bootstrap=repository.files["metadata/1.root.json"]
        with patch.object(publisher,"upload",side_effect=upload), patch.object(publisher,"fetch",side_effect=fetch):
            def lost_receipt(): raise RuntimeError("lost commit receipt")
            with self.assertRaisesRegex(RuntimeError,"lost commit"):
                publisher.publish([],"open",repository.files,None,bootstrap,["releases/31.json"],lost_receipt)
            self.assertTrue((remote / "metadata/timestamp.json").is_file())
            publisher.publish([],"open",repository.files,None,bootstrap,["releases/31.json"])
            publisher.verify_public(origins,bootstrap,["releases/31.json"],self.open.config)
        for base in origins:
            self.assertIn("/firmware/open/v1/", base)
            self.assertTrue(any(host==base and path.startswith("targets/artifacts/") for host,path in fetches))
        self.assertFalse(set(origins) & set(publisher.ORIGINS["trusted"]))
        remote2=root / "failed-origin";remote2.mkdir();remote=remote2
        def unavailable(base,path,expected=None):
            if base==origins[1]: raise OSError("backup origin unavailable")
            return fetch(base,path,expected)
        with patch.object(publisher,"upload",side_effect=upload),patch.object(publisher,"fetch",side_effect=unavailable):
            with self.assertRaisesRegex(OSError,"backup origin"):
                publisher.publish([],"open",repository.files,None,bootstrap,["releases/31.json"])
        self.assertFalse((remote / "metadata/timestamp.json").exists())
        # A publisher aimed at the wrong track's directory stops at its first object.
        remote3=root / "trusted-origin";remote3.mkdir()
        def misdirected(command, track, path, data, previous=None):
            origin.write(remote3, "trusted", self.header(path, data, previous, track), data)
        with patch.object(publisher,"upload",side_effect=misdirected),patch.object(publisher,"fetch",side_effect=fetch):
            with self.assertRaisesRegex(ValueError,"different release track"):
                publisher.publish([],"open",repository.files,None,bootstrap,["releases/31.json"])
        self.assertEqual(list(remote3.iterdir()), [])

    def test_metadata_preparation_resumes_its_frozen_signatures(self):
        state=Path(tempfile.mkdtemp(dir=self.base))
        repo=Repository(state/"repository",self.signers);repo.bootstrap()
        image,key=sign_image(self.image(),self.signers.config,False)
        repo.add_release(sequence=31,version="0.1.0",revision="a"*40,image=image,board_family=board_family(image),boot_key_id=key,provenance=b"{}",licenses=b"[]",notes=b"Notes\n")
        repo.publish_local();bootstrap=repo.files["metadata/1.root.json"]
        directory=state/"transactions/metadata-3";directory.mkdir(parents=True)
        tx={"phase":"preparing","previous_timestamp":digest(repo.files["metadata/timestamp.json"]),"action":"promote","channel":"canary","release":31,"percent":25}
        release.save_transaction(directory,tx,self.signers)
        original=repository_module.immutable
        calls=0
        def interrupted(path,data):
            nonlocal calls
            original(path,data);calls+=1
            if calls==2:raise RuntimeError("interrupted candidate write")
        with patch.object(repository_module,"immutable",side_effect=interrupted):
            with self.assertRaisesRegex(RuntimeError,"interrupted candidate"):
                release.prepare_metadata(directory,tx,{"state_dir":str(state)},self.signers,bootstrap)
        frozen=(directory/"candidate-bundle.json").read_bytes()
        restored=release.load_transaction(directory,self.signers)
        self.assertEqual(restored["phase"],"preparing")
        release.prepare_metadata(directory,restored,{"state_dir":str(state)},self.signers,bootstrap)
        self.assertFalse((directory/"candidate-bundle.json").exists())
        for name, value in json.loads(frozen).items():
            self.assertEqual((directory/"candidate"/name).read_bytes(), base64.b64decode(value))
        self.assertEqual(release.load_transaction(directory,self.signers)["phase"],"prepared")
        checked=Repository(directory/"candidate",self.signers);checked.load(bootstrap)
        self.assertEqual(checked.channel_value("canary")["percentage"],25)
        candidate = directory / "candidate"
        cache = state / "repository"
        self.assertTrue((candidate / "metadata/1.root.json").samefile(cache / "metadata/1.root.json"))
        self.assertFalse((candidate / "metadata/timestamp.json").samefile(cache / "metadata/timestamp.json"))
        self.assertEqual(digest((cache / "metadata/timestamp.json").read_bytes()), tx["previous_timestamp"])
        config = {"state_dir": str(state), "track": "test", "publish_command": [], "read_origin": None}
        with patch.object(release, "publish"), contextlib.redirect_stdout(io.StringIO()):
            release.finish(directory, restored, config, self.signers, bootstrap)
            self.assertEqual(restored["phase"], "complete")
            self.assertFalse(candidate.exists())
            release.finish(directory, restored, config, self.signers, bootstrap)
        published = release.validate_repository(Repository(cache, self.signers), bootstrap)
        self.assertEqual(published.channel_value("canary")["percentage"], 25)

    def aged_state(self, days):
        """A published test repository bootstrapped the given number of days before the real clock."""
        state = Path(tempfile.mkdtemp(dir=self.base))
        repo = Repository(state / "repository", self.signers, now=datetime.now(timezone.utc) - timedelta(days=days))
        repo.bootstrap()
        image, key = sign_image(self.image(), self.signers.config, False)
        repo.add_release(sequence=31, version="0.1.0", revision="a" * 40, image=image, board_family=board_family(image), boot_key_id=key, provenance=b"{}", licenses=b"[]", notes=b"Notes\n")
        repo.publish_local()
        return state, repo.files["metadata/1.root.json"], digest(repo.files["metadata/timestamp.json"])

    def test_offline_renewal_transactions_start_from_an_expired_repository(self):
        # The transactions use the real clock; this repository's targets and
        # releases expired 35 days ago while root has two years to run.
        state, bootstrap, previous = self.aged_state(400)
        directory = state / "transactions/metadata-3"; directory.mkdir(parents=True)
        tx = {"phase": "preparing", "previous_timestamp": previous, "action": "renew-offline", "roles": ["targets", "releases"],
              "new_signers": None, "release": None, "channel": None, "percent": None}
        release.save_transaction(directory, tx, self.signers)
        with self.assertRaisesRegex(ValueError, "offline targets expired"):
            Repository(state / "repository", self.signers).load(bootstrap)
        release.prepare_metadata(directory, tx, {"state_dir": str(state), "track": "test"}, self.signers, bootstrap)
        self.assertEqual(release.load_transaction(directory, self.signers)["phase"], "prepared")
        checked = Repository(directory / "candidate", self.signers); checked.load(bootstrap)
        self.assertEqual((checked.versions["targets"], checked.versions["releases"], checked.versions["root"]), (2, 3, 1))
        # Root expired as well: only a rotation starts, and it leaves the other
        # offline roles for renew-offline to follow, so its candidate check is relaxed.
        state, bootstrap, previous = self.aged_state(800)
        directory = state / "transactions/metadata-3"; directory.mkdir(parents=True)
        tx = {**tx, "action": "rotate-root", "roles": []}
        release.save_transaction(directory, tx, self.signers)
        release.prepare_metadata(directory, tx, {"state_dir": str(state), "track": "test"}, self.signers, bootstrap)
        self.assertEqual(release.load_transaction(directory, self.signers)["phase"], "prepared")
        with self.assertRaisesRegex(ValueError, "offline targets expired"):
            Repository(directory / "candidate", self.signers).load(bootstrap)
        checked = Repository(directory / "candidate", self.signers); checked.load(bootstrap, renewing=True)
        self.assertEqual((checked.versions["root"], checked.expired_offline()), (2, ["targets", "releases"]))

    def test_lifetime_report_warns_ninety_days_before_an_offline_role_expires(self):
        state, bootstrap, _ = self.aged_state(0)
        def report(days):
            repository = Repository(state / "repository", self.signers, now=datetime.now(timezone.utc) + timedelta(days=days))
            repository.load(bootstrap, renewing=True)
            out, err = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                release.report_lifetimes(repository)
            return out.getvalue(), err.getvalue()
        out, err = report(10)
        self.assertRegex(out, r"root\s+version 1\s+expires \d{4}-\d{2}-\d{2}  7(19|20) days left")
        self.assertRegex(out, r"timestamp\s+version 2\s+expires \d{4}-\d{2}-\d{2}  [34] days left")
        self.assertEqual(err, "")
        out, err = report(300)
        self.assertIn("warning: offline targets expires in 6", err)
        self.assertIn("make release-renew-offline ROLES=targets", err)
        self.assertIn("make release-renew-offline ROLES=releases", err)
        self.assertNotIn("rotate-root", err)
        out, err = report(700)
        self.assertIn("warning: offline targets has expired", err)
        self.assertIn("warning: offline root expires in", err)
        self.assertIn("make release-rotate-root", err)
        self.assertRegex(out, r"targets\s+version 1\s+expires \d{4}-\d{2}-\d{2}  expired 33[45] days ago")

    def release_config(self, **changes):
        directory = Path(tempfile.mkdtemp(dir=self.base))
        state = directory / "state"
        if not (self.base / "open-state").exists():
            repository = Repository(self.base / "open-state/repository", self.open); repository.bootstrap(); repository.publish_local()
            (self.base / "open-state/trust-root.json").write_bytes(repository.files["metadata/1.root.json"])
        value = {"track": "open", "open_approved": True, "state_dir": str(state), "signers": str(self.open_keys),
            "root": str(self.base / "open-state/trust-root.json"), "branch": "main", "remotes": ["origin", "github"],
            "build_command": [sys.executable], "publish_command": [sys.executable]}
        value.update(changes)
        path = directory / "release.json"
        path.write_bytes(encoded({k: v for k, v in value.items() if v is not None}))
        return path

    def test_release_configuration_names_one_approved_track_with_matching_keys_and_root(self):
        config, signers, bootstrap = release.configuration(self.release_config())
        self.assertEqual(config["origins"], publisher.ORIGINS["open"])
        self.assertEqual(signers.profile, "open")
        for changes, message in (({"track": None}, "must name its track"), ({"track": "production"}, "must name its track"),
                ({"track": "test"}, "must name its track"), ({"open_approved": False}, "open track is not approved"),
                ({"open_approved": None}, "open track is not approved"), ({"trusted_approved": True}, "another track's approval"),
                ({"track": "trusted", "open_approved": None, "trusted_approved": True}, "separate signer configuration"),
                ({"signers": str(self.signers.path)}, "separate signer configuration")):
            with self.assertRaisesRegex(ValueError, message):
                release.configuration(self.release_config(**changes))
        test_state = self.base / "test-state"
        if not test_state.exists():
            repository = Repository(test_state / "repository", self.signers); repository.bootstrap()
            test_state.mkdir(exist_ok=True); (test_state / "trust-root.json").write_bytes(repository.files["metadata/1.root.json"])
        with self.assertRaisesRegex(ValueError, "marked for another profile"):
            release.configuration(self.release_config(root=str(test_state / "trust-root.json")))

    def test_common_release_signs_once_and_both_tracks_must_authorize_the_identical_image(self):
        opened, open_signers, open_root = release.configuration(self.release_config())
        work = Path(tempfile.mkdtemp(dir=self.base))
        trusted_keys, secret = init_release_keys(work / "keys", "trusted")
        # Keep the independent fixture vaults unlocked at the same time.
        trusted_keys.write_text(trusted_keys.read_text().replace(PASSPHRASE_ENV, "NAVLISTEN_FIXTURE_TRUSTED"))
        with patch.dict(os.environ, {"NAVLISTEN_FIXTURE_TRUSTED": secret}):
            trusted_state = work / "trusted"
            repo = Repository(trusted_state / "repository", Signers(trusted_keys, profile="trusted"))
            repo.bootstrap()
            repo.publish_local()
            trusted_root = trusted_state / "trust-root.json"
            trusted_root.write_bytes(repo.files["metadata/1.root.json"])
            common = {"roots": {"open": opened["root"], "trusted": str(trusted_root)}, "image_signers": str(trusted_keys)}
            trusted_path = self.release_config(track="trusted", open_approved=None, trusted_approved=False,
                state_dir=str(trusted_state), signers=str(trusted_keys), root=str(trusted_root), common_application=common)
            open_path = self.release_config(state_dir=opened["state_dir"], common_application=common,
                                            common_peer_config=str(trusted_path))
            opened, open_signers, open_root = release.configuration(open_path, prepare_only=True)
            trusted, trusted_signers, bootstrap = release.configuration(trusted_path, prepare_only=True)
            identity, _ = release.common_application(opened)
            self.assertEqual(identity, release.common_application(trusted)[0])
            with self.assertRaisesRegex(ValueError, "incorrect common trusted root"):
                release.common_application(dict(opened, common_application=dict(common, roots=dict.fromkeys(common["roots"], opened["root"]))))
            with self.assertRaisesRegex(ValueError, "Trusted hardware image key"):
                release.common_application(dict(opened, common_application=dict(common, image_signers=str(self.open_keys))))

            state = Path(opened["state_dir"])
            shutil.copytree(self.base / "open-state/repository", state / "repository")
            directory = state / "transactions/7"
            directory.mkdir(parents=True)
            image = bytearray(self.image(65536))
            revision = "abc1234" + "0" * 33
            image[32:36] = bytes.fromhex("3254cdab")
            image[48:63] = b"1.0.0+7.abc1234"
            image[80:93] = b"navfeeder-esp"
            image[297] = 0
            provenance = {"trust_profile": "common", "source_revision": revision, "unsigned_image_sha256": digest(image),
                          "bootstrap_roots_sha256": identity["roots_sha256"]}
            with self.assertRaisesRegex(ValueError, "secure boot page padding"):
                release.check_common_build(image[:-1], provenance, identity, revision)
            with self.assertRaisesRegex(ValueError, "provenance differs"):
                release.check_common_build(image, dict(provenance, bootstrap_roots_sha256={}), identity, revision)
            notes = b"Common release"
            (directory / "notes.md").write_bytes(notes)
            tx = dict(sequence=7, version="1.0.0", revision=revision, phase="built", common_application=identity,
                      notes_sha256=digest(notes), prepared_from_timestamp=digest((state / "repository/metadata/timestamp.json").read_bytes()),
                      previous_timestamp=None, build={})
            for name, data in {"image": image, "elf": b"test ELF", "provenance": encoded(provenance), "licenses": b"[]"}.items():
                artifact = directory / "build-inputs" / name
                artifact.parent.mkdir(exist_ok=True)
                artifact.write_bytes(data)
                tx["build"][name] = {"path": str(artifact), "sha256": digest(data)}
            with contextlib.redirect_stdout(io.StringIO()), patch.object(release, "publish") as publish:
                release.finish(directory, tx, opened, open_signers, open_root, prepare_only=True)
                self.assertFalse((directory / "build-inputs").exists())
                with self.assertRaisesRegex(ValueError, "both tracks"):
                    release.require_common_peer(tx, opened)
                with patch.object(release, "git", side_effect=["7", "1.0.0"]), patch.object(release, "sign_image") as signing:
                    release.adopt_common(7, open_path, trusted, trusted_signers, bootstrap, {})
                    signing.assert_not_called()
                release.require_common_peer(tx, opened)
                publish.assert_not_called()
            image = (directory / "signed-image.bin").read_bytes()
            self.assertEqual(image, (trusted_state / "transactions/7/signed-image.bin").read_bytes())
            for track, path, signers, root in (("open", directory, open_signers, open_root),
                    ("trusted", trusted_state / "transactions/7", trusted_signers, bootstrap)):
                candidate = Repository(path / "candidate", signers)
                candidate.load(root)
                manifest = json.loads(candidate.target_bytes("releases", "releases/7.json"))
                self.assertEqual((manifest["profile"], manifest["sha256"]), (track, digest(image)))
                self.assertEqual(candidate.channel_value("lab")["release_sequence"], 7)
                self.assertEqual(candidate.channel_value("stable")["release_sequence"], 0)

            # A second privately prepared common build extends each track's own
            # history. Refuse a pending Trusted build that names other bytes.
            successor = state / "transactions/8"
            successor.mkdir()
            (successor / 'notes.md').write_bytes(notes)
            unsigned = bytearray(image[:-4096])
            unsigned[48:63] = b'1.0.0+8.def5678'
            revision8 = 'def5678' + '0' * 33
            build = {}
            for name, data in {'image': unsigned, 'elf': b'test ELF', 'licenses': b'[]', 'provenance': encoded(dict(provenance,
                    source_revision=revision8, unsigned_image_sha256=digest(unsigned)))}.items():
                artifact = successor / name
                artifact.write_bytes(data)
                build[name] = {'path': str(artifact), 'sha256': digest(data)}
            next_tx = dict(sequence=8, supersedes=7, version='1.0.0', revision=revision8, phase='built',
                           common_application=identity, notes_sha256=digest(notes), build=build,
                           prepared_from_timestamp=tx['prepared_from_timestamp'], previous_timestamp=None)
            prior = release.load_transaction(trusted_state / 'transactions/7', trusted_signers)
            later = trusted_state.with_name("delayed-trusted")
            shutil.copytree(trusted_state, later)
            with contextlib.redirect_stdout(io.StringIO()):
                release.finish(successor, next_tx, opened, open_signers, open_root, prepare_only=True)
                with patch.object(release, 'git', side_effect=['8','1.0.0','']), self.assertRaisesRegex(ValueError,'different common'):
                    release.adopt_common(8, open_path, trusted, trusted_signers, bootstrap, {'7': dict(prior, image_sha256='0'*64)})
                with patch.object(release, 'git', side_effect=['8','1.0.0','']):
                    release.adopt_common(8, open_path, trusted, trusted_signers, bootstrap, {'7': prior})
            release.require_common_peer(next_tx, opened)
            self.assertFalse((directory / "candidate").exists())
            self.assertFalse((trusted_state / "transactions/7/candidate").exists())
            next_trusted = Repository(trusted_state / 'transactions/8/candidate', trusted_signers)
            next_trusted.load(bootstrap)
            self.assertEqual(next_trusted.channel_value('lab')['release_sequence'], 8)
            self.assertEqual(json.loads(next_trusted.target_bytes('releases','releases/7.json'))['sha256'], digest(image))

            # Open can publish before Trusted. Advancing the pending Trusted
            # branch still needs a matching predecessor and an explicit choice.
            del next_tx['supersedes']
            release.save_transaction(successor, next_tx, open_signers)
            delayed = dict(trusted, state_dir=str(later))
            with patch.object(release, 'git', side_effect=['8','1.0.0','']), self.assertRaisesRegex(ValueError, 'Open predecessor'):
                release.adopt_common(8, open_path, delayed, trusted_signers, bootstrap, {'7': prior}, supersede=7)
            release.save_transaction(directory, dict(tx, phase='complete'), open_signers)
            # A later Trusted adoption reads the published objects after Open retires staging.
            release.stage_objects(successor / "candidate", state / "repository")
            release.atomic(state / "repository/metadata/timestamp.json",
                           (successor / "candidate/metadata/timestamp.json").read_bytes())
            release.save_transaction(successor, dict(next_tx, phase="complete"), open_signers)
            shutil.rmtree(successor / "candidate")
            with patch.object(release, 'git', side_effect=['8','1.0.0','']), contextlib.redirect_stdout(io.StringIO()):
                release.adopt_common(8, open_path, delayed, trusted_signers, bootstrap, {'7': prior}, supersede=7)
            self.assertEqual(release.load_transaction(later/'transactions/8', trusted_signers)['supersedes'], 7)

    def test_prepare_release_checks_the_local_inventory_before_publication(self):
        config_path = self.release_config(open_approved=False, publish_command=None)
        config, signers, root = release.configuration(config_path, prepare_only=True)
        with self.assertRaisesRegex(ValueError, "open track is not approved"):
            release.configuration(config_path)
        directory = Path(config["state_dir"]) / "transactions/2"
        candidate = directory / "candidate"
        directory.mkdir(parents=True)
        shutil.copytree(self.base / "open-state/repository", candidate)
        artifact = candidate / "sample.bin"
        artifact.write_bytes(b"sample")
        tx = {"phase": "signed", "sequence": 2, "revision": "a" * 40, "prepared_from_timestamp": "b" * 64}
        release.freeze_candidate(directory, tx, signers)
        with patch.object(release, "public_timestamp") as public, patch.object(release, "git") as git, patch.object(release, "publish") as publish, \
                contextlib.redirect_stdout(io.StringIO()):
            release.finish(directory, tx, config, signers, root, prepare_only=True)
            self.assertEqual(release.load_transaction(directory, signers)["phase"], "prepared")
            public.assert_not_called()
            public.return_value = "c" * 64
            with self.assertRaisesRegex(ValueError, "public timestamp differs"):
                release.finish(directory, tx, config, signers, root)
            artifact.write_bytes(b"changed")
            with self.assertRaisesRegex(ValueError, "transaction output differs"):
                release.finish(directory, tx, config, signers, root, prepare_only=True)
            git.assert_not_called()
            publish.assert_not_called()

    def test_prepared_release_with_expired_online_metadata_is_refused_before_anything_is_pushed(self):
        config, signers, root = release.configuration(self.release_config())
        directory = Path(config["state_dir"]) / "transactions/2"
        directory.mkdir(parents=True)
        # Prepared twenty days ago: its timestamp lapsed six days ago.
        old = Repository(directory / "candidate", signers, now=datetime.now(timezone.utc) - timedelta(days=20))
        old.bootstrap(); old.publish_local()
        tx = {"phase": "signed", "sequence": 2, "revision": "a" * 40, "prepared_from_timestamp": "b" * 64}
        release.freeze_candidate(directory, tx, signers)
        with patch.object(release, "public_timestamp") as public, patch.object(release, "git") as git, \
                patch.object(release, "publish") as publish, patch.object(release.subprocess, "run") as run, \
                contextlib.redirect_stdout(io.StringIO()):
            with self.assertRaisesRegex(ValueError, r"prepared timestamp metadata expired on \d{4}-\d\d-\d\d.*--supersede-prepared 2"):
                release.finish(directory, tx, config, signers, root)
            for untouched in (public, git, publish, run):
                untouched.assert_not_called()
        self.assertEqual(release.load_transaction(directory, signers)["phase"], "prepared")

    def test_source_push_leaves_an_advanced_branch_alone_and_refuses_a_diverged_one(self):
        work = Path(tempfile.mkdtemp(dir=self.base))
        remote = Path(tempfile.mkdtemp(dir=self.base)) / "remote.git"
        def run(*args, cwd=work):
            return subprocess.check_output(["git", "-c", "user.name=release-test", "-c", "user.email=release-test@example.invalid",
                                            "-c", "core.hooksPath=/dev/null", *args], cwd=cwd, text=True, stderr=subprocess.DEVNULL).strip()
        def commit(name):
            (work / name).write_text(name)
            run("add", "--", name); run("commit", "--quiet", "-m", name)
            return run("rev-parse", "HEAD")
        run("init", "--quiet", "--bare", str(remote), cwd=self.base)
        run("init", "--quiet", "-b", "main")
        reserved = commit("BUILD_NUMBER")
        tag = "firmware-5"
        branch, tagged = f"{reserved}:refs/heads/main", f"refs/tags/{tag}"
        refs = lambda revision=reserved: release.source_refs(str(remote), revision, "main", tag, source=work)
        # A new remote, and one whose branch is behind the release commit, take the branch too.
        self.assertEqual(refs(), [branch, tagged])
        run("push", "--quiet", str(remote), f"{reserved}:refs/heads/main")
        self.assertEqual(refs(), [tagged])
        later = commit("later-work")
        self.assertEqual(refs(later), [f"{later}:refs/heads/main", tagged])
        # The branch has moved past the reserved commit: it contains the release and is left
        # alone, so the push that follows cannot be refused as a rewind after the tag went out.
        run("push", "--quiet", str(remote), "main:refs/heads/main")
        self.assertEqual(refs(), [tagged])
        run("tag", "-a", tag, reserved, "-m", "release")
        run("push", "--quiet", str(remote), *refs())
        self.assertEqual(run("ls-remote", str(remote), "refs/heads/main").split()[0], later)
        self.assertEqual(run("ls-remote", str(remote), f"refs/tags/{tag}^{{}}").split()[0], reserved)
        # A branch that does not contain the release commit is refused before any tag exists.
        run("checkout", "--quiet", "--orphan", "elsewhere"); run("rm", "--quiet", "-rf", ".")
        unrelated = commit("unrelated")
        run("push", "--quiet", "--force", str(remote), f"{unrelated}:refs/heads/main")
        with self.assertRaisesRegex(ValueError, "does not contain the release commit"):
            refs()
        # So is one at a commit this checkout has never fetched.
        other = Path(tempfile.mkdtemp(dir=self.base))
        run("clone", "--quiet", str(remote), str(other), cwd=self.base)
        (other / "elsewhere-only").write_text("x")
        run("add", "--", "elsewhere-only", cwd=other); run("commit", "--quiet", "-m", "elsewhere", cwd=other)
        run("push", "--quiet", str(remote), "HEAD:refs/heads/main", cwd=other)
        with self.assertRaisesRegex(ValueError, "does not have; fetch it"):
            refs()

    def test_common_tag_is_shared_across_checkouts_and_tracks(self):
        work = Path(tempfile.mkdtemp(dir=self.base))
        origin, mirror, opened, trusted = [work / name for name in ("origin", "mirror", "open", "trusted")]
        run = release.git
        for remote in (origin, mirror):
            run("init", "--quiet", "--bare", str(remote), cwd=work)
        run("init", "--quiet", "-b", "main", str(opened), cwd=work)
        run("config", "user.name", "Release test", cwd=opened)
        run("config", "user.email", "release@example.invalid", cwd=opened)
        run("commit", "--allow-empty", "-qm", "Reserve firmware release 13", cwd=opened)
        revision = run("rev-parse", "HEAD", cwd=opened)
        tx = dict(sequence=13, revision=revision, common_application={}, image_sha256="a" * 64)
        tag = "firmware-13"
        remotes = [str(origin), str(mirror)]
        self.assertEqual(release.source_tag(tx, "open"), tag)
        self.assertEqual(release.source_tag(tx, "trusted"), tag)
        self.assertEqual(release.source_tag({"sequence": 5}, "open"), "firmware-open-5")
        run("clone", "--quiet", "--no-tags", str(opened), str(trusted), cwd=work)
        release.prepare_source_tag(tx, "open", remotes, source=opened)
        annotation = f"Firmware release 13\n\nSigned image SHA-256 {tx['image_sha256']}"
        self.assertEqual(run("tag", "--list", tag, "--format=%(contents)", cwd=opened), annotation)
        run("push", "--quiet", str(origin), "refs/tags/" + tag, cwd=opened)
        release.prepare_source_tag(tx, "trusted", remotes, source=trusted)
        winner = run("rev-parse", tag, cwd=opened)
        self.assertEqual(run("rev-parse", tag, cwd=trusted), winner)
        # A concurrent publisher made an equivalent local annotation before
        # seeing the first remote. A retry converges on its existing object.
        run("-c", "user.name=Second", "-c", "user.email=second@example.invalid",
            "tag", "-fa", tag, revision, "-m", annotation, cwd=trusted)
        self.assertNotEqual(run("rev-parse", tag, cwd=trusted), winner)
        release.prepare_source_tag(tx, "trusted", list(reversed(remotes)), source=trusted)
        self.assertEqual(run("rev-parse", tag, cwd=trusted), winner)
        with patch.object(release, "git", side_effect=lambda *args: run(*args, cwd=trusted)):
            self.assertFalse(release.source_publication_started(tx, "trusted"))
            self.assertTrue(release.source_publication_started(dict(tx, source_tag=tag), "trusted"))
        run("push", "--quiet", str(mirror), "refs/tags/" + tag, cwd=trusted)
        with self.assertRaisesRegex(ValueError, "authorized common image"):
            release.prepare_source_tag(dict(tx, image_sha256="b" * 64), "open", remotes, source=opened)
        run("update-ref", "refs/tags/" + tag, revision, cwd=mirror)
        with self.assertRaisesRegex(ValueError, "unannotated"):
            release.prepare_source_tag(tx, "trusted", remotes, source=trusted)

    def test_a_superseded_release_stays_authorized_and_cannot_be_promoted(self):
        config_path = self.release_config()
        config, signers, root = release.configuration(config_path)
        state = Path(config["state_dir"])
        state.mkdir(parents=True)
        shutil.copytree(self.base / "open-state/repository", state / "repository")
        repository = Repository(state / "repository", signers); repository.load(root)
        for sequence in (2, 3):
            signed, key = sign_image(self.image(), signers.config, True)
            repository.add_release(sequence=sequence, version="0.1.0", revision="a" * 40, image=signed, board_family=board_family(signed),
                boot_key_id=key, provenance=b"{}", licenses=b"[]", notes=b"notes\n", layout=3)
        repository.publish_local()
        # Release 3 was prepared on top of the unpublished candidate 2 and then published.
        for name, tx in (("2", {"phase": "prepared", "sequence": 2}), ("3", {"phase": "complete", "sequence": 3, "supersedes": 2})):
            (state / "transactions" / name).mkdir(parents=True)
            release.save_transaction(state / "transactions" / name, tx, signers)
        def promote(sequence):
            argv = ["release.py", "--config", str(config_path), "promote", "--release", str(sequence), "--channel", "canary", "--percent", "5"]
            with patch.object(sys, "argv", argv), patch.object(release, "clean"), patch.object(release, "public_timestamp", return_value=None), \
                    patch.object(release, "finish") as finish, contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                release.main()
            return finish
        with self.assertRaisesRegex(ValueError, "release 2 was superseded before publication; promote its successor"):
            promote(2)
        promote(3).assert_called_once()

    def test_superseded_candidate_requires_the_signed_inventory_and_original_base(self):
        config, signers, _ = release.configuration(self.release_config(open_approved=False), prepare_only=True)
        directory = Path(config["state_dir"]) / "transactions/2"
        candidate = directory / "candidate"
        candidate.mkdir(parents=True)
        artifact = candidate / "unchanged.bin"
        artifact.write_bytes(b"first release")
        tx = {"phase": "signed", "sequence": 2, "prepared_from_timestamp": "b" * 64}
        release.freeze_candidate(directory, tx, signers)
        self.assertEqual(release.prepared_predecessor(directory, signers, "b" * 64), candidate)
        with self.assertRaisesRegex(ValueError, "repository base"):
            release.prepared_predecessor(directory, signers, "c" * 64)
        (candidate / "extra").write_bytes(b"unexpected")
        with self.assertRaisesRegex(ValueError, "inventory differs"):
            release.prepared_predecessor(directory, signers, "b" * 64)
        tx["phase"] = "source-pushed"
        release.save_transaction(directory, tx, signers)
        with self.assertRaisesRegex(ValueError, "unpublished"):
            release.prepared_predecessor(directory, signers, "b" * 64)

    def test_clean_refuses_a_dirty_pinned_idf_before_any_reservation(self):
        pin = json.loads((Path(release.SOURCE) / "tools/releases/toolchain.json").read_bytes())
        idf = Path(tempfile.mkdtemp(dir=self.base))
        status = [""]
        def fake_git(*args, cwd=release.SOURCE):
            if cwd == idf:
                return pin["esp_idf_revision"] if args == ("rev-parse", "HEAD") else status[0]
            return {("branch", "--show-current"): "main", ("status", "--porcelain", "--untracked-files=no"): ""}.get(args, "ssh://git.invalid/software")
        config = {"branch": "main", "remotes": ["origin", "github"]}
        with patch.object(release, "git", side_effect=fake_git), patch.dict(os.environ, {"IDF_PATH": str(idf)}):
            release.clean(config)
            status[0] = " M components/esp_system/system_api.c"
            with self.assertRaisesRegex(ValueError, f"clean ESP-IDF {re.escape(pin['esp_idf_tag'])} environment"):
                release.clean(config)

    def test_release_signers_refuse_test_only_adapters_and_warn_about_checkout_paths(self):
        def written(config):
            path = Path(tempfile.mkdtemp(dir=self.base)) / "signers.json"
            path.write_bytes(encoded(config))
            return path
        metadata = copy.deepcopy(self.open.config)
        metadata["roles"]["timestamp"][0]["command"].append("--test-only")
        with self.assertRaisesRegex(ValueError, "timestamp release signing command enables the adapter's test-only mode"):
            Signers(written(metadata), profile="open")
        firmware = copy.deepcopy(self.open.config)
        firmware["firmware"][0]["command"].append("--test-only")
        with self.assertRaisesRegex(ValueError, "firmware release signing command enables the adapter's test-only mode"):
            keys(firmware, True)
        # The supplied adapter script lives in the checkout by design and is silent;
        # anything else named there is warned about when the configuration loads.
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            Signers(self.open_keys, profile="open")
            keys(self.open.config, True)
        self.assertEqual(err.getvalue(), "")
        inside = copy.deepcopy(self.open.config)
        inside["roles"]["snapshot"][0]["command"][-1] = str(Path(release.SOURCE) / "tools/releases/snapshot.key")
        with contextlib.redirect_stderr(err):
            Signers(written(inside), profile="open")
        self.assertIn("warning: snapshot signing command names", err.getvalue())
        self.assertIn("inside the source checkout", err.getvalue())

    def test_release_tool_reports_a_corrupt_bootstrap_root_in_one_line(self):
        corrupt = Path(tempfile.mkdtemp(dir=self.base)) / "trust-root.json"
        corrupt.write_bytes(b"{not json")
        tool = str(Path(__file__).with_name("release.py"))
        result = subprocess.run([sys.executable, tool, "--config", str(self.release_config(root=str(corrupt))), "dry-run"], capture_output=True, text=True)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        self.assertEqual(result.stderr.strip().splitlines(), ["Failed to deserialize JSON"])

    def test_signer_entry_matches_the_generated_configuration_without_private_material(self):
        config = self.open.config
        spec = config["roles"]["timestamp"][0]
        public = Path(spec["command"][-1]).with_suffix(".pub")
        self.assertEqual(release.signer_entry(public, firmware=False), spec["public"])
        firmware = config["firmware"][0]
        self.assertEqual(release.signer_entry(firmware["public"], firmware=True), firmware["key_id"])
        with self.assertRaisesRegex(ValueError, "P-256"):
            release.signer_entry(firmware["public"], firmware=False)
        with self.assertRaises(ValueError):
            release.signer_entry(public, firmware=True)

    def test_build_adapter_selects_the_track_profile_and_refuses_others(self):
        self.assertEqual(build_idf.DEFAULTS, {"trusted": "sdkconfig.defaults.production", "open": "sdkconfig.defaults.open",
                                              "common": "sdkconfig.defaults.common"})
        for name in build_idf.DEFAULTS.values():
            self.assertTrue((Path(release.SOURCE) / "esp32" / name).is_file())
        with patch.object(sys, "stdin", __import__("io").StringIO(json.dumps({"profile": "test"}))):
            with self.assertRaisesRegex(ValueError, "unrecognized release build profile"):
                build_idf.main()

if __name__ == "__main__": unittest.main()
