#!/usr/bin/env bash
# Only the protected release job supplies a token. Local acceptance is anonymous.
set -euo pipefail
umask 077

if [[ $# -lt 3 || ( $2 != local && $2 != ghcr ) ]] ||
   [[ ! ( $# == 3 && $1 == readback ) && ! ( $# == 5 && ( $1 == check || $1 == copy ) ) ]]; then
  echo 'usage: transfer-release-oci.sh check|copy|readback local|ghcr APPROVED_LOCK [OCI_TAR BUILDX_JSON]' >&2
  exit 2
fi
mode=$1
target=$2
mapfile -t identity < "$3"
if [[ ${#identity[@]} != 4 || ! ${identity[0]} =~ ^[0-9a-f]{64}$ || ! ${identity[1]} =~ ^[0-9a-f]{64}$ ||
      ! ${identity[2]} =~ ^sha256:[0-9a-f]{64}$ || ! ${identity[3]} =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo 'invalid approval lock' >&2
  exit 1
fi
manifest=${identity[2]}
config=${identity[3]}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

if [[ $target == ghcr ]]; then
  remote="docker://ghcr.io/ztt928999373-ops/suanjie-api@$manifest"
  src_auth=(--src-authfile "$work/auth.json" --src-tls-verify=true)
  dest_auth=(--dest-authfile "$work/auth.json" --dest-tls-verify=true)
else
  remote="docker://registry:5000/suanjie-test/api@$manifest"
  src_auth=(--src-no-creds --src-tls-verify=false)
  dest_auth=(--dest-no-creds --dest-tls-verify=false)
fi

if [[ $mode != readback ]]; then
  # Hash the private staged bytes before parsing them or contacting a Registry.
  cp -- "$4" "$work/image.tar"
  cp -- "$5" "$work/buildx.json"
  chmod 400 "$work/image.tar" "$work/buildx.json"
  (cd "$work" && printf '%s  image.tar\n%s  buildx.json\n' "${identity[0]}" "${identity[1]}" | sha256sum -c --strict -)
  jq -e --arg manifest "$manifest" --arg config "$config" '
    ."containerimage.digest" == $manifest and ."containerimage.config.digest" == $config' "$work/buildx.json" >/dev/null
  src="oci-archive:$work/image.tar"
  skopeo inspect --raw "$src" > "$work/manifest.json"
  printf '%s  %s\n' "${manifest#sha256:}" "$work/manifest.json" | sha256sum -c --strict -
  jq -e --arg config "$config" '.config.digest == $config' "$work/manifest.json" >/dev/null
fi

if [[ $mode == check ]]; then
  exit 0
fi

if [[ $target == ghcr ]]; then
  skopeo login --authfile "$work/auth.json" --tls-verify=true --username "$GITHUB_ACTOR" --password-stdin ghcr.io
fi

if [[ $mode == copy ]]; then
  printf 'WRITE_POSSIBLE %s\n' "$manifest"
  skopeo copy --preserve-digests --retry-times 0 "${dest_auth[@]}" "$src" "$remote"
  printf 'AWAITING_REGISTRY_VERIFICATION %s\n' "$manifest"
  exit
fi

# Read back by digest in an independent invocation. No Registry write permissions are needed.
skopeo copy --preserve-digests --retry-times 0 "${src_auth[@]}" "$remote" "oci:$work/remote:readback"
blobs=$work/remote/blobs/sha256
downloaded="$blobs/${manifest#sha256:}"
printf '%s  %s\n' "${manifest#sha256:}" "$downloaded" | sha256sum -c --strict -
jq -e --arg config "$config" '.config.digest == $config' "$downloaded" >/dev/null
jq -er '[.config, .layers[]][] | .digest | capture("^sha256:(?<hex>[0-9a-f]{64})$").hex' "$downloaded" > "$work/digests"
while IFS= read -r digest; do
  printf '%s  %s\n' "$digest" "$blobs/$digest" | sha256sum -c --strict -
done < "$work/digests"
printf 'REGISTRY_VERIFIED %s\n' "$manifest"
