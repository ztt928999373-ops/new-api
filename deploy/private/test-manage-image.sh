#!/usr/bin/env bash
set -Eeuo pipefail
set +x

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
repo=$(git -C "$here" rev-parse --show-toplevel)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

readonly source_sha=bc610398bc61fb5822399bd357ff8fb8488b9be6
readonly image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:78d938a85610ee99849ddb21696688924437801c29b56741eae90baf5e105c4c'
readonly config='sha256:d3f249518a8820895b11d182823fdba450efcfaed754ca20e4969caf9784b3c5'
readonly source='https://github.com/ztt928999373-ops/new-api'
readonly mock="$tmp/docker"
readonly log="$tmp/docker.log"

cat > "$mock" <<'MOCK'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ $1 == --host ]] || exit 90
shift 2
printf '%s\n' "$*" >> "$MOCK_DOCKER_LOG"
case "$1 $2" in
  'version --format') printf '%s\n' '29.10.1' ;;
  'compose version') printf '%s\n' '5.8.1' ;;
  'image inspect')
    format=$4
    case "$format" in
      '{{.Id}}') printf '%s\n' "${MOCK_CONFIG_DIGEST:-$MOCK_EXPECTED_CONFIG}" ;;
      '{{json .RepoDigests}}') printf '["%s"]\n' "${MOCK_REPO_DIGEST:-$MOCK_EXPECTED_IMAGE}" ;;
      *)
        printf 'linux/amd64 %s %s AGPL-3.0-only ["/new-api"]\n' \
          "${MOCK_REVISION:-$MOCK_EXPECTED_REVISION}" "$MOCK_EXPECTED_SOURCE"
        ;;
    esac
    ;;
  run\ *)
    file=${!#}
    file=${file##*/}
    hash=$(git -C "$MOCK_REPO_ROOT" cat-file blob "$MOCK_EXPECTED_REVISION:$file" | sha256sum)
    if [[ ${MOCK_BAD_LICENSE:-} == "$file" ]]; then hash="${hash/????????????????????????????????????????????????????????????????/$(printf '%064d' 0)}"; fi
    printf '%s  %s\n' "${hash%% *}" "/licenses/$file"
    ;;
  pull\ *) : ;;
  *) printf 'Unexpected mocked Docker command.\n' >&2; exit 91 ;;
esac
MOCK
chmod +x "$mock"

export PATH="$tmp:$PATH"
export MOCK_DOCKER_LOG="$log"
export MOCK_REPO_ROOT="$repo"
export MOCK_EXPECTED_REVISION="$source_sha"
export MOCK_EXPECTED_CONFIG="$config"
export MOCK_EXPECTED_IMAGE="$image"
export MOCK_EXPECTED_SOURCE="$source"

if bash "$here/manage.sh" build >"$tmp/build.out" 2>&1; then
  echo 'COLD_BUILD_REJECTION=FAIL' >&2
  exit 1
fi
[[ ! -e $log ]] || { echo 'Cold-build rejection contacted Docker.' >&2; exit 1; }
echo 'COLD_BUILD_REJECTION=PASS (no Docker command executed)'

if ! bash "$here/manage.sh" import >"$tmp/import.out" 2>&1; then
  cat "$tmp/import.out" >&2
  echo 'PINNED_IMPORT_AND_IDENTITY=FAIL (manage.sh import rejected the positive fixture)' >&2
  exit 1
fi
cat "$tmp/import.out"
grep -Fxq "IMAGE_SOURCE_SHA=$source_sha" "$tmp/import.out"
grep -Fxq "IMAGE_MANIFEST_DIGEST=${image##*@}" "$tmp/import.out"
grep -Fxq "IMAGE_CONFIG_DIGEST=$config" "$tmp/import.out"
grep -Fxq "DEPLOY_TOOL_SHA=$(git -C "$repo" rev-parse HEAD)" "$tmp/import.out"
grep -Fqx "pull --platform linux/amd64 $image" "$log"
echo 'PINNED_IMPORT_AND_IDENTITY=PASS'

expect_import_rejected() {
  local name=$1
  shift
  if env "$@" bash "$here/manage.sh" import >"$tmp/$name.out" 2>&1; then
    printf '%s=FAIL (unexpected success)\n' "$name" >&2
    exit 1
  fi
  printf '%s=PASS (rejected)\n' "$name"
}

expect_import_rejected WRONG_CONFIG_DIGEST MOCK_CONFIG_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_REPO_DIGEST MOCK_REPO_DIGEST='ghcr.io/ztt928999373-ops/suanjie-api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
expect_import_rejected WRONG_SOURCE_REVISION MOCK_REVISION=6132c5d8cb5d95e28a6444af4def7da780c2776f
expect_import_rejected WRONG_LICENSE_HASH MOCK_BAD_LICENSE=NOTICE

grep -Fqx "    image: $image" "$here/compose.yml"
grep -Fqx 'readonly expected_revision=bc610398bc61fb5822399bd357ff8fb8488b9be6' "$here/persistence-acceptance.sh"
echo 'COMPOSE_AND_LIFECYCLE_TARGETS=PASS'
