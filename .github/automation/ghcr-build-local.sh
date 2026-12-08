#!/usr/bin/env bash
set -euo pipefail
test "$(git rev-parse HEAD)" = "$RELEASE_SHA"
: "${D2_LOCAL_EVIDENCE:?}"
umask 077
mkdir -m 700 "$D2_LOCAL_EVIDENCE"
git archive "$RELEASE_SHA" | docker buildx build --platform linux/amd64 --provenance=false --sbom=false \
  --output "type=oci,oci-mediatypes=true,compression=gzip,dest=$D2_LOCAL_EVIDENCE/release.tar" \
  --metadata-file "$D2_LOCAL_EVIDENCE/buildx.json" \
  --build-arg "SOURCE_REVISION=$RELEASE_SHA" \
  --label "org.opencontainers.image.revision=$RELEASE_SHA" \
  --label "org.opencontainers.image.version=sha-$RELEASE_SHA" \
  --label 'org.opencontainers.image.source=https://github.com/ztt928999373-ops/new-api' \
  --label 'org.opencontainers.image.licenses=AGPL-3.0-only' -
chmod 400 "$D2_LOCAL_EVIDENCE/"{release.tar,buildx.json}
python3 .github/automation/ghcr-oci-release.py verify "$D2_LOCAL_EVIDENCE" "$RELEASE_SHA"
