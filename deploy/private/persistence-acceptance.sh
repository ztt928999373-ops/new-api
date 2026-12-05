#!/usr/bin/env bash
set -Eeuo pipefail
set +x
umask 077
export LC_ALL=C COMPOSE_DISABLE_ENV_FILE=1
unset DOCKER_CONTEXT DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH

readonly here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
readonly repo=$(git -C "$here" rev-parse --show-toplevel)
readonly manager="$here/manage.sh"
readonly pg_image=${1:?Missing pinned PostgreSQL image}
readonly root=${2:?Missing lifecycle temp root}
readonly original="$root/original"
readonly restored="$root/restored"
readonly legacy="$root/legacy"
readonly legacy_restored="$root/legacy-restored"
readonly legacy_worktree="$root/legacy-worktree"
readonly legacy_tool_revision=853ce7c757ca8c8b25445db2dbd49b797be46db5
readonly legacy_source_revision=bc610398bc61fb5822399bd357ff8fb8488b9be6
readonly app_port=39129
readonly restore_port=39130
readonly expected_revision=fe93204679e85566a965cb452f165089f814e008
readonly bun_image=oven/bun:1.4.4@sha256:1d22548f177f4ff38e0c15baa3c2c46c6c2060ba2d1bc573bb4720b407548f1d
readonly credential_test_image=${DEPLOY_R3_CREDENTIAL_TEST_IMAGE:?Missing isolated credential test image}
readonly frontend_dist=${DEPLOY_R3_FRONTEND_DIST_DIR:?Missing built frontend assets}
source "$here/persistence-acceptance-helpers.sh"

record() { printf '%s\n' "$*"; }
fail() { record "FAIL: $*"; exit 1; }
docker_local() { docker --host unix:///var/run/docker.sock "$@"; }

[[ $pg_image =~ ^docker\.io/library/postgres:17\.[0-9]+-bookworm@sha256:[0-9a-f]{64}$ ]] || fail 'PostgreSQL image must be pinned to an official 17.x Bookworm digest.'
[[ $root == "${RUNNER_TEMP:?}"/deploy-01c/lifecycle && ! -e $root && ! -L $root ]] || fail 'Lifecycle temp path is not fresh and runner-scoped.'
mkdir -m 700 -- "$root"
cleanup_rc=0

cleanup_state() {
  local state=$1 envfile project
  [[ -e $state ]] || return 0
  [[ $state == "$root/"* && -d $state && ! -L $state ]] || { record 'LIFECYCLE_CLEANUP=REFUSED_PATH'; return 1; }
  envfile="$state/.env"
  [[ -f $envfile && ! -L $envfile ]] || { record 'LIFECYCLE_CLEANUP=FAILED_ENV'; return 1; }
  project=$(sed -n 's/^PRIVATE_PROJECT=//p' "$envfile")
  [[ $project =~ ^suanjie-private-[0-9a-f]{16}$ ]] || { record 'LIFECYCLE_CLEANUP=FAILED_PROJECT'; return 1; }
  compose_state "$state" "$here/compose.yml" down --volumes --remove-orphans || return 1
  lifecycle_project_resources_absent "$project" || { record 'LIFECYCLE_CLEANUP=FAILED_INVENTORY_OR_RESIDUE'; return 1; }
  rm -rf -- "$state"
  [[ ! -e $state ]] || return 1
  record "LIFECYCLE_CLEANUP=$project=PASS"
}

finish() {
  local rc=$?
  trap - EXIT
  set +e
  cleanup_state "$original" || cleanup_rc=1
  cleanup_state "$restored" || cleanup_rc=1
  cleanup_state "$legacy" || cleanup_rc=1
  cleanup_state "$legacy_restored" || cleanup_rc=1
  if [[ -e $legacy_worktree/.git ]]; then git -C "$repo" worktree remove --force "$legacy_worktree" || cleanup_rc=1; fi
  rm -f -- "$root/root-credentials.json" || cleanup_rc=1
  [[ ! -e $root/root-credentials.json ]] || cleanup_rc=1
  rm -f -- "$root/outer-age-key.txt" "$root/full-backup.tar.age" "$root/tampered-backup.tar.age" "$root/wrong-keyring-backup.key" "$root/tampered-keyring-backup.enc" || cleanup_rc=1
  rm -rf -- "$root/wrong-keyring-restore" || cleanup_rc=1
  cleanup_status_files "$root" || cleanup_rc=1
  rmdir -- "$root" 2>/dev/null || cleanup_rc=1
  if (( cleanup_rc == 0 )); then record 'LIFECYCLE_RESOURCE_CLEANUP=PASS'; else record 'LIFECYCLE_RESOURCE_CLEANUP=FAIL'; fi
  if (( rc == 0 && cleanup_rc == 0 )); then record 'PERSISTENCE_ACCEPTANCE=PASS'; else record "PERSISTENCE_ACCEPTANCE=FAIL EXIT=$rc CLEANUP_EXIT=$cleanup_rc"; (( rc != 0 )) || rc=1; fi
  exit "$rc"
}
trap finish EXIT

state_project() { sed -n 's/^PRIVATE_PROJECT=//p' "$1/.env"; }

verify_private_runtime() {
  local state_dir=$1 port=$2 project app_id db_id app_inspect db_inspect database_inspect edge_inspect
  project=$(state_project "$state_dir")
  app_id=$(compose_state "$state_dir" "$here/compose.yml" ps -q app)
  db_id=$(compose_state "$state_dir" "$here/compose.yml" ps -q db)
  [[ -n $app_id && -n $db_id ]] || fail 'PRIVATE_RUNTIME_CONTAINERS=FAIL (missing app or database).'
  app_inspect=$(docker_local inspect "$app_id") || fail 'PRIVATE_RUNTIME_INSPECT=FAIL (app inspect failed).'
  jq -e --arg port "$port" '
    length == 1 and
    (.[0].HostConfig.PortBindings | keys) == ["3000/tcp"] and
    .[0].HostConfig.PortBindings["3000/tcp"] == [{"HostIp":"127.0.0.1","HostPort":$port}]
  ' <<<"$app_inspect" >/dev/null || fail 'PRIVATE_APP_LOOPBACK_BINDING=FAIL (actual mapping is not IPv4 loopback only).'
  db_inspect=$(docker_local inspect "$db_id") || fail 'PRIVATE_RUNTIME_INSPECT=FAIL (database inspect failed).'
  jq -e 'length == 1 and ((.[0].HostConfig.PortBindings // {}) | length) == 0' <<<"$db_inspect" >/dev/null \
    || fail 'PRIVATE_POSTGRES_NO_HOST_PORTS=FAIL (database has a host port mapping).'
  jq -e --arg database "${project}_database" --arg edge "${project}_edge" '
    length == 1 and
    (.[0].NetworkSettings.Networks | keys | sort) == ([$database, $edge] | sort)
  ' <<<"$app_inspect" >/dev/null || fail 'PRIVATE_APP_NETWORK_MEMBERSHIP=FAIL.'
  jq -e --arg database "${project}_database" 'length == 1 and (.[0].NetworkSettings.Networks | keys) == [$database]' \
    <<<"$db_inspect" >/dev/null || fail 'PRIVATE_DATABASE_NETWORK_MEMBERSHIP=FAIL.'
  database_inspect=$(docker_local network inspect "${project}_database") || fail 'PRIVATE_DATABASE_NETWORK_INSPECT=FAIL.'
  jq -e --arg name "${project}_database" '
    length == 1 and .[0].Name == $name and .[0].Internal == true and
    .[0].Options["com.docker.network.bridge.gateway_mode_ipv4"] == "isolated"
  ' <<<"$database_inspect" >/dev/null || fail 'PRIVATE_DATABASE_INTERNAL_NETWORK=FAIL.'
  edge_inspect=$(docker_local network inspect "${project}_edge") || fail 'PRIVATE_EDGE_NETWORK_INSPECT=FAIL.'
  jq -e --arg name "${project}_edge" 'length == 1 and .[0].Name == $name and .[0].Internal == false' \
    <<<"$edge_inspect" >/dev/null || fail 'PRIVATE_EDGE_NETWORK_STATE=FAIL.'
  record 'PRIVATE_APP_LOOPBACK_BINDING=PASS (127.0.0.1 only)'
  record 'PRIVATE_POSTGRES_NO_HOST_PORTS=PASS'
  record 'PRIVATE_DATABASE_INTERNAL_NETWORK=PASS (actual network and container attachments match)'
}

run_root_acceptance() {
  local state=$1 mode=$2 project output owner mode_bits
  project=$(state_project "$state")
  output="$root/root-credentials.json"
  if [[ $mode == initialize ]]; then
    docker_local run --rm --network "${project}_edge" --read-only --cap-drop ALL --security-opt no-new-privileges \
      -v "$here/smoke.mjs:/fixture/smoke.mjs:ro" "$bun_image" bun /fixture/smoke.mjs initialize-root > "$output"
    chmod 600 "$output" || fail 'CREDENTIAL_FILE_READ: could not secure the generated credential file.'
    mode_bits=$(stat -c '%a' "$output") || fail 'CREDENTIAL_FILE_READ: could not inspect credential file permissions.'
    [[ $mode_bits == 600 ]] || fail 'CREDENTIAL_FILE_READ: generated credential file mode is not 600.'
    jq -e 'type == "object" and keys == ["password", "username"] and (.username | type == "string" and length > 0) and (.password | type == "string" and length > 0)' "$output" >/dev/null \
      || fail 'CREDENTIAL_JSON_PARSE: initialization stdout is not one valid credential JSON object.'
    record 'CREDENTIAL_JSON_PARSE=PASS INITIALIZATION_STDOUT=ONE_OBJECT MODE=600'
  else
    [[ -f $output && ! -L $output ]] || fail 'CREDENTIAL_FILE_READ: credential file is missing or unsafe.'
    mode_bits=$(stat -c '%a' "$output") || fail 'CREDENTIAL_FILE_READ: could not inspect credential file permissions.'
    [[ $mode_bits == 600 ]] || fail 'CREDENTIAL_FILE_READ: credential file mode is not 600.'
    owner=$(stat -c '%u:%g' "$output") || fail 'CREDENTIAL_FILE_READ: could not inspect credential file ownership.'
    docker_local run --rm --network "${project}_edge" --user "$owner" --read-only --cap-drop ALL --security-opt no-new-privileges \
      -v "$here/smoke.mjs:/fixture/smoke.mjs:ro" -v "$output:/credentials/root.json:ro" \
      "$bun_image" bun /fixture/smoke.mjs login-existing /credentials/root.json || fail 'Restored Root authentication or private-access acceptance failed.'
    docker_local run --rm --network "${project}_edge" --user "$owner" --read-only --cap-drop ALL --security-opt no-new-privileges \
      -v "$here/smoke.mjs:/fixture/smoke.mjs:ro" -v "$output:/credentials/root.json:ro" \
      "$bun_image" bun /fixture/smoke.mjs verify-r3-restored /credentials/root.json || fail 'Restored API token balance verification failed.'
  fi
}

bash "$manager" init "$original" "$pg_image" "$app_port"
candidate_image=$(sed -n "s/^image='\(.*\)'$/\1/p" "$manager")
[[ -n $candidate_image ]] || fail 'CANDIDATE_IMAGE_REF=FAIL.'
chmod 755 "$original/keyring"
if docker_local run --rm --pull never --platform linux/amd64 --network none --read-only --cap-drop ALL --security-opt no-new-privileges --mount "type=bind,src=$original/keyring,dst=/keys" --entrypoint /new-api "$candidate_image" ops keyring-check --state /keys >/dev/null 2>&1; then
  fail 'KEYRING_PERMISSION_REJECTION=FAIL.'
fi
chmod 700 "$original/keyring"
chmod 644 "$original/keyring/supplier.ring"
if docker_local run --rm --pull never --platform linux/amd64 --network none --read-only --cap-drop ALL --security-opt no-new-privileges --mount "type=bind,src=$original/keyring,dst=/keys" --entrypoint /new-api "$candidate_image" ops keyring-check --state /keys >/dev/null 2>&1; then
  chmod 600 "$original/keyring/supplier.ring"
  fail 'KEYRING_FILE_PERMISSION_REJECTION=FAIL.'
fi
chmod 600 "$original/keyring/supplier.ring"
record 'KEYRING_DIRECTORY_AND_FILE_PERMISSION_REJECTION=PASS'
bash "$manager" start "$original"
verify_private_runtime "$original" "$app_port"
for attempt in {1..60}; do
  if curl --fail --silent --show-error "http://127.0.0.1:$app_port/api/status" > "$root/status.json"; then break; fi
  (( attempt < 60 )) || fail 'Original app did not become healthy.'
  sleep 2
done
jq -e '.success == true and .data.register_enabled == false' "$root/status.json" >/dev/null || fail 'Original app registration is not closed.'
[[ $(jq -r '.data.version' "$root/status.json") == "commit-$expected_revision" && $(jq -r '.data.source_revision' "$root/status.json") == "$expected_revision" ]] || fail 'RUNTIME_BUILD_IDENTITY=FAIL.'
grep -R -Fq "commit-$expected_revision" "$frontend_dist" || fail 'FRONTEND_BUILD_VERSION=FAIL.'
record 'RUNTIME_BUILD_IDENTITY=PASS'
record 'FRONTEND_BUILD_VERSION=PASS'
run_root_acceptance "$original" initialize
record 'SYNTHETIC_ROOT_INITIALIZATION_AND_LOGIN=PASS'

original_project=$(state_project "$original")
credential_json="$root/root-credentials.json"
credential_owner=$(stat -c '%u:%g' "$credential_json")
docker_local run --rm --network "${original_project}_edge" --user "$credential_owner" --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$here/smoke.mjs:/fixture/smoke.mjs:ro" -v "$credential_json:/credentials/root.json:ro" \
  "$bun_image" bun /fixture/smoke.mjs create-managed-bailian /credentials/root.json >/dev/null || fail 'MANAGED_BAILIAN_API_CREATE=FAIL.'
[[ $(stat -c %a "$original/keyring") == 700 && $(stat -c %a "$original/keyring/supplier.ring") == 600 ]] || fail 'KEYRING_MODE=FAIL.'
db_password=$(sed -n 's/^PRIVATE_DB_PASSWORD=//p' "$original/.env")
credential_query="SELECT count(*) FROM supplier_credentials c JOIN channels ch ON ch.credential_ref = c.id WHERE c.provider = 'bailian' AND c.status = 'active' AND ch.name = 'r3-synthetic-bailian' AND ch.status <> 1 AND ch.key = ''"
credential_count=$(compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "$1"' sh "$credential_query")
[[ $credential_count == 1 ]] || fail 'MANAGED_CREDENTIAL_DATABASE_STATE=FAIL.'
envelope_query="SELECT count(*) FROM supplier_credential_versions WHERE envelope NOT LIKE '%r3-synthetic-only-not-a-provider-key%'"
envelope_safe=$(compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "$1"' sh "$envelope_query")
[[ $envelope_safe =~ ^[0-9]+$ && $envelope_safe -gt 0 ]] || fail 'CREDENTIAL_CIPHERTEXT=FAIL.'
record 'MANAGED_CREDENTIAL_API_CIPHERTEXT_DISABLED_CHANNEL=PASS'
docker_local run --rm --network "${original_project}_database" --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=$original/keyring,dst=/keys" \
  -e "DEPLOY_R3_DATABASE_URL=postgresql://suanjie:$db_password@db:5432/suanjie?sslmode=disable" \
  -e DEPLOY_R3_KEYRING_DIR=/keys "$credential_test_image" -test.run '^TestR3PostgresContainerManagedCredentialDecryptAndRotate$' -test.v || fail 'POSTGRES_CREDENTIAL_DECRYPT_OR_ROTATION=FAIL.'
record 'POSTGRES_CREDENTIAL_DECRYPT_AND_ACTIVE_KEK_ROTATION=PASS'
counter_before_restart=$(jq '[(.Keys // .keys // {})[]?.Counter] | add // 0' "$original/keyring/supplier.ring")
(( counter_before_restart > 0 )) || fail 'NONCE_COUNTER_PERSISTENCE=FAIL (no counter reservation occurred).'

marker=$(openssl rand -hex 16)
marker_sql="CREATE TABLE IF NOT EXISTS deploy_acceptance_marker (value text PRIMARY KEY); INSERT INTO deploy_acceptance_marker(value) VALUES ('$marker') ON CONFLICT DO NOTHING;"
compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -c "$1"' sh "$marker_sql" >/dev/null
app_volume="${original_project}_app-data"
db_volume="${original_project}_pg-data"
docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$app_volume:/data" --entrypoint /bin/bash "$pg_image" -eu -c 'printf "%s" "$1" > /data/.deploy-acceptance-marker' bash "$marker"
original_volumes=$(docker_local volume inspect --format '{{.Name}} {{.Mountpoint}}' "$app_volume" "$db_volume" | sort)
original_db_marker=$(compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT value FROM deploy_acceptance_marker"')
original_file_marker=$(docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges -v "$app_volume:/data:ro" --entrypoint /bin/bash "$pg_image" -eu -c 'cat /data/.deploy-acceptance-marker')

bash "$manager" stop-app "$original"
compose_state "$original" "$here/compose.yml" rm -f app >/dev/null
bash "$manager" start "$original"
for attempt in {1..60}; do
  if curl --fail --silent --show-error "http://127.0.0.1:$app_port/api/status" >/dev/null; then break; fi
  (( attempt < 60 )) || fail 'Recreated app did not become healthy.'
  sleep 2
done
counter_after_restart=$(jq '[(.Keys // .keys // {})[]?.Counter] | add // 0' "$original/keyring/supplier.ring")
[[ $counter_after_restart == "$counter_before_restart" ]] || fail 'NONCE_COUNTER_RESTART_PERSISTENCE=FAIL.'
record 'KEYRING_WRITABLE_MOUNT_NONCE_PERSISTENCE_AFTER_RESTART=PASS'
docker_local run --rm --network "${original_project}_database" --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=$original/keyring,dst=/keys" \
  -e "DEPLOY_R3_DATABASE_URL=postgresql://suanjie:$db_password@db:5432/suanjie?sslmode=disable" \
  -e DEPLOY_R3_KEYRING_DIR=/keys "$credential_test_image" -test.run '^TestR3PostgresContainerManagedCredentialDecryptAndRotate$' -test.v || fail 'POSTGRES_CREDENTIAL_DECRYPT_AFTER_RESTART=FAIL.'
record 'MANAGED_CREDENTIAL_DECRYPT_AFTER_APP_RESTART=PASS'
persisted_marker=$(compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT value FROM deploy_acceptance_marker"')
[[ $persisted_marker == "$marker" ]] || fail 'Database marker did not survive app recreation.'
file_marker=$(docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges -v "$app_volume:/data:ro" --entrypoint /bin/bash "$pg_image" -eu -c 'cat /data/.deploy-acceptance-marker')
[[ $file_marker == "$marker" ]] || fail 'App-data marker did not survive app recreation.'
[[ $(docker_local volume inspect --format '{{.Name}} {{.Mountpoint}}' "$app_volume" "$db_volume" | sort) == "$original_volumes" ]] || fail 'Original volume identities changed.'
record 'PERSISTENT_DATA_AFTER_APP_CONTAINER_RECREATION=PASS'

bash "$manager" stop-app "$original"
compose_state "$original" "$here/compose.yml" stop db >/dev/null
compose_state "$original" "$here/compose.yml" rm -f db >/dev/null
compose_state "$original" "$here/compose.yml" up -d --no-deps --wait --wait-timeout 120 db
bash "$manager" start "$original"
recreated_db_marker=$(compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT value FROM deploy_acceptance_marker"')
[[ $recreated_db_marker == "$marker" ]] || fail 'Database marker did not survive PostgreSQL container recreation.'
record 'POSTGRES_DATA_AFTER_CONTAINER_RECREATION=PASS'

bash "$manager" stop-app "$original"
backup_output=$(bash "$manager" backup "$original")
backup_path=$(sed -n 's/^Backup complete: \(.*\) (contains secrets; encrypt before transfer)$/\1/p' <<< "$backup_output")
[[ -n $backup_path && -d $backup_path && ! -L $backup_path ]] || fail 'Backup directory was not created.'
(cd "$backup_path" && sha256sum --check SHA256SUMS) >/dev/null || fail 'Backup checksums do not verify.'
wrong_key="$root/wrong-keyring-backup.key"
wrong_restore="$root/wrong-keyring-restore"
mkdir -m 700 "$wrong_restore"
openssl rand -out "$wrong_key" 32
chmod 600 "$wrong_key"
if docker_local run --rm --pull never --platform linux/amd64 --network none --read-only --cap-drop ALL --security-opt no-new-privileges --mount "type=bind,src=$wrong_restore,dst=/keys" --mount "type=bind,src=$backup_path,dst=/backup,readonly" --mount "type=bind,src=$wrong_key,dst=/run/secrets/wrong-key,readonly" --entrypoint /new-api "$candidate_image" ops keyring-restore --state /keys --key-backup /backup/supplier.ring.enc --key-file /run/secrets/wrong-key >/dev/null 2>&1; then
  fail 'KEYRING_WRONG_BACKUP_KEY_REJECTION=FAIL.'
fi
[[ ! -e $wrong_restore/supplier.ring ]] || fail 'KEYRING_WRONG_KEY_LEFT_PARTIAL_STATE=FAIL.'
cp "$backup_path/supplier.ring.enc" "$root/tampered-keyring-backup.enc"
printf x | dd of="$root/tampered-keyring-backup.enc" bs=1 seek=20 conv=notrunc status=none
if docker_local run --rm --pull never --platform linux/amd64 --network none --read-only --cap-drop ALL --security-opt no-new-privileges --mount "type=bind,src=$wrong_restore,dst=/keys" --mount "type=bind,src=$root,dst=/backup,readonly" --mount "type=bind,src=$PRIVATE_KEYRING_BACKUP_KEY,dst=/run/secrets/backup-key,readonly" --entrypoint /new-api "$candidate_image" ops keyring-restore --state /keys --key-backup /backup/tampered-keyring-backup.enc --key-file /run/secrets/backup-key >/dev/null 2>&1; then
  fail 'KEYRING_TAMPER_REJECTION=FAIL.'
fi
[[ ! -e $wrong_restore/supplier.ring ]] || fail 'KEYRING_TAMPER_LEFT_PARTIAL_STATE=FAIL.'
rmdir "$wrong_restore" || fail 'KEYRING_NEGATIVE_TEST_CLEANUP=FAIL.'
rm -f -- "$wrong_key" "$root/tampered-keyring-backup.enc" || fail 'KEYRING_NEGATIVE_TEST_CLEANUP=FAIL.'
record 'KEYRING_WRONG_KEY_TAMPER_AND_NO_PARTIAL_RESTORE=PASS'
age-keygen -o "$root/outer-age-key.txt" > /dev/null 2>&1 || fail 'AGE_KEYGEN=FAIL.'
chmod 600 "$root/outer-age-key.txt"
recipient=$(sed -n 's/^# public key: //p' "$root/outer-age-key.txt")
[[ $recipient =~ ^age1[0-9a-z]+$ ]] || fail 'AGE_RECIPIENT=FAIL.'
tar -C "$backup_path" -cf - . | age -r "$recipient" > "$root/full-backup.tar.age" || fail 'AGE_BACKUP_ENCRYPTION=FAIL.'
age -d -i "$root/outer-age-key.txt" "$root/full-backup.tar.age" | tar -tf - >/dev/null || fail 'AGE_BACKUP_DECRYPT_OR_INTEGRITY=FAIL.'
age -d -i "$root/outer-age-key.txt" "$root/full-backup.tar.age" | tar -xOf - ./versions.txt | grep -Fqx "SOURCE_REVISION=$expected_revision" || fail 'AGE_BACKUP_CONTENT_VALIDATION=FAIL.'
cp "$root/full-backup.tar.age" "$root/tampered-backup.tar.age"
printf x | dd of="$root/tampered-backup.tar.age" bs=1 seek=24 conv=notrunc status=none
if age -d -i "$root/outer-age-key.txt" "$root/tampered-backup.tar.age" >/dev/null 2>&1; then fail 'AGE_TAMPER_REJECTION=FAIL.'; fi
record 'AGE_OUTER_ENCRYPTION_DECRYPTION_AND_TAMPER_REJECTION=PASS'
bash "$manager" restart "$original"
original_volume_snapshot=$(docker_local volume inspect --format '{{.Name}} {{.Mountpoint}}' "$app_volume" "$db_volume" | sort)
bash "$manager" restore "$restored" "$backup_path" "$restore_port"
restored_project=$(state_project "$restored")
[[ $restored_project != "$original_project" ]] || fail 'Restore reused the original project.'
restored_marker=$(compose_state "$restored" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT value FROM deploy_acceptance_marker"')
[[ $restored_marker == "$marker" ]] || fail 'Database marker did not survive backup and restore.'
restored_app_volume="${restored_project}_app-data"
restored_file_marker=$(docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges -v "$restored_app_volume:/data:ro" --entrypoint /bin/bash "$pg_image" -eu -c 'cat /data/.deploy-acceptance-marker')
[[ $restored_file_marker == "$marker" ]] || fail 'App-data marker did not survive backup and restore.'
bash "$manager" start "$restored"
verify_private_runtime "$restored" "$restore_port"
for attempt in {1..60}; do
  if curl --fail --silent --show-error "http://127.0.0.1:$restore_port/api/status" > "$root/restored-status.json"; then break; fi
  (( attempt < 60 )) || fail 'Restored app did not become healthy.'
  sleep 2
done
jq -e '.success == true and .data.register_enabled == false' "$root/restored-status.json" >/dev/null || fail 'Restored app registration is not closed.'
[[ $(jq -r '.data.version' "$root/restored-status.json") == "commit-$expected_revision" && $(jq -r '.data.source_revision' "$root/restored-status.json") == "$expected_revision" ]] || fail 'RESTORED_BUILD_IDENTITY=FAIL.'
restored_db_password=$(sed -n 's/^PRIVATE_DB_PASSWORD=//p' "$restored/.env")
docker_local run --rm --network "${restored_project}_database" --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=$restored/keyring,dst=/keys" \
  -e "DEPLOY_R3_DATABASE_URL=postgresql://suanjie:$restored_db_password@db:5432/suanjie?sslmode=disable" \
  -e DEPLOY_R3_KEYRING_DIR=/keys "$credential_test_image" -test.run '^TestR3PostgresContainerManagedCredentialDecryptAndRotate$' -test.v || fail 'RESTORED_POSTGRES_CREDENTIAL_DECRYPT=FAIL.'
record 'RESTORED_MANAGED_CREDENTIAL_DECRYPT_AND_KEY_ROTATION=PASS'
run_root_acceptance "$restored" login
record 'RESTORED_ROOT_LOGIN_AND_PRIVATE_ACCESS_FLAGS=PASS'
restored_credential_count=$(compose_state "$restored" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "$1"' sh "$credential_query")
[[ $restored_credential_count == 1 ]] || fail 'RESTORED_MANAGED_CREDENTIAL_DATABASE_STATE=FAIL.'
record 'RESTORED_MANAGED_CHANNEL_AND_CIPHERTEXT=PASS'
original_db_marker_after_restore=$(compose_state "$original" "$here/compose.yml" exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT value FROM deploy_acceptance_marker"')
original_file_marker_after_restore=$(docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges -v "$app_volume:/data:ro" --entrypoint /bin/bash "$pg_image" -eu -c 'cat /data/.deploy-acceptance-marker')
[[ $original_db_marker_after_restore == "$original_db_marker" && $original_file_marker_after_restore == "$original_file_marker" ]] || fail 'Restore changed or lost original instance marker data.'
record 'ORIGINAL_INSTANCE_MARKERS_UNCHANGED_AFTER_RESTORE=PASS'
[[ $(docker_local volume inspect --format '{{.Name}} {{.Mountpoint}}' "$app_volume" "$db_volume" | sort) == "$original_volume_snapshot" ]] || fail 'Restore modified original volumes.'
record 'MANAGE_BACKUP_RESTORE_NEW_PROJECT_NEW_VOLUMES_AND_SYNTHETIC_DATA=PASS'

bash "$manager" stop-app "$restored"
docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$restored_app_volume:/data" --entrypoint /bin/bash "$pg_image" -eu -c '
    mkdir -p /data/logs
    printf expired > /data/logs/expired.log
    touch -d "31 days ago" /data/logs/expired.log
    printf recent > /data/logs/recent.log
    truncate -s 220200960 /data/logs/oversized.log
    touch -d "2 days ago" /data/logs/oversized.log
  '
bash "$manager" prune-logs "$restored"
docker_local run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$restored_app_volume:/data:ro" --entrypoint /bin/bash "$pg_image" -eu -c '
    [[ ! -e /data/logs/expired.log && -f /data/logs/recent.log ]]
    bytes=$(du -sb /data/logs | cut -f1)
    (( bytes <= 209715200 ))
  '
record 'PERSISTENT_LOG_MAINTENANCE_30D_AND_200MIB=PASS (manual; not a continuous quota)'

git -C "$repo" worktree add --quiet --detach "$legacy_worktree" "$legacy_tool_revision" || fail 'LEGACY_TOOL_WORKTREE=FAIL.'
chmod 644 "$legacy_worktree/deploy/private/init-db.sql" || fail 'LEGACY_TOOL_ASSET_PERMISSIONS=FAIL.'
legacy_manager="$legacy_worktree/deploy/private/manage.sh"
bash "$legacy_manager" import
bash "$legacy_manager" init "$legacy" "$pg_image" 39131
bash "$legacy_manager" start "$legacy"
verify_private_runtime "$legacy" 39131
for attempt in {1..60}; do
  if curl --fail --silent --show-error http://127.0.0.1:39131/api/status > "$root/legacy-status.json"; then break; fi
  (( attempt < 60 )) || fail 'Legacy app did not become healthy.'
  sleep 2
done
run_root_acceptance "$legacy" initialize
legacy_project=$(state_project "$legacy")
legacy_credential_owner=$(stat -c '%u:%g' "$root/root-credentials.json")
docker_local run --rm --network "${legacy_project}_edge" --user "$legacy_credential_owner" --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$here/smoke.mjs:/fixture/smoke.mjs:ro" -v "$root/root-credentials.json:/credentials/root.json:ro" \
  "$bun_image" bun /fixture/smoke.mjs create-legacy-state /credentials/root.json >/dev/null || fail 'LEGACY_SYNTHETIC_DATA_CREATE=FAIL.'
bash "$legacy_manager" stop-app "$legacy"
legacy_backup_output=$(bash "$legacy_manager" backup "$legacy")
legacy_backup=$(sed -n 's/^Backup complete: \(.*\) (contains secrets; encrypt before transfer)$/\1/p' <<< "$legacy_backup_output")
[[ -n $legacy_backup && $(wc -l < "$legacy_backup/versions.txt") == 5 && ! -e $legacy_backup/supplier.ring.enc ]] || fail 'LEGACY_BACKUP_FORMAT=FAIL.'
grep -Fqx "SOURCE_REVISION=$legacy_source_revision" "$legacy_backup/versions.txt" || fail 'LEGACY_BACKUP_SOURCE_IDENTITY=FAIL.'
grep -Fqx "DEPLOY_TOOL_REVISION=$legacy_tool_revision" "$legacy_backup/versions.txt" || fail 'LEGACY_BACKUP_TOOL_IDENTITY=FAIL.'
bash "$manager" restore "$legacy_restored" "$legacy_backup" 39132
bash "$manager" start "$legacy_restored"
for attempt in {1..60}; do
  if curl --fail --silent --show-error http://127.0.0.1:39132/api/status > "$root/legacy-status.json"; then break; fi
  (( attempt < 60 )) || fail 'Legacy restored app did not become healthy.'
  sleep 2
done
jq -e '.success == true and .data.register_enabled == false' "$root/legacy-status.json" >/dev/null || fail 'LEGACY_EMPTY_KEYRING_RESTORE=FAIL.'
[[ -f $legacy_restored/keyring/supplier.ring && $(stat -c %a "$legacy_restored/keyring") == 700 && $(stat -c %a "$legacy_restored/keyring/supplier.ring") == 600 ]] || fail 'LEGACY_KEYRING_INITIALIZATION=FAIL.'
legacy_restored_owner=$(stat -c '%u:%g' "$root/root-credentials.json")
docker_local run --rm --network "$(state_project "$legacy_restored")_edge" --user "$legacy_restored_owner" --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$here/smoke.mjs:/fixture/smoke.mjs:ro" -v "$root/root-credentials.json:/credentials/root.json:ro" \
  "$bun_image" bun /fixture/smoke.mjs verify-r3-legacy-restored /credentials/root.json >/dev/null || fail 'LEGACY_APP_DATA_UPGRADE=FAIL.'
record 'LEGACY_OLD_TOOL_BACKUP_TO_CANDIDATE_IMAGE_UPGRADE=PASS'
