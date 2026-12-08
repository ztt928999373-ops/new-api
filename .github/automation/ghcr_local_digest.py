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
BLOB = re.compile(r"(?:blobs/sha256/([0-9a-f]{64})|([0-9a-f]{64})\.json)")


def read_image_archive(archive, image, metadata):
    def read(name, checksum=None):
        entries = [member for member in archive.getmembers() if member.name == name]
        if len(entries) != 1 or not entries[0].isfile() or entries[0].size > 1024 * 1024:
            raise ValueError("D2_LOCAL_ARCHIVE_ENTRY_INVALID")
        with archive.extractfile(entries[0]) as file:
            raw = file.read()
        if checksum and "sha256:" + hashlib.sha256(raw).hexdigest() != checksum:
            raise ValueError("D2_LOCAL_BLOB_HASH_MISMATCH")
        return json.loads(raw)

    entries = read("manifest.json")
    if not isinstance(entries, list) or len(entries) != 1:
        raise ValueError("D2_LOCAL_ARCHIVE_NOT_SINGLE_IMAGE")
    config_path = entries[0]["Config"]
    match = BLOB.fullmatch(config_path)
    if not match:
        raise ValueError("D2_LOCAL_CONFIG_PATH_INVALID")
    config_digest = "sha256:" + (match[1] or match[2])
    config = read(config_path, config_digest)
    if (config.get("os"), config.get("architecture")) != ("linux", "amd64") or any(
        config["config"].get(key) != image["Config"].get(key) for key in ("Labels", "Entrypoint", "Env")
    ):
        raise ValueError("D2_LOCAL_CONFIG_METADATA_MISMATCH")

    saved_manifest = None
    if "index.json" in archive.getnames():
        index = read("index.json")
        if index.get("schemaVersion") != 2 or len(index["manifests"]) != 1:
            raise ValueError("D2_LOCAL_OCI_INDEX_INVALID")
        saved_manifest = index["manifests"][0]["digest"]
        if not DIGEST.fullmatch(saved_manifest) or saved_manifest == config_digest:
            raise ValueError("D2_LOCAL_MANIFEST_INVALID")
        manifest = read("blobs/sha256/" + saved_manifest[7:], saved_manifest)
        if manifest.get("schemaVersion") != 2 or manifest["config"]["digest"] != config_digest:
            raise ValueError("D2_LOCAL_MANIFEST_CONFIG_MISMATCH")

    exported_manifest = None
    metadata_config = None
    if metadata is not None:
        exported_manifest = metadata["containerimage.digest"]
        if not DIGEST.fullmatch(exported_manifest) or exported_manifest == config_digest:
            raise ValueError("D2_LOCAL_EXPORT_DIGEST_INVALID")
        if saved_manifest and (image.get("Descriptor") or {}).get("digest") == image["Id"] and exported_manifest != saved_manifest:
            raise ValueError("D2_LOCAL_EXPORT_MANIFEST_MISMATCH")
        if "containerimage.config.digest" in metadata:
            metadata_config = metadata["containerimage.config.digest"]
            if metadata_config != config_digest:
                raise ValueError("D2_LOCAL_EXPORT_CONFIG_MISMATCH")

    image_id = image["Id"]
    if not DIGEST.fullmatch(image_id) or image_id not in (config_digest, saved_manifest):
        raise ValueError("D2_LOCAL_IMAGE_ID_INVALID")
    return {"imageInspectId": image_id, "configDigest": config_digest,
            "buildxConfigDigest": metadata_config, "localManifestDigest": saved_manifest,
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
