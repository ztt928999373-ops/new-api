#!/usr/bin/env bash
set -Eeuo pipefail
set +x

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
repo=$(git -C "$here" rev-parse --show-toplevel)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

readonly source_sha=bc610398bc61fb5822399bd357ff8fb8488b9be6
readonly image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:78d938a85610ee99849ddb21696688924437801c29b56741eae90baf5e105c4c'
readonly manifest=sha256:78d938a85610ee99849ddb21696688924437801c29b56741eae90baf5e105c4c
readonly config=sha256:d3f249518a8820895b11d182823fdba450efcfaed754ca20e4969caf9784b3c5
readonly source='https://github.com/ztt928999373-ops/new-api'
readonly mock="$tmp/docker"
readonly log="$tmp/docker.log"
readonly manifest_file="$here/testdata/accepted-app-manifest.json"

manifest_raw=$(<"$manifest_file")
[[ $(printf '%s' "$manifest_raw" | sha256sum | cut -d ' ' -f 1) == "${manifest#sha256:}" ]] || {
  echo 'Accepted OCI manifest fixture does not hash to the pinned manifest digest.' >&2
  exit 1
}

cat > "$mock" <<'MOCK'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ $1 == --host ]] || exit 90
shift 2
printf '%s\n' "$*" >> "$MOCK_DOCKER_LOG"
case "$1 $2" in
  'version --format') printf '%s\n' '29.10.1' ;;
  'compose version') printf '%s\n' '5.8.1' ;;
  'buildx imagetools')
    [[ ${MOCK_MANIFEST_FAIL:-0} != 1 ]] || exit 92
    if [[ ${MOCK_MANIFEST_MODE:-valid} == tampered ]]; then
      jq -c --arg config "$MOCK_MANIFEST_CONFIG" '.config.digest = $config' "$MOCK_MANIFEST_FILE"
    else
      printf '%s' "$(<"$MOCK_MANIFEST_FILE")"
    fi
    ;;
  'image inspect')
    [[ ${MOCK_INSPECT_FAIL:-0} != 1 ]] || exit 93
    jq -n \
      --arg id "${MOCK_RUNTIME_ID:-$MOCK_EXPECTED_CONFIG}" \
      --arg descriptor "${MOCK_DESCRIPTOR_DIGEST:-none}" \
      --arg media "${MOCK_DESCRIPTOR_MEDIA:-application/vnd.oci.image.manifest.v1+json}" \
      --arg repo "${MOCK_REPO_DIGEST:-$MOCK_EXPECTED_IMAGE}" \
      --arg os "${MOCK_OS:-linux}" --arg arch "${MOCK_ARCH:-amd64}" \
      --arg revision "${MOCK_REVISION:-$MOCK_EXPECTED_REVISION}" \
      --arg source "$MOCK_EXPECTED_SOURCE" --arg licenses "${MOCK_LICENSES:-AGPL-3.0-only}" \
      --arg entrypoint "${MOCK_ENTRYPOINT:-/new-api}" \
      '[{Id:$id,Descriptor:(if $descriptor == "none" then null else {digest:$descriptor,mediaType:$media} end),RepoDigests:[$repo],Os:$os,Architecture:$arch,Config:{Labels:{"org.opencontainers.image.revision":$revision,"org.opencontainers.image.source":$source,"org.opencontainers.image.licenses":$licenses},Entrypoint:[$entrypoint]}}]'
    ;;
  'inspect --format')
    case "$3" in
      '{{.Image}}') printf '%s\n' "${MOCK_CONTAINER_IMAGE:-${MOCK_RUNTIME_ID:-$MOCK_EXPECTED_CONFIG}}" ;;
      '{{.State.Health.Status}}') printf 'healthy\n' ;;
      *) exit 97 ;;
    esac
    ;;
  ps\ *) : ;;
  'volume ls'|'network ls') : ;;
  'compose '* )
    args=" $* "
    if [[ $args == *' config --format json '* ]]; then
      [[ ${MOCK_COMPOSE_CONFIG_FAIL:-0} != 1 ]] || { echo 'mock compose config stop' >&2; exit 95; }
      if [[ $args == *compose.smoke.yml* ]]; then
        jq -n '{services:{app:{environment:{REDIS_CONN_STRING:"",BATCH_UPDATE_ENABLED:"false",SESSION_COOKIE_SECURE:"false"},networks:{database:{}},ports:[]},db:{networks:{database:{}},ports:[]},mock:{networks:{database:{}}}},networks:{database:{internal:true,driver_opts:{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}}}'
      else
        jq -n '{services:{app:{environment:{REDIS_CONN_STRING:"",BATCH_UPDATE_ENABLED:"false",SESSION_COOKIE_SECURE:"false"},networks:{database:{},edge:{}},ports:[{host_ip:"127.0.0.1",target:3000}]},db:{networks:{database:{}},ports:[]}},networks:{database:{internal:true,driver_opts:{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}}}'
      fi
    elif [[ ${MOCK_COMPOSE_UP_FAIL:-0} == 1 && $args == *' --wait-timeout 120 db '* ]]; then
      echo 'mock compose up stop after identity gate' >&2
      exit 95
    elif [[ $args == *' pull db mock '* || $args == *' down --volumes '* ]]; then
      :
    elif [[ $args == *' ps --status running -q app '* ]]; then
      :
    elif [[ $args == *' ps --all -q app '* || $args == *' ps -q app '* ]]; then
      printf 'container-identity-test\n'
    elif [[ $args == *server_version_num* ]]; then
      printf '170012\n'
    elif [[ $args == *' pg_dump '* && ${MOCK_BACKUP_FAIL:-0} == 1 ]]; then
      echo 'mock backup stop after image identity gate' >&2
      exit 96
    elif [[ $args == *' restart app '* || $args == *' down --volumes '* ]]; then
      :
    else
      printf 'Unexpected mocked Compose command: %s\n' "$*" >&2
      exit 98
    fi
    ;;
  run\ *)
    file=${!#}; file=${file##*/}
    hash=$(git -C "$MOCK_REPO_ROOT" cat-file blob "$MOCK_EXPECTED_REVISION:$file" | sha256sum)
    if [[ ${MOCK_BAD_LICENSE:-} == "$file" ]]; then hash="${hash/????????????????????????????????????????????????????????????????/$(printf '%064d' 0)}"; fi
    printf '%s  %s\n' "${hash%% *}" "/licenses/$file"
    ;;
  pull\ *) : ;;
  *) printf 'Unexpected mocked Docker command: %s\n' "$*" >&2; exit 91 ;;
esac
MOCK
chmod +x "$mock"

export PATH="$tmp:$PATH" MOCK_DOCKER_LOG="$log" MOCK_REPO_ROOT="$repo"
export MOCK_EXPECTED_REVISION="$source_sha" MOCK_EXPECTED_CONFIG="$config"
export MOCK_EXPECTED_IMAGE="$image" MOCK_EXPECTED_SOURCE="$source"
export MOCK_MANIFEST_FILE="$manifest_file" MOCK_MANIFEST_CONFIG="$config" MOCK_DESCRIPTOR_DIGEST=none

if bash "$here/manage.sh" build >"$tmp/build.out" 2>&1; then echo 'COLD_BUILD_REJECTION=FAIL' >&2; exit 1; fi
[[ ! -e $log ]] || { echo 'Cold-build rejection contacted Docker.' >&2; exit 1; }
echo 'COLD_BUILD_REJECTION=PASS'

run_import() {
  local name=$1 expected_runtime=$2; shift 2
  if ! env "$@" bash "$here/manage.sh" import >"$tmp/$name.out" 2>&1; then cat "$tmp/$name.out" >&2; exit 1; fi
  grep -Fxq "IMAGE_SOURCE_SHA=$source_sha" "$tmp/$name.out"
  grep -Fxq "IMAGE_MANIFEST_DIGEST=$manifest" "$tmp/$name.out"
  grep -Fxq "IMAGE_CONFIG_DIGEST=$config" "$tmp/$name.out"
  grep -Fxq "IMAGE_RUNTIME_ID=$expected_runtime" "$tmp/$name.out"
  grep -Fxq "DEPLOY_TOOL_SHA=$(git -C "$repo" rev-parse HEAD)" "$tmp/$name.out"
  printf '%s=PASS\n' "$name"
}
run_import LEGACY_CONFIG_IDENTITY "$config" MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none
run_import CONTAINERD_MANIFEST_IDENTITY "$manifest" MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST="$manifest"

smoke_state="$tmp/smoke-state"
if env MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST="$manifest" MOCK_COMPOSE_UP_FAIL=1 \
  bash "$here/manage.sh" smoke "$smoke_state" \
  'docker.io/library/postgres:17.12-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7' >"$tmp/smoke.out" 2>&1; then
  echo 'SMOKE_IMAGE_IDENTITY=FAIL (controlled Compose stop was not reached)' >&2
  exit 1
fi
if ! grep -Fq 'mock compose up stop after identity gate' "$tmp/smoke.out" || ! grep -Fxq 'SMOKE_RESOURCE_CLEANUP=PASS' "$tmp/smoke.out"; then
  cat "$tmp/smoke.out" >&2
  echo 'SMOKE_IMAGE_IDENTITY=FAIL (identity gate or scoped cleanup diagnostics missing)' >&2
  exit 1
fi
[[ ! -e $smoke_state ]]
echo 'SMOKE_IMAGE_IDENTITY=PASS (containerd identity verified before isolated stop)'

write_state() {
  local path=$1 project=$2
  mkdir -m 700 -- "$path"
  printf 'PRIVATE_PROJECT=%s\nPRIVATE_POSTGRES_IMAGE=%s\nPRIVATE_PORT=3000\n' \
    "$project" 'docker.io/library/postgres:17.12-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7' > "$path/.env"
  printf 'PRIVATE_DB_ADMIN_PASSWORD=%064d\nPRIVATE_DB_PASSWORD=%064d\nPRIVATE_SESSION_SECRET=%064d\nPRIVATE_CRYPTO_SECRET=%064d\n' 1 2 3 4 >> "$path/.env"
  chmod 600 "$path/.env"
}

legacy_state="$tmp/legacy-state"
write_state "$legacy_state" suanjie-private-1111111111111111
if ! env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" \
  bash "$here/manage.sh" restart "$legacy_state" >"$tmp/restart-legacy.out" 2>&1; then
  cat "$tmp/restart-legacy.out" >&2
  echo 'RESTART_LEGACY_IDENTITY=FAIL' >&2
  exit 1
fi
echo 'RESTART_LEGACY_IDENTITY=PASS'
rm -rf -- "$legacy_state"

containerd_state="$tmp/containerd-state"
write_state "$containerd_state" suanjie-private-2222222222222222
if ! env MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST="$manifest" MOCK_CONTAINER_IMAGE="$manifest" \
  bash "$here/manage.sh" restart "$containerd_state" >"$tmp/restart-containerd.out" 2>&1; then
  cat "$tmp/restart-containerd.out" >&2
  echo 'RESTART_CONTAINERD_IDENTITY=FAIL' >&2
  exit 1
fi
echo 'RESTART_CONTAINERD_IDENTITY=PASS'
rm -rf -- "$containerd_state"

backup_state="$tmp/backup-state"
write_state "$backup_state" suanjie-private-3333333333333333
if env MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST="$manifest" MOCK_CONTAINER_IMAGE="$manifest" MOCK_BACKUP_FAIL=1 \
  bash "$here/manage.sh" backup "$backup_state" >"$tmp/backup.out" 2>&1; then
  echo 'BACKUP_RUNTIME_IDENTITY=FAIL (test stop was not reached)' >&2
  exit 1
fi
grep -Fq 'mock backup stop after image identity gate' "$tmp/backup.out"
! grep -Fq 'Stopped app and approved image digest differ.' "$tmp/backup.out"
echo 'BACKUP_RUNTIME_IDENTITY=PASS (containerd identity accepted before isolated stop)'
rm -rf -- "$backup_state"

restore_backup="$tmp/restore-backup"
mkdir -m 700 -- "$restore_backup"
write_state "$restore_backup/secret-state" suanjie-private-4444444444444444
cp "$restore_backup/secret-state/.env" "$restore_backup/secrets.env"
rm -rf -- "$restore_backup/secret-state"
: > "$restore_backup/database.dump"
: > "$restore_backup/app-data.tar"
printf 'SOURCE_REVISION=%s\nAPP_IMAGE_REF=%s\nDEPLOY_TOOL_REVISION=%s\nPOSTGRES_IMAGE=%s\nAPP_IMAGE_ID=%s\n' \
  "$source_sha" "$image" "$(git -C "$repo" rev-parse HEAD)" \
  'docker.io/library/postgres:17.12-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7' "$config" > "$restore_backup/versions.txt"
(cd "$restore_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt > SHA256SUMS)
chmod 600 "$restore_backup"/{database.dump,app-data.tar,secrets.env,versions.txt,SHA256SUMS}

restore_state="$tmp/restored-state"
if env MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST="$manifest" MOCK_COMPOSE_CONFIG_FAIL=1 \
  bash "$here/manage.sh" restore "$restore_state" "$restore_backup" >"$tmp/restore.out" 2>&1; then
  echo 'RESTORE_RUNTIME_IDENTITY=FAIL (controlled Compose stop was not reached)' >&2
  exit 1
fi
if ! grep -Fq 'mock compose config stop' "$tmp/restore.out" || grep -Fq 'Backup image ID is not an approved runtime identity' "$tmp/restore.out"; then
  cat "$tmp/restore.out" >&2
  echo 'RESTORE_CROSS_BACKEND_BACKUP_ID=FAIL (backup ID validation or controlled stop mismatch)' >&2
  exit 1
fi
echo 'RESTORE_CROSS_BACKEND_BACKUP_ID=PASS (legacy config ID accepted on containerd fixture)'
rm -rf -- "$restore_state"

sed -i "s/^APP_IMAGE_ID=.*/APP_IMAGE_ID=sha256:$(printf '%064d' 9)/" "$restore_backup/versions.txt"
(cd "$restore_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt > SHA256SUMS)
restore_bad_state="$tmp/restored-bad-state"
if bash "$here/manage.sh" restore "$restore_bad_state" "$restore_backup" >"$tmp/restore-bad.out" 2>&1; then
  echo 'RESTORE_WRONG_RUNTIME_ID=FAIL' >&2
  exit 1
fi
grep -Fq 'Backup image ID is not an approved runtime identity' "$tmp/restore-bad.out"
[[ ! -e $restore_bad_state ]]
echo 'RESTORE_WRONG_RUNTIME_ID=PASS (rejected before state creation)'

expect_import_rejected() {
  local name=$1; shift
  if env "$@" bash "$here/manage.sh" import >"$tmp/$name.out" 2>&1; then printf '%s=FAIL\n' "$name" >&2; exit 1; fi
  printf '%s=PASS (rejected)\n' "$name"
}
expect_import_rejected WRONG_RUNTIME_ID MOCK_RUNTIME_ID=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_DESCRIPTOR MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_DESCRIPTOR_MEDIA_TYPE MOCK_RUNTIME_ID="$manifest" MOCK_DESCRIPTOR_DIGEST="$manifest" MOCK_DESCRIPTOR_MEDIA=application/vnd.oci.image.index.v1+json
expect_import_rejected WRONG_REPO_DIGEST MOCK_REPO_DIGEST=ghcr.io/ztt928999373-ops/suanjie-api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_PLATFORM MOCK_OS=linux MOCK_ARCH=arm64
expect_import_rejected WRONG_SOURCE_REVISION MOCK_REVISION=6132c5d8cb5d95e28a6444af4def7da780c2776f
expect_import_rejected WRONG_LICENSE_LABEL MOCK_LICENSES=MIT
expect_import_rejected WRONG_ENTRYPOINT MOCK_ENTRYPOINT=/unexpected
expect_import_rejected MANIFEST_LOOKUP_FAILURE MOCK_MANIFEST_FAIL=1
expect_import_rejected IMAGE_INSPECT_FAILURE MOCK_INSPECT_FAIL=1
expect_import_rejected MANIFEST_CONFIG_REPLACED MOCK_MANIFEST_MODE=tampered MOCK_MANIFEST_CONFIG=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected LICENSE_HASH_MISMATCH MOCK_BAD_LICENSE=NOTICE

grep -Fqx "    image: $image" "$here/compose.yml"
grep -Fqx 'readonly expected_revision=bc610398bc61fb5822399bd357ff8fb8488b9be6' "$here/persistence-acceptance.sh"
grep -Fq 'verify_image "$image"' "$here/manage.sh"
grep -Fq '== "$runtime_image_id"' "$here/manage.sh"
grep -Fq 'approved_runtime_image_id "${backup_version_lines[4]#APP_IMAGE_ID=}"' "$here/manage.sh"
grep -Fq 'SMOKE_RESOURCE_CLEANUP' "$here/manage.sh"
echo 'COMPOSE_AND_LIFECYCLE_TARGETS=PASS'
