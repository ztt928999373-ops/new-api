#!/usr/bin/env bash
set +x
set -euo pipefail
umask 077
export LC_ALL=C

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
repo=$(git -C "$here" rev-parse --show-toplevel)
revision=fe93204679e85566a965cb452f165089f814e008
image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:48b24819d54e2a1d0d31486978ddaffe9cdc6e6b4aec28ffdb514f30dcc39d64'
config_digest='sha256:3e40965f507e189dba61faba396c72e3e671a9cfadfda80f21878e401037c1d2'
legacy_source_revision=7153f13d25a9573e7c782c3646cac8f2b5c0e4f1
legacy_tool_revision=11dedba961ad6bf6769ca278086e8a49568bc75f
legacy_image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:d84c16f373bf4c40473b2d86aeac11f3223cdf90d7814e114ae2116d8a7eabc0'
legacy_manifest_digest=sha256:d84c16f373bf4c40473b2d86aeac11f3223cdf90d7814e114ae2116d8a7eabc0
legacy_config_digest=sha256:767c7469efb6379e98a932df07da075ff51eda164efddc57802c8fe69fcfd237
historic_source_revision=bc610398bc61fb5822399bd357ff8fb8488b9be6
historic_tool_revision=853ce7c757ca8c8b25445db2dbd49b797be46db5
historic_image='ghcr.io/ztt928999373-ops/suanjie-api@sha256:78d938a85610ee99849ddb21696688924437801c29b56741eae90baf5e105c4c'
historic_manifest_digest=sha256:78d938a85610ee99849ddb21696688924437801c29b56741eae90baf5e105c4c
historic_config_digest=sha256:d3f249518a8820895b11d182823fdba450efcfaed754ca20e4969caf9784b3c5
manifest_digest=${image##*@}
tool_revision=$(git -C "$repo" rev-parse HEAD)
source_url=https://github.com/ztt928999373-ops/new-api
runtime_image_id=
unset DOCKER_CONTEXT DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH
unset PRIVATE_PROJECT PRIVATE_POSTGRES_IMAGE PRIVATE_PORT PRIVATE_DB_ADMIN_PASSWORD PRIVATE_DB_PASSWORD PRIVATE_SESSION_SECRET PRIVATE_CRYPTO_SECRET
unset COMPOSE_PROFILES COMPOSE_REMOVE_ORPHANS COMPOSE_ENV_FILES
export COMPOSE_DISABLE_ENV_FILE=1

die() { echo "$*" >&2; exit 1; }
docker_local() { docker --host unix:///var/run/docker.sock "$@"; }

check_keyring_backup_key() {
	local key_file=${PRIVATE_KEYRING_BACKUP_KEY:-} key_real
	[[ $key_file == /* && -f $key_file && ! -L $key_file && -O $key_file && $(stat -c %a "$key_file") == 600 && $(stat -c %s "$key_file") == 32 ]] \
        || die 'Set PRIVATE_KEYRING_BACKUP_KEY to an owner-only 32-byte key file (0600), stored outside deployment and backup directories.'
	key_real=$(realpath -e -- "$key_file")
	[[ $key_real != "$repo"/* && $key_real != "$state"/* && ( -z ${backup:-} || $key_real != "$backup"/* ) ]] \
		|| die 'Keep the keyring backup key outside the source tree, deployment state and backup directories.'
}

run_keyring_backup() {
    local mode=$1 ring_dir=$2 backup_dir=$3
    check_keyring_backup_key
    docker_local run --rm --pull never --platform linux/amd64 --network none --read-only \
        --cap-drop ALL --security-opt no-new-privileges \
        --mount "type=bind,src=$ring_dir,dst=/keys" \
        --mount "type=bind,src=$backup_dir,dst=/backup" \
        --mount "type=bind,src=$PRIVATE_KEYRING_BACKUP_KEY,dst=/run/secrets/keyring-backup-key,readonly" \
        --entrypoint /new-api "$image" ops "keyring-$mode" --state /keys \
        --key-backup /backup/supplier.ring.enc --key-file /run/secrets/keyring-backup-key
}

check_docker() {
    [[ $(uname -s):$(uname -m) == Linux:x86_64 ]] || die 'Linux amd64 required.'
    local engine compose_version
    engine=$(docker_local version --format '{{.Server.Version}}')
    compose_version=$(docker_local compose version --short)
    compose_version=${compose_version#v}
    [[ $engine =~ ^([0-9]+)\. ]] && (( BASH_REMATCH[1] >= 28 )) || die 'Docker Engine 28 or later required.'
    [[ $compose_version =~ ^([0-9]+)\.([0-9]+)\. ]] && (( BASH_REMATCH[1] > 2 || (BASH_REMATCH[1] == 2 && BASH_REMATCH[2] >= 24) )) || die 'Compose 2.24.4 or later required.'
    if [[ $compose_version =~ ^2\.24\.([0-9]+) ]] && (( BASH_REMATCH[1] < 4 )); then
        die 'Compose 2.24.4 or later required.'
    fi
}

verify_image() {
    local ref=$1 inspect manifest manifest_sha actual file expected
    [[ $ref == "$image" ]] || die 'Application image reference is not the reviewed digest.'
    if ! manifest=$(docker_local buildx imagetools inspect --raw "$ref" 2>/dev/null); then
        die 'Could not read the pinned OCI manifest from the registry.'
    fi
    manifest_sha=$(printf '%s' "$manifest" | sha256sum)
    [[ ${manifest_sha%% *} == "${manifest_digest#sha256:}" ]] || die 'Registry manifest bytes do not match the pinned manifest digest.'
    jq -e --arg config "$config_digest" '
        .schemaVersion == 2 and
        (.mediaType == "application/vnd.oci.image.manifest.v1+json" or
         .mediaType == "application/vnd.docker.distribution.manifest.v2+json") and
        .config.digest == $config and
        (.layers | type == "array")
    ' <<<"$manifest" >/dev/null || die 'Pinned manifest does not reference the reviewed config digest.'

    if ! inspect=$(docker_local image inspect "$ref"); then
        die 'Could not inspect the pulled application image.'
    fi
    runtime_image_id=$(jq -er \
        --arg image "$image" \
        --arg manifest "$manifest_digest" \
        --arg config "$config_digest" \
        --arg revision "$revision" \
        --arg source "$source_url" \
        'if length == 1 and
         (.[0].Id == $manifest or .[0].Id == $config) and
         ((.[0].Descriptor == null) or
          (.[0].Descriptor.digest == $manifest and
           (.[0].Descriptor.mediaType == "application/vnd.oci.image.manifest.v1+json" or
            .[0].Descriptor.mediaType == "application/vnd.docker.distribution.manifest.v2+json"))) and
         (.[0].RepoDigests | type == "array" and index($image) != null) and
         .[0].Os == "linux" and .[0].Architecture == "amd64" and
         .[0].Config.Labels["org.opencontainers.image.revision"] == $revision and
         .[0].Config.Labels["org.opencontainers.image.source"] == $source and
         .[0].Config.Labels["org.opencontainers.image.licenses"] == "AGPL-3.0-only" and
         .[0].Config.Entrypoint == ["/new-api"]
         then .[0].Id else empty end' <<<"$inspect") \
        || die 'Pulled image identity does not match the approved manifest, platform, or source.'
    for file in LICENSE NOTICE THIRD-PARTY-LICENSES.md; do
        expected=$(git -C "$repo" cat-file blob "$revision:$file" | sha256sum)
        actual=$(docker_local run --rm --pull never --platform linux/amd64 --network none --read-only --cap-drop ALL --entrypoint sha256sum "$ref" "/licenses/$file")
        [[ ${actual%% *} == "${expected%% *}" ]] || die "Image license checksum mismatch: $file"
    done
}

approved_runtime_image_id() {
    [[ $1 == "$config_digest" || $1 == "$manifest_digest" ]]
}

approved_legacy_runtime_image_id() {
    [[ $1 == "$legacy_config_digest" || $1 == "$legacy_manifest_digest" ||
       $1 == "$historic_config_digest" || $1 == "$historic_manifest_digest" ]]
}

validate_pg() {
    [[ $1 =~ ^(docker\.io/library/)?postgres:17\.(0|[1-9][0-9]{0,2})-bookworm@sha256:[0-9a-f]{64}$ ]] || die 'Provide an official postgres:17.MINOR-bookworm@sha256:<verified digest> reference.'
}

validate_port() {
    [[ $1 =~ ^[1-9][0-9]{3,4}$ ]] && (( $1 >= 1024 && $1 <= 65535 )) || die 'Invalid local port.'
}

new_state() {
    local mode=$1 pg=$2 port=$3 name value project_suffix
    validate_pg "$pg"
    validate_port "$port"
    project_suffix=$(openssl rand -hex 8)
    mkdir -m 700 -- "$state" || die 'State directory must be new.'
    {
        printf 'PRIVATE_PROJECT=suanjie-%s-%s\n' "$mode" "$project_suffix"
        printf 'PRIVATE_POSTGRES_IMAGE=%s\nPRIVATE_PORT=%s\n' "$pg" "$port"
        printf 'PRIVATE_BAILIAN_ALLOWED_MODELS=qwen3.7-flash-2026-07-15,qwen4-max\n'
        printf 'PRIVATE_BAILIAN_BASE_URL=https://dashscope.aliyuncs.com\n'
        for name in DB_ADMIN_PASSWORD DB_PASSWORD SESSION_SECRET CRYPTO_SECRET; do
            value=$(openssl rand -hex 32)
            [[ $value =~ ^[0-9a-f]{64}$ ]] || die 'Could not generate a secret.'
            printf 'PRIVATE_%s=%s\n' "$name" "$value"
        done
    } > "$state/.env"
    mkdir -m 700 -- "$state/keyring"
    docker_local run --rm --pull never --platform linux/amd64 --network none --read-only \
        --cap-drop ALL --security-opt no-new-privileges \
        --mount "type=bind,src=$state/keyring,dst=/keys" \
        --entrypoint /new-api "$image" ops keyring-init --state /keys >/dev/null \
        || die 'Could not initialize the private supplier keyring.'
}

load_state() {
    local envfile=$1 line key val secret allowed_models
    local -A entries=() seen_secrets=()

    [[ -f $envfile && ! -L $envfile && -O $envfile && $(stat -c %a "$envfile") == 600 ]] || die 'Private .env must be an owner-only regular file (0600).'
    while IFS= read -r line || [[ -n $line ]]; do
        [[ $line =~ ^(PRIVATE_[A-Z_]+)=([0-9a-zA-Z./:@,-]+)$ ]] || die 'Invalid private state format.'
        key=${BASH_REMATCH[1]} val=${BASH_REMATCH[2]}
        [[ ! -v entries[$key] ]] || die 'Duplicate private state field.'
        entries[$key]=$val
    done < "$envfile"
    [[ ${#entries[@]} -ge 7 && ${#entries[@]} -le 9 ]] || die 'Incomplete private state.'
    project=${entries[PRIVATE_PROJECT]:-}
    pg_image=${entries[PRIVATE_POSTGRES_IMAGE]:-}
    [[ $project =~ ^suanjie-(private|smoke)-[0-9a-f]{16}$ ]] || die 'Unexpected project name.'
    validate_pg "$pg_image"
    validate_port "${entries[PRIVATE_PORT]:-}"
    allowed_models=${entries[PRIVATE_BAILIAN_ALLOWED_MODELS]:-qwen3.7-flash-2026-07-15,qwen4-max}
    [[ $allowed_models =~ ^[a-z0-9._-]+(,[a-z0-9._-]+)*$ ]] || die 'Invalid managed Bailian model allowlist.'
    bailian_base_url=${entries[PRIVATE_BAILIAN_BASE_URL]:-https://dashscope.aliyuncs.com}
    [[ $bailian_base_url == https://dashscope.aliyuncs.com ||
       $bailian_base_url =~ ^https://ws-[a-z0-9]{16}\.cn-beijing\.maas\.aliyuncs\.com/compatible-mode/v1$ ]] || die 'Invalid managed Bailian instance endpoint.'
    for key in DB_ADMIN_PASSWORD DB_PASSWORD SESSION_SECRET CRYPTO_SECRET; do
        secret=${entries[PRIVATE_$key]:-}
        [[ $secret =~ ^[0-9a-f]{64}$ && ! -v seen_secrets[$secret] ]] || die 'Invalid or reused secret in private state.'
        seen_secrets[$secret]=1
    done
}

compose() {
    docker_local compose --env-file "$state/.env" -p "$project" -f "$here/compose.yml" "${overlay[@]}" "$@"
}

check_app_image() {
    verify_image "$image"
}

validate_plan() {
    local mode=$1 path permissions rendered violations
    local -a assets=(init-db.sql)
    if [[ $mode == smoke ]]; then assets+=(smoke.mjs); fi
    for path in "${assets[@]}"; do
        [[ -f $here/$path && ! -L $here/$path ]] || die "Missing or linked container asset: $path"
        permissions=$(stat -c %a "$here/$path")
        (( 8#$permissions & 4 )) || die "Non-secret container asset must be readable by its container user: $path"
    done
    [[ -d $PRIVATE_KEYRING_DIR && ! -L $PRIVATE_KEYRING_DIR && -O $PRIVATE_KEYRING_DIR && $(stat -c %a "$PRIVATE_KEYRING_DIR") == 700 &&
       -f $PRIVATE_KEYRING_DIR/supplier.ring && ! -L $PRIVATE_KEYRING_DIR/supplier.ring && -O $PRIVATE_KEYRING_DIR/supplier.ring && $(stat -c %a "$PRIVATE_KEYRING_DIR/supplier.ring") == 600 ]] || die 'Supplier keyring directory/file permissions must be 0700/0600.'
    # Never print rendered Compose JSON because it contains interpolated secrets.
    rendered=$(compose config --format json) || die 'Could not render the private Compose plan.'
    violations=$(jq -r --arg mode "$mode" --arg keyring "$PRIVATE_KEYRING_DIR" --arg bailian "$bailian_base_url" '
        [
            {name:"database_internal", ok:(.networks.database.internal == true)},
            {name:"database_isolated_gateway", ok:(.networks.database.driver_opts["com.docker.network.bridge.gateway_mode_ipv4"] == "isolated")},
            {name:"database_network_membership", ok:((.services.db.networks | keys) == ["database"])},
            {name:"database_host_ports_absent", ok:((.services.db.ports // []) == [])},
            {name:"keyring_path", ok:(.services.app.environment.SUPPLIER_CREDENTIAL_KEYRING_PATH == "/run/credentials/supplier.ring")},
            {name:"keyring_environment", ok:(.services.app.environment.SUPPLIER_CREDENTIAL_ENVIRONMENT == "production")},
            {name:"bailian_endpoint", ok:(.services.app.environment.BAILIAN_BASE_URL == $bailian)},
            {name:"app_read_only", ok:(.services.app.read_only == true)},
            {name:"app_capabilities_dropped", ok:(.services.app.cap_drop == ["ALL"])},
            {name:"no_new_privileges", ok:(.services.app.security_opt | any(. == "no-new-privileges:true"))},
            {name:"writable_private_keyring_mount", ok:(.services.app.volumes | any(.type == "bind" and .source == $keyring and .target == "/run/credentials" and ((.read_only // false) == false)))},
            {name:"redis_disabled", ok:(.services.app.environment.REDIS_CONN_STRING == "")},
            {name:"batch_updates_disabled", ok:(.services.app.environment.BATCH_UPDATE_ENABLED == "false")},
            {name:"secure_cookie_disabled_for_ssh_tunnel", ok:(.services.app.environment.SESSION_COOKIE_SECURE == "false")},
            (if $mode == "smoke" then {name:"smoke_services", ok:((.services | keys) == ["app", "db", "mock"])} else {name:"private_services", ok:((.services | keys) == ["app", "db"])} end),
            (if $mode == "smoke" then {name:"smoke_app_network", ok:((.services.app.networks | keys) == ["database"])} else {name:"private_app_networks", ok:((.services.app.networks | keys) == ["database", "edge"])} end),
            (if $mode == "smoke" then {name:"smoke_mock_network", ok:((.services.mock.networks | keys) == ["database"])} else {name:"private_loopback_port", ok:((.services.app.ports | length) == 1 and .services.app.ports[0].host_ip == "127.0.0.1" and .services.app.ports[0].target == 3000)} end),
            (if $mode == "smoke" then {name:"smoke_ports_absent", ok:((.services.app.ports // []) == [] and (.services.mock.ports // []) == [])} else {name:"private_app_port_present", ok:((.services.app.ports | length) == 1)} end)
        ] | map(select(.ok != true) | .name) | .[]
    ' <<<"$rendered") || die 'Could not inspect the private Compose plan.'
    if [[ -n $violations ]]; then
        printf 'Compose contract mismatch: %s\n' "$violations" >&2
        die 'Rendered Compose plan violates the private network or configuration contract.'
    fi
}

check_pg17() {
    local version minor=${pg_image#*postgres:17.}
    version=$(compose exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SHOW server_version_num"')
    minor=${minor%%-*}
    [[ $version =~ ^17[0-9]{4}$ ]] && (( 10#$version == 170000 + 10#$minor )) || die 'Running PostgreSQL version does not match the pinned tag.'
    echo "PG_SERVER_VERSION_NUM=$version"
}

ensure_legacy_state_has_no_managed_credentials() {
    local column_count credential_count
    column_count=$(compose exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = '\''channels'\'' AND column_name = '\''credential_ref'\''"') \
        || die 'Could not verify legacy managed-credential state.'
    [[ $column_count =~ ^[01]$ ]] || die 'Could not verify legacy managed-credential state.'
    [[ $column_count == 0 ]] && return 0
    credential_count=$(compose exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec psql -X -w -h 127.0.0.1 -U suanjie -d suanjie -Atqc "SELECT count(*) FROM channels WHERE credential_ref <> '\'''\''"') \
        || die 'Could not verify legacy managed-credential state.'
    [[ $credential_count =~ ^[0-9]+$ ]] || die 'Could not verify legacy managed-credential state.'
    [[ $credential_count == 0 ]] || die 'Supplier keyring is missing while managed credentials are referenced; refusing an incomplete backup.'
}

require_fresh_project() {
    local containers volumes networks
    containers=$(docker_local ps -aq --filter "label=com.docker.compose.project=$project")
    volumes=$(docker_local volume ls -q --filter "label=com.docker.compose.project=$project")
    networks=$(docker_local network ls -q --filter "label=com.docker.compose.project=$project")
    [[ -z $containers && -z $volumes && -z $networks ]] || die 'Project already has Docker resources.'
}

action=${1:-}
case $action in
    build)
        die 'Cold builds are disabled for this deployment target; import the reviewed GHCR digest instead.' ;;
    import)
        check_docker
        [[ $(git -C "$repo" rev-parse --verify "$revision^{commit}") == "$revision" ]] || die 'Required source object not found.'
        [[ $# == 1 ]] || die 'Usage: manage.sh import'
        docker_local pull --platform linux/amd64 "$image"
        verify_image "$image"
        printf 'IMAGE_SOURCE_SHA=%s\nIMAGE_MANIFEST_DIGEST=%s\nIMAGE_CONFIG_DIGEST=%s\nIMAGE_RUNTIME_ID=%s\nDEPLOY_TOOL_SHA=%s\n' \
            "$revision" "$manifest_digest" "$config_digest" "$runtime_image_id" "$tool_revision"
        exit 0 ;;
    init|smoke|start|status|stop|stop-app|restart|backup|restore|prune-logs) ;;
    *) die 'Usage: manage.sh import | init STATE PG_DIGEST [PORT] | smoke NEW_STATE PG_DIGEST | start/status/stop/stop-app/restart/prune-logs STATE | backup STATE | restore NEW_STATE TRUSTED_BACKUP [PORT]' ;;
esac

[[ ${2:-} == /* ]] || die 'An absolute private state path is required.'
state=$(realpath -m -- "$2")
[[ $state != / && $state != "$repo" && $state != "$repo"/* ]] || die 'Keep private state outside the source tree.'
check_docker
overlay=()
case $action in
    init|smoke)
        [[ $# -ge 3 && $# -le 4 ]] || die 'Supply new state path and approved PostgreSQL reference.'
        mode=private
        [[ $action != smoke ]] || mode=smoke
        check_app_image
        new_state "$mode" "$3" "${4:-3000}"
        ;;
    restore)
        [[ $# -ge 3 && $# -le 4 && $3 == /* ]] || die 'Provide an absolute trusted backup path and optional port.'
        backup=$(realpath -e -- "$3")
        [[ -d $backup && -O $backup && $(stat -c %a "$backup") == 700 ]] || die 'Backup must be in an owner-only directory.'
        [[ ! -e $state && ! -L $state ]] || die 'Restore requires a new state directory.'
        load_state "$backup/secrets.env"
        [[ $project == suanjie-private-* ]] || die 'Not a private deployment backup.'
        validate_port "${4:-3000}"
        verify_image "$image"
        for file in database.dump app-data.tar secrets.env versions.txt SHA256SUMS; do
            [[ -f $backup/$file && ! -L $backup/$file && -O $backup/$file && $(stat -c %a "$backup/$file") == 600 ]] || die 'Backup file is missing or not owner-only.'
        done
        version_count=$(wc -l < "$backup/versions.txt")
        [[ $version_count == 5 || $version_count == 7 ]] || die 'Backup version manifest has an invalid line count.'
        mapfile -t backup_version_lines < "$backup/versions.txt"
        legacy_backup=false
        if [[ ( $version_count == 5 || $version_count == 7 ) &&
              ${backup_version_lines[0]} == "SOURCE_REVISION=$legacy_source_revision" &&
              ${backup_version_lines[1]} == "APP_IMAGE_REF=$legacy_image" &&
              ${backup_version_lines[2]} == "DEPLOY_TOOL_REVISION=$legacy_tool_revision" &&
              ${backup_version_lines[3]} == "POSTGRES_IMAGE=$pg_image" &&
              ${backup_version_lines[4]} =~ ^APP_IMAGE_ID=(sha256:[0-9a-f]{64})$ ]]; then
            legacy_backup=true
        elif [[ $version_count == 5 &&
                ${backup_version_lines[0]} == "SOURCE_REVISION=$historic_source_revision" &&
                ${backup_version_lines[1]} == "APP_IMAGE_REF=$historic_image" &&
                ${backup_version_lines[2]} == "DEPLOY_TOOL_REVISION=$historic_tool_revision" &&
                ${backup_version_lines[3]} == "POSTGRES_IMAGE=$pg_image" &&
                ${backup_version_lines[4]} =~ ^APP_IMAGE_ID=(sha256:[0-9a-f]{64})$ ]]; then
            legacy_backup=true
        elif [[ ${backup_version_lines[0]} == "SOURCE_REVISION=$revision" &&
                ${backup_version_lines[1]} == "APP_IMAGE_REF=$image" &&
                ${backup_version_lines[2]} =~ ^DEPLOY_TOOL_REVISION=[0-9a-f]{40}$ &&
                ${backup_version_lines[3]} == "POSTGRES_IMAGE=$pg_image" &&
                ${backup_version_lines[4]} =~ ^APP_IMAGE_ID=(sha256:[0-9a-f]{64})$ ]]; then
            legacy_backup=false
        else
            die 'Backup requires a current or specifically approved legacy deployment identity.'
        fi
        if [[ $version_count == 7 ]]; then
            expected_config_digest=$config_digest
            [[ $legacy_backup == false ]] || expected_config_digest=$legacy_config_digest
            [[ ${backup_version_lines[5]} == 'KEYRING_BACKUP_FORMAT=1' &&
               ${backup_version_lines[6]} == "APP_CONFIG_DIGEST=$expected_config_digest" ]] || die 'Backup keyring or application config identity is invalid.'
            [[ -f $backup/supplier.ring.enc && ! -L $backup/supplier.ring.enc && -O $backup/supplier.ring.enc && $(stat -c %a "$backup/supplier.ring.enc") == 600 ]] || die 'Encrypted keyring backup is missing or not owner-only.'
            check_keyring_backup_key
        fi
        if [[ $legacy_backup == true ]]; then
            approved_legacy_runtime_image_id "${backup_version_lines[4]#APP_IMAGE_ID=}" || die 'Backup image ID is not an approved legacy runtime identity.'
        else
            approved_runtime_image_id "${backup_version_lines[4]#APP_IMAGE_ID=}" || die 'Backup image ID is not an approved runtime identity for the pinned manifest.'
        fi
        # Recompute only the fixed files, rather than opening arbitrary paths from a manifest.
        backup_files=(database.dump app-data.tar secrets.env versions.txt)
        [[ $version_count != 7 ]] || backup_files+=(supplier.ring.enc)
        backup_checksums=$(cd -- "$backup"; sha256sum "${backup_files[@]}")
        [[ $backup_checksums == "$(cat "$backup/SHA256SUMS")" ]] || die 'Backup checksums do not match.'
        suffix=$(openssl rand -hex 8)
        mkdir -m 700 -- "$state"
        sed -e "s/^PRIVATE_PROJECT=.*/PRIVATE_PROJECT=suanjie-private-$suffix/" \
            -e "s/^PRIVATE_PORT=.*/PRIVATE_PORT=${4:-3000}/" "$backup/secrets.env" > "$state/.env"
        mkdir -m 700 -- "$state/keyring"
        ;;
    *) [[ $# == 2 ]] || die 'Expected only the private state path.' ;;
esac
[[ -d $state && ! -L $state && -O $state && $(stat -c %a "$state") == 700 ]] || die 'State must be an owner-only directory (0700).'
PRIVATE_KEYRING_DIR="$state/keyring"
export PRIVATE_KEYRING_DIR
if [[ $action == restore ]]; then
	if [[ ${version_count:-0} == 7 ]]; then
		run_keyring_backup restore "$state/keyring" "$backup"
	else
		docker_local run --rm --pull never --platform linux/amd64 --network none --read-only \
			--cap-drop ALL --security-opt no-new-privileges \
			--mount "type=bind,src=$state/keyring,dst=/keys" \
			--entrypoint /new-api "$image" ops keyring-init --state /keys >/dev/null \
			|| die 'Could not initialize an empty keyring for a legacy backup.'
	fi
fi
exec 9< "$state"
flock -n 9 || die 'Another operation is using this state.'
load_state "$state/.env"

if [[ $action == smoke ]]; then
    overlay=(-f "$here/compose.smoke.yml")
    verify_image "$image"
    validate_plan smoke
    require_fresh_project
    compose pull db mock
    cleanup_smoke() {
        local rc=$? cleanup_rc=0 containers volumes networks failed_app
        trap - EXIT
        if (( rc != 0 )); then
            failed_app=$(compose ps --all -q app) || cleanup_rc=1
            if [[ -n $failed_app ]]; then
                printf 'SMOKE_APP_LOG_REDACTED_BEGIN\n' >&2
                docker_local logs --tail 30 "$failed_app" 2>&1 | sed -E 's/(password|secret|token|api[_-]?key|authorization|credential)([=: ]+)[^[:space:]]+/\1\2<redacted>/Ig; s/Bearer[[:space:]]+[^[:space:]]+/Bearer <redacted>/Ig; s/sk-[A-Za-z0-9_-]{8,}/<redacted>/g; s/[[:xdigit:]]{32,}/<redacted>/g'
                printf 'SMOKE_APP_LOG_REDACTED_END\n' >&2
                printf 'SMOKE_KEYRING_MOUNT_METADATA_BEGIN\n' >&2
                docker_local inspect --format '{{json .Config.User}} {{json .Mounts}}' "$failed_app" | sed -E 's#("Source":")[^"]+#\1<path>#g' >&2 || cleanup_rc=1
                stat -c 'keyring_directory mode=%a uid=%u gid=%g; file mode=%a uid=%u gid=%g size=%s' "$PRIVATE_KEYRING_DIR" "$PRIVATE_KEYRING_DIR/supplier.ring" >&2 || cleanup_rc=1
                if docker_local run --rm --pull never --platform linux/amd64 --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
                    --mount "type=bind,src=$PRIVATE_KEYRING_DIR,dst=/keys" --entrypoint /new-api "$image" ops keyring-check --state /keys >/dev/null 2>&1; then
                    echo 'SMOKE_KEYRING_CHECK=PASS' >&2
                else
                    echo 'SMOKE_KEYRING_CHECK=FAIL' >&2
                fi
                printf 'SMOKE_KEYRING_MOUNT_METADATA_END\n' >&2
            fi
        fi
        if ! compose down --volumes; then
            echo "Smoke cleanup failed for $project; inspect only this synthetic project." >&2
            cleanup_rc=1
        fi
        containers=$(docker_local ps -aq --filter "label=com.docker.compose.project=$project") || cleanup_rc=1
        volumes=$(docker_local volume ls -q --filter "label=com.docker.compose.project=$project") || cleanup_rc=1
        networks=$(docker_local network ls -q --filter "label=com.docker.compose.project=$project") || cleanup_rc=1
        [[ -z $containers && -z $volumes && -z $networks ]] || cleanup_rc=1
        if (( cleanup_rc == 0 )); then
            [[ -f $state/.env && ! -L $state/.env && -d $state/keyring && ! -L $state/keyring && -O $state/keyring && $(stat -c %a "$state/keyring") == 700 &&
                -f $state/keyring/supplier.ring && ! -L $state/keyring/supplier.ring && -O $state/keyring/supplier.ring && $(stat -c %a "$state/keyring/supplier.ring") == 600 &&
                $(find "$state" -mindepth 1 -maxdepth 1 -print | wc -l) -eq 2 &&
                $(find "$state/keyring" -mindepth 1 -maxdepth 1 -print | wc -l) -eq 1 ]] || cleanup_rc=1
            if (( cleanup_rc == 0 )); then
                rm -f -- "$state/keyring/supplier.ring" || cleanup_rc=1
                rmdir -- "$state/keyring" || cleanup_rc=1
                rm -f -- "$state/.env" || cleanup_rc=1
                rmdir -- "$state" || cleanup_rc=1
            fi
        fi
        [[ ! -e $state/.env && ! -e $state ]] || cleanup_rc=1
        if (( cleanup_rc == 0 )); then
            echo 'SMOKE_RESOURCE_CLEANUP=PASS'
        else
            echo 'SMOKE_RESOURCE_CLEANUP=FAIL' >&2
        fi
        if (( rc == 0 && cleanup_rc == 0 )); then echo 'SMOKE=PASS (synthetic PostgreSQL 17 only)'; else (( rc != 0 )) || rc=1; fi
        exit "$rc"
    }
    trap cleanup_smoke EXIT
    compose up -d --no-build --pull never --wait --wait-timeout 120 db
    check_pg17
    compose up -d --no-build --pull never --wait --wait-timeout 180
    app_id=$(compose ps -q app)
    db_id=$(compose ps -q db)
    mock_id=$(compose ps -q mock)
    for id in "$app_id" "$db_id" "$mock_id"; do
        [[ -n $id ]] || die 'SMOKE_CONTAINER_TOPOLOGY=FAIL (missing container).'
        docker_local inspect "$id" | jq -e --arg network "${project}_database" '
            length == 1 and
            ((.[0].HostConfig.PortBindings // {}) | length) == 0 and
            (.[0].NetworkSettings.Networks | keys) == [$network]
        ' >/dev/null || die 'SMOKE_CONTAINER_TOPOLOGY=FAIL (ports or network attachment mismatch).'
    done
    docker_local network inspect "${project}_database" | jq -e --arg name "${project}_database" '
        length == 1 and .[0].Name == $name and .[0].Internal == true and
        .[0].Options["com.docker.network.bridge.gateway_mode_ipv4"] == "isolated"
    ' >/dev/null || die 'SMOKE_INTERNAL_NETWORK=FAIL (internal or isolated network contract mismatch).'
    echo 'SMOKE_CONTAINER_PORTS=PASS (none)'
    echo 'SMOKE_NETWORK_ISOLATION=PASS (single internal isolated network; no external route)'
    compose exec -T mock bun /fixture/smoke.mjs verify
    exit 0
fi

[[ $project == suanjie-private-* ]] || die 'Refusing to run private-instance operations on smoke state.'
case $action in
    init) echo 'Private state created; no database or app started.' ;;
    start)
        verify_image "$image"
        validate_plan private
        compose pull db
        compose up -d --no-build --pull never --wait --wait-timeout 120 db
        check_pg17
        compose up -d --no-build --pull never --wait --wait-timeout 180
        ;;
    status) compose ps ;;
    stop) compose stop ;;
    stop-app) compose stop app ;;
    restart)
        check_app_image
        id=$(compose ps --all -q app)
        [[ -n $id && $(docker_local inspect --format '{{.Image}}' "$id") == "$runtime_image_id" ]] || die 'Existing app container does not match the approved image digest.'
        compose restart app
        # Wait without replacing services or applying new configuration.
        for ((i=0; i<36; i++)); do
            id=$(compose ps -q app)
            if [[ -n $id && $(docker_local inspect --format '{{.State.Health.Status}}' "$id") == healthy ]]; then exit 0; fi
            sleep 5
        done
        die 'Application did not become healthy after restart.'
        ;;
    backup)
        check_app_image
        running=$(compose ps --status running -q app)
        [[ -z $running ]] || die 'Stop app before backup; it will not be restarted automatically.'
        app_id=$(compose ps --all -q app)
        [[ -n $app_id ]] || die 'An existing stopped app container is required.'
        app_image_id=$(docker_local inspect --format '{{.Image}}' "$app_id")
        [[ $app_image_id == "$runtime_image_id" ]] || die 'Stopped app and approved image digest differ.'
        check_pg17
        if [[ -e $state/keyring/supplier.ring || -L $state/keyring/supplier.ring ]]; then
            [[ -d $state/keyring && ! -L $state/keyring && -O $state/keyring && $(stat -c %a "$state/keyring") == 700 &&
               -f $state/keyring/supplier.ring && ! -L $state/keyring/supplier.ring && -O $state/keyring/supplier.ring && $(stat -c %a "$state/keyring/supplier.ring") == 600 ]] || die 'Supplier keyring permissions are invalid.'
        else
            ensure_legacy_state_has_no_managed_credentials
        fi
        backup=$(mktemp -d "$state/backup-XXXXXXXXXX")
        compose exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec pg_dump -w -h 127.0.0.1 -U suanjie -d suanjie --format=custom --no-owner --no-acl' > "$backup/database.dump"
        compose exec -T db pg_restore --list < "$backup/database.dump" >/dev/null
        compose run --no-deps --rm -T --entrypoint tar app -C /data -cf - . > "$backup/app-data.tar"
        tar -tf "$backup/app-data.tar" >/dev/null
        cp -- "$state/.env" "$backup/secrets.env"
        backup_files=(database.dump app-data.tar secrets.env versions.txt)
        if [[ -f $state/keyring/supplier.ring ]]; then
            check_keyring_backup_key
            run_keyring_backup backup "$state/keyring" "$backup"
            backup_keyring_format=1
            backup_files+=(supplier.ring.enc)
        else
            backup_keyring_format=0
        fi
        printf 'SOURCE_REVISION=%s\nAPP_IMAGE_REF=%s\nDEPLOY_TOOL_REVISION=%s\nPOSTGRES_IMAGE=%s\nAPP_IMAGE_ID=%s\n' \
            "$revision" "$image" "$tool_revision" "$pg_image" "$app_image_id" > "$backup/versions.txt"
        if [[ $backup_keyring_format == 1 ]]; then
            printf 'KEYRING_BACKUP_FORMAT=1\nAPP_CONFIG_DIGEST=%s\n' "$config_digest" >> "$backup/versions.txt"
        fi
        ( cd -- "$backup"; sha256sum "${backup_files[@]}" > SHA256SUMS )
        echo "Backup complete: $backup (contains secrets; encrypt before transfer)"
        ;;
    restore)
        require_fresh_project
        validate_plan private
        compose pull db
        compose up -d --no-build --pull never --wait --wait-timeout 120 db
        check_pg17
        compose exec -T db sh -eu -c 'export PGPASSWORD="$SUANJIE_DB_PASSWORD"; exec pg_restore -w -h 127.0.0.1 -U suanjie -d suanjie --single-transaction --exit-on-error --no-owner --no-acl' < "$backup/database.dump"
        compose run --no-deps --rm -T --entrypoint tar app -C /data --no-same-owner --no-same-permissions -xf - < "$backup/app-data.tar"
        echo 'Restore loaded into new volumes; app was not started. Verify before switching traffic.'
        ;;
    prune-logs)
        docker_local image inspect "$pg_image" >/dev/null 2>&1 || die 'Pinned PostgreSQL image is not present locally.'
        [[ $project =~ ^suanjie-private-[0-9a-f]{16}$ ]] || die 'Log pruning requires a generated private project.'
        running=$(compose ps --status running -q app)
        [[ -z $running ]] || die 'Stop app before log maintenance; active log files must not be pruned.'
        docker_local volume inspect "${project}_app-data" >/dev/null || die 'Existing app-data volume is required; refusing implicit volume creation.'
        docker_local run --rm --pull never --platform linux/amd64 --network none --read-only \
            --cap-drop ALL --security-opt no-new-privileges \
            -v "${project}_app-data:/data" \
            -v "$here/log-retention.sh:/usr/local/bin/log-retention.sh:ro" \
            --entrypoint /bin/bash "$pg_image" /usr/local/bin/log-retention.sh
        ;;
esac
