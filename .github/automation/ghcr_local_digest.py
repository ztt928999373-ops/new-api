"""Verify a single loaded image's config bytes, independent of Docker image ID semantics."""
import hashlib
import json
import re
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
OCI_MANIFEST = "application/vnd.oci.image.manifest.v1+json"
DOCKER_MANIFEST = "application/vnd.docker.distribution.manifest.v2+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
DOCKER_CONFIG = "application/vnd.docker.container.image.v1+json"
OCI_INDEX = "application/vnd.oci.image.index.v1+json"
JSON_MAX = 1024 * 1024
BLOB = re.compile(r"(?:blobs/sha256/([0-9a-f]{64})|([0-9a-f]{64})\.json)")


def sha256(raw):
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def unique_json(raw):
    def pairs(items):
        result = dict(items)
        if len(result) != len(items):
            raise ValueError("D2_JSON_DUPLICATE_KEY")
        return result

    return json.loads(raw, object_pairs_hook=pairs)


def descriptor_fields(descriptor, types):
    digest, size, media = (descriptor[key] for key in ("digest", "size", "mediaType"))
    platform = descriptor.get("platform", {})
    if (not DIGEST.fullmatch(digest) or type(size) is not int or size < 1 or media not in types
            or ("platform" in descriptor and (
                (platform.get("os"), platform.get("architecture")) != ("linux", "amd64")
                or platform.get("variant") not in (None, "", "v1")))
            or "urls" in descriptor or "data" in descriptor):
        raise ValueError("D2_DESCRIPTOR_INVALID")
    return digest, size, media


def check_buildx(metadata, manifest, config_digest, *, rebuilt_manifest=False):
    exported = metadata["containerimage.digest"]
    if not DIGEST.fullmatch(exported) or exported == config_digest:
        raise ValueError("D2_LOCAL_EXPORT_DIGEST_INVALID")
    supplied = metadata.get("containerimage.config.digest")
    if "containerimage.config.digest" in metadata and supplied != config_digest:
        raise ValueError("D2_LOCAL_EXPORT_CONFIG_MISMATCH")
    if rebuilt_manifest:
        # Classic store can reconstruct a different manifest (e.g. uncompressed layers).
        # Only the config digest can bind that representation to the exporter output.
        if supplied != config_digest:
            raise ValueError("D2_LOCAL_EXPORT_CONFIG_REQUIRED")
    elif manifest is None or exported != manifest[0]:
        raise ValueError("D2_LOCAL_EXPORT_MANIFEST_MISMATCH")
    if "containerimage.descriptor" in metadata:
        descriptor = metadata["containerimage.descriptor"]
        fields = descriptor_fields(descriptor, (OCI_MANIFEST, DOCKER_MANIFEST))
        if fields[0] != exported or (not rebuilt_manifest and fields != manifest):
            raise ValueError("D2_LOCAL_EXPORT_DESCRIPTOR_MISMATCH")
        declared = descriptor.get("annotations", {}).get("config.digest")
        if declared is not None and declared != config_digest:
            raise ValueError("D2_LOCAL_EXPORT_CONFIG_MISMATCH")
    return exported, supplied


def read_image_archive(archive, image, metadata):
    def read(name, checksum=None):
        entries = [member for member in archive.getmembers() if member.name == name]
        if len(entries) != 1 or not entries[0].isfile() or entries[0].sparse or entries[0].size > JSON_MAX:
            raise ValueError("D2_LOCAL_ARCHIVE_ENTRY_INVALID")
        with archive.extractfile(entries[0]) as file:
            raw = file.read()
        if checksum and sha256(raw) != checksum:
            raise ValueError("D2_LOCAL_BLOB_HASH_MISMATCH")
        return raw

    entries = unique_json(read("manifest.json"))
    if not isinstance(entries, list) or len(entries) != 1:
        raise ValueError("D2_LOCAL_ARCHIVE_NOT_SINGLE_IMAGE")
    config_path = entries[0]["Config"]
    match = BLOB.fullmatch(config_path)
    if not match:
        raise ValueError("D2_LOCAL_CONFIG_PATH_INVALID")
    config_digest = "sha256:" + (match[1] or match[2])
    raw_config = read(config_path, config_digest)
    config = unique_json(raw_config)
    if (config.get("os"), config.get("architecture")) != ("linux", "amd64") or any(
        config["config"].get(key) != image["Config"].get(key) for key in ("Labels", "Entrypoint", "Env")
    ):
        raise ValueError("D2_LOCAL_CONFIG_METADATA_MISMATCH")

    saved_manifest = None
    if "index.json" in archive.getnames():
        index = unique_json(read("index.json"))
        if index.get("schemaVersion") != 2 or len(index["manifests"]) != 1:
            raise ValueError("D2_LOCAL_OCI_INDEX_INVALID")
        saved_manifest = descriptor_fields(index["manifests"][0], (OCI_MANIFEST, DOCKER_MANIFEST))
        digest, size, media = saved_manifest
        raw_manifest = read("blobs/sha256/" + digest[7:], digest)
        manifest = unique_json(raw_manifest)
        if (size != len(raw_manifest) or manifest.get("mediaType", media) != media
                or manifest.get("schemaVersion") != 2):
            raise ValueError("D2_LOCAL_MANIFEST_INVALID")
        desc = descriptor_fields(manifest["config"], (OCI_CONFIG if media == OCI_MANIFEST else DOCKER_CONFIG,))
        if desc[:2] != (config_digest, len(raw_config)):
            raise ValueError("D2_LOCAL_MANIFEST_CONFIG_MISMATCH")

    image_id = image["Id"]
    local_manifest = saved_manifest[0] if saved_manifest else None
    if not DIGEST.fullmatch(image_id) or image_id not in (config_digest, local_manifest):
        raise ValueError("D2_LOCAL_IMAGE_ID_INVALID")
    if "Descriptor" in image and image["Descriptor"] is not None:
        if descriptor_fields(image["Descriptor"], (OCI_MANIFEST, DOCKER_MANIFEST)) != saved_manifest:
            raise ValueError("D2_LOCAL_INSPECT_DESCRIPTOR_MISMATCH")

    exported_manifest, metadata_config = None, None
    if metadata is not None:
        exported_manifest, metadata_config = check_buildx(metadata, saved_manifest, config_digest,
                                                         rebuilt_manifest=image_id == config_digest)
    return {"imageInspectId": image_id, "configDigest": config_digest,
            "buildxConfigDigest": metadata_config, "localManifestDigest": local_manifest,
            "buildxManifestDigest": exported_manifest}


def verify_saved_image(docker, reference, image, metadata=None, env=None):
    # Read only named regular JSON files; never extract archive paths or expose config contents.
    with tempfile.TemporaryFile() as output:
        subprocess.run([*docker, "image", "save", reference], stdout=output, stderr=subprocess.DEVNULL,
                       env=env, check=True, timeout=150)
        output.seek(0)
        with tarfile.open(fileobj=output, mode="r:") as archive:
            return read_image_archive(archive, image, metadata)


if __name__ == "__main__":
    try:
        reference, inspect_path, metadata_path = sys.argv[1:]
        image, = json.loads(Path(inspect_path).read_bytes())
        report = verify_saved_image(["docker"], reference, image, json.loads(Path(metadata_path).read_bytes()))
        print(json.dumps(report))
    except Exception as error:
        code = str(error)
        sys.exit(code if re.fullmatch(r"D2_[A-Z0-9_]{1,64}", code) else "D2_LOCAL_DIGEST_UNVERIFIED")
