"""Verified static-origin publication, with timestamp as the commit point."""
import json
import re
import ssl
from pathlib import Path
import subprocess
import tempfile
import urllib.error
import urllib.request

from tuf.ngclient import Updater, UpdaterConfig
from tuf.ngclient.fetcher import FetcherInterface
from tuf.api.exceptions import DownloadHTTPError
from repository import digest, encoded

ORIGINS = {
    "field": ("https://firmware.intsat.net/firmware/v1/", "https://firmware.intsat.space/firmware/v1/"),
}

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        raise ValueError("firmware origin redirected a signed repository object")

class OriginReader:
    """Read either official HTTPS origin with the release workstation's own identity."""
    def __init__(self, credentials):
        self.credentials = credentials
        self.opener = None

    def __call__(self, origin, path, expected=None):
        if not any(origin in pair for pair in ORIGINS.values()):
            raise ValueError("the firmware verification credential is restricted to the configured firmware hostnames")
        if self.opener is None:
            if not isinstance(self.credentials, dict) or set(self.credentials) != {"certificate", "key"}:
                raise ValueError("firmware origin reads require origin_client.certificate and origin_client.key")
            files = [Path(self.credentials[name]) for name in ("certificate", "key")]
            if any(not p.is_absolute() or p.resolve().is_relative_to(Path(__file__).resolve().parents[2]) for p in files):
                raise ValueError("firmware origin credential paths must be absolute and outside the source checkout")
            context = ssl.create_default_context()
            context.load_cert_chain(*files)
            self.opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPSHandler(context=context))
        return fetch(origin, path, expected, opener=self.opener)

def fetch(origin, path, expected=None, *, opener=None):
    if not re.fullmatch(r"(?:metadata|targets)/[A-Za-z0-9._/-]+", path) or ".." in path or "//" in path:
        raise ValueError("invalid public repository object path")
    if opener is None:
        raise ValueError("firmware origin reads require an authenticated client")
    request = urllib.request.Request(origin + path, headers={"Accept-Encoding": "identity", "Cache-Control": "no-cache"})
    with opener.open(request, timeout=30) as response:
        if response.status != 200 or response.headers.get("Content-Encoding", "identity").lower() != "identity":
            raise ValueError("origin must serve unmodified identity-encoded bytes")
        size = response.headers.get("Content-Length", "")
        if not size.isdecimal() or not 0 < int(size) <= 0x400000:
            raise ValueError("origin must supply a bounded exact Content-Length")
        content_type = response.headers.get_content_type()
        wanted = "application/json" if path.endswith(".json") else "application/octet-stream" if path.endswith(".bin") else "text/markdown"
        if content_type != wanted:
            raise ValueError(f"origin Content-Type for {path} must be {wanted}")
        data = response.read(int(size) + 1)
        if len(data) != int(size) or (expected is not None and data != expected):
            raise ValueError(f"public bytes differ for {path}")
        return data

def upload(command, track, path, data, previous_timestamp=None):
    header = {"track": track, "path": path, "length": len(data), "sha256": digest(data), "previous_timestamp": previous_timestamp}
    result = subprocess.run(command, input=encoded(header) + b"\n" + data, stdout=subprocess.PIPE, check=True, timeout=120)
    receipt = json.loads(result.stdout)
    if receipt.get("sha256") != header["sha256"]:
        raise ValueError("publisher receipt does not match the uploaded object")

class OriginFetcher(FetcherInterface):
    def __init__(self, origin, read):
        self.origin = origin
        self.read = read

    def _fetch(self, url):
        if not url.startswith(self.origin):
            raise ValueError("reference verifier left its configured origin")
        try:
            yield self.read(self.origin, url[len(self.origin):])
        except urllib.error.HTTPError as error:
            error.close()
            raise DownloadHTTPError("origin request failed", error.code) from error

def verify_public(origins, bootstrap, paths, firmware=None, *, read=None, channels=None):
    """Prove each path through every origin with a clean TUF client.

    A release manifest also proves its image, provenance, licenses, and notes.
    """
    for origin in origins:
        with tempfile.TemporaryDirectory(prefix="navlisten-public-check-") as temporary:
            updater = Updater(temporary, origin + "metadata/", target_base_url=origin + "targets/", bootstrap=bootstrap,
                fetcher=OriginFetcher(origin, read or fetch), config=UpdaterConfig(max_root_rotations=32, max_delegations=4,
                root_max_length=8192, timestamp_max_length=4096, snapshot_max_length=8192, targets_max_length=12288))
            updater.refresh()
            # One origin serves a target once: a file listed by name and again by
            # its release manifest is the same verified bytes.
            verified = {}
            def download(path):
                if path not in verified:
                    info = updater.get_targetinfo(path)
                    if info is None:
                        raise ValueError(f"public TUF repository cannot resolve {path}")
                    updater.download_target(info, str(Path(temporary) / "verified-target"))
                    verified[path] = (Path(temporary) / "verified-target").read_bytes()
                return verified[path]
            required = set(paths)
            for channel, expected in (channels or {}).items():
                path = f"channels/{channel}.json"
                choice = json.loads(download(path))
                if encoded(choice) != encoded(expected):
                    raise ValueError(f"{channel} differs from its prepared decision")
                sequence = choice["release_sequence"]
                manifest = choice["release_manifest"]
                if manifest != (f"releases/{sequence}.json" if sequence else ""):
                    raise ValueError(f"{channel} selected an inconsistent release")
                if manifest:
                    if json.loads(download(manifest))["release_sequence"] != sequence:
                        raise ValueError(f"{channel} manifest sequence differs")
                    required.add(manifest)
            for path in sorted(required):
                data = download(path)
                if path.startswith("releases/"):
                    manifest = json.loads(data)
                    image = download(manifest["artifact"])
                    if digest(image) != manifest["sha256"] or len(image) != manifest["length"]:
                        raise ValueError("public image differs from its manifest")
                    for field in ("provenance", "licenses", "notes"):
                        if digest(download(manifest[field])) != manifest[field + "_sha256"]:
                            raise ValueError("public companion target differs from its manifest")
                    if firmware:
                        from firmware_signing import keys, key_id, verify_image
                        public, _ = keys(firmware, release=firmware["profile"] != "test")
                        key = next((key for key in public if key_id(key) == manifest["secure_boot_key_id"]), None)
                        if key is None:
                            raise ValueError("public image uses an unconfigured firmware signing key")
                        verify_image(image, key)

def verify_candidate(files, bootstrap, targets, channels):
    """Use the same clean updater against only the prepared local objects."""
    def local(base, path):
        if path not in files:
            raise urllib.error.HTTPError(base + path, 404, "absent", {}, None)
        return files[path]
    verify_public(("https://candidate.invalid/",), bootstrap, targets, read=local, channels=channels)


def publish(command, track, files, previous_timestamp, bootstrap, targets, checkpoint=lambda: None, *, read=None, proven=frozenset(), channels=None):
    """Publish a repository, committing with the timestamp, then prove the targets.

    An object in proven was uploaded and read back through both hostnames by
    an earlier publication, and the origin never replaces it, so it is not
    sent again. Every other object is uploaded and read back through both
    hostnames before the timestamp makes it reachable. Sending an object twice
    is safe: the origin keeps the bytes it holds and refuses different ones.
    With nothing proven, every object is sent, which also restores one the
    origin has lost.
    """
    read = read or fetch
    origins = ORIGINS[track]
    for path, data in sorted(files.items()):
        if path == "metadata/timestamp.json" or path in proven:
            continue
        upload(command, track, path, data)
        for origin in origins:
            read(origin, path, data)
    if channels is not None:
        # Resolve even previously proven objects at both origins while serving
        # only the new timestamp from memory. The live pointer is unchanged.
        def preview(base, path):
            return files[path] if path == "metadata/timestamp.json" else read(base, path)
        verify_public(origins, bootstrap, targets, read=preview, channels=channels)
    # Repeatable after a lost receipt: the adapter accepts byte-identical data.
    upload(command, track, "metadata/timestamp.json", files["metadata/timestamp.json"], previous_timestamp)
    checkpoint()
    for origin in origins:
        read(origin, "metadata/timestamp.json", files["metadata/timestamp.json"])
    verify_public(origins, bootstrap, targets, read=read, channels=channels)
