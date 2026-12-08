#!/usr/bin/env bash
set -euo pipefail
test "$(git rev-parse HEAD)" = "$RELEASE_SHA"
: "${D2_LOCAL_EVIDENCE:?}"
mkdir -m 700 "$D2_LOCAL_EVIDENCE"
# Refuse to verify a stale local tag if an exporter did not load the candidate.
if docker image inspect "$RELEASE_IMAGE" >/dev/null 2>&1; then
  echo D2_LOCAL_IMAGE_ALREADY_EXISTS >&2
  exit 1
fi
docker buildx build --platform linux/amd64 --provenance=false --load --metadata-file "$D2_LOCAL_EVIDENCE/buildx.json" \
  --build-arg "SOURCE_REVISION=$RELEASE_SHA" \
  --label "org.opencontainers.image.revision=$RELEASE_SHA" \
  --label "org.opencontainers.image.version=sha-$RELEASE_SHA" \
  --label 'org.opencontainers.image.source=https://github.com/ztt928999373-ops/new-api' \
  --label 'org.opencontainers.image.licenses=AGPL-3.0-only' -t "$RELEASE_IMAGE" .
docker image inspect "$RELEASE_IMAGE" > "$D2_LOCAL_EVIDENCE/inspect.json"
node -e "const fs=require('node:fs'); require('./.github/automation/ghcr-release.cjs').validateMetadata(JSON.parse(fs.readFileSync(process.env.D2_LOCAL_EVIDENCE+'/inspect.json','utf8'))[0],process.env.RELEASE_SHA)"
docker run --rm --pull=never --network none --entrypoint sha256sum "$RELEASE_IMAGE" /licenses/LICENSE /licenses/NOTICE /licenses/THIRD-PARTY-LICENSES.md | awk '{print $1}' > "$D2_LOCAL_EVIDENCE/licenses"
sha256sum LICENSE NOTICE THIRD-PARTY-LICENSES.md | awk '{print $1}' | diff - "$D2_LOCAL_EVIDENCE/licenses"
python3 .github/automation/ghcr_local_digest.py "$RELEASE_IMAGE" "$D2_LOCAL_EVIDENCE/inspect.json" "$D2_LOCAL_EVIDENCE/buildx.json" > "$D2_LOCAL_EVIDENCE/digest.json"
cat "$D2_LOCAL_EVIDENCE/digest.json"
