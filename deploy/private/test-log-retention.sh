#!/usr/bin/env bash
set -Eeuo pipefail
set +x
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
log_dir="$tmp/data/logs"
mkdir -p "$log_dir"
printf expired > "$log_dir/expired.log"
touch -d '31 days ago' "$log_dir/expired.log"
truncate -s 115343360 "$log_dir/oldest.log"
touch -d '3 days ago' "$log_dir/oldest.log"
truncate -s 104857600 "$log_dir/newer.log"
touch -d '2 days ago' "$log_dir/newer.log"
printf recent > "$log_dir/recent.log"

output=$(LOG_RETENTION_DIR="$log_dir" bash "$here/log-retention.sh")
[[ ! -e $log_dir/expired.log ]]
[[ ! -e $log_dir/oldest.log ]]
[[ -f $log_dir/newer.log && -f $log_dir/recent.log ]]
bytes=$(du -sb "$log_dir" | awk '{print $1}')
(( bytes <= 209715200 ))
[[ $output == *'max_age_days=30'* && $output == *'max_bytes=209715200'* && $output == *'manual; not a continuous quota'* ]]

if LOG_RETENTION_DIR="$tmp/missing/logs" bash "$here/log-retention.sh" >/dev/null 2>&1; then
  echo 'log maintenance accepted a missing path' >&2
  exit 1
fi
echo 'PERSISTENT_LOG_MAINTENANCE_MOCKS=PASS age-expiry deterministic-size-cap recent-retention missing-path-rejection'
