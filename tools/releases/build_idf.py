#!/usr/bin/env python3
"""Build adapter for an isolated release checkout; activate ESP-IDF first."""
import hashlib
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys

def run(command, cwd):
    subprocess.run(command, cwd=cwd, check=True, stdout=sys.stderr)

def license_inventory(source, idf, project, pqc=None):
    notices = {}
    # IDF includes an empty path for its synthetic component. Path("") would
    # scan the publisher's working directory instead of an isolated build input.
    directories = [source, idf, *(Path(p) for p in project["build_component_paths"] if p)]
    for directory in directories:
        if not directory.is_absolute():
            raise ValueError("license source must be an absolute build input")
        paths = directory.iterdir() if directory in (source, idf) else directory.rglob("*")
        for path in paths:
            if not path.is_file() or not path.name.upper().startswith(("LICENSE", "COPYING", "NOTICE")):
                continue
            resolved = path.resolve()
            if resolved.is_relative_to(source):
                name = resolved.relative_to(source).as_posix()
            elif resolved.is_relative_to(idf):
                name = "esp-idf/" + resolved.relative_to(idf).as_posix()
            elif pqc and resolved.is_relative_to(pqc):
                name = "esp-pqc/" + resolved.relative_to(pqc).as_posix()
            else:
                raise ValueError("license source is outside the pinned build inputs")
            data = path.read_bytes()
            notices[name] = {"path": name, "sha256": hashlib.sha256(data).hexdigest(), "text": data.decode("utf-8")}
    return [notices[k] for k in sorted(notices)]

DEFAULTS = {"common": "sdkconfig.defaults.common"}

# The one file ESP-IDF may regenerate inside the isolated checkout.
REGENERATED = "esp32/dependencies.lock"

def check_dirty(source, provenance):
    """Keep the provenance's dirty flag and insist on what it is allowed to mean.

    A set flag must come from nothing but the lock IDF regenerates; the CMake
    gate enforces the same, and the published provenance keeps saying so.
    """
    dirty = provenance.get("project_dirty")
    if dirty is None:
        raise ValueError("release provenance could not establish whether the isolated checkout is clean")
    if dirty:
        status = subprocess.check_output(["git", "-C", str(source), "status", "--porcelain", "--untracked-files=normal"], text=True)
        if any(line[3:] != REGENERATED for line in status.splitlines()):
            raise ValueError(f"isolated release checkout differs from its commit beyond {REGENERATED}")

def main():
    request = json.load(sys.stdin)
    profile = request["profile"]
    if profile not in DEFAULTS:
        raise ValueError("unrecognized release build profile")
    source, build = Path(request["source"]).resolve(strict=True), Path(request["build"]).resolve()
    idf = Path(os.environ["IDF_PATH"]).resolve(strict=True)
    python = Path(os.environ["IDF_PYTHON_ENV_PATH"]) / "bin/python"
    pin = json.loads((source / "tools/releases/toolchain.json").read_bytes())
    revision = subprocess.check_output(["git", "-C", str(idf), "rev-parse", "HEAD"], text=True).strip()
    if revision != pin["esp_idf_revision"]:
        raise ValueError("activate the pinned ESP-IDF checkout before releasing")
    pqc = Path(os.environ.get("NVF_ESP_PQC_PATH", idf.parent / "esp-pqc")).resolve(strict=True)
    def pqc_git(*args):
        return subprocess.check_output(["git", "-C", str(pqc), *args], text=True).rstrip()
    if (pqc_git("rev-parse", "HEAD") != pin["esp_pqc_revision"] or
            pqc_git("status", "--porcelain", "--ignore-submodules=none") or
            any(not line.startswith(" ") for line in pqc_git("submodule", "status", "--recursive").splitlines())):
        raise ValueError("release requires the pinned, clean esp-pqc checkout with initialized submodules")
    if os.environ.get("ESP_HARDWARE_DISCOVERY_PATH"):
        raise ValueError("release builds refuse local component overrides")
    # CMake and the compiler can spell a symlinked build directory differently.
    # Cover its canonical spelling as well as IDF's own debug-prefix mappings.
    debug_flags = shlex.join([f"-fdebug-prefix-map={build}=/IDF_BUILD", f"-ffile-prefix-map={pqc}=/ESP_PQC"])
    path_flags = [argument for language in ("C", "CXX", "ASM")
                  for argument in ("-D", f"CMAKE_{language}_FLAGS={debug_flags}")]
    root_args = ["-D", f"NVF_TUF_ROOT_FILE={request['root']}"]
    run([str(python), str(idf / "tools/idf.py"), "-B", str(build), "-D", f"SDKCONFIG={build}/sdkconfig",
        "-D", f"SDKCONFIG_DEFAULTS=sdkconfig.defaults;sdkconfig.defaults.s3;{DEFAULTS[profile]};sdkconfig.defaults.pqc",
        "-D", "IDF_TARGET=esp32s3", *root_args,
        "-D", f"NVF_RELEASE_REVISION={request['revision']}", "-D", f"NVF_ESP_PQC_PATH={pqc}", *path_flags, "build"], source / "esp32")
    run([str(python), "tools/production_profile.py", "--profile", profile, str(build / "sdkconfig")], source / "esp32")
    run([str(python), "tools/build_provenance.py", "--build-dir", str(build)], source / "esp32")
    provenance = json.loads((build / "firmware-provenance.json").read_bytes())
    if not provenance["dependencies_lock_matches_pin"] or provenance["hardware_discovery"]["local_override"]:
        raise ValueError("release dependency provenance is not pinned")
    selected = provenance.get("esp_pqc", {})
    if selected.get("revision") != pin["esp_pqc_revision"] or selected.get("dirty") is not False:
        raise ValueError("release build did not select the pinned esp-pqc TLS implementation")
    # The esp-pqc build solves its lock afresh. Refuse any component the review did not cover.
    if selected.get("dependencies_match_committed_lock") is not True:
        raise ValueError("release build resolved components that differ from the committed dependencies.lock")
    check_dirty(source, provenance)
    provenance["source_revision"] = request["revision"]
    provenance["trust_profile"] = profile
    provenance["catalog_root_sha256"] = hashlib.sha256(Path(request["root"]).read_bytes()).hexdigest()
    provenance["elf_sha256"] = hashlib.sha256((build / "navfeeder-esp.elf").read_bytes()).hexdigest()
    provenance["unsigned_image_sha256"] = hashlib.sha256((build / "navfeeder-esp.bin").read_bytes()).hexdigest()
    (build / "release-provenance.json").write_text(json.dumps(provenance, sort_keys=True, indent=2) + "\n")
    project=json.loads((build/"project_description.json").read_bytes())
    (build/"release-licenses.json").write_text(json.dumps(license_inventory(source, idf, project, pqc),sort_keys=True)+"\n")
    print(json.dumps({"image": str(build / "navfeeder-esp.bin"), "elf": str(build / "navfeeder-esp.elf"),
        "provenance": str(build / "release-provenance.json"),"licenses":str(build/"release-licenses.json")}))

if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        raise SystemExit(str(error)) from None
