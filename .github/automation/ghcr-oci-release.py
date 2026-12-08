"""Validate and transfer one Buildx OCI export without rebuilding or changing its bytes."""
import base64
import gzip
import hashlib
import io
import json
import os
import re
import subprocess
import sys
import tarfile
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

from ghcr_local_digest import (
    DIGEST, JSON_MAX, OCI_CONFIG, OCI_INDEX, OCI_MANIFEST, check_buildx,
    descriptor_fields, sha256, unique_json,
)

LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
LICENSES = ("LICENSE", "NOTICE", "THIRD-PARTY-LICENSES.md")
ARCHIVE_MAX = 256 * 1024 * 1024
ROOTFS_MAX = 512 * 1024 * 1024
REGISTRY = "https://ghcr.io"
REPOSITORY = "ztt928999373-ops/suanjie-api"
BLOB_PATH = re.compile(r"blobs/sha256/[0-9a-f]{64}")


def read_bounded(path, limit):
    with path.open("rb") as file:
        data = file.read(limit + 1)
    if len(data) > limit:
        raise ValueError("D2_OCI_SIZE_LIMIT")
    return data


def verify_oci(raw, metadata, licenses):
    """Return only verified bytes; never unpack untrusted archive paths to disk."""
    with tarfile.open(fileobj=io.BytesIO(raw), mode="r:", ignore_zeros=False) as archive:
        files = {}
        names = set()
        for member in archive:
            name = member.name
            if (name in names or member.sparse or member.size < 0
                    or member.offset_data + member.size > len(raw)
                    or not (member.isdir() and member.size == 0 and name in ("blobs", "blobs/sha256")
                            or member.isreg() and (name in ("index.json", "oci-layout") or BLOB_PATH.fullmatch(name)))):
                raise ValueError("D2_OCI_ARCHIVE_ENTRY_INVALID")
            names.add(name)
            if member.isreg():
                files[name] = member
        # Reject hidden extra archives/data after TAR end and missing end blocks.
        if len(raw) - archive.offset < 1024 or any(memoryview(raw)[archive.offset:]):
            raise ValueError("D2_OCI_ARCHIVE_END_INVALID")

        def read(name, cap):
            member = files.pop(name)
            if member.size > cap:
                raise ValueError("D2_OCI_SIZE_LIMIT")
            with archive.extractfile(member) as file:
                return file.read()

        def blob(descriptor, media, cap):
            digest, size, _ = descriptor_fields(descriptor, (media,))
            data = read("blobs/sha256/" + digest[7:], cap)
            if len(data) != size or sha256(data) != digest:
                raise ValueError("D2_OCI_BLOB_MISMATCH")
            return data

        if unique_json(read("oci-layout", JSON_MAX)) != {"imageLayoutVersion": "1.0.0"}:
            raise ValueError("D2_OCI_LAYOUT_INVALID")
        index = unique_json(read("index.json", JSON_MAX))
        if index.get("schemaVersion") != 2 or index.get("mediaType", OCI_INDEX) != OCI_INDEX:
            raise ValueError("D2_OCI_INDEX_INVALID")
        descriptor, = index["manifests"]
        if "platform" not in descriptor or "containerimage.descriptor" not in metadata:
            raise ValueError("D2_OCI_DESCRIPTOR_REQUIRED")
        raw_manifest = blob(descriptor, OCI_MANIFEST, JSON_MAX)
        manifest = unique_json(raw_manifest)
        if (manifest.get("schemaVersion") != 2 or manifest.get("mediaType", OCI_MANIFEST) != OCI_MANIFEST
                or any(key in manifest for key in ("artifactType", "subject"))):
            raise ValueError("D2_OCI_MANIFEST_INVALID")
        raw_config = blob(manifest["config"], OCI_CONFIG, JSON_MAX)
        config = unique_json(raw_config)
        if ((config.get("os"), config.get("architecture")) != ("linux", "amd64")
                or config.get("variant") not in (None, "", "v1") or config["rootfs"].get("type") != "layers"):
            raise ValueError("D2_OCI_CONFIG_INVALID")
        config_digest = manifest["config"]["digest"]
        check_buildx(metadata, descriptor_fields(descriptor, (OCI_MANIFEST,)), config_digest)
        if len(manifest["layers"]) == 0:
            raise ValueError("D2_OCI_LAYER_REQUIRED")
        layers = {}
        seen = {}
        remaining = ROOTFS_MAX
        for layer_desc, diff_id in zip(manifest["layers"], config["rootfs"]["diff_ids"], strict=True):
            layer_digest = layer_desc["digest"]
            layer = blob(layer_desc, LAYER, ARCHIVE_MAX)
            with gzip.GzipFile(fileobj=io.BytesIO(layer)) as compressed:
                rootfs = compressed.read(remaining + 1)
            remaining -= len(rootfs)
            if remaining < 0 or sha256(rootfs) != diff_id:
                raise ValueError("D2_OCI_DIFF_ID_MISMATCH")
            with tarfile.open(fileobj=io.BytesIO(rootfs), mode="r:") as content:
                license_entries = set()
                for entry in content:
                    name = entry.name.removeprefix("./").rstrip("/")
                    if name in (".", "", "licenses") and any(
                        key.startswith(("SCHILY.xattr.trusted.overlay.", "SCHILY.xattr.user.overlay.")) for key in entry.pax_headers
                    ):
                        raise ValueError("D2_OCI_LICENSE_OVERLAY_ENTRY")
                    if name in (".wh.licenses", ".wh..wh..opq") or name.startswith("licenses/.wh."):
                        raise ValueError("D2_OCI_LICENSE_WHITEOUT")
                    if name == "licenses":
                        if not entry.isdir() or name in license_entries:
                            raise ValueError("D2_OCI_LICENSE_ENTRY_INVALID")
                        license_entries.add(name)
                    elif name in licenses:
                        if (not entry.isreg() or entry.sparse or entry.size < 0 or entry.size > JSON_MAX
                                or entry.offset_data + entry.size > len(rootfs) or name in license_entries):
                            raise ValueError("D2_OCI_LICENSE_ENTRY_INVALID")
                        license_entries.add(name)
                        with content.extractfile(entry) as file:
                            seen[name] = sha256(file.read())
                    elif (name.startswith("/") or ".." in name.split("/") or "\\" in name
                          or any(part in ("", ".") for part in name.split("/") if name not in ("", "."))):
                        raise ValueError("D2_OCI_LAYER_PATH_INVALID")
                if len(rootfs) - content.offset < 1024 or any(memoryview(rootfs)[content.offset:]):
                    raise ValueError("D2_OCI_LAYER_END_INVALID")
            layers[layer_digest] = layer
        if files or seen != licenses:
            raise ValueError("D2_OCI_FILES_OR_LICENSE_MISMATCH")
    summary = {"archiveDigest": sha256(raw), "manifestDigest": descriptor["digest"],
               "configDigest": config_digest, "layers": manifest["layers"], "licenses": seen}
    return summary, config, raw_manifest, {config_digest: raw_config, **layers}


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def transfer(summary, manifest, blobs, sha, authenticate, send, mark_attempt):
    """Distribution API, one attempt. Submit immutable verified bytes under digest only."""
    digest = summary["manifestDigest"]
    config_digest = summary["configDigest"]
    if (not re.fullmatch(r"[0-9a-f]{40}", sha) or sha256(manifest) != digest
            or set(blobs) != {config_digest, *(layer["digest"] for layer in summary["layers"])}
            or any(type(data) is not bytes or sha256(data) != key for key, data in blobs.items())
            or type(manifest) is not bytes):
        raise ValueError("D2_TRANSFER_IDENTITY_MISMATCH")
    bearer = authenticate()
    base = "/v2/" + REPOSITORY
    status, _ = send("HEAD", f"{base}/manifests/sha-{sha}", bearer, OCI_MANIFEST)
    if status != 404:
        raise ValueError("D2_REGISTRY_TAG_NOT_ABSENT")
    mark_attempt()
    for key, data in blobs.items():
        status, headers = send("HEAD", f"{base}/blobs/{key}", bearer)
        if status == 200:
            if headers.get("Docker-Content-Digest") != key or headers.get("Content-Length") != str(len(data)):
                raise ValueError("D2_REGISTRY_BLOB_IDENTITY_MISMATCH")
            continue
        if status != 404:
            raise ValueError("D2_REGISTRY_BLOB_CHECK_FAILED")
        status, headers = send("POST", f"{base}/blobs/uploads/", bearer, data=b"")
        if status != 202:
            raise ValueError("D2_REGISTRY_UPLOAD_START_FAILED")
        location = urllib.parse.urlsplit(urllib.parse.urljoin(REGISTRY + "/", headers["Location"]))
        if (f"{location.scheme}://{location.netloc}" != REGISTRY or location.fragment
                or not re.fullmatch(re.escape(base) + r"/blobs/uploads/[a-zA-Z0-9_.-]+", location.path)
                or location.path.rsplit("/", 1)[-1] in (".", "..")
                or any(key == "digest" for key, _ in urllib.parse.parse_qsl(location.query))):
            raise ValueError("D2_REGISTRY_UPLOAD_LOCATION_INVALID")
        target = location.path + "?" + (location.query + "&" if location.query else "") + "digest=" + key
        status, headers = send("PUT", target, bearer, "application/octet-stream", data)
        if status != 201 or headers.get("Docker-Content-Digest") != key:
            raise ValueError("D2_REGISTRY_BLOB_UPLOAD_UNVERIFIED")
    status, headers = send("PUT", f"{base}/manifests/{digest}", bearer, OCI_MANIFEST, manifest)
    if status != 201 or headers.get("Docker-Content-Digest") != digest:
        raise ValueError("D2_REGISTRY_MANIFEST_UPLOAD_UNVERIFIED")


def main(command, directory, sha):
    if not re.fullmatch(r"[0-9a-f]{40}", sha) or not directory.is_absolute():
        raise ValueError("D2_OCI_ARGUMENT_INVALID")
    if command not in ("verify", "publish"):
        raise ValueError("D2_OCI_ARGUMENT_INVALID")
    locked = None
    if command == "publish":
        if (directory / "push-attempted").exists():
            raise ValueError("D2_OCI_RETRY_REFUSED")
        locked = {field: os.environ[name] for field, name in (
            ("archiveDigest", "D2_ARCHIVE_DIGEST"), ("manifestDigest", "D2_MANIFEST_DIGEST"),
            ("configDigest", "D2_CONFIG_DIGEST"))}
        if not all(DIGEST.fullmatch(value) for value in locked.values()):
            raise ValueError("D2_OCI_LOCK_INVALID")
    raw = read_bounded(directory / "release.tar", ARCHIVE_MAX)
    if locked is not None and sha256(raw) != locked["archiveDigest"]:
        raise ValueError("D2_OCI_LOCK_MISMATCH")
    validator_env = {key: value for key, value in os.environ.items() if key not in ("GHCR_TOKEN", "GHCR_ACTOR")}
    licenses = {}
    for name in LICENSES:
        content = subprocess.check_output(["git", "show", f"{sha}:{name}"], env=validator_env, timeout=10)
        licenses["licenses/" + name] = sha256(content)
    summary, config, manifest, blobs = verify_oci(raw, unique_json(read_bounded(directory / "buildx.json", JSON_MAX)), licenses)
    # Reuse the existing source/entrypoint/architecture/secret policy on the exact Config bytes.
    image = {"Os": config["os"], "Architecture": config["architecture"], "Config": config["config"]}
    subprocess.run(["node", "-e", "const fs=require('node:fs'); require('./.github/automation/ghcr-release.cjs').validateMetadata(JSON.parse(fs.readFileSync(0)),process.argv[1])", sha],
                   input=json.dumps(image).encode(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                   env=validator_env,
                   check=True, timeout=30)
    if command == "verify":
        print(json.dumps(summary), flush=True)
        if output := os.getenv("GITHUB_OUTPUT"):
            with open(output, "a", encoding="utf-8") as file:
                for field in ("archiveDigest", "manifestDigest", "configDigest"):
                    print(f"{field}={summary[field]}", file=file)
        return
    if any(summary[key] != value for key, value in locked.items()):
        raise ValueError("D2_OCI_LOCK_MISMATCH")
    # From here forward the filesystem archive is never read again. All request
    # bodies are the same immutable bytes whose digests and licenses just passed.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())

    def authenticate():
        basic = base64.b64encode(f'{os.environ["GHCR_ACTOR"]}:{os.environ["GHCR_TOKEN"]}'.encode()).decode()
        url = REGISTRY + "/token?" + urllib.parse.urlencode({"service": "ghcr.io", "scope": f"repository:{REPOSITORY}:pull,push"})
        with opener.open(urllib.request.Request(url, headers={"Authorization": "Basic " + basic}), timeout=30) as response:
            data = response.read(JSON_MAX + 1)
        if len(data) > JSON_MAX:
            raise ValueError("D2_REGISTRY_AUTH_FAILED")
        message = unique_json(data)
        token = message.get("token") or message.get("access_token")
        if not token or not re.fullmatch(r"[!-~]{1,16384}", token):
            raise ValueError("D2_REGISTRY_AUTH_FAILED")
        return token

    def send(method, path, bearer, media=None, data=None):
        headers = {"Authorization": "Bearer " + bearer}
        if media:
            headers["Content-Type" if method == "PUT" else "Accept"] = media
        if method == "HEAD" and "/manifests/" in path:
            headers["Accept"] = OCI_MANIFEST + ", " + OCI_INDEX + ", application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"
        try:
            with opener.open(urllib.request.Request(REGISTRY + path, method=method, headers=headers, data=data), timeout=120) as response:
                return response.status, response.headers
        except urllib.error.HTTPError as error:
            with error:
                return error.code, error.headers

    def mark_attempt():
        with (directory / "push-attempted").open("x", encoding="ascii") as file:
            file.write(summary["manifestDigest"] + "\n")

    transfer(summary, manifest, blobs, sha, authenticate, send, mark_attempt)
    print(f'Published transport digest: {summary["manifestDigest"]}')


if __name__ == "__main__":
    try:
        command, directory, sha = sys.argv[1:]
        main(command, Path(directory), sha)
    except Exception as error:
        code = str(error)
        sys.exit(code if re.fullmatch(r"D2_[A-Z0-9_]{1,64}", code) else "D2_OCI_RELEASE_UNVERIFIED")
