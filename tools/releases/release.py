#!/usr/bin/env python3
"""Build, sign and publish a release through explicit external adapters."""
from __future__ import annotations
import argparse
import copy
from datetime import datetime, timedelta, timezone
import errno
import fcntl
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import sys
import urllib.error

import securesystemslib.exceptions
import tuf.api.exceptions
from tuf.api.metadata import Metadata, Targets
from tuf.api.serialization.json import JSONSerializer
from repository import (Repository, Signers, THRESHOLDS, CHANNELS, RELEASE_PROFILES, OFFLINE_ROLES, RENEWABLE, WARNING_DAYS,
                        atomic, immutable, encoded, digest, init_test_keys, object_path)
from firmware_signing import board_family, sign_image, verify_image, key_id, keys as firmware_keys
from publisher import ORIGINS, OriginReader, publish, verify_public

SOURCE = Path(__file__).resolve().parents[2]
# The offline ceremonies: the only transactions that may start from a repository
# whose offline roles have already expired.
RENEWALS = ("renew-offline", "rotate-root")
APPROVALS = {
    "trusted": "the trusted track is not approved; complete and retain the commissioning and soak checklist first",
    "open": "the open track is not approved; back up its signing keys and confirm both open origins serve before releasing",
}

def git(*args, cwd=SOURCE):
    return subprocess.check_output(["git", *args], cwd=cwd, text=True).strip()

def source_tag(tx, track):
    if "common_application" in tx or track == "trusted":
        return f"firmware-{tx['sequence']}"
    return f"firmware-open-{tx['sequence']}"

def source_publication_started(tx, track):
    if tx.get("source_tag"):
        return True
    # Older transactions had only a track-specific annotated tag as a checkpoint.
    legacy = source_tag({"sequence": tx["sequence"]}, track)
    if track == "trusted" and "common_application" in tx:
        subject = git("tag", "--list", legacy, "--format=%(contents:subject)")
        return subject == f"Firmware release {tx['sequence']} on the trusted track; initial channel Lab"
    return bool(git("tag", "--list", legacy))

def prepare_source_tag(tx, track, remotes, *, source=SOURCE):
    tag = source_tag(tx, track)
    ref = f"refs/tags/{tag}"
    revision = tx["revision"]
    common = "common_application" in tx
    message = (f"Firmware release {tx['sequence']}\n\nSigned image SHA-256 {tx['image_sha256']}"
               if common else f"Firmware release {tx['sequence']} on the {track} track; initial channel Lab")
    legacy = f"Firmware release {tx['sequence']} on the trusted track; initial channel Lab"

    def annotation(oid):
        body = git("cat-file", "-p", oid, cwd=source).partition("\n\n")[2]
        body = body.partition("\n-----BEGIN ")[0].rstrip()
        if common and body not in (message, legacy):
            raise ValueError(f"{tag} does not identify the authorized common image")
        return body

    local = git("tag", "--list", tag, "--format=%(objectname)", cwd=source)
    if local and (git("cat-file", "-t", local, cwd=source) != "tag" or
                  git("rev-parse", local + "^{commit}", cwd=source) != revision):
        raise ValueError(f"local {tag} is not an annotated tag for the reserved commit")
    if local and common:
        annotation(local)

    # An independent publisher can work from a checkout without tags. Reuse the
    # exact tag object that the first publisher put on either software remote.
    existing = {}
    for remote in remotes:
        lines = git("ls-remote", "--tags", remote, ref, ref + "^{}", cwd=source).splitlines()
        refs = {name: oid for oid, name in (line.split() for line in lines)}
        if refs:
            if refs.get(ref + "^{}") != revision or ref not in refs:
                raise ValueError(f"{remote} has a different or unannotated {tag}")
            existing[refs[ref]] = remote
    if len(existing) > 1:
        raise ValueError(f"software remotes disagree on the annotated {tag}")
    if existing:
        published, remote = next(iter(existing.items()))
        if published != local:
            git("fetch", "--no-tags", remote, ref, cwd=source)
            if git("rev-parse", "FETCH_HEAD", cwd=source) != published:
                raise ValueError(f"{remote} changed {tag} during publication")
            # Two simultaneous publishers can annotate identical bytes with
            # different tagger dates. Adopt the winning object only in that case.
            published_message = annotation(published)
            if local and (not common or published_message != message or annotation(local) != message):
                raise ValueError(f"local and published annotations differ for {tag}")
            git("update-ref", ref, published, local, cwd=source)
    elif not local:
        git("tag", "-a", tag, revision, "-m", message, cwd=source)

def command_available(command):
    return isinstance(command, list) and command and all(isinstance(x, str) and x for x in command) and shutil.which(command[0]) is not None

def image_identity(image):
    if len(image)<304 or image[32:36]!=b"\x32\x54\xcd\xab" or image[80:112].split(b"\0",1)[0]!=b"navfeeder-esp":
        raise ValueError("release image has the wrong application descriptor")
    version=image[48:80].split(b"\0",1)[0].decode("ascii")
    match=re.fullmatch(r"[^+]+\+([1-9][0-9]*)\.([0-9a-f]{7})(-dirty)?",version)
    if not match: raise ValueError("release image lacks its compiled build/revision identity")
    return int(match[1]),match[2],bool(match[3])

def configuration(path, *, prepare_only=False):
    if not path:
        raise ValueError("No release configuration. Start with make release-test-setup; see esp32/docs/UPDATE-OPERATIONS.md before releasing to a track.")
    path = Path(path).expanduser().resolve(strict=True)
    if path.is_relative_to(SOURCE):
        raise ValueError("release configuration and private key locations must stay outside the checkout")
    config = json.loads(path.read_bytes())
    track = config.get("track")
    if track not in RELEASE_PROFILES:
        raise ValueError("release configuration must name its track: trusted or open")
    # One configuration serves one track. Approval for the other is meaningless
    # here and usually means a copied file that still points at the wrong keys.
    if any(config.get(f"{other}_approved") is not None for other in RELEASE_PROFILES if other != track):
        raise ValueError(f"a {track} release configuration cannot carry another track's approval")
    if config.get(f"{track}_approved") is not True and not (prepare_only and (track == "open" or "common_application" in config)):
        raise ValueError(APPROVALS[track])
    external_paths = ["state_dir", "signers", "root"]
    if "build_scratch_dir" in config:
        external_paths.append("build_scratch_dir")
    for name in external_paths:
        value = Path(config[name]).expanduser()
        if not value.is_absolute() or value.resolve().is_relative_to(SOURCE):
            raise ValueError(f"{name} must be an explicit external absolute path")
        config[name] = str(value.resolve())
    signers = Signers(Path(config["signers"]), profile=track)
    firmware_keys(signers.config, True)
    config["origins"] = ORIGINS[track]
    config["read_origin"] = OriginReader(config.get("origin_client"))
    adapters = ("build_command",) if prepare_only else ("build_command", "publish_command")
    for name in adapters:
        if not command_available(config.get(name)):
            raise ValueError(f"{name} adapter is unavailable")
    if set(config.get("remotes", [])) != {"origin", "github"} or config.get("branch") != "main":
        raise ValueError("releases require main and both origin/github software remotes")
    bootstrap = Path(config["root"]).read_bytes()
    root = Metadata.from_bytes(bootstrap)
    if root.signed.unrecognized_fields.get("x_navlisten_profile") != track:
        raise ValueError(f"the {track} track refuses a bootstrap root marked for another profile or unmarked")
    root.verify_delegate("root", root)
    return config, signers, bootstrap

def common_application(config):
    """Pin the two independent roots and the first ESP signature block of a field release."""
    settings = config.get("common_application")
    if not isinstance(settings, dict) or set(settings.get("roots", {})) != {"trusted", "open"}:
        raise ValueError("a 1.x field release requires common_application with both public roots and the Trusted image signer")
    hashes, role_keys = {}, set()
    for track, name in settings["roots"].items():
        path = Path(name)
        if not path.is_absolute() or path.resolve().is_relative_to(SOURCE):
            raise ValueError("common roots must be external absolute files")
        raw = path.read_bytes()
        meta = Metadata.from_bytes(raw)
        if len(raw) > 8192 or meta.signed.unrecognized_fields.get("x_navlisten_profile") != track:
            raise ValueError(f"incorrect common {track} root")
        meta.verify_delegate("root", meta)
        if role_keys.intersection(meta.signed.keys):
            raise ValueError("common application repositories need independent metadata keys")
        role_keys.update(meta.signed.keys)
        hashes[track] = digest(raw)
    if hashes[config["track"]] != digest(Path(config["root"]).read_bytes()):
        raise ValueError("common application and release configuration disagree on the bootstrap root")
    signer_path = Path(settings["image_signers"])
    if not signer_path.is_absolute() or signer_path.resolve().is_relative_to(SOURCE):
        raise ValueError("common image signer configuration must be external")
    signer = json.loads(signer_path.read_bytes())
    if signer.get("profile") != "trusted":
        raise ValueError("the common first signature block requires a Trusted hardware image key")
    keys, active = firmware_keys(signer, True)
    return {"roots_sha256": hashes, "image_key_id": key_id(keys[active])}, signer

def check_common_build(unsigned, provenance, identity, revision):
    if board_family(unsigned) != "gnss-color" or len(unsigned) % 65536:
        raise ValueError("common field image must cover all supported boards and use secure boot page padding")
    if (provenance.get("trust_profile") != "common" or
            provenance.get("bootstrap_roots_sha256") != identity["roots_sha256"] or
            provenance.get("source_revision") != revision or
            provenance.get("unsigned_image_sha256") != digest(unsigned)):
        raise ValueError("common build provenance differs from the reserved source, image, or embedded roots")

def signer_entry(path, *, firmware):
    """The public half of one signers.json entry. No private material is read."""
    from cryptography.hazmat.primitives import serialization
    key = serialization.load_pem_public_key(Path(path).expanduser().read_bytes())
    if firmware:
        return key_id(key)
    from cryptography.hazmat.primitives.asymmetric import ec
    from securesystemslib.signer import SSlibKey
    if not isinstance(key, ec.EllipticCurvePublicKey) or not isinstance(key.curve, ec.SECP256R1):
        raise ValueError("metadata keys must use ECDSA P-256")
    public = SSlibKey.from_crypto(key)
    return {"keyid": public.keyid, **public.to_dict()}

def clean(config):
    if git("branch", "--show-current") != config["branch"] or git("status", "--porcelain", "--untracked-files=no"):
        raise ValueError("release requires the clean main branch; finish or isolate other work first")
    for remote in config["remotes"]:
        git("remote", "get-url", "--push", remote)
    pin = json.loads((SOURCE / "tools/releases/toolchain.json").read_bytes())
    idf = Path(os.environ.get("IDF_PATH", "/nonexistent"))
    # Checked here, before a number is reserved and committed, rather than first by the build adapter.
    if not idf.is_dir() or git("rev-parse", "HEAD", cwd=idf) != pin["esp_idf_revision"] or git("status", "--porcelain", "--untracked-files=no", cwd=idf):
        raise ValueError(f"activate the pinned, clean ESP-IDF {pin['esp_idf_tag']} environment before releasing")

def source_refs(remote, revision, branch, tag, *, source=SOURCE):
    """The refs one software remote still needs for a release.

    Always the tag. The branch only to advance it: a candidate prepared earlier
    is published from a commit the branch has since moved past, and pushing that
    commit to the branch would be refused as a rewind after the tag had already
    gone out with it. A branch that neither contains the release commit nor can
    be fast-forwarded to it is refused here, before any tag exists.
    """
    listed = git("ls-remote", remote, f"refs/heads/{branch}", cwd=source).split()
    tip = listed[0] if listed else None

    def descends(descendant, ancestor):
        result = subprocess.run(["git", "merge-base", "--is-ancestor", ancestor, descendant], cwd=source,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if result.returncode not in (0, 1):
            raise ValueError(f"{remote}/{branch} is at a commit this checkout does not have; fetch it before publishing")
        return result.returncode == 0

    if tip is None or (tip != revision and descends(revision, tip)):
        return [f"{revision}:refs/heads/{branch}", f"refs/tags/{tag}"]
    if tip == revision or descends(tip, revision):
        return [f"refs/tags/{tag}"]
    raise ValueError(f"{remote}/{branch} does not contain the release commit and is not behind it; "
                     "integrate the release commit into that branch before publishing")

def require_current(repository, successor):
    """Refuse to publish online metadata that devices already reject as expired.

    The timestamp, snapshot and channel roles are signed when a candidate is
    prepared, so one published much later arrives with little or none of their
    lifetime left. Checked before anything leaves this machine.
    """
    expiry = repository.expiry()
    expired = [role for role in ("timestamp", "snapshot", *CHANNELS) if expiry[role] <= repository.now]
    if expired:
        raise ValueError(f"the prepared {', '.join(expired)} metadata expired on "
                         f"{min(expiry[role] for role in expired):%Y-%m-%d}; devices would refuse it. {successor}")

def save_transaction(directory, transaction, signers):
    role = "releases" if directory.name.isdecimal() else "timestamp"
    envelope = Metadata(Targets(unrecognized_fields={"transaction": transaction}))
    # Use the appropriate signature adapters, retaining a signed compact record
    # of the immutable inventory digest rather than copying artifact bytes.
    atomic(directory / "transaction.json", signers.sign(role, envelope), private=True)

def load_transaction(directory, signers):
    role = "releases" if directory.name.isdecimal() else "timestamp"
    envelope = Metadata.from_file(str(directory / "transaction.json"))
    valid = set()
    for key in signers.keys[role]:
        signature = envelope.signatures.get(key.keyid)
        if signature:
            key.verify_signature(signature, envelope.signed_bytes); valid.add(key.keyid)
    if len(valid) < THRESHOLDS[role]:
        raise ValueError("transaction signature threshold failed")
    return envelope.signed.unrecognized_fields["transaction"]

def inventory(directory):
    return {str(p.relative_to(directory)): digest(p.read_bytes()) for p in sorted(directory.rglob("*")) if p.is_file()}

def verify_inventory(directory, expected):
    for name, sha in expected.items():
        path = Path(name)
        if path.is_absolute() or ".." in path.parts or digest((directory / name).read_bytes()) != sha:
            raise ValueError("transaction output differs; never replace an existing release artifact")

def link_immutable(source, destination):
    """Share an immutable object between local repositories, including on retry."""
    destination.parent.mkdir(parents=True, exist_ok=True)
    try:
        os.link(source, destination)
    except FileExistsError:
        if not destination.samefile(source) and destination.read_bytes() != source.read_bytes():
            raise ValueError(f"immutable object differs: {destination.name}") from None
    except OSError as error:
        if error.errno != errno.EXDEV:
            raise
        immutable(destination, source.read_bytes())
        return
    descriptor = os.open(destination.parent, os.O_RDONLY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)

def stage_objects(base, destination):
    for source in base.rglob("*"):
        name = source.relative_to(base).as_posix()
        if source.is_file() and name != "metadata/timestamp.json":
            link_immutable(object_path(base, name), object_path(destination, name))

def discard_tree(path):
    if path.is_symlink():
        path.unlink()
    elif path.exists():
        shutil.rmtree(path)

def peer_material(source, repository, index, sequence, name):
    # The signed inventory also addresses releases that aged out of the current index.
    keys = [path for path, sha in index.items()
            if path == f"targets/artifacts/{sha}.{sequence}.{name}.json"]
    if len(keys) != 1:
        raise ValueError(f"peer inventory requires one {name} object for this release")
    key = keys[0]
    for base in (source / "candidate", repository, *source.parent.glob("*/candidate")):
        path = object_path(base, key)
        try:
            data = path.read_bytes()
        except FileNotFoundError:
            continue
        if digest(data) != index[key]:
            raise ValueError(f"peer {name} differs from its signed inventory")
        return data
    raise ValueError(f"peer {name} missing from the signed repository")

def prepared_predecessor(directory, signers, base_timestamp):
    tx = load_transaction(directory, signers)
    if (tx.get("phase") != "prepared" or str(tx.get("sequence")) != directory.name or
            tx.get("prepared_from_timestamp") != base_timestamp):
        raise ValueError("only an unpublished firmware candidate on this repository base can be superseded")
    index = (directory / "inventory.json").read_bytes()
    candidate = directory / "candidate"
    if digest(index) != tx["inventory_sha256"] or inventory(candidate) != json.loads(index):
        raise ValueError("prepared predecessor inventory differs")
    return candidate


def public_timestamp(origins, read):
    values = []
    for origin in origins:
        try:
            values.append(digest(read(origin, "metadata/timestamp.json")))
        except urllib.error.HTTPError as error:
            if error.code != 404:
                raise
            values.append(None)
    if values[0] != values[1]:
        raise ValueError("the primary and secondary firmware origins disagree")
    return values[0]

def require_common_peer(tx, config):
    peer, peer_keys, _ = configuration(config.get("common_peer_config"), prepare_only=True)
    if peer["track"] == config["track"] or common_application(peer)[0] != tx["common_application"]:
        raise ValueError("the peer configuration must authorize the other track of this common release")
    directory = Path(peer["state_dir"]) / "transactions" / str(tx["sequence"])
    if not (directory / "transaction.json").is_file():
        raise ValueError("prepare this common image on both tracks before publication")
    other = load_transaction(directory, peer_keys)
    if (other["phase"] not in ("prepared", "source-pushed", "published", "complete") or
            any(other.get(field) != tx[field] for field in
                ("sequence", "revision", "version", "image_sha256", "firmware_key_id", "common_application")) or
            digest((directory / "signed-image.bin").read_bytes()) != tx["image_sha256"]):
        raise ValueError("the peer track has not independently authorized the identical common image")

def adopt_common(number, peer_config, config, signers, bootstrap, transactions, *, supersede=None):
    """Authorize the same signed application independently on Trusted."""
    if config["track"] != "trusted" or number <= 0:
        raise ValueError("adopt-common prepares the Trusted track of a numbered field release")
    peer, peer_keys, _ = configuration(peer_config, prepare_only=True)
    if peer["track"] != "open":
        raise ValueError("the canonical build must come from the Open release transaction")
    source = Path(peer["state_dir"]) / "transactions" / str(number)
    origin = load_transaction(source, peer_keys)
    identity, signer = common_application(config)
    if (origin.get("common_application") != identity or origin["sequence"] != number or
            origin["phase"] not in ("prepared", "source-pushed", "published", "complete") or
            common_application(peer)[0] != identity):
        raise ValueError("peer transaction and hardware signing identity must match the common release")
    revision = origin["revision"]
    if git("show", revision + ":BUILD_NUMBER") != str(number) or git("show", revision + ":VERSION") != origin["version"]:
        raise ValueError("peer release differs from its reserved source commit")
    data = (source / "signed-image.bin").read_bytes()
    keys, active = firmware_keys(signer, True)
    verify_image(data, keys[active])
    if (digest(data) != origin["image_sha256"] or origin["firmware_key_id"] != key_id(keys[active]) or
            image_identity(data) != (number, revision[:7], False)):
        raise ValueError("peer application bytes or embedded release identity differ")
    root = Path(config["state_dir"])
    directory = root / "transactions" / str(number)
    if str(number) in transactions:
        tx = transactions[str(number)]
        if tx.get("common_application") != identity or tx.get("image_sha256") != digest(data) or tx.get("revision") != revision:
            raise ValueError("local release number already names a different application")
        if tx["phase"] == "complete":
            return
    else:
        superseded = {str(t["supersedes"]) for t in transactions.values() if "supersedes" in t}
        pending = {name for name, t in transactions.items() if t["phase"] != "complete" and name not in superseded}
        predecessor = origin.get("supersedes")
        if supersede is not None:
            if supersede <= 0 or supersede >= number or pending != {str(supersede)} or predecessor not in (None, supersede):
                raise ValueError("supersede must name the pending Trusted predecessor of this common release")
            predecessor = supersede
        base_timestamp = digest((root / "repository/metadata/timestamp.json").read_bytes())
        if pending:
            if not predecessor or pending != {str(predecessor)} or source_publication_started(transactions[str(predecessor)], "trusted"):
                raise ValueError("finish the current Trusted transaction first")
            # Extend Trusted's own verified graph. The other track can only
            # supersede the same common application that Trusted authorized.
            old = transactions[str(predecessor)]
            peer_old = load_transaction(source.parent / str(predecessor), peer_keys)
            if origin.get("supersedes") is None and peer_old["phase"] != "complete":
                raise ValueError("the Open predecessor must be published or superseded on its own track")
            if any(old.get(k) != peer_old[k] for k in ("sequence", "revision", "image_sha256", "common_application")):
                raise ValueError("the two prepared predecessors name different common applications")
            prepared_predecessor(directory.parent / str(predecessor), signers, base_timestamp)
        directory.mkdir(parents=True, exist_ok=True)
        notes = (source / "notes.md").read_bytes()
        if digest(notes) != origin["notes_sha256"]:
            raise ValueError("peer notes changed")
        immutable(directory / "notes.md", notes)
        link_immutable(source / "signed-image.bin", directory / "signed-image.bin")
        tx = {k: origin[k] for k in ("sequence", "version", "revision", "notes_sha256", "image_sha256",
                                     "firmware_key_id", "common_application")}
        tx.update(phase="signed", previous_timestamp=None, prepared_from_timestamp=base_timestamp, build={})
        if pending:
            tx["supersedes"] = predecessor
        unsigned = data[:-4096]
        if digest(unsigned) != origin["build"]["image"]["sha256"]:
            raise ValueError("shared signed application differs from the canonical build")
        index_bytes = (source / "inventory.json").read_bytes()
        if digest(index_bytes) != origin["inventory_sha256"]:
            raise ValueError("peer inventory differs from its signed transaction")
        index = json.loads(index_bytes)
        for name in ("elf", "image"):
            tx["build"][name] = {"sha256": origin["build"][name]["sha256"]}
        for name in ("licenses", "provenance"):
            contents = peer_material(source, Path(peer["state_dir"]) / "repository", index, number, name)
            path = directory / "build-inputs" / name
            immutable(path, contents)
            tx["build"][name] = {"path": str(path), "sha256": digest(contents)}
        check_common_build(unsigned, json.loads((directory / "build-inputs/provenance").read_bytes()), identity, revision)
        save_transaction(directory, tx, signers)
    finish(directory, tx, config, signers, bootstrap, prepare_only=True)

def validate_repository(repository, bootstrap, *, renewing=False):
    checked = Repository(repository.directory, repository.signers, now=repository.now)
    checked.load(bootstrap, renewing=renewing)
    for role in ("releases", *CHANNELS):
        for path, target in checked.metadata[role].signed.targets.items():
            target.verify_length_and_hashes(checked.target_bytes(role, path))
    return checked

def report_lifetimes(repository):
    """Print how long each role stays valid; warn ahead of every offline ceremony."""
    now = repository.now
    expiry = repository.expiry()
    print(f"Metadata lifetimes on the {repository.signers.profile} track at {now:%Y-%m-%dT%H:%M:%SZ}:")
    for role in (*OFFLINE_ROLES, "snapshot", *CHANNELS, "timestamp"):
        remaining = expiry[role] - now
        state = f"expired {(now - expiry[role]).days} days ago" if remaining < timedelta(0) else f"{remaining.days} days left"
        print(f"  {role:<10} version {repository.versions[role]:<4} expires {expiry[role]:%Y-%m-%d}  {state}")
    for role in OFFLINE_ROLES:
        remaining = expiry[role] - now
        if remaining >= timedelta(days=WARNING_DAYS):
            continue
        command = "make release-rotate-root" if role == "root" else f"make release-renew-offline ROLES={role}"
        when = "has expired" if remaining < timedelta(0) else f"expires in {remaining.days} days"
        print(f"warning: offline {role} {when}; plan the signing ceremony: {command}", file=sys.stderr)

BUILD_OUTPUTS = {"elf", "image", "licenses", "provenance"}

def read_build_output(output):
    data = Path(output["path"]).read_bytes()
    if digest(data) != output["sha256"]:
        raise ValueError("a completed build output changed")
    return data

def verify_build_outputs(outputs, required_paths):
    if set(outputs) != BUILD_OUTPUTS:
        raise ValueError("build adapter must report the ELF, image, licenses and provenance")
    for name, output in outputs.items():
        if not re.fullmatch(r"[0-9a-f]{64}", output["sha256"]):
            raise ValueError("invalid build output digest")
        if name in required_paths or "path" in output:
            read_build_output(output)

def build_pass(directory, tx, config, index):
    receipt = directory / f"build-{index}.json"
    required = {"image", "licenses", "provenance"} if index == 1 else set()
    # A killed process can leave one pass here. The track lock protects its reuse.
    scratch_root = Path(config.get("build_scratch_dir", directory))
    owner = digest(os.fsencode(directory.resolve()))[:20]
    scratch = scratch_root / f"navlisten-build-{owner}-{index}"
    discard_tree(scratch)
    if not receipt.exists():
        scratch.mkdir(mode=0o700, parents=True)
        try:
            clone = scratch / "source"
            subprocess.run(["git", "clone", "--quiet", "--shared", "--no-checkout", str(SOURCE), str(clone)], check=True)
            subprocess.run(["git", "checkout", "--quiet", "--detach", tx["revision"]], cwd=clone, check=True)
            if git("rev-parse", "HEAD", cwd=clone) != tx["revision"]:
                raise ValueError("isolated build checkout changed")
            request = {"source": str(clone), "build": str(scratch / "build"), "revision": tx["revision"],
                       "root": config["root"], "profile": config["track"]}
            if "common_application" in tx:
                request.update(profile="common", roots=config["common_application"]["roots"])
            result = subprocess.run(config["build_command"], cwd=clone, input=encoded(request), stdout=subprocess.PIPE, check=True)
            if index == 1:
                # The host tests use the pinned hardware catalogue fetched by IDF.
                subprocess.run(["make", "-C", "go", "check"], cwd=clone, check=True)
            paths = json.loads(result.stdout)
            if set(paths) != BUILD_OUTPUTS:
                raise ValueError("incomplete build adapter outputs")
            outputs = {}
            for name, path in paths.items():
                data = Path(path).read_bytes()
                outputs[name] = {"sha256": digest(data)}
                if name in required:
                    saved = directory / "build-inputs" / name
                    atomic(saved, data, private=True)
                    outputs[name]["path"] = str(saved)
            atomic(receipt, encoded(outputs), private=True)
        finally:
            discard_tree(scratch)
    outputs = json.loads(receipt.read_bytes())
    verify_build_outputs(outputs, required)
    return outputs

def release_build(directory, tx, config, signers):
    image_signers = signers.config
    if "common_application" in tx:
        identity, image_signers = common_application(config)
        if tx["common_application"] != identity:
            raise ValueError("common application roots or active image key changed after reservation")
    if tx["phase"] == "reserved":
        outputs = [build_pass(directory, tx, config, index) for index in (1, 2)]
        if any(outputs[0][name]["sha256"] != outputs[1][name]["sha256"] for name in ("elf", "image")):
            raise ValueError("independent release ELFs and padded images must match byte-for-byte")
        tx["build"] = outputs[0]; tx["phase"] = "built"; save_transaction(directory, tx, signers)
    if tx["phase"] == "built":
        verify_build_outputs(tx["build"], {"image", "licenses", "provenance"})
        unsigned = Path(tx["build"]["image"]["path"]).read_bytes()
        if image_identity(unsigned)!=(tx["sequence"],tx["revision"][:7],False):
            raise ValueError("compiled image identity differs from the reserved release commit")
        if "common_application" in tx:
            check_common_build(unsigned, json.loads(Path(tx["build"]["provenance"]["path"]).read_bytes()),
                               tx["common_application"], tx["revision"])
        if (directory / "signed-image.bin").is_file():
            image = (directory / "signed-image.bin").read_bytes()
            public, active = firmware_keys(image_signers, True)
            verify_image(image, public[active]); key = key_id(public[active])
            if image[:-4096] != unsigned + b"\xff" * (-len(unsigned) % 4096):
                raise ValueError("interrupted signing output belongs to a different build")
        else:
            image, key = sign_image(unsigned, image_signers, True)
            immutable(directory / "signed-image.bin", image)
        tx["image_sha256"] = digest(image); tx["firmware_key_id"] = key; tx["phase"] = "signed"
        save_transaction(directory, tx, signers)

def finish(directory, tx, config, signers, bootstrap, *, prepare_only=False):
    if prepare_only and ("sequence" not in tx or tx["phase"] not in ("reserved", "built", "signed", "prepared")):
        raise ValueError("local preparation requires an unpublished firmware release")
    if tx["phase"] == "preparing":
        prepare_metadata(directory,tx,config,signers,bootstrap)
    if tx["phase"] in ("reserved", "built"):
        release_build(directory, tx, config, signers)
    candidate = directory / "candidate"
    if tx["phase"] == "signed":
        if digest((directory / "signed-image.bin").read_bytes()) != tx["image_sha256"]:
            raise ValueError("signed image changed")
        if not candidate.exists():
            base = Path(config["state_dir"]) / "repository"
            if "supersedes" in tx:
                base = prepared_predecessor(directory.parent / str(tx["supersedes"]), signers,
                                            tx["prepared_from_timestamp"])
            staging = directory / "candidate-base"
            stage_objects(base, staging)
            atomic(staging / "metadata/timestamp.json", (base / "metadata/timestamp.json").read_bytes())
            if inventory(staging) != inventory(base):
                raise ValueError("candidate base copy differs")
            staging.rename(candidate)
        bundle_path = directory / "candidate-bundle.json"
        if not bundle_path.exists():
            repository = Repository(candidate, signers); repository.load(bootstrap)
            notes = (directory / "notes.md").read_bytes()
            if digest(notes) != tx["notes_sha256"]:
                raise ValueError("release notes changed after number reservation")
            licenses = json.loads(read_build_output(tx["build"]["licenses"]))
            provenance = read_build_output(tx["build"]["provenance"])
            signed = (directory / "signed-image.bin").read_bytes()
            repository.add_release(sequence=tx["sequence"], version=tx["version"], revision=tx["revision"], image=signed,
                board_family=board_family(signed), boot_key_id=tx["firmware_key_id"], provenance=provenance, licenses=encoded(licenses),
                notes=notes, layout=3, hardware_min=config.get("hardware_min", 1), hardware_max=config.get("hardware_max", 1))
            import base64
            immutable(bundle_path, encoded({path: base64.b64encode(data).decode() for path, data in repository.files.items()}))
        import base64
        bundle = {path: base64.b64decode(value, validate=True) for path, value in json.loads(bundle_path.read_bytes()).items()}
        artifact = f"targets/artifacts/{tx['image_sha256']}.{tx['sequence']}.navfeeder-esp.bin"
        link_immutable(directory / "signed-image.bin", object_path(candidate, artifact))
        repository = Repository(candidate, signers); repository.files = bundle; repository.publish_local()
        checked = validate_repository(repository, bootstrap)
        manifest = json.loads(checked.target_bytes("releases", f"releases/{tx['sequence']}.json"))
        if manifest["sha256"] != tx["image_sha256"] or manifest["source_revision"] != tx["revision"] or manifest["build_number"] != tx["sequence"]:
            raise ValueError("interrupted candidate differs from its signed release transaction")
        freeze_candidate(directory, tx, signers)
    if tx["phase"] in ("prepared", "source-pushed", "published"):
        index_bytes = (directory / "inventory.json").read_bytes()
        if digest(index_bytes) != tx["inventory_sha256"]:
            raise ValueError("transaction inventory signature differs")
        index = json.loads(index_bytes); verify_inventory(candidate, index)
        discard_preparation(directory, tx)
        if prepare_only:
            print(f"Signed release {tx['sequence']} prepared at {candidate}")
            return
        if tx["phase"] == "prepared" and "revision" in tx:
            # Nothing has left this machine yet, so a candidate that can no longer be
            # published is refused while it can still be superseded.
            held = Repository(candidate, signers); held.load(bootstrap)
            report_lifetimes(held)
            require_current(held, f"Prepare its successor: release --prepare-only --supersede-prepared {tx['sequence']}")
            if "common_application" in tx:
                require_common_peer(tx, config)
            if "prepared_from_timestamp" in tx:
                previous = public_timestamp(config["origins"], config["read_origin"])
                if previous is not None and previous != tx["prepared_from_timestamp"]:
                    raise ValueError("public timestamp differs from the base of the prepared release")
                tx["previous_timestamp"] = previous
            tag = source_tag(tx, config["track"])
            # Settle every remote's push before the tag exists. A push refused after
            # that leaves a published tag and a candidate that cannot be superseded.
            # Both tracks establish the tag on the same first remote even when
            # their configured remote order differs.
            remotes = ("origin", "github") if "common_application" in tx else config["remotes"]
            pushes = [(remote, source_refs(remote, tx["revision"], config["branch"], tag)) for remote in remotes]
            prepare_source_tag(tx, config["track"], remotes)
            tx["source_tag"] = tag
            save_transaction(directory, tx, signers)
            for remote, refs in pushes:
                subprocess.run(["git", "push", "--atomic", remote, *refs], cwd=SOURCE, check=True)
            tx["phase"] = "source-pushed"; save_transaction(directory, tx, signers)
        files = {name: (candidate / name).read_bytes() for name in index}
        repository = Repository(candidate, signers); repository.load(bootstrap, renewing=tx.get("action") in RENEWALS)
        targets = list(repository.metadata["releases"].signed.targets)
        def committed():
            tx["phase"] = "published"; save_transaction(directory, tx, signers)
        publish(config["publish_command"], config["track"], files, tx["previous_timestamp"], bootstrap, targets, committed, read=config["read_origin"])
        # Bring the local cache to the verified public commit without changing
        # or deleting historical immutable objects.
        cache = Path(config["state_dir"]) / "repository"
        for name in index:
            if name != "metadata/timestamp.json":
                link_immutable(object_path(candidate, name), object_path(cache, name))
        atomic(cache / "metadata/timestamp.json", files["metadata/timestamp.json"])
        tx["phase"] = "complete"; save_transaction(directory, tx, signers)
    if tx["phase"] == "complete":
        discard_preparation(directory, tx)
        discard_tree(candidate)
    print(f"Transaction {directory.name}: {tx['phase']}")
    if "sequence" in tx:
        print(f"Release {tx['sequence']} is selected for 100% of Lab on the {config['track']} track. Inspect device status before promotion.")
        print(f"make release-promote RELEASE={tx['sequence']} CHANNEL=canary PERCENT=1")
        print(f"make release-withdraw RELEASE={tx['sequence']} CHANNEL=lab")
    if tx["phase"] == "complete" and tx.get("action") in RENEWALS:
        published = Repository(Path(config["state_dir"]) / "repository", signers); published.load(bootstrap, renewing=True)
        if tx["action"] == "renew-offline":
            print(f"Renewed offline {', '.join(tx['roles'])} on the {config['track']} track.")
        elif tx.get("new_signers"):
            print(f"Root version {published.versions['root']} names the keys in {tx['new_signers']}. Point the release configuration's "
                  "signers at that file before the next command; the previous configuration no longer satisfies this root.")
        else:
            print(f"Root version {published.versions['root']} renews the current keys on the {config['track']} track.")
        report_lifetimes(published)

def discard_preparation(directory, tx):
    (directory / "candidate-bundle.json").unlink(missing_ok=True)
    for name in ("build-inputs", "source-1", "source-2", "build-1", "build-2", "shared-build"):
        discard_tree(directory / name)
    if "supersedes" in tx:
        # The verified successor already contains the predecessor's immutable objects.
        discard_tree(directory.parent / str(int(tx["supersedes"])) / "candidate")

def freeze_candidate(directory, tx, signers):
    data = encoded(inventory(directory / "candidate")); immutable(directory / "inventory.json", data)
    tx["inventory_sha256"] = digest(data); tx["phase"] = "prepared"; save_transaction(directory, tx, signers)
    discard_preparation(directory, tx)

def prepare_metadata(directory,tx,config,signers,bootstrap):
    import base64
    candidate=directory/"candidate"
    base=Path(config["state_dir"])/"repository"
    # Repeating an interrupted copy is safe: immutable objects must match.
    stage_objects(base, candidate)
    bundle_path=directory/"candidate-bundle.json"
    renewing=tx["action"] in RENEWALS
    if not bundle_path.exists():
        atomic(candidate/"metadata/timestamp.json",(base/"metadata/timestamp.json").read_bytes())
        repository=Repository(candidate,signers);repository.load(bootstrap,renewing=renewing)
        if tx["action"]=="refresh-online":
            for channel in CHANNELS:repository.metadata_for(channel,copy.deepcopy(repository.metadata[channel].signed))
        elif tx["action"]=="renew-offline":
            repository.renew(tx["roles"])
        elif tx["action"]=="rotate-root":
            repository.rotate_root(Signers(Path(tx["new_signers"]),profile=config["track"]) if tx.get("new_signers") else None)
        else:
            path=f"releases/{tx['release']}.json"
            if path not in repository.metadata["releases"].signed.targets:raise ValueError("release is not authorized by the offline release role")
            old=repository.channel_value(tx["channel"])
            if tx["action"]=="withdraw":
                repository.set_channel(tx["channel"],old["release_sequence"],old["release_manifest"],percentage=old["percentage"],withdrawn=sorted(set(old["withdrawn"]+[tx["release"]])))
            else:
                if tx["release"] in old["withdrawn"]:raise ValueError("withdrawn release cannot be promoted; publish a new release")
                repository.set_channel(tx["channel"],tx["release"],path,percentage=tx["percent"])
        repository.online()
        immutable(bundle_path,encoded({path:base64.b64encode(data).decode() for path,data in repository.files.items()}))
    repository=Repository(candidate,signers)
    repository.files={path:base64.b64decode(value,validate=True) for path,value in json.loads(bundle_path.read_bytes()).items()}
    repository.publish_local()
    # A rotation may leave targets/releases expired until renew-offline follows it; a renewal must leave nothing expired.
    validate_repository(repository,bootstrap,renewing=tx["action"]=="rotate-root");freeze_candidate(directory,tx,signers)

def license_inventory(source):
    paths = [source/line for line in git("ls-files",cwd=source).splitlines() if Path(line).name.startswith(("LICENSE","COPYING"))]
    return [{"path": str(p.relative_to(source)), "sha256": digest(p.read_bytes()), "text": p.read_text()} for p in paths]

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", default=os.environ.get("NAVLISTEN_RELEASE_CONFIG"))
    sub = parser.add_subparsers(dest="command", required=True)
    p = sub.add_parser("adopt-common", help="prepare Trusted with the same signed field application")
    p.add_argument("--from-config", required=True, type=Path)
    p.add_argument("--release", required=True, type=int)
    p.add_argument("--supersede-prepared", type=int, metavar="BUILD",
                   help="extend a pending Trusted build whose same Open image has already been published")
    for name in ("init-test", "init-trusted", "init-open"):
        p = sub.add_parser(name); p.add_argument("--keys", required=True, type=Path); p.add_argument("--state", required=True, type=Path)
    p = sub.add_parser("test-release"); p.add_argument("--keys", required=True, type=Path); p.add_argument("--state", required=True, type=Path)
    p.add_argument("--image", required=True, type=Path); p.add_argument("--release", type=int, required=True)
    p = sub.add_parser("release"); p.add_argument("--notes", required=True, type=Path)
    p.add_argument("--prepare-only", action="store_true", help="sign and verify the release locally, then stop before publication")
    p.add_argument("--supersede-prepared", type=int, metavar="BUILD",
                   help="prepare a successor to this local firmware candidate without publishing either")
    sub.add_parser("dry-run")
    p = sub.add_parser("resume"); p.add_argument("--release", required=True)
    p.add_argument("--prepare-only", action="store_true", help="finish preparing an unpublished firmware release locally")
    for name in ("promote", "withdraw", "check"):
        p = sub.add_parser(name); p.add_argument("--release", required=True, type=int)
        if name != "check": p.add_argument("--channel", choices=CHANNELS, required=True)
        if name == "promote": p.add_argument("--percent", type=int, required=True)
    sub.add_parser("refresh-online")
    p = sub.add_parser("renew-offline", help="re-sign the offline targets and/or releases roles unchanged under a new expiry")
    p.add_argument("--roles", default="targets", help="comma-separated offline roles to renew: targets, releases or both")
    p = sub.add_parser("rotate-root", help="publish the next root: renew its expiry, or hand over to a new signer configuration")
    p.add_argument("--new-signers", type=Path, help="signers.json whose keys the next root names; omit to keep the current keys")
    p = sub.add_parser("signer-entry", help="print the public half of a signers.json entry for one public key")
    p.add_argument("--public-key", required=True, type=Path); p.add_argument("--firmware", action="store_true")
    args = parser.parse_args()
    if args.command=="promote" and not 0<=args.percent<=100:raise ValueError("rollout percentage must be between 0 and 100")
    if args.command == "renew-offline":
        args.roles = tuple(dict.fromkeys(role.strip() for role in args.roles.split(",")))
        if not args.roles or any(role not in RENEWABLE for role in args.roles):
            raise ValueError("--roles names targets, releases or both")
    if args.command == "signer-entry":
        print(json.dumps(signer_entry(args.public_key, firmware=args.firmware), indent=2)); return
    if args.command.startswith("init-"):
        state = args.state.expanduser().resolve()
        if state.is_relative_to(SOURCE): raise ValueError("release state must live outside the checkout")
        if state.exists(): raise ValueError("release state already exists; initialization never overwrites it")
        # Reject an unusable signer configuration before leaving any state behind.
        if args.command != "init-test":
            firmware_keys(Signers(args.keys, profile=args.command.removeprefix("init-")).config, True)
        state.mkdir(parents=True, mode=0o700, exist_ok=False)
        path = init_test_keys(args.keys) if args.command == "init-test" else args.keys
        signers = Signers(path, profile=args.command.removeprefix("init-"))
        repository = Repository(state / "repository", signers); repository.bootstrap(); repository.publish_local()
        atomic(state / "trust-root.json", repository.files["metadata/1.root.json"])
        print(f"Created {'TEST-ONLY' if signers.test_only else signers.profile} repository and public trust root in {state}")
        print(f"Private signer configuration: {path}. Back up the entire key directory securely; never copy it into Git or onto the origin.")
        return
    if args.command == "test-release":
        signers = Signers(args.keys.expanduser(), profile="test")
        state = args.state.expanduser().resolve(); root = (state / "trust-root.json").read_bytes()
        repository = Repository(state / "repository", signers); repository.load(root)
        unsigned=args.image.read_bytes()
        if image_identity(unsigned)[0]!=args.release:
            raise ValueError("test release number must match the image's compiled BUILD_NUMBER")
        image, key = sign_image(unsigned, signers.config, False)
        repository.add_release(sequence=args.release, version="0.0.0-test", revision=git("rev-parse", "HEAD"), image=image,
            board_family=board_family(image), boot_key_id=key,
            provenance=encoded({"profile": "test"}), licenses=encoded(license_inventory(SOURCE)), notes=b"TEST ONLY; never publish to a release track.\n", layout=3)
        repository.publish_local(); validate_repository(repository, root)
        print(f"Signed TEST-ONLY release {args.release} locally. No source push, remote publication or chip lock was performed.")
        return
    prepare_only = args.command == "adopt-common" or getattr(args, "prepare_only", False)
    config, signers, bootstrap = configuration(args.config, prepare_only=prepare_only)
    state = Path(config["state_dir"]); state.mkdir(parents=True, mode=0o700, exist_ok=True)
    with (state / "release.lock").open("a+b") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        transactions = {path.parent.name: load_transaction(path.parent, signers)
                        for path in (state / "transactions").glob("*/transaction.json")}
        if args.command == "adopt-common":
            adopt_common(args.release,args.from_config,config,signers,bootstrap,transactions,supersede=args.supersede_prepared)
            return
        superseded = {str(tx["supersedes"]) for tx in transactions.values() if "supersedes" in tx}
        predecessor = getattr(args, "supersede_prepared", None)
        if predecessor is not None and not prepare_only:
            raise ValueError("superseding an unpublished candidate requires --prepare-only")
        if args.command == "resume":
            if args.release in superseded and (not prepare_only or not (state / "transactions" / args.release / "candidate").is_dir()):
                raise ValueError("this local candidate was superseded; resume its successor to publish")
            if not args.release or any(c not in "0123456789metadata-" for c in args.release): raise ValueError("invalid transaction name")
            directory = state / "transactions" / args.release; tx = load_transaction(directory, signers)
            if tx["phase"] == "reserving":
                if git("rev-parse","HEAD")==tx["parent"]:
                    changed=git("diff","--name-only","HEAD").splitlines()
                    if changed not in ([],["BUILD_NUMBER"]):raise ValueError("reservation source changed; finish other work before resuming")
                    if int((SOURCE/"BUILD_NUMBER").read_text()) not in (tx["sequence"]-1,tx["sequence"]):raise ValueError("reserved build number changed")
                    atomic(SOURCE/"BUILD_NUMBER",f"{tx['sequence']}\n".encode())
                    subprocess.run(["git","add","--","BUILD_NUMBER"],cwd=SOURCE,check=True)
                    subprocess.run(["git","commit","-m",f"Reserve firmware release {tx['sequence']}","--","BUILD_NUMBER"],cwd=SOURCE,check=True)
                if int((SOURCE / "BUILD_NUMBER").read_text()) != tx["sequence"] or git("rev-parse","HEAD^")!=tx["parent"] or git("log", "-1", "--format=%s") != f"Reserve firmware release {tx['sequence']}":
                    raise ValueError("reservation did not finish; inspect the signed transaction and source commit before continuing")
                tx["revision"] = git("rev-parse", "HEAD"); tx["phase"] = "reserved"; save_transaction(directory, tx, signers)
            finish(directory, tx, config, signers, bootstrap, prepare_only=prepare_only); return
        if args.command == "check":
            firmware = dict(signers.config)
            if "common_application" in config:
                firmware["common_image_signers"] = common_application(config)[1]
            verify_public(config["origins"], bootstrap, [f"releases/{args.release}.json"], firmware, read=config["read_origin"]); print("Both public origins passed TUF, image signature, provenance, license and release-note verification."); return
        pending = [name for name, tx in transactions.items() if tx["phase"] != "complete" and name not in superseded]
        if predecessor is not None:
            if pending != [str(predecessor)] or int((SOURCE / "BUILD_NUMBER").read_text()) != predecessor:
                raise ValueError("supersede must name the current pending firmware build")
            if source_publication_started(transactions[str(predecessor)], config["track"]):
                raise ValueError("publication has already started for this build")
            prepared_predecessor(state / "transactions" / str(predecessor), signers,
                                 digest((state / "repository/metadata/timestamp.json").read_bytes()))
        elif pending:
            raise ValueError(f"unfinished transaction {pending[0]}; use release-resume")
        clean(config)
        # Every command starts from the authenticated local cache. Only the two
        # offline ceremonies may start from expired offline roles; anything
        # else would publish metadata the devices already refuse.
        base = Repository(state / "repository", signers); base.load(bootstrap, renewing=True)
        report_lifetimes(base)
        expired = base.expired_offline()
        if expired and args.command not in RENEWALS:
            raise ValueError(f"offline {', '.join(expired)} expired; renew with rotate-root and renew-offline before other commands")
        if args.command == "renew-offline":
            if "root" in expired:
                raise ValueError("offline root expired; run rotate-root first")
            missing = [role for role in expired if role not in args.roles]
            if missing:
                raise ValueError(f"offline {', '.join(missing)} expired as well; renew it in the same ceremony: --roles {','.join(args.roles + tuple(missing))}")
        new_signers = None
        if args.command == "rotate-root" and args.new_signers is not None:
            new_signers = args.new_signers.expanduser().resolve(strict=True)
            if new_signers.is_relative_to(SOURCE):
                raise ValueError("signer configurations must stay outside the checkout")
            # The next configuration replaces the current one after the rotation, so it must be complete now.
            firmware_keys(Signers(new_signers, profile=config["track"]).config, True)
        if args.command == "dry-run":
            print(f"The {config['track']} track preflight passed. No number reserved, signer called, build run, source pushed or file published."); return
        cached = state / "repository/metadata/timestamp.json"
        previous = None if prepare_only else public_timestamp(config["origins"], config["read_origin"])
        if previous is not None and digest(cached.read_bytes()) != previous:
            raise ValueError("local repository cache differs from public timestamp; reconcile it before reserving a version")
        if args.command == "release":
            version = (SOURCE / "VERSION").read_text().strip()
            common = None
            if int(version.split(".")[0]) >= 1:
                if config["track"] != "open":
                    raise ValueError("reserve the common build once on Open and use adopt-common on Trusted")
                common, _ = common_application(config)
            sequence = int((SOURCE / "BUILD_NUMBER").read_text()) + 1
            if not 0 < sequence < 2**64: raise ValueError("release number exhausted")
            directory = state / "transactions" / str(sequence); directory.mkdir(parents=True, exist_ok=False)
            notes = args.notes.read_bytes(); immutable(directory / "notes.md", notes)
            tx = {"phase": "reserving", "sequence": sequence, "version": (SOURCE / "VERSION").read_text().strip(),
                "parent": git("rev-parse", "HEAD"), "notes_sha256": digest(notes), "previous_timestamp": previous}
            if common:
                tx["common_application"] = common
            if prepare_only:
                tx["prepared_from_timestamp"] = digest(cached.read_bytes())
                if predecessor is not None:
                    tx["supersedes"] = predecessor
            save_transaction(directory, tx, signers)
            atomic(SOURCE / "BUILD_NUMBER", f"{sequence}\n".encode())
            subprocess.run(["git", "add", "--", "BUILD_NUMBER"], cwd=SOURCE, check=True)
            subprocess.run(["git", "commit", "-m", f"Reserve firmware release {sequence}", "--", "BUILD_NUMBER"], cwd=SOURCE, check=True)
            tx["revision"] = git("rev-parse", "HEAD"); tx["phase"] = "reserved"; save_transaction(directory, tx, signers)
        else:
            if args.command in ("promote","withdraw"):
                if f"releases/{args.release}.json" not in base.metadata["releases"].signed.targets:raise ValueError("release is not authorized by the offline release role")
                # A superseded candidate's files are published with its successor, which was
                # built on them, and it stays authorized. It was replaced before it reached
                # a device, so no channel may select it.
                if args.command=="promote" and str(args.release) in superseded:raise ValueError(f"release {args.release} was superseded before publication; promote its successor")
                old=base.channel_value(args.channel)
                if args.command=="promote" and args.release in old["withdrawn"]:raise ValueError("withdrawn release cannot be promoted; publish a new release")
                if args.command=="withdraw" and len(set(old["withdrawn"]+[args.release]))>32:raise ValueError("withdrawal list exceeds the device profile")
            directory = state / "transactions" / f"metadata-{base.versions['timestamp'] + 1}"; directory.mkdir(parents=True, exist_ok=False)
            tx = {"phase": "preparing", "previous_timestamp": previous,"action":args.command,
                "release":getattr(args,"release",None),"channel":getattr(args,"channel",None),"percent":getattr(args,"percent",None),
                "roles":list(getattr(args,"roles",())),"new_signers":str(new_signers) if new_signers else None}
            save_transaction(directory,tx,signers)
        finish(directory, tx, config, signers, bootstrap, prepare_only=prepare_only)

if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError,
            tuf.api.exceptions.RepositoryError, tuf.api.exceptions.DownloadError, securesystemslib.exceptions.Error) as error:
        raise SystemExit(str(error)) from None
