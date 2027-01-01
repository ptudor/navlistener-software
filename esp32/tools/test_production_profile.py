"""Release profile checks against disposable sdkconfig and root fixtures."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from production_profile import FORBIDDEN, OPEN_REQUIRED, PROFILE_DEFAULTS, REQUIRED, check_defaults, settings, verify

TOOLS = Path(__file__).resolve().parent


def sdkconfig(directory, values):
    path = Path(directory) / "sdkconfig"
    path.write_text("".join(f"{key}={value}\n" for key, value in values.items()))
    return path


class ProfileTests(unittest.TestCase):
    def test_bundled_tls_checks_the_component_defaults(self):
        with tempfile.TemporaryDirectory() as temporary:
            values = {**REQUIRED, **settings(TOOLS.parent / "sdkconfig.defaults.pqc")}
            verify(sdkconfig(temporary, values))
            group = "CONFIG_MBEDTLS_SSL_TLS1_3_KEY_EXCHANGE_GROUP_X25519MLKEM768"
            with self.assertRaisesRegex(ValueError, group):
                verify(sdkconfig(temporary, {**values, group: "n"}))
            del values["CONFIG_LIBOQS_MINIMAL_COMMON"]
            with self.assertRaisesRegex(ValueError, "CONFIG_LIBOQS_MINIMAL_COMMON"):
                verify(sdkconfig(temporary, values))

    def test_each_release_profile_accepts_only_its_own_settings(self):
        with tempfile.TemporaryDirectory() as temporary:
            verify(sdkconfig(temporary, REQUIRED))
            verify(sdkconfig(temporary, OPEN_REQUIRED), "open")
            with self.assertRaisesRegex(ValueError, "CONFIG_NVF_UPDATE_PROFILE_OPEN"):
                verify(sdkconfig(temporary, REQUIRED), "open")
            with self.assertRaisesRegex(ValueError, "CONFIG_NVF_UPDATE_PROFILE_TRUSTED"):
                verify(sdkconfig(temporary, OPEN_REQUIRED))

    def test_open_release_cannot_lock_a_chip_or_carry_test_trust(self):
        with tempfile.TemporaryDirectory() as temporary:
            # The setup-password reprint is a development aid; a fielded open board prints
            # its label only on the boot that creates it.
            for setting in ("CONFIG_SECURE_BOOT", "CONFIG_SECURE_FLASH_ENC_ENABLED", "CONFIG_NVF_UPDATE_TEST_KEYS",
                            "CONFIG_NVF_MANIFEST_FACTORY_INIT", "CONFIG_NVF_INSECURE", "CONFIG_NVF_SETUP_CONSOLE_PASSWORD"):
                with self.assertRaisesRegex(ValueError, setting):
                    verify(sdkconfig(temporary, {**OPEN_REQUIRED, setting: "y"}), "open")
            with self.assertRaisesRegex(ValueError, "CONFIG_SECURE_BOOT_SIGNING_KEY"):
                verify(sdkconfig(temporary, {**OPEN_REQUIRED, "CONFIG_SECURE_BOOT_SIGNING_KEY": '"key.pem"'}), "open")

    def test_trusted_release_can_prove_its_microcontroller(self):
        # A locked unit cannot be reflashed over USB, so the release build itself must be able
        # to make and protect the microcontroller key and to bind a proof to a TLS session.
        with tempfile.TemporaryDirectory() as temporary:
            for setting in ("CONFIG_MBEDTLS_SSL_KEYING_MATERIAL_EXPORT", "CONFIG_SECURE_BOOT_V2_ALLOW_EFUSE_RD_DIS",
                            "CONFIG_NVF_COMMISSION_CONSOLE"):
                self.assertIn(setting, REQUIRED)
                with self.assertRaisesRegex(ValueError, setting):
                    verify(sdkconfig(temporary, {key: value for key, value in REQUIRED.items() if key != setting}))
            # The unlocked-board key option is a bench aid and never ships on either track.
            with self.assertRaisesRegex(ValueError, "CONFIG_NVF_MCU_KEY_UNLOCKED_TEST"):
                verify(sdkconfig(temporary, {**REQUIRED, "CONFIG_NVF_MCU_KEY_UNLOCKED_TEST": "y"}))
            with self.assertRaisesRegex(ValueError, "CONFIG_NVF_MCU_KEY_UNLOCKED_TEST"):
                verify(sdkconfig(temporary, {**OPEN_REQUIRED, "CONFIG_NVF_MCU_KEY_UNLOCKED_TEST": "y"}), "open")
            # An open release changes no eFuse, so it must not ask the bootloader for anything.
            self.assertNotIn("CONFIG_SECURE_BOOT_V2_ALLOW_EFUSE_RD_DIS", OPEN_REQUIRED)

    def test_trusted_release_refuses_open_and_test_trust(self):
        with tempfile.TemporaryDirectory() as temporary:
            for setting in ("CONFIG_NVF_UPDATE_PROFILE_OPEN", "CONFIG_NVF_UPDATE_TEST_KEYS"):
                with self.assertRaisesRegex(ValueError, setting):
                    verify(sdkconfig(temporary, {**REQUIRED, setting: "y"}))

    def test_locked_factory_recovery_preserves_both_nvs_stores_and_usb(self):
        with tempfile.TemporaryDirectory() as temporary:
            for key, value in {
                "CONFIG_BOOTLOADER_DATA_FACTORY_RESET": '"nvs"',
                "CONFIG_BOOTLOADER_OTA_DATA_ERASE": "n",
                "CONFIG_BOOTLOADER_APP_ANTI_ROLLBACK": "y",
                "CONFIG_ESP_CONSOLE_USB_SERIAL_JTAG": "n",
                "CONFIG_SECURE_FLASH_ENCRYPTION_AES128": "n",
                "CONFIG_SECURE_BOOT_INSECURE": "y",
            }.items():
                with self.assertRaisesRegex(ValueError, key):
                    verify(sdkconfig(temporary, {**REQUIRED, key: value}))

    def test_profile_defaults_must_reach_the_generated_configuration(self):
        # Kconfig ignores a symbol it does not know, so a misspelled pin in a defaults file
        # is silent: the generated sdkconfig neither sets nor unsets it. The check reads the
        # build's menu tree, so a declared-but-hidden symbol (pinned to no effect) passes while
        # an unknown one fails, and a pin the build overrode fails on its value.
        with tempfile.TemporaryDirectory() as temporary:
            build = Path(temporary)
            (build / "config").mkdir()
            menus = build / "config" / "kconfig_menus.json"
            menus.write_text(json.dumps([
                {"name": "SECURE_BOOT", "type": "bool", "children": []},
                {"name": "SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE", "type": "bool", "children": []},
                {"name": None, "type": "menu", "children": [
                    {"name": "NVF_SETUP_CONSOLE_PASSWORD", "type": "bool", "children": []}]}]))
            generated = sdkconfig(temporary, {"CONFIG_SECURE_BOOT": "y"})
            generated.write_text(generated.read_text() + "# CONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE is not set\n")
            defaults = build / "sdkconfig.defaults.production"
            # NVF_SETUP_CONSOLE_PASSWORD depends on !SECURE_BOOT, so a locked build hides it.
            defaults.write_text("CONFIG_SECURE_BOOT=y\nCONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE=n\n"
                                "CONFIG_NVF_SETUP_CONSOLE_PASSWORD=n\n")
            check_defaults(generated, defaults)
            defaults.write_text("CONFIG_SECURE_BOOT=y\nCONFIG_SECURE_BOOT_V2_AGGRESSIVE_KEY_REVOKE=n\n")
            with self.assertRaisesRegex(ValueError, "CONFIG_SECURE_BOOT_V2_AGGRESSIVE_KEY_REVOKE is not a symbol"):
                check_defaults(generated, defaults)
            defaults.write_text("CONFIG_SECURE_BOOT=y\nCONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE=y\n")
            with self.assertRaisesRegex(ValueError, "CONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE is n, pinned to y"):
                check_defaults(generated, defaults)
            # Without the menu tree nothing can vouch for an absent symbol, so it is refused.
            menus.unlink()
            defaults.write_text("CONFIG_SECURE_BOOT=y\nCONFIG_NVF_SETUP_CONSOLE_PASSWORD=n\n")
            with self.assertRaisesRegex(ValueError, "CONFIG_NVF_SETUP_CONSOLE_PASSWORD is not in the generated sdkconfig"):
                check_defaults(generated, defaults)

    def test_checked_in_profiles_pin_real_symbols(self):
        # The symbol that disables automatic key revocation is SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE
        # in ESP-IDF's bootloader Kconfig; the earlier spelling pinned nothing.
        production = settings(TOOLS.parent / PROFILE_DEFAULTS["trusted"])
        self.assertEqual(production.get("CONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE"), "n")
        self.assertIn("CONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE", FORBIDDEN)
        for name in PROFILE_DEFAULTS.values():
            self.assertNotIn("CONFIG_SECURE_BOOT_V2_AGGRESSIVE_KEY_REVOKE", settings(TOOLS.parent / name))
        self.assertNotIn("CONFIG_SECURE_BOOT_V2_AGGRESSIVE_KEY_REVOKE", FORBIDDEN)


class EmbeddedRootTests(unittest.TestCase):
    def embed(self, directory, signed, profile):
        root = Path(directory) / "root.json"
        root.write_text(json.dumps({"signed": signed, "signatures": []}))
        return subprocess.run([sys.executable, str(TOOLS / "embed_update_root.py"), str(root),
            str(Path(directory) / "update_root.c"), "--profile", profile], capture_output=True, text=True)

    def test_root_marker_must_name_the_build_profile(self):
        with tempfile.TemporaryDirectory() as temporary:
            signed = {"_type": "root", "keys": {}, "x_navlisten_profile": "field"}
            self.assertEqual(self.embed(temporary, signed, "field").returncode, 0)
            self.assertIn("nvf_update_root_length", (Path(temporary) / "update_root.c").read_text())
            for profile in ("test",):
                result = self.embed(temporary, signed, profile)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"{profile} build profile marker", result.stderr)
            unmarked = {"_type": "root", "keys": {}}
            for profile in ("field", "test"):
                self.assertNotEqual(self.embed(temporary, unmarked, profile).returncode, 0)


if __name__ == "__main__":
    unittest.main()
