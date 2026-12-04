#!/usr/bin/env python3
"""Record the component actually selected by CMake; run in the IDF Python env."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import shutil

import yaml
from idf_component_tools.hash_tools.calculate import hash_dir
from idf_component_tools.manager import ManifestManager


def git(path, *args):
    result = subprocess.run(['git', '-C', str(path), *args], capture_output=True, text=True)
    return result.stdout.strip() if result.returncode == 0 else None


def matches_committed_lock(root, lock):
    """Whether an esp-pqc build resolved exactly what dependencies.lock records.

    esp-pqc adds its mbedtls override to the resolution, so IDF solves that build's
    lock afresh in the build directory and never reads the committed one. The
    override is the only entry the two may differ by.
    """
    committed = yaml.safe_load((root / 'dependencies.lock').read_text())
    resolved = dict(lock['dependencies'])
    override = resolved.pop('mbedtls', {})
    return (override.get('source', {}).get('type') == 'local' and
            resolved == committed['dependencies'] and lock.get('target') == committed.get('target'))


def record(root, build_dir='build'):
    root = root.resolve()
    build = (root / build_dir).resolve()
    destination = build / 'firmware-provenance.json'
    destination.unlink(missing_ok=True)
    description_path = build / 'project_description.json'
    project = json.loads(description_path.read_text())
    app = build / project['app_bin']
    # The record names one firmware image and one CMake configuration; a binary
    # older than the configuration that selected the component is some earlier
    # build's output (standalone use after `idf.py reconfigure`, say), and
    # hashing it would attribute the wrong component to that image.
    if app.stat().st_mtime < description_path.stat().st_mtime:
        raise ValueError('firmware predates the current CMake configuration; rebuild before recording provenance')
    # esp-pqc overrides the selected mbedtls component. IDF names a local
    # component after its checkout directory, which can be renamed.
    components = project['build_component_info']
    tls = components.get('mbedtls')
    pqc = None
    if tls:
        tls_dir = Path(tls['dir']).resolve()
        owner = tls_dir.parent.parent
        if tls_dir == owner / 'components/mbedtls' and any(
                Path(item['dir']).resolve() == owner for item in components.values() if item.get('dir')):
            pqc = owner
    lock_path = build / 'pqc-dependencies.lock' if pqc else root / 'dependencies.lock'
    lock = yaml.safe_load(lock_path.read_text())
    pin = yaml.safe_load((root / 'main/idf_component.yml').read_text())['dependencies']['esp_hardware_discovery']
    dependency = lock['dependencies'].get('esp_hardware_discovery', {})
    component = Path(project['build_component_info']['esp_hardware_discovery']['dir']).resolve()
    managed = component == (root / 'managed_components/esp_hardware_discovery').resolve()
    manifest = ManifestManager(str(component / 'idf_component.yml'), name='esp_hardware_discovery').load()
    digest = hash_dir(component, use_gitignore=manifest.use_gitignore,
                      include=manifest.include_set, exclude=manifest.exclude_set)
    if not re.fullmatch('[0-9a-f]{40}', pin['version']):
        raise ValueError('hardware discovery must be pinned to an immutable Git commit')
    lock_matches_pin = (dependency.get('version') == pin['version'] and
                        dependency.get('source', {}).get('git') == pin['git'])
    if managed:
        if not lock_matches_pin or dependency.get('component_hash') != digest:
            raise ValueError('selected hardware discovery does not match the pinned resolution')
    else:
        print('WARNING: local hardware-discovery override; this is a development build, '
              'not a reproducible release from the committed dependency resolution.')
        if not lock_matches_pin:
            # The component manager rewrites the tracked lock for an override
            # build (type: local, a machine-specific path, no commit or content
            # hash). Committing that would discard the reviewed resolution the
            # lock exists to record.
            print('NOTE: dependencies.lock was rewritten for this override build and no longer '
                  'records the pinned Git resolution; restore it with '
                  '`git checkout -- esp32/dependencies.lock` before committing.')
    bmp3 = root / 'components/environment/vendor/bmp3'
    shutil.copyfile(bmp3 / 'LICENSE', build / 'LICENSE-BMP3-SensorAPI.txt')
    dirty = git(root, 'status', '--porcelain', '--untracked-files=normal')
    result = {
        'schema': 1,
        'project_revision': git(root, 'rev-parse', 'HEAD'),
        # None, not False, when the tree is not a Git checkout: "unknown" must
        # not read as "clean".
        'project_dirty': None if dirty is None else bool(dirty),
        'idf_revision': project['git_revision'],
        'target': project['target'],
        'dependencies_lock_sha256': hashlib.sha256(lock_path.read_bytes()).hexdigest(),
        'dependencies_lock_matches_pin': lock_matches_pin,
        'hardware_discovery': {
            'source': pin['git'] if managed else str(component),
            'commit': dependency['version'] if managed else git(component, 'rev-parse', 'HEAD'),
            'component_hash': digest,
            'local_override': not managed,
            'matches_manifest_pin': managed,
        },
        'bmp3_sensor_api': {
            'source': 'https://github.com/boschsensortec/BMP3_SensorAPI',
            'commit': 'db4cf8e4140c593b8c3d85f8c6c07335c7ffa9dc',
            'files_sha256': {name: hashlib.sha256((bmp3 / name).read_bytes()).hexdigest()
                             for name in ('bmp3.c', 'bmp3.h', 'bmp3_defs.h', 'LICENSE')},
            'binary_distribution_notice': 'LICENSE-BMP3-SensorAPI.txt',
        },
        'firmware_sha256': hashlib.sha256(app.read_bytes()).hexdigest(),
    }
    if pqc:
        changes = git(pqc, 'status', '--porcelain', '--untracked-files=normal')
        pinned = matches_committed_lock(root, lock)
        if not pinned:
            print('WARNING: this build resolved managed components that differ from the committed '
                  'dependencies.lock. Review the difference and update the lock before releasing.')
        result['esp_pqc'] = {
            'revision': git(pqc, 'rev-parse', 'HEAD'),
            'dirty': None if changes is None else bool(changes),
            'submodules': git(pqc, 'submodule', 'status', '--recursive'),
            'dependencies_match_committed_lock': pinned,
        }
    destination.write_text(json.dumps(result, indent=2) + '\n')
    print('Firmware provenance:', destination)
    return result


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--build-dir', default='build')
    args = parser.parse_args()
    record(Path(__file__).resolve().parents[1], args.build_dir)
