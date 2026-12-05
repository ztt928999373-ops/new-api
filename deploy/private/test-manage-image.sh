#!/usr/bin/env bash
set -Eeuo pipefail
set +x

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
repo=$(git -C "$here" rev-parse --show-toplevel)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

readonly source_sha=fe93204679e85566a965cb452f165089f814e008
readonly image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:48b24819d54e2a1d0d31486978ddaffe9cdc6e6b4aec28ffdb514f30dcc39d64'
readonly manifest=sha256:48b24819d54e2a1d0d31486978ddaffe9cdc6e6b4aec28ffdb514f30dcc39d64
readonly config=sha256:3e40965f507e189dba61faba396c72e3e671a9cfadfda80f21878e401037c1d2
readonly legacy_source_sha=7153f13d25a9573e7c782c3646cac8f2b5c0e4f1
readonly legacy_image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:d84c16f373bf4c40473b2d86aeac11f3223cdf90d7814e114ae2116d8a7eabc0'
readonly legacy_config=sha256:767c7469efb6379e98a932df07da075ff51eda164efddc57802c8fe69fcfd237
readonly historic_source_sha=bc610398bc61fb5822399bd357ff8fb8488b9be6
readonly historic_image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:78d938a85610ee99849ddb21696688924437801c29b56741eae90baf5e105c4c'
readonly historic_config=sha256:d3f249518a8820895b11d182823fdba450efcfaed754ca20e4969caf9784b3c5
readonly source='https://github.com/ztt928999373-ops/new-api'
readonly mock="$tmp/docker"
readonly log="$tmp/docker.log"
readonly manifest_file="$here/testdata/accepted-app-manifest.json"
readonly test_manager_dir=$(mktemp -d "$repo/.manage-image-test.XXXXXX")
readonly test_manager="$test_manager_dir/manage.sh"
trap 'rm -rf -- "$tmp" "$test_manager_dir"' EXIT
[[ $manifest == "${image#*@}" ]] || { echo 'Published manifest pin does not match the fixed image reference.' >&2; exit 1; }

manifest_raw=$(<"$manifest_file")
mock_manifest="sha256:$(printf '%s' "$manifest_raw" | sha256sum | cut -d ' ' -f 1)"
mock_image="ghcr.io/ztt928999373-ops/suanjie-api@$mock_manifest"
mkdir -m 700 -p "$test_manager_dir"
cp "$here/manage.sh" "$here/compose.yml" "$here/compose.smoke.yml" "$here/init-db.sql" "$here/smoke.mjs" "$here/log-retention.sh" "$test_manager_dir/"
sed -i "s|^image='$image'$|image='$mock_image'|" "$test_manager"
[[ $(grep -c "^image='$mock_image'$" "$test_manager") == 1 ]] || {
  echo 'Isolated manager fixture did not receive the synthetic test digest.' >&2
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
      '{{json .Mounts}}') printf '[]\n' ;;
      '{{json .Config.User}} {{json .Mounts}}') printf '"" []\n' ;;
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
        jq -n --arg keyring "$PRIVATE_KEYRING_DIR" --argjson readonly "${MOCK_KEYRING_READONLY:-false}" '{services:{app:{read_only:true,cap_drop:["ALL"],security_opt:["no-new-privileges:true"],environment:{SUPPLIER_CREDENTIAL_KEYRING_PATH:"/run/credentials/supplier.ring",SUPPLIER_CREDENTIAL_ENVIRONMENT:"production",BAILIAN_BASE_URL:"https://dashscope.aliyuncs.com",REDIS_CONN_STRING:"",BAILIAN_ALLOWED_MODELS:"qwen3.7-flash-2026-07-15,qwen4-max",BATCH_UPDATE_ENABLED:"false",SESSION_COOKIE_SECURE:"false"},volumes:[{type:"bind",source:$keyring,target:"/run/credentials",read_only:$readonly}],networks:{database:{}},ports:[]},db:{networks:{database:{}},ports:[]},mock:{networks:{database:{}}}},networks:{database:{internal:true,driver_opts:{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}}}'
      else
        jq -n --arg keyring "$PRIVATE_KEYRING_DIR" --argjson readonly "${MOCK_KEYRING_READONLY:-false}" '{services:{app:{read_only:true,cap_drop:["ALL"],security_opt:["no-new-privileges:true"],environment:{SUPPLIER_CREDENTIAL_KEYRING_PATH:"/run/credentials/supplier.ring",SUPPLIER_CREDENTIAL_ENVIRONMENT:"production",BAILIAN_BASE_URL:"https://dashscope.aliyuncs.com",REDIS_CONN_STRING:"",BAILIAN_ALLOWED_MODELS:"qwen3.7-flash-2026-07-15,qwen4-max",BATCH_UPDATE_ENABLED:"false",SESSION_COOKIE_SECURE:"false"},volumes:[{type:"bind",source:$keyring,target:"/run/credentials",read_only:$readonly}],networks:{database:{},edge:{}},ports:[{host_ip:"127.0.0.1",target:3000}]},db:{networks:{database:{}},ports:[]}},networks:{database:{internal:true,driver_opts:{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}}}'
      fi
    elif [[ ${MOCK_COMPOSE_UP_FAIL:-0} == 1 && $args == *' --wait-timeout 120 db '* ]]; then
      echo 'mock compose up stop after identity gate' >&2
      exit 95
    elif [[ $args == *' pull db mock '* || $args == *' pull db '* || $args == *' pull db' || $args == *' up -d --no-build --pull never --wait --wait-timeout 120 db '* || $args == *' exec -T db sh -eu -c export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec pg_restore '* || $args == *' down --volumes '* ]]; then
      :
    elif [[ $args == *' ps --status running -q app '* ]]; then
      :
    elif [[ $args == *' ps --all -q app '* || $args == *' ps -q app '* ]]; then
      printf 'container-identity-test\n'
    elif [[ $args == *server_version_num* ]]; then
      printf '170012\n'
    elif [[ $args == *information_schema.columns* ]]; then
      printf '%s\n' "${MOCK_CREDENTIAL_REF_COLUMN:-0}"
    elif [[ $args == *'count(*) FROM channels WHERE credential_ref'* ]]; then
      printf '%s\n' "${MOCK_MANAGED_CREDENTIAL_COUNT:-0}"
    elif [[ $args == *' pg_restore --list '* ]]; then
      :
    elif [[ $args == *' pg_dump '* && ${MOCK_BACKUP_FAIL:-0} == 1 ]]; then
      echo 'mock backup stop after image identity gate' >&2
      exit 96
    elif [[ $args == *' pg_dump '* ]]; then
      printf 'synthetic postgres dump'
    elif [[ $args == *' run --no-deps --rm -T --entrypoint tar app '* ]]; then
      tar -cf - --files-from /dev/null
    elif [[ $args == *' restart app '* || $args == *' down --volumes '* ]]; then
      :
    else
      printf 'Unexpected mocked Compose command: %s\n' "$*" >&2
      exit 98
    fi
    ;;
  run\ *)
    args=" $* "
    if [[ $args == *' ops keyring-init --state /keys '* ]]; then
      ring_dir=
      for arg in "$@"; do
        if [[ $arg == type=bind,src=*,dst=/keys ]]; then ring_dir=${arg#type=bind,src=}; ring_dir=${ring_dir%,dst=/keys}; fi
      done
      [[ -n $ring_dir && -d $ring_dir ]] || { echo 'missing mock keyring directory' >&2; exit 99; }
      printf '{"format":1,"active":"synthetic","keys":{"synthetic":{"Key":"mock","Counter":0}}}' > "$ring_dir/supplier.ring"
      chmod 600 "$ring_dir/supplier.ring"
      exit 0
    fi
    if [[ $args == *' ops keyring-check --state /keys '* ]]; then
      exit 0
    fi
    if [[ $args == *' ops keyring-restore '* ]]; then
      ring_dir=
      for arg in "$@"; do
        if [[ $arg == type=bind,src=*,dst=/keys ]]; then ring_dir=${arg#type=bind,src=}; ring_dir=${ring_dir%,dst=/keys}; fi
      done
      [[ -n $ring_dir && -d $ring_dir ]] || { echo 'missing restore keyring directory' >&2; exit 99; }
      printf '{"format":1,"active":"synthetic","keys":{"synthetic":{"Key":"mock","Counter":0}}}' > "$ring_dir/supplier.ring"
      chmod 600 "$ring_dir/supplier.ring"
      exit 0
    fi
    if [[ $args == *' ops keyring-backup '* ]]; then
      backup_file=
      for arg in "$@"; do
        if [[ $arg == type=bind,src=*,dst=/backup ]]; then backup_dir=${arg#type=bind,src=}; backup_dir=${backup_dir%,dst=/backup}; fi
      done
      [[ -n ${backup_dir:-} && -d $backup_dir ]] || { echo 'missing keyring backup directory' >&2; exit 99; }
      printf 'SJKR-mock-encrypted' > "$backup_dir/supplier.ring.enc"
      chmod 600 "$backup_dir/supplier.ring.enc"
      exit 0
    fi
    if [[ $args == *' -C /data -cf - . '* ]]; then
      tar -cf - --files-from /dev/null
      exit 0
    fi
    if [[ $args == *' -C /data --no-same-owner --no-same-permissions -xf - '* ]]; then
      cat >/dev/null
      exit 0
    fi
    file=${!#}; file=${file##*/}
    hash=$(git -C "$MOCK_REPO_ROOT" cat-file blob "$MOCK_EXPECTED_REVISION:$file" | sha256sum)
    if [[ ${MOCK_BAD_LICENSE:-} == "$file" ]]; then hash="${hash/????????????????????????????????????????????????????????????????/$(printf '%064d' 0)}"; fi
    printf '%s  %s\n' "${hash%% *}" "/licenses/$file"
    ;;
  pull\ *) : ;;
  logs\ *) printf '%s\n' 'mock app startup failure';;
  *) printf 'Unexpected mocked Docker command: %s\n' "$*" >&2; exit 91 ;;
esac
MOCK
chmod +x "$mock"

export PATH="$tmp:$PATH" MOCK_DOCKER_LOG="$log" MOCK_REPO_ROOT="$repo"
export MOCK_KEYRING_SOURCE="$tmp/smoke-state/keyring/supplier.ring"
export MOCK_EXPECTED_REVISION="$source_sha" MOCK_EXPECTED_CONFIG="$config"
export MOCK_EXPECTED_IMAGE="$mock_image" MOCK_EXPECTED_SOURCE="$source"
export MOCK_MANIFEST_FILE="$manifest_file" MOCK_MANIFEST_CONFIG="$config" MOCK_DESCRIPTOR_DIGEST=none

if bash "$test_manager" build >"$tmp/build.out" 2>&1; then echo 'COLD_BUILD_REJECTION=FAIL' >&2; exit 1; fi
[[ ! -e $log ]] || { echo 'Cold-build rejection contacted Docker.' >&2; exit 1; }
echo 'COLD_BUILD_REJECTION=PASS'

run_import() {
  local name=$1 expected_runtime=$2; shift 2
  if ! env "$@" bash "$test_manager" import >"$tmp/$name.out" 2>&1; then cat "$tmp/$name.out" >&2; exit 1; fi
  grep -Fxq "IMAGE_SOURCE_SHA=$source_sha" "$tmp/$name.out"
  grep -Fxq "IMAGE_MANIFEST_DIGEST=$mock_manifest" "$tmp/$name.out"
  grep -Fxq "IMAGE_CONFIG_DIGEST=$config" "$tmp/$name.out"
  grep -Fxq "IMAGE_RUNTIME_ID=$expected_runtime" "$tmp/$name.out"
  grep -Fxq "DEPLOY_TOOL_SHA=$(git -C "$repo" rev-parse HEAD)" "$tmp/$name.out"
  printf '%s=PASS\n' "$name"
}
run_import LEGACY_CONFIG_IDENTITY "$config" MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none
run_import CONTAINERD_MANIFEST_IDENTITY "$mock_manifest" MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST="$mock_manifest"

smoke_state="$tmp/smoke-state"
if env MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST="$mock_manifest" MOCK_COMPOSE_UP_FAIL=1 \
  bash "$test_manager" smoke "$smoke_state" \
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
  local path=$1 project=$2 keyring_mode=${3:-managed}
  mkdir -m 700 -- "$path"
  if [[ $keyring_mode == managed ]]; then
    mkdir -m 700 -- "$path/keyring"
    printf '{"format":1,"active":"synthetic","keys":{"synthetic":{"Key":"mock","Counter":0}}}' > "$path/keyring/supplier.ring"
    chmod 600 "$path/keyring/supplier.ring"
  fi
  printf 'PRIVATE_PROJECT=%s\nPRIVATE_POSTGRES_IMAGE=%s\nPRIVATE_PORT=3000\n' \
    "$project" 'docker.io/library/postgres:17.12-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7' > "$path/.env"
  printf 'PRIVATE_BAILIAN_BASE_URL=https://dashscope.aliyuncs.com\n' >> "$path/.env"
  printf 'PRIVATE_DB_ADMIN_PASSWORD=%064d\nPRIVATE_DB_PASSWORD=%064d\nPRIVATE_SESSION_SECRET=%064d\nPRIVATE_CRYPTO_SECRET=%064d\n' 1 2 3 4 >> "$path/.env"
  chmod 600 "$path/.env"
}

invalid_endpoint_state="$tmp/invalid-endpoint-state"
write_state "$invalid_endpoint_state" suanjie-private-0101010101010101
sed -i 's#PRIVATE_BAILIAN_BASE_URL=.*#PRIVATE_BAILIAN_BASE_URL=https://not-official.invalid/v1#' "$invalid_endpoint_state/.env"
if bash "$test_manager" status "$invalid_endpoint_state" >"$tmp/invalid-endpoint.out" 2>&1; then
  echo 'BAILIAN_INSTANCE_ENDPOINT=FAIL (unapproved host accepted)' >&2
  exit 1
fi
grep -Fq 'Invalid managed Bailian instance endpoint.' "$tmp/invalid-endpoint.out"
echo 'BAILIAN_INSTANCE_ENDPOINT=PASS (unapproved host rejected)'
rm -rf -- "$invalid_endpoint_state"

backup_key_dir="$tmp/backup-key"
mkdir -m 700 -- "$backup_key_dir"
printf '0123456789abcdef0123456789abcdef' > "$backup_key_dir/key"
chmod 600 "$backup_key_dir/key"
export PRIVATE_KEYRING_BACKUP_KEY="$backup_key_dir/key"

legacy_state="$tmp/legacy-state"
write_state "$legacy_state" suanjie-private-1111111111111111
if ! env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" \
  bash "$test_manager" restart "$legacy_state" >"$tmp/restart-legacy.out" 2>&1; then
  cat "$tmp/restart-legacy.out" >&2
  echo 'RESTART_LEGACY_IDENTITY=FAIL' >&2
  exit 1
fi
echo 'RESTART_LEGACY_IDENTITY=PASS'
rm -rf -- "$legacy_state"

containerd_state="$tmp/containerd-state"
write_state "$containerd_state" suanjie-private-2222222222222222
if ! env MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST="$mock_manifest" MOCK_CONTAINER_IMAGE="$mock_manifest" \
  bash "$test_manager" restart "$containerd_state" >"$tmp/restart-containerd.out" 2>&1; then
  cat "$tmp/restart-containerd.out" >&2
  echo 'RESTART_CONTAINERD_IDENTITY=FAIL' >&2
  exit 1
fi
echo 'RESTART_CONTAINERD_IDENTITY=PASS'
rm -rf -- "$containerd_state"

backup_state="$tmp/backup-state"
write_state "$backup_state" suanjie-private-3333333333333333
if env MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST="$mock_manifest" MOCK_CONTAINER_IMAGE="$mock_manifest" MOCK_BACKUP_FAIL=1 \
  bash "$test_manager" backup "$backup_state" >"$tmp/backup.out" 2>&1; then
  echo 'BACKUP_RUNTIME_IDENTITY=FAIL (test stop was not reached)' >&2
  exit 1
fi
grep -Fq 'mock backup stop after image identity gate' "$tmp/backup.out"
! grep -Fq 'Stopped app and approved image digest differ.' "$tmp/backup.out"
echo 'BACKUP_RUNTIME_IDENTITY=PASS (containerd identity accepted before isolated stop)'
rm -rf -- "$backup_state"

legacy_backup_state="$tmp/legacy-backup-state"
write_state "$legacy_backup_state" suanjie-private-3131313131313131 no-keyring
if ! env -u PRIVATE_KEYRING_BACKUP_KEY MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" \
  bash "$test_manager" backup "$legacy_backup_state" >"$tmp/legacy-backup.out" 2>&1; then
  cat "$tmp/legacy-backup.out" >&2
  echo 'LEGACY_NO_KEYRING_BACKUP=FAIL' >&2
  exit 1
fi
legacy_backup=$(find "$legacy_backup_state" -mindepth 1 -maxdepth 1 -type d -name 'backup-*' -print -quit)
[[ -n $legacy_backup && $(wc -l < "$legacy_backup/versions.txt") == 5 && ! -e $legacy_backup/supplier.ring.enc ]]
sed -i \
  -e "s/^SOURCE_REVISION=.*/SOURCE_REVISION=$historic_source_sha/" \
  -e "s#^APP_IMAGE_REF=.*#APP_IMAGE_REF=$historic_image#" \
  -e 's/^DEPLOY_TOOL_REVISION=.*/DEPLOY_TOOL_REVISION=853ce7c757ca8c8b25445db2dbd49b797be46db5/' \
  -e "s#^APP_IMAGE_ID=.*#APP_IMAGE_ID=$historic_config#" \
  "$legacy_backup/versions.txt"
(cd "$legacy_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt > SHA256SUMS)
chmod 600 "$legacy_backup/versions.txt" "$legacy_backup/SHA256SUMS"
grep -Fq 'Backup complete:' "$tmp/legacy-backup.out"
echo 'HISTORIC_BC610_NO_KEYRING_BACKUP=PASS (approved five-entry backup remains accepted)'

previous_backup_state="$tmp/previous-backup-state"
write_state "$previous_backup_state" suanjie-private-3131313131313131
if ! env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" \
  bash "$test_manager" backup "$previous_backup_state" >"$tmp/previous-backup.out" 2>&1; then
  cat "$tmp/previous-backup.out" >&2
  echo 'PREVIOUS_7153_BACKUP=FAIL' >&2
  exit 1
fi
previous_backup=$(find "$previous_backup_state" -mindepth 1 -maxdepth 1 -type d -name 'backup-*' -print -quit)
[[ -n $previous_backup && $(wc -l < "$previous_backup/versions.txt") == 7 && -f $previous_backup/supplier.ring.enc ]]
sed -i \
  -e "s/^SOURCE_REVISION=.*/SOURCE_REVISION=$legacy_source_sha/" \
  -e "s#^APP_IMAGE_REF=.*#APP_IMAGE_REF=$legacy_image#" \
  -e 's/^DEPLOY_TOOL_REVISION=.*/DEPLOY_TOOL_REVISION=11dedba961ad6bf6769ca278086e8a49568bc75f/' \
  -e "s#^APP_IMAGE_ID=.*#APP_IMAGE_ID=$legacy_config#" \
  -e "s#^APP_CONFIG_DIGEST=.*#APP_CONFIG_DIGEST=$legacy_config#" \
  "$previous_backup/versions.txt"
(cd "$previous_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt supplier.ring.enc > SHA256SUMS)
chmod 600 "$previous_backup/versions.txt" "$previous_backup/SHA256SUMS"
previous_restore_state="$tmp/previous-restore-state"
if ! env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" \
  bash "$test_manager" restore "$previous_restore_state" "$previous_backup" >"$tmp/previous-restore.out" 2>&1; then
  cat "$tmp/previous-restore.out" >&2
  echo 'PREVIOUS_7153_BACKUP_RESTORE=FAIL' >&2
  exit 1
fi
[[ -f $previous_restore_state/keyring/supplier.ring ]]
grep -Fq 'Restore loaded into new volumes; app was not started.' "$tmp/previous-restore.out"
echo 'PREVIOUS_7153_BACKUP_RESTORE=PASS (keyring backup restored with its historical image and config identity)'
sed -i "s#^APP_IMAGE_ID=.*#APP_IMAGE_ID=$historic_config#" "$previous_backup/versions.txt"
(cd "$previous_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt supplier.ring.enc > SHA256SUMS)
chmod 600 "$previous_backup/versions.txt" "$previous_backup/SHA256SUMS"
previous_cross_id_state="$tmp/previous-cross-id-state"
if bash "$test_manager" restore "$previous_cross_id_state" "$previous_backup" >"$tmp/previous-cross-id.out" 2>&1; then
  echo 'PREVIOUS_7153_CROSS_IMAGE_ID=FAIL' >&2
  exit 1
fi
grep -Fq 'Backup image ID does not match the manifest and config digests for its approved image.' "$tmp/previous-cross-id.out"
[[ ! -e $previous_cross_id_state ]]
echo 'PREVIOUS_7153_CROSS_IMAGE_ID=PASS (bc610398 config ID rejected before state creation)'
sed -i "s#^APP_IMAGE_ID=.*#APP_IMAGE_ID=$legacy_config#" "$previous_backup/versions.txt"
(cd "$previous_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt supplier.ring.enc > SHA256SUMS)
chmod 600 "$previous_backup/versions.txt" "$previous_backup/SHA256SUMS"
sed -i 's#^APP_CONFIG_DIGEST=.*#APP_CONFIG_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa#' "$previous_backup/versions.txt"
(cd "$previous_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt supplier.ring.enc > SHA256SUMS)
chmod 600 "$previous_backup/versions.txt" "$previous_backup/SHA256SUMS"
previous_bad_restore="$tmp/previous-bad-restore-state"
if bash "$test_manager" restore "$previous_bad_restore" "$previous_backup" >"$tmp/previous-bad-restore.out" 2>&1; then
  echo 'PREVIOUS_7153_CONFIG_MISMATCH=FAIL' >&2
  exit 1
fi
grep -Fq 'Backup keyring or application config identity is invalid.' "$tmp/previous-bad-restore.out"
[[ ! -e $previous_bad_restore ]]
echo 'PREVIOUS_7153_CONFIG_MISMATCH=PASS'
rm -rf -- "$previous_backup_state" "$previous_restore_state" "$previous_backup" "$previous_bad_restore"
missing_ring_state="$tmp/missing-ring-state"
write_state "$missing_ring_state" suanjie-private-3232323232323232 no-keyring
if env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" MOCK_CREDENTIAL_REF_COLUMN=1 MOCK_MANAGED_CREDENTIAL_COUNT=1 \
  bash "$test_manager" backup "$missing_ring_state" >"$tmp/missing-ring-backup.out" 2>&1; then
  echo 'MISSING_MANAGED_KEYRING=FAIL (backup accepted referenced credentials without the ring)' >&2
  exit 1
fi
grep -Fq 'Supplier keyring is missing while managed credentials are referenced' "$tmp/missing-ring-backup.out"
[[ -z $(find "$missing_ring_state" -mindepth 1 -maxdepth 1 -type d -name 'backup-*' -print -quit) ]]
echo 'MISSING_MANAGED_KEYRING=PASS (incomplete backup rejected before creating artifacts)'
rm -rf -- "$missing_ring_state"
legacy_restore_state="$tmp/legacy-restore-state"
if ! env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_CONTAINER_IMAGE="$config" \
  bash "$test_manager" restore "$legacy_restore_state" "$legacy_backup" >"$tmp/legacy-restore.out" 2>&1; then
  cat "$tmp/legacy-restore.out" >&2
  echo 'LEGACY_PRE_UPGRADE_RESTORE=FAIL' >&2
  exit 1
fi
[[ -f $legacy_restore_state/keyring/supplier.ring ]]
grep -Fq 'Restore loaded into new volumes; app was not started.' "$tmp/legacy-restore.out"
echo 'LEGACY_PRE_UPGRADE_RESTORE=PASS (empty keyring initialized, app remains stopped)'
sed -i "s#^APP_IMAGE_ID=.*#APP_IMAGE_ID=$legacy_config#" "$legacy_backup/versions.txt"
(cd "$legacy_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt > SHA256SUMS)
chmod 600 "$legacy_backup/versions.txt" "$legacy_backup/SHA256SUMS"
historic_cross_id_state="$tmp/historic-cross-id-state"
if bash "$test_manager" restore "$historic_cross_id_state" "$legacy_backup" >"$tmp/historic-cross-id.out" 2>&1; then
  echo 'HISTORIC_BC610_CROSS_IMAGE_ID=FAIL' >&2
  exit 1
fi
grep -Fq 'Backup image ID does not match the manifest and config digests for its approved image.' "$tmp/historic-cross-id.out"
[[ ! -e $historic_cross_id_state ]]
echo 'HISTORIC_BC610_CROSS_IMAGE_ID=PASS (7153f13 config ID rejected before state creation)'
sed -i "s#^APP_IMAGE_ID=.*#APP_IMAGE_ID=$historic_config#" "$legacy_backup/versions.txt"
(cd "$legacy_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt > SHA256SUMS)
chmod 600 "$legacy_backup/versions.txt" "$legacy_backup/SHA256SUMS"
sed -i 's/^APP_IMAGE_REF=.*/APP_IMAGE_REF=ghcr.io\/ztt928999373-ops\/suanjie-api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/' "$legacy_backup/versions.txt"
(cd "$legacy_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt > SHA256SUMS)
chmod 600 "$legacy_backup/versions.txt" "$legacy_backup/SHA256SUMS"
legacy_bad_state="$tmp/legacy-unapproved-restore-state"
if bash "$test_manager" restore "$legacy_bad_state" "$legacy_backup" >"$tmp/legacy-bad-restore.out" 2>&1; then
  echo 'LEGACY_UNAPPROVED_IMAGE=FAIL' >&2
  exit 1
fi
grep -Fq 'Backup requires a current or specifically approved legacy deployment identity.' "$tmp/legacy-bad-restore.out"
[[ ! -e $legacy_bad_state ]]
echo 'LEGACY_UNAPPROVED_IMAGE=PASS (unapproved image rejected before state creation)'
rm -rf -- "$legacy_backup_state" "$legacy_restore_state" "$legacy_backup" "$legacy_bad_state"

restore_backup="$tmp/restore-backup"
mkdir -m 700 -- "$restore_backup"
write_state "$restore_backup/secret-state" suanjie-private-4444444444444444
cp "$restore_backup/secret-state/.env" "$restore_backup/secrets.env"
rm -rf -- "$restore_backup/secret-state"
: > "$restore_backup/database.dump"
: > "$restore_backup/app-data.tar"
printf 'SJKR-mock-encrypted' > "$restore_backup/supplier.ring.enc"
printf 'SOURCE_REVISION=%s\nAPP_IMAGE_REF=%s\nDEPLOY_TOOL_REVISION=%s\nPOSTGRES_IMAGE=%s\nAPP_IMAGE_ID=%s\n' \
  "$source_sha" "$mock_image" "$(git -C "$repo" rev-parse HEAD)" \
  'docker.io/library/postgres:17.12-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7' "$config" > "$restore_backup/versions.txt"
printf 'KEYRING_BACKUP_FORMAT=1\nAPP_CONFIG_DIGEST=%s\n' "$config" >> "$restore_backup/versions.txt"
(cd "$restore_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt supplier.ring.enc > SHA256SUMS)
chmod 600 "$restore_backup"/{database.dump,app-data.tar,secrets.env,supplier.ring.enc,versions.txt,SHA256SUMS}

restore_state="$tmp/restored-state"
if env MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST="$mock_manifest" MOCK_COMPOSE_CONFIG_FAIL=1 \
  bash "$test_manager" restore "$restore_state" "$restore_backup" >"$tmp/restore.out" 2>&1; then
  echo 'RESTORE_RUNTIME_IDENTITY=FAIL (controlled Compose stop was not reached)' >&2
  exit 1
fi
if ! grep -Fq 'mock compose config stop' "$tmp/restore.out" || grep -Fq 'Backup image ID does not match the manifest and config digests for its approved image.' "$tmp/restore.out"; then
  cat "$tmp/restore.out" >&2
  echo 'RESTORE_CROSS_BACKEND_BACKUP_ID=FAIL (backup ID validation or controlled stop mismatch)' >&2
  exit 1
fi
echo 'RESTORE_CROSS_BACKEND_BACKUP_ID=PASS (legacy config ID accepted on containerd fixture)'
rm -rf -- "$restore_state"

sed -i "s/^APP_IMAGE_ID=.*/APP_IMAGE_ID=sha256:$(printf '%064d' 9)/" "$restore_backup/versions.txt"
(cd "$restore_backup" && sha256sum database.dump app-data.tar secrets.env versions.txt supplier.ring.enc > SHA256SUMS)
restore_bad_state="$tmp/restored-bad-state"
if bash "$test_manager" restore "$restore_bad_state" "$restore_backup" >"$tmp/restore-bad.out" 2>&1; then
  echo 'RESTORE_WRONG_RUNTIME_ID=FAIL' >&2
  exit 1
fi
grep -Fq 'Backup image ID does not match the manifest and config digests for its approved image.' "$tmp/restore-bad.out"
[[ ! -e $restore_bad_state ]]
echo 'RESTORE_WRONG_RUNTIME_ID=PASS (rejected before state creation)'

expect_import_rejected() {
  local name=$1; shift
  if env "$@" bash "$test_manager" import >"$tmp/$name.out" 2>&1; then printf '%s=FAIL\n' "$name" >&2; exit 1; fi
  printf '%s=PASS (rejected)\n' "$name"
}
expect_import_rejected WRONG_RUNTIME_ID MOCK_RUNTIME_ID=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_DESCRIPTOR MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_DESCRIPTOR_MEDIA_TYPE MOCK_RUNTIME_ID="$mock_manifest" MOCK_DESCRIPTOR_DIGEST="$mock_manifest" MOCK_DESCRIPTOR_MEDIA=application/vnd.oci.image.index.v1+json
expect_import_rejected WRONG_REPO_DIGEST MOCK_REPO_DIGEST=ghcr.io/ztt928999373-ops/suanjie-api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected WRONG_PLATFORM MOCK_OS=linux MOCK_ARCH=arm64
expect_import_rejected WRONG_SOURCE_REVISION MOCK_REVISION=6132c5d8cb5d95e28a6444af4def7da780c2776f
expect_import_rejected WRONG_LICENSE_LABEL MOCK_LICENSES=MIT
expect_import_rejected WRONG_ENTRYPOINT MOCK_ENTRYPOINT=/unexpected
expect_import_rejected MANIFEST_LOOKUP_FAILURE MOCK_MANIFEST_FAIL=1
expect_import_rejected IMAGE_INSPECT_FAILURE MOCK_INSPECT_FAIL=1
expect_import_rejected MANIFEST_CONFIG_REPLACED MOCK_MANIFEST_MODE=tampered MOCK_MANIFEST_CONFIG=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
expect_import_rejected LICENSE_HASH_MISMATCH MOCK_BAD_LICENSE=NOTICE

readonly readonly_mount_state="$tmp/readonly-mount-state"
write_state "$readonly_mount_state" suanjie-private-5555555555555555
if env MOCK_RUNTIME_ID="$config" MOCK_DESCRIPTOR_DIGEST=none MOCK_KEYRING_READONLY=true \
  bash "$test_manager" start "$readonly_mount_state" >"$tmp/readonly-mount.out" 2>&1; then
  echo 'KEYRING_BIND_READONLY=FAIL (private startup accepted a read-only keyring mount)' >&2
  exit 1
fi
grep -Fq 'Rendered Compose plan violates the private network or configuration contract.' "$tmp/readonly-mount.out"
echo 'KEYRING_BIND_READONLY=PASS (private startup rejected a read-only keyring mount)'
rm -rf -- "$readonly_mount_state"

grep -Fqx "revision=$source_sha" "$here/manage.sh"
grep -Fqx "image='$image'" "$here/manage.sh"
grep -Fqx "config_digest='$config'" "$here/manage.sh"
grep -Fqx "    image: $image" "$here/compose.yml"
grep -Fqx 'readonly expected_revision=fe93204679e85566a965cb452f165089f814e008' "$here/persistence-acceptance.sh"
grep -Fqx '      EXPECTED_SOURCE_SHA: fe93204679e85566a965cb452f165089f814e008' "$repo/.github/workflows/deploy-02c-lifecycle-acceptance.yml"
grep -Fqx '      EXPECTED_MANIFEST_DIGEST: sha256:48b24819d54e2a1d0d31486978ddaffe9cdc6e6b4aec28ffdb514f30dcc39d64' "$repo/.github/workflows/deploy-02c-lifecycle-acceptance.yml"
grep -Fqx '      EXPECTED_CONFIG_DIGEST: sha256:3e40965f507e189dba61faba396c72e3e671a9cfadfda80f21878e401037c1d2' "$repo/.github/workflows/deploy-02c-lifecycle-acceptance.yml"
grep -Fq 'verify_image "$image"' "$here/manage.sh"
grep -Fq '== "$runtime_image_id"' "$here/manage.sh"
grep -Fq 'approved_runtime_image_id' "$here/manage.sh"
grep -Fq 'APP_IMAGE_REF=$legacy_image' "$here/manage.sh"
grep -Fq 'APP_IMAGE_REF=$historic_image' "$here/manage.sh"
grep -Fq 'SMOKE_RESOURCE_CLEANUP' "$here/manage.sh"
echo 'COMPOSE_AND_LIFECYCLE_TARGETS=PASS'
