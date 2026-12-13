#!/usr/bin/env bash
# Run in an isolated Linux environment with no credentials and an empty scratch filesystem.
set -euo pipefail
umask 077

if [[ $# != 5 || ! $3 =~ ^[0-9a-f]{40}$ ]]; then
  echo 'usage: verify-release-oci.sh OCI_TAR BUILDX_JSON SOURCE_SHA LICENSE_HASHES OUTPUT_LOCK' >&2
  exit 2
fi
archive=$(realpath "$1")
metadata=$(realpath "$2")
sha=$3
license_hashes=$(realpath "$4")
lock=$5
# Always write to a fresh lock so a failed check cannot leave a stale success.
[[ ! -e $lock && ! -L $lock ]]
work=$(mktemp -d)
# Rootless unpack may leave non-writable directories. The caller discards the container scratch filesystem.
mkdir "$work/oci"
layout=$work/oci

# The caller provides only the trusted Buildx export and mounts it read-only.
sha256sum "$archive" "$metadata" > "$work/input.sha256"
read -r tar_hash _ < "$work/input.sha256"
read -r metadata_hash _ < <(tail -n 1 "$work/input.sha256")
tar -xf "$archive" -C "$layout"
jq -e '.imageLayoutVersion == "1.0.0"' "$layout/oci-layout" >/dev/null
jq -e '.schemaVersion == 2 and (.manifests | length == 1) and
  .manifests[0].platform.os == "linux" and .manifests[0].platform.architecture == "amd64"' "$layout/index.json" >/dev/null

# The digest check also verifies descriptor size and prohibits external blob sources.
check_blob() {
  local descriptor=$1 expected_type=$2 digest size file
  digest=$(jq -er --arg type "$expected_type" 'select(.mediaType == $type and
    (has("urls") or has("data") | not)) | .digest | select(test("^sha256:[0-9a-f]{64}$"))' <<< "$descriptor")
  size=$(jq -er '.size | select(type == "number" and . > 0 and . == floor)' <<< "$descriptor")
  file="$layout/blobs/sha256/${digest#sha256:}"
  [[ ! -L $file && -f $file && $(stat -c %s -- "$file") == "$size" ]]
  printf '%s  %s\n' "${digest#sha256:}" "$file" | sha256sum --status -c -
  printf '%s\n' "$file"
}

manifest_desc=$(jq -c '.manifests[0]' "$layout/index.json")
manifest=$(check_blob "$manifest_desc" application/vnd.oci.image.manifest.v1+json)
manifest_digest=sha256:${manifest##*/}
config=$(check_blob "$(jq -ec '.config' "$manifest")" application/vnd.oci.image.config.v1+json)
config_digest=sha256:${config##*/}
jq -e --arg manifest "$manifest_digest" --arg config "$config_digest" --argjson descriptor "$manifest_desc" '
  ."containerimage.digest" == $manifest and
    ."containerimage.config.digest" == $config and
  (."containerimage.descriptor" | {digest, size, mediaType}) == ($descriptor | {digest, size, mediaType}) and
  (."containerimage.descriptor".platform // $descriptor.platform) == $descriptor.platform' "$metadata" >/dev/null
jq -e --arg sha "$sha" '
  .os == "linux" and .architecture == "amd64" and .rootfs.type == "layers" and
  .config.Entrypoint == ["/new-api"] and
  (.config.Env // [] | all(test("^(SESSION_SECRET|CRYPTO_SECRET|GITHUB_TOKEN|.*PASSWORD|.*API_KEY|.*BOT_TOKEN)="; "i") | not)) and
  (.config.Labels | ."org.opencontainers.image.revision" == $sha and
    ."org.opencontainers.image.version" == ("sha-" + $sha) and
    ."org.opencontainers.image.source" == "https://github.com/ztt928999373-ops/new-api" and
    ."org.opencontainers.image.licenses" == "AGPL-3.0-only")' "$config" >/dev/null
jq -e '(.config.Volumes // {}) == {}' "$config" >/dev/null || {
  echo 'image declares volumes' >&2
  exit 1
}

layers=$(jq -er 'select(.schemaVersion == 2) | .layers | length | select(. > 0)' "$manifest")
test "$layers" = "$(jq -er '.rootfs.diff_ids | length' "$config")"
for ((i=0; i<layers; i++)); do
  blob=$(check_blob "$(jq -ec --argjson i "$i" '.layers[$i]' "$manifest")" application/vnd.oci.image.layer.v1.tar+gzip)
  diff_hash=$(gzip -dc -- "$blob" | sha256sum)
  diff_id=${diff_hash%% *}
  test "sha256:$diff_id" = "$(jq -er --argjson i "$i" '.rootfs.diff_ids[$i]' "$config")"
done

# Set a temporary local reference for umoci. The original OCI TAR is the transfer input.
jq '.manifests[0].annotations["org.opencontainers.image.ref.name"] = "verify"' "$layout/index.json" > "$work/index.json"
mv -- "$work/index.json" "$layout/index.json"
umoci unpack --rootless --image "$layout:verify" "$work/bundle"
licenses=$work/bundle/rootfs/licenses
[[ -d $licenses && ! -L $licenses ]] || { echo 'unsafe /licenses directory' >&2; exit 1; }
mapfile -t hashes < "$license_hashes"
[[ ${#hashes[@]} == 3 ]]
names=(LICENSE NOTICE THIRD-PARTY-LICENSES.md)
for i in "${!names[@]}"; do
  name=${names[i]}
  file="$licenses/$name"
  if [[ ! -f $file || -L $file || $(stat -c %h -- "$file") != 1 ]]; then
    printf 'missing or unsafe license file: %s\n' "$name" >&2
    exit 1
  fi
  [[ ${hashes[i]} =~ ^([0-9a-f]{64})\ \ (.*)$ && ${BASH_REMATCH[2]} == "$name" ]]
  (cd "$licenses" && printf '%s\n' "${hashes[i]}" | sha256sum --check --strict -)
done
sha256sum --check --strict "$work/input.sha256"
set -o noclobber
printf '%s\n' "$tar_hash" "$metadata_hash" "$manifest_digest" "$config_digest" > "$lock"
printf 'source=%s\nmanifest=%s\nconfig=%s\nlayers=%s\n' "$sha" "$manifest_digest" "$config_digest" "$layers"
