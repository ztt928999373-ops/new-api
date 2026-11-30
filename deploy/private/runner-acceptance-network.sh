#!/usr/bin/env bash

record_sysctl_changes() {
  local before=$1 after=$2 changes key old_value new_value scope
  changes=$(sysctl_changes "$before" "$after") || return 1
  while IFS=$'\t' read -r key old_value new_value; do
    [[ -n $key ]] || continue
    scope=HOST_POLICY_OR_UNKNOWN
    if [[ $key == net.ipv4.ip_forward || $key == net.ipv6.conf.*.forwarding || $key == net.bridge.bridge-nf-call-* ]]; then
      scope=DOCKER_GLOBAL_OR_TEST_NETWORK_EFFECT
    fi
    record "SYSCTL_CHANGE=$key SCOPE=$scope BEFORE=${old_value:-MISSING} AFTER=${new_value:-MISSING}"
  done <<< "$changes"
}

snapshot_sysctls() {
  local destination=$1 key value error_file
  error_file="$destination.error"
  : > "$destination" || return 1
  for key in net.ipv4.ip_forward net.ipv6.conf.all.forwarding net.ipv6.conf.default.forwarding net.ipv6.conf.all.disable_ipv6 net.bridge.bridge-nf-call-iptables net.bridge.bridge-nf-call-ip6tables; do
    if value=$(sysctl -n "$key" 2>"$error_file"); then
      :
    elif [[ $key == net.bridge.* ]] && grep -Eqi 'cannot stat|no such file' "$error_file"; then
      value=UNAVAILABLE
    else
      rm -f -- "$error_file"
      return 1
    fi
    printf '%s=%s\n' "$key" "$value" >> "$destination" || { rm -f -- "$error_file"; return 1; }
  done
  rm -f -- "$error_file" || return 1
}

snapshot_services() {
  local destination=$1 unit details load_state active_state
  : > "$destination" || return 1
  for unit in docker containerd ufw ssh aliyun cloudmonitor; do
    details=$(systemctl show --property=LoadState --property=ActiveState "$unit") || return 1
    load_state=$(sed -n 's/^LoadState=//p' <<< "$details") || return 1
    active_state=$(sed -n 's/^ActiveState=//p' <<< "$details") || return 1
    if [[ $load_state == not-found ]]; then
      active_state=NOT_INSTALLED
    elif [[ -z $load_state || -z $active_state ]]; then
      return 1
    fi
    printf '%s=%s\n' "$unit" "$active_state" >> "$destination" || return 1
  done
}

snapshot_listeners() {
  ss -H -lntu | sort > "$1" || return 1
}

test_resource_inventory() {
  local grep_rc
  if grep -Eq '(^|[[:space:]])(deploy-01c-|suanjie-private-|suanjie-smoke-|com\.docker\.compose\.project=(deploy-01c-|suanjie-private-|suanjie-smoke-))' "$@"; then
    printf 'PRESENT\n'
    return 0
  else
    grep_rc=$?
  fi
  (( grep_rc == 1 )) || return 2
  printf 'NONE\n'
}

test_network_metadata() {
  local expected_id=$1 expected_name=$2 inspect_json=$3 metadata id name driver bridge ipv4 ipv4_gateway ipv6 ipv6_gateway link_json rc
  if metadata=$(jq -r --arg id "$expected_id" --arg name "$expected_name" '
    if type != "array" or length != 1 then "NETWORK_METADATA_INVALID" else .[0] end |
    . as $n |
    ($n.Options // {}) as $options |
    ($n.IPAM.Config // []) as $configs |
    [$configs[] | select((.Subnet // "") | contains(":") | not)] as $v4 |
    [$configs[] | select((.Subnet // "") | contains(":"))] as $v6 |
    ($options["com.docker.network.bridge.name"] // "") as $configured_bridge |
    if $n.Id != $id or $n.Name != $name or $n.Driver != "bridge" or
       ($options | type) != "object" or
       ($configured_bridge != "" and ($configured_bridge | type) != "string") then
      "NETWORK_METADATA_INVALID"
    elif ($v4 | length) != 1 or (($v4[0].Subnet // "") | test("^([0-9]{1,3}\\.){3}[0-9]{1,3}/[0-9]{1,2}$") | not) or
         ($v4[0].Gateway // "") == "" or
         (($name | endswith("-ipv6")) and (($v6 | length) != 1 or $v6[0].Subnet != "fd42:1c::/64" or ($v6[0].Gateway // "") == "")) or
         (($name | endswith("-ipv6") | not) and ($v6 | length) != 0) then
      "NETWORK_IPAM_INVALID"
    else
      [ "OK", $n.Id, $n.Name, $n.Driver,
        (if $configured_bridge == "" then "br-" + ($n.Id[0:12]) else $configured_bridge end),
        $v4[0].Subnet, $v4[0].Gateway,
        (if ($v6 | length) == 1 then $v6[0].Subnet else "" end),
        (if ($v6 | length) == 1 then $v6[0].Gateway else "" end) ] | @tsv
    end
  ' <<< "$inspect_json" 2>/dev/null); then
    :
  else
    rc=$?
    record "NETWORK_METADATA_INVALID EXIT=$rc"
    return 1
  fi
  IFS=$'\t' read -r id name driver bridge ipv4 ipv4_gateway ipv6 ipv6_gateway <<< "$metadata"
  if [[ $id == NETWORK_METADATA_INVALID || $id == NETWORK_IPAM_INVALID ]]; then
    record "$id EXIT=1"
    return 1
  fi
  [[ $id == OK ]] || { record 'NETWORK_METADATA_INVALID EXIT=1'; return 1; }
  IFS=$'\t' read -r id name driver bridge ipv4 ipv4_gateway ipv6 ipv6_gateway <<< "${metadata#*$'\t'}"
  [[ $id == "$expected_id" && $name == "$expected_name" && $driver == bridge ]] || {
    record 'NETWORK_METADATA_INVALID EXIT=1'
    return 1
  }
  [[ $bridge =~ ^[a-zA-Z0-9_.-]{1,15}$ ]] || {
    record 'NETWORK_METADATA_INVALID EXIT=1'
    return 1
  }
  if link_json=$(ip -j -d addr show dev "$bridge" 2>/dev/null); then
    :
  else
    rc=$?
    record "NETWORK_BRIDGE_MISMATCH EXIT=$rc"
    return 1
  fi
  if jq -e --arg bridge "$bridge" --arg gateway4 "$ipv4_gateway" --arg gateway6 "$ipv6_gateway" '
    length == 1 and .[0].ifname == $bridge and .[0].linkinfo.info_kind == "bridge" and
    ([.[0].addr_info[]?.local] as $addresses |
      ($gateway4 == "" or ($addresses | index($gateway4) != null)) and
      ($gateway6 == "" or ($addresses | index($gateway6) != null)))
  ' <<< "$link_json" >/dev/null 2>&1; then
    :
  else
    rc=$?
    record "NETWORK_BRIDGE_MISMATCH EXIT=$rc"
    return 1
  fi
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$id" "$name" "$driver" "$bridge" "$ipv4" "$ipv6"
}

snapshot_test_network_details() {
  local destination=$1 prefix="deploy-01c-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}" id name networks inspect_json rc details
  : > "$destination" || return 1
  if networks=$(docker_local network ls --no-trunc --format '{{.ID}} {{.Name}}' 2>/dev/null); then
    :
  else
    rc=$?
    record "NETWORK_LIST_FAILED EXIT=$rc"
    return 1
  fi
  while IFS=' ' read -r id name; do
    [[ $name == "$prefix" || $name == "$prefix-ipv6" ]] || continue
    [[ $id =~ ^[0-9a-f]{64}$ ]] || { record 'NETWORK_METADATA_INVALID EXIT=1'; return 1; }
    if inspect_json=$(docker_local network inspect "$id" 2>/dev/null); then
      :
    else
      rc=$?
      record "NETWORK_INSPECT_FAILED EXIT=$rc"
      return 1
    fi
    if details=$(test_network_metadata "$id" "$name" "$inspect_json"); then
      printf '%s\n' "$details" >> "$destination" || return 1
    else
      [[ -z $details ]] || record "$details"
      return 1
    fi
  done <<< "$networks"
}

network_transition_context() {
  local from=$1 to=$2 destination=$3 raw_root=$4 before after added removed action id name driver bridge ipv4 ipv6 work_dir
  before="$raw_root/network-$from/test-network-details"
  after="$raw_root/network-$to/test-network-details"
  [[ -r $before && -r $after ]] || return 1
  work_dir=$(mktemp -d) || return 1
  if ! sort "$before" > "$work_dir/before" || ! sort "$after" > "$work_dir/after"; then
    rm -rf -- "$work_dir"
    return 1
  fi
  if ! added=$(comm -13 "$work_dir/before" "$work_dir/after") ||
     ! removed=$(comm -23 "$work_dir/before" "$work_dir/after"); then
    rm -rf -- "$work_dir"
    return 1
  fi
  rm -rf -- "$work_dir" || return 1
  if [[ -n $added && -z $removed ]]; then
    [[ $(wc -l <<< "$added") == 1 ]] || return 1
    printf 'ADD\t%s\n' "$added" > "$destination" || return 1
  elif [[ -n $removed && -z $added ]]; then
    [[ $(wc -l <<< "$removed") == 1 ]] || return 1
    printf 'REMOVE\t%s\n' "$removed" > "$destination" || return 1
  else
    return 1
  fi
  IFS=$'\t' read -r action id name driver bridge ipv4 ipv6 < "$destination"
  [[ $id =~ ^[0-9a-f]{64}$ && $bridge =~ ^[a-zA-Z0-9_.-]{1,15}$ &&
     ( $name == "deploy-01c-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}" ||
       $name == "deploy-01c-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}-ipv6" ) &&
     $driver == bridge && $ipv4 =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}/[0-9]{1,2}$ ]] || return 1
  if [[ $name == *-ipv6 ]]; then [[ $ipv6 == fd42:1c::/64 ]]; else [[ -z $ipv6 ]]; fi
}

nft_state_records() {
  awk '
    function trim(value) { sub(/^[[:space:]]+/, "", value); sub(/[[:space:]]+$/, "", value); gsub(/[[:space:]]+/, " ", value); return value }
    {
      line = trim($0)
      if (line == "" || line ~ /^#/) next
      if (line ~ /^table[[:space:]]/) {
        split(line, fields, /[[:space:]]+/)
        family = fields[2]; table = fields[3]; chain = ""
        print "TABLE|" family "|" table
        next
      }
      if (line ~ /^chain[[:space:]]/) {
        split(line, fields, /[[:space:]]+/)
        chain = fields[2]
        print "CHAIN|" family "|" table "|" chain
        next
      }
      if (line == "}") { chain = ""; next }
      if (chain == "") next
      if (line ~ /^type[[:space:]]/) {
        if (line ~ / hook / && line ~ / policy /) {
          gsub(/;/, "", line)
          split(line, fields, /[[:space:]]+/)
          print "POLICY|" family "|" table "|" chain "|" fields[2] "|" fields[4] "|" fields[6] "|" fields[8]
        }
        next
      }
      print "RULE|" family "|" table "|" chain "|" line
    }
  ' "$1"
}

nft_transient_state_delta_allowed() {
  local before=$1 after=$2 context=$3 from=$4 action id name driver bridge ipv4 ipv6 record
  local expected_add expected_remove actual_add actual_remove raw_additions raw_removals policy_additions policy_removals
  [[ -r $before && -r $after && -r $context ]] || return 1
  IFS=$'\t' read -r action id name driver bridge ipv4 ipv6 < "$context" || return 1
  expected_add="$raw/nft.expected-add"
  expected_remove="$raw/nft.expected-remove"
  actual_add="$raw/nft.actual-add"
  actual_remove="$raw/nft.actual-remove"
  : > "$expected_add" || return 1
  : > "$expected_remove" || return 1
  local normalized_before="$raw/nft.$from.transient-before.normalized"
  local normalized_after="$raw/nft.$from.transient-after.normalized"
  normalize_firewall nft "$before" "$normalized_before" || return 1
  normalize_firewall nft "$after" "$normalized_after" || return 1
  actual_before=$(nft_state_records "$normalized_before" | sort) || return 1
  actual_after=$(nft_state_records "$normalized_after" | sort) || return 1
  comm -13 <(printf '%s\n' "$actual_before" | sed '/^$/d') <(printf '%s\n' "$actual_after" | sed '/^$/d') > "$actual_add" || return 1
  comm -23 <(printf '%s\n' "$actual_before" | sed '/^$/d') <(printf '%s\n' "$actual_after" | sed '/^$/d') > "$actual_remove" || return 1
  raw_additions="$raw/nft.$from.raw-additions"
  raw_removals="$raw/nft.$from.raw-removals"
  policy_additions="$raw/nft.$from.forward-policy-additions"
  policy_removals="$raw/nft.$from.forward-policy-removals"
  awk -F '|' '$1 == "TABLE" && $2 == "ip" && $3 == "raw" || $1 == "CHAIN" && $2 == "ip" && $3 == "raw" || $1 == "POLICY" && $2 == "ip" && $3 == "raw"' "$actual_add" | sort > "$raw_additions" || return 1
  awk -F '|' '$1 == "TABLE" && $2 == "ip" && $3 == "raw" || $1 == "CHAIN" && $2 == "ip" && $3 == "raw" || $1 == "POLICY" && $2 == "ip" && $3 == "raw"' "$actual_remove" | sort > "$raw_removals" || return 1
  [[ ! -s $raw_removals ]] || return 1
  if [[ -s $raw_additions ]]; then
    printf '%s\n' 'CHAIN|ip|raw|PREROUTING' 'POLICY|ip|raw|PREROUTING|filter|prerouting|raw|accept' 'TABLE|ip|raw' | sort > "$raw/expected-empty-raw-table"
    cmp -s "$raw/expected-empty-raw-table" "$raw_additions" || return 1
  fi
  awk -F '|' '$1 == "POLICY" && $2 == "ip6" && $3 == "filter" && $4 == "FORWARD"' "$actual_add" | sort > "$policy_additions" || return 1
  awk -F '|' '$1 == "POLICY" && $2 == "ip6" && $3 == "filter" && $4 == "FORWARD"' "$actual_remove" | sort > "$policy_removals" || return 1
  if [[ -s $policy_additions || -s $policy_removals ]]; then
    printf '%s\n' 'POLICY|ip6|filter|FORWARD|filter|forward|filter|drop' > "$raw/expected-forward-policy-addition"
    printf '%s\n' 'POLICY|ip6|filter|FORWARD|filter|forward|filter|accept' > "$raw/expected-forward-policy-removal"
    cmp -s "$raw/expected-forward-policy-addition" "$policy_additions" &&
      cmp -s "$raw/expected-forward-policy-removal" "$policy_removals" || return 1
  fi
  awk -F '|' '!(($1 == "TABLE" && $2 == "ip" && $3 == "raw") || ($1 == "CHAIN" && $2 == "ip" && $3 == "raw") || ($1 == "POLICY" && $2 == "ip" && $3 == "raw") || ($1 == "POLICY" && $2 == "ip6" && $3 == "filter" && $4 == "FORWARD"))' "$actual_add" > "$raw/nft.$from.network-additions" || return 1
  awk -F '|' '!(($1 == "TABLE" && $2 == "ip" && $3 == "raw") || ($1 == "CHAIN" && $2 == "ip" && $3 == "raw") || ($1 == "POLICY" && $2 == "ip" && $3 == "raw") || ($1 == "POLICY" && $2 == "ip6" && $3 == "filter" && $4 == "FORWARD"))' "$actual_remove" > "$raw/nft.$from.network-removals" || return 1
  mv "$raw/nft.$from.network-additions" "$actual_add" || return 1
  mv "$raw/nft.$from.network-removals" "$actual_remove" || return 1
  if [[ $name == *-ipv6 ]]; then
    if [[ $action == ADD ]]; then
      printf '%s\n' \
        "RULE|ip|filter|DOCKER-FORWARD|iifname \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" \
        "RULE|ip|filter|DOCKER-INTERNAL|ip saddr != $ipv4 oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
        "RULE|ip|filter|DOCKER-INTERNAL|ip daddr != $ipv4 iifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
        "RULE|ip6|filter|DOCKER-FORWARD|iifname \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" \
        "RULE|ip6|filter|DOCKER-INTERNAL|ip6 saddr != $ipv6 iifname != \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
        "RULE|ip6|filter|DOCKER-INTERNAL|ip6 daddr != $ipv6 iifname \"$bridge\" oifname != \"$bridge\" counter packets COUNTER bytes COUNTER drop" >> "$expected_add" || return 1
    else
      printf '%s\n' \
        "RULE|ip|filter|DOCKER-FORWARD|iifname \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" \
        "RULE|ip|filter|DOCKER-INTERNAL|ip saddr != $ipv4 oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
        "RULE|ip|filter|DOCKER-INTERNAL|ip daddr != $ipv4 iifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
        "RULE|ip6|filter|DOCKER-FORWARD|iifname \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" \
        "RULE|ip6|filter|DOCKER-INTERNAL|ip6 saddr != $ipv6 iifname != \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
        "RULE|ip6|filter|DOCKER-INTERNAL|ip6 daddr != $ipv6 iifname \"$bridge\" oifname != \"$bridge\" counter packets COUNTER bytes COUNTER drop" >> "$expected_remove" || return 1
    fi
  else
    local sign=add
    [[ $action == ADD ]] || sign=remove
    printf '%s\n' \
      "RULE|ip|nat|POSTROUTING|ip saddr $ipv4 oifname != \"$bridge\" counter packets COUNTER bytes COUNTER masquerade" \
      "RULE|ip|filter|DOCKER-FORWARD|iifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" \
      "RULE|ip|filter|DOCKER|iifname != \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" \
      "RULE|ip|filter|DOCKER-BRIDGE|oifname \"$bridge\" counter packets COUNTER bytes COUNTER jump DOCKER" \
      "RULE|ip|filter|DOCKER-CT|oifname \"$bridge\" ct state related,established counter packets COUNTER bytes COUNTER accept" > "$raw/nft.expected-network-rules" || return 1
    if [[ $sign == add ]]; then cat "$raw/nft.expected-network-rules" >> "$expected_add" || return 1
    else cat "$raw/nft.expected-network-rules" >> "$expected_remove" || return 1; fi
  fi
  sort -o "$expected_add" "$expected_add" || return 1
  sort -o "$expected_remove" "$expected_remove" || return 1
  if ! cmp -s "$expected_add" "$actual_add" || ! cmp -s "$expected_remove" "$actual_remove"; then
    comm -23 "$expected_add" "$actual_add" | sed 's/^/MISSING_ADD|/' > "$raw/nft.$from.missing-records" || return 1
    comm -23 "$expected_remove" "$actual_remove" | sed 's/^/MISSING_REMOVE|/' >> "$raw/nft.$from.missing-records" || return 1
    comm -13 "$expected_add" "$actual_add" | sed 's/^/EXTRA_ADD|/' > "$raw/nft.$from.extra-records" || return 1
    comm -13 "$expected_remove" "$actual_remove" | sed 's/^/EXTRA_REMOVE|/' >> "$raw/nft.$from.extra-records" || return 1
    sed -E 's/([0-9]{1,3}\.){3}[0-9]{1,3}(<\/[0-9]{1,3}>)?/<IPV4>\2/g; s/([[:xdigit:]]{0,4}:){2,}[[:xdigit:]:]{0,39}/<IPV6>/g; s/br-[[:xdigit:]]{12}/br-<ID>/g; s/^MISSING_ADD\|/STRUCTURED_NFT_DELTA_MISSING_ADD=/; s/^MISSING_REMOVE\|/STRUCTURED_NFT_DELTA_MISSING_REMOVE=/' "$raw/nft.$from.missing-records" | while IFS= read -r line; do printf '%s\n' "$line"; done
    sed -E 's/([0-9]{1,3}\.){3}[0-9]{1,3}(<\/[0-9]{1,3}>)?/<IPV4>\2/g; s/([[:xdigit:]]{0,4}:){2,}[[:xdigit:]:]{0,39}/<IPV6>/g; s/br-[[:xdigit:]]{12}/br-<ID>/g; s/^EXTRA_ADD\|/STRUCTURED_NFT_DELTA_EXTRA_ADD=/; s/^EXTRA_REMOVE\|/STRUCTURED_NFT_DELTA_EXTRA_REMOVE=/' "$raw/nft.$from.extra-records" | while IFS= read -r line; do printf '%s\n' "$line"; done
    return 1
  fi
  return 0
}

snapshot_network_state() {
  local phase=$1 rc
  local destination="$raw/network-$phase"

  mkdir -m 700 -p -- "$destination" || { rc=$?; record "NETWORK_SNAPSHOT_DIRECTORY_FAILED EXIT=$rc"; return 1; }
  rm -f -- "$destination/.complete" || { rc=$?; record "NETWORK_SNAPSHOT_MARKER_RESET_FAILED EXIT=$rc"; return 1; }
  if sudo iptables-save -c > "$destination/iptables-v4" 2>/dev/null; then :; else rc=$?; record "FIREWALL_SNAPSHOT_FAILED FAMILY=ipv4 EXIT=$rc"; return 1; fi
  if sudo ip6tables-save -c > "$destination/iptables-v6" 2>/dev/null; then :; else rc=$?; record "FIREWALL_SNAPSHOT_FAILED FAMILY=ipv6 EXIT=$rc"; return 1; fi
  if sudo nft list ruleset > "$destination/nft" 2>/dev/null; then :; else rc=$?; record "FIREWALL_SNAPSHOT_FAILED FAMILY=nft EXIT=$rc"; return 1; fi
  if snapshot_sysctls "$destination/sysctls" 2>/dev/null; then :; else rc=$?; record "SYSCTL_SNAPSHOT_FAILED EXIT=$rc"; return 1; fi
  if snapshot_services "$destination/services" 2>/dev/null; then :; else rc=$?; record "SERVICE_SNAPSHOT_FAILED EXIT=$rc"; return 1; fi
  if snapshot_listeners "$destination/listeners" 2>/dev/null; then :; else rc=$?; record "LISTENER_SNAPSHOT_FAILED EXIT=$rc"; return 1; fi
  if docker_local ps -a --format '{{.Names}} {{.Labels}}' 2>/dev/null | sort > "$destination/test-containers"; then :; else rc=$?; record "RESOURCE_INVENTORY_FAILED KIND=containers EXIT=$rc"; return 1; fi
  if docker_local network ls --format '{{.Name}} {{.Labels}}' 2>/dev/null | sort > "$destination/test-networks"; then :; else rc=$?; record "RESOURCE_INVENTORY_FAILED KIND=networks EXIT=$rc"; return 1; fi
  if snapshot_test_network_details "$destination/test-network-details"; then :; else return 1; fi
  if docker_local volume ls --format '{{.Name}} {{.Labels}}' 2>/dev/null | sort > "$destination/test-volumes"; then :; else rc=$?; record "RESOURCE_INVENTORY_FAILED KIND=volumes EXIT=$rc"; return 1; fi

  inventory_state=$(test_resource_inventory "$destination/test-containers" "$destination/test-networks" "$destination/test-volumes") || {
    record "RESOURCE_INVENTORY_FAILED KIND=classification EXIT=1"
    return 1
  }
  record "NETWORK_TEST_RESOURCES_AT_$phase=$inventory_state" || return 1
  printf '%s\n' "$phase" > "$destination/.complete" || return 1
  record "NETWORK_STATE_SNAPSHOT=$phase"
}

compare_network_state() {
  local from=$1 to=$2 allow_resource_transition=${3:-0} phase family snapshot before after scope key old_value new_value changes
  local required=(iptables-v4 iptables-v6 nft sysctls services listeners test-containers test-networks test-network-details test-volumes .complete)

  for phase in "$from" "$to"; do
    before="$raw/network-$phase"
    for snapshot in "${required[@]}"; do
      [[ -f $before/$snapshot && -r $before/$snapshot ]] || return 1
    done
    [[ $(<"$before/.complete") == "$phase" ]] || return 1
  done

  for family in iptables-v4 iptables-v6 nft; do
    before="$raw/network-$from/$family"
    after="$raw/network-$to/$family"
    normalize_firewall "$family" "$before" "$raw/$family.$from.normalized" || return 1
    normalize_firewall "$family" "$after" "$raw/$family.$to.normalized" || return 1
    if compare_files "$raw/$family.$from.normalized" "$raw/$family.$to.normalized" "$raw/$family.$from-to-$to.diff"; then
      record "NETWORK_PHASE_${from}_TO_${to}_${family^^}=$diff_result" || return 1
      if [[ $diff_result == CHANGED ]]; then
        record_sanitized_rule_diff "${from}_TO_${to}_${family}" "$raw/$family.$from-to-$to.diff" || return 1
        [[ $allow_resource_transition == 1 ]] || return 1
        network_transition_context "$from" "$to" "$raw/$from-to-$to.network-context" "$raw" || return 1
        if [[ $family == nft ]]; then
          nft_transient_state_delta_allowed "$before" "$after" "$raw/$from-to-$to.network-context" "$from" || return 1
        else
          docker_transient_firewall_diff_allowed "$family" "$raw/$family.$from-to-$to.diff" "$raw/$from-to-$to.network-context" || return 1
        fi
        if [[ $family == nft ]]; then
          nft_forward_policy_transition_valid "$before" "$after" 0 || return 1
        fi
      fi
    else
      record "NETWORK_PHASE_${from}_TO_${to}_${family^^}=ERROR" || return 1
      return 1
    fi
  done

  if compare_files "$raw/network-$from/sysctls" "$raw/network-$to/sysctls" "$raw/sysctls.$from-to-$to.diff"; then
    if [[ $diff_result == UNCHANGED ]]; then
      record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=UNCHANGED" || return 1
    else
      record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=CHANGED" || return 1
      changes=$(sysctl_changes "$raw/network-$from/sysctls" "$raw/network-$to/sysctls") || return 1
      while IFS=$'\t' read -r key old_value new_value; do
        [[ -n $key ]] || continue
        scope=HOST_POLICY_OR_UNKNOWN
        if [[ $key == net.ipv4.ip_forward || $key == net.ipv6.conf.*.forwarding || $key == net.bridge.bridge-nf-call-* ]]; then
          scope=DOCKER_OR_TEST_NETWORK_EFFECT_UNATTRIBUTED
        fi
        record "NETWORK_PHASE_SYSCTL_CHANGE=$from->$to KEY=$key SCOPE=$scope BEFORE=${old_value:-MISSING} AFTER=${new_value:-MISSING}" || return 1
      done <<< "$changes"
      if [[ $allow_resource_transition == 1 ]]; then
        docker_initialization_sysctls_allowed "$changes" || return 1
        record "DOCKER_TRANSIENT_SYSCTL_CHANGE=$from->$to EXPECTED_IPV6_FORWARDING" || return 1
      else
        return 1
      fi
    fi
  else
    record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=ERROR" || return 1
    return 1
  fi

  for snapshot in services listeners test-containers test-networks test-volumes; do
    before="$raw/network-$from/$snapshot"
    after="$raw/network-$to/$snapshot"
    if compare_files "$before" "$after" "$raw/$snapshot.$from-to-$to.diff"; then
      record "NETWORK_PHASE_${from}_TO_${to}_${snapshot^^}=$diff_result" || return 1
      if [[ $diff_result == CHANGED && ( $snapshot == services || $snapshot == listeners ) ]]; then
        return 1
      fi
      if [[ $diff_result == CHANGED && ( $snapshot == test-containers || $snapshot == test-networks || $snapshot == test-volumes ) ]]; then
        sed -E 's/deploy-01c-[^[:space:]]+/<TEST_RESOURCE>/g' "$raw/$snapshot.$from-to-$to.diff" | sed '/^--- /d; /^\+\+\+ /d' | while IFS= read -r line; do record "NETWORK_TEST_RESOURCE_DIFF=$line"; done || return 1
        [[ $allow_resource_transition == 1 ]] || return 1
        docker_test_resource_diff_allowed "$raw/$snapshot.$from-to-$to.diff" || return 1
      fi
    else
      record "NETWORK_PHASE_${from}_TO_${to}_${snapshot^^}=ERROR" || return 1
      return 1
    fi
  done
}

docker_test_resource_diff_allowed() {
  local file=$1 line expected_prefix="deploy-01c-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    [[ $line == *"$expected_prefix"* ]] || return 1
  done < "$file"
}

docker_initialization_line_allowed() {
  local family=$1 line=$2 sign=${2:0:1} body=${2:1}
  body=${body#"${body%%[![:space:]]*}"}
  body=$(sed -E 's/[[:space:]]+/ /g' <<< "$body")
  case $family in
    iptables-v4)
      [[ $line == '+*raw' || $line == '+:PREROUTING ACCEPT [COUNTERS]' ||
         $line == '+:OUTPUT ACCEPT [COUNTERS]' || $line == '+COMMIT' ]] ;;
    iptables-v6)
      [[ $line == '-:FORWARD ACCEPT [COUNTERS]' || $line == '+:FORWARD DROP [COUNTERS]' ]] ;;
    nft)
      case "$sign $body" in
        '- type filter hook forward priority filter; policy accept;'|'+ type filter hook forward priority filter; policy drop;'|'+ table ip raw {'|'+ chain PREROUTING {'|'+ type filter hook prerouting priority raw; policy accept;'|'+ }') return 0 ;;
      esac
      return 1 ;;
    *) return 1 ;;
  esac
}

docker_initialization_sysctls_allowed() {
  local changes=$1 line key before after count=0
  while IFS= read -r line; do
    [[ -n $line ]] || continue
    IFS=$'\t' read -r key before after <<< "$line"
    [[ ( $key == net.ipv6.conf.all.forwarding || $key == net.ipv6.conf.default.forwarding ) && $before == 0 && $after == 1 ]] || return 1
    ((count+=1))
  done <<< "$changes"
  (( count > 0 && count <= 2 ))
}

docker_transient_firewall_diff_allowed() {
  local family=$1 file=$2 context=$3 line rule action id name driver bridge ipv4 ipv6 expected
  local nft_raw=0 nft_prerouting=0 nft_prerouting_policy=0 nft_closures=0 sign body
  IFS=$'\t' read -r action id name driver bridge ipv4 ipv6 < "$context" || return 1
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    if [[ $family == nft && ${line:0:1} == + ]]; then
      sign=${line:0:1}
      body=${line:1}
      body=${body#"${body%%[![:space:]]*}"}
      body=$(sed -E 's/[[:space:]]+/ /g' <<< "$body")
      case $body in
        'table ip raw {') ((nft_raw+=1)) ;;
        'chain PREROUTING {') ((nft_prerouting+=1)) ;;
        'type filter hook prerouting priority raw; policy accept;') ((nft_prerouting_policy+=1)) ;;
        '}') ((nft_closures+=1)) ;;
      esac
    fi
    if docker_initialization_line_allowed "$family" "$line"; then continue; fi
    rule=${line:1}
    rule=${rule#"${rule%%[![:space:]]*}"}
    case $family in
      iptables-v4)
        [[ $rule == "[COUNTERS] -A DOCKER ! -i $bridge -o $bridge -j DROP" ||
           $rule == "[COUNTERS] -A DOCKER-BRIDGE -o $bridge -j DOCKER" ||
           $rule == "[COUNTERS] -A DOCKER-CT -o $bridge -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT" ||
           $rule == "[COUNTERS] -A DOCKER-FORWARD -i $bridge -j ACCEPT" ||
           $rule == "[COUNTERS] -A DOCKER-FORWARD -i $bridge -o $bridge -j ACCEPT" ||
           $rule == "[COUNTERS] -A DOCKER-INTERNAL ! -s $ipv4 -o $bridge -j DROP" ||
           $rule == "[COUNTERS] -A DOCKER-INTERNAL ! -d $ipv4 -i $bridge -j DROP" ||
           ( -n $ipv6 && $rule == "[COUNTERS] -A DOCKER-INTERNAL ! -s $ipv6 ! -i $bridge -o $bridge -j DROP" ) ||
           ( -n $ipv6 && $rule == "[COUNTERS] -A DOCKER-INTERNAL ! -d $ipv6 -i $bridge ! -o $bridge -j DROP" ) ||
           $rule == "[COUNTERS] -A POSTROUTING -s $ipv4 ! -o $bridge -j MASQUERADE" ]] || return 1 ;;
      iptables-v6)
        [[ $rule == "[COUNTERS] -A DOCKER-FORWARD -i $bridge -o $bridge -j ACCEPT" ||
           ( -n $ipv6 && $rule == "[COUNTERS] -A DOCKER-INTERNAL ! -s $ipv6 ! -i $bridge -o $bridge -j DROP" ) ||
           ( -n $ipv6 && $rule == "[COUNTERS] -A DOCKER-INTERNAL ! -d $ipv6 -i $bridge ! -o $bridge -j DROP" ) ]] || return 1 ;;
      nft)
        rule=$(sed -E 's/^[[:space:]]+//; s/[[:space:]]+/ /g' <<< "$rule")
        expected="ip saddr $ipv4 oifname != \"$bridge\" counter packets COUNTER bytes COUNTER masquerade"
        [[ $rule == "$expected" ||
           $rule == "iifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" ||
           $rule == "iifname \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER accept" ||
           $rule == "iifname != \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" ||
           $rule == "oifname \"$bridge\" counter packets COUNTER bytes COUNTER jump DOCKER" ||
           $rule == "oifname \"$bridge\" ct state related,established counter packets COUNTER bytes COUNTER accept" ||
           $rule == "ip saddr != $ipv4 oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" ||
           $rule == "ip daddr != $ipv4 iifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" ||
           ( -n $ipv6 && $rule == "ip6 saddr != $ipv6 iifname != \"$bridge\" oifname \"$bridge\" counter packets COUNTER bytes COUNTER drop" ) ||
           ( -n $ipv6 && $rule == "ip6 daddr != $ipv6 iifname \"$bridge\" oifname != \"$bridge\" counter packets COUNTER bytes COUNTER drop" ) ]] || return 1 ;;
      *) return 1 ;;
    esac
  done < "$file"
  if [[ $family == nft ]] && (( nft_raw + nft_prerouting + nft_prerouting_policy + nft_closures > 0 )); then
    (( nft_raw == 1 && nft_prerouting == 1 && nft_prerouting_policy == 1 && nft_closures == 2 )) || return 1
  fi
}

docker_initialization_diff_allowed() {
  local family=$1 file=$2 line sign body raw_table_count=0 prerouting=0 output=0 commit=0 forward_old=0 forward_new=0 nft_drop_old=0 nft_drop_new=0 nft_raw=0 nft_prerouting=0 nft_prerouting_policy=0 nft_closures=0
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    if [[ $family == nft ]]; then
      sign=${line:0:1}
      body=${line:1}
      body=${body#"${body%%[![:space:]]*}"}
      body=$(sed -E 's/[[:space:]]+/ /g' <<< "$body")
      case "$sign $body" in
        '- type filter hook forward priority filter; policy accept;') ((nft_drop_old+=1)) ;;
        '+ type filter hook forward priority filter; policy drop;') ((nft_drop_new+=1)) ;;
        '+ table ip raw {') ((nft_raw+=1)) ;;
        '+ chain PREROUTING {') ((nft_prerouting+=1)) ;;
        '+ type filter hook prerouting priority raw; policy accept;') ((nft_prerouting_policy+=1)) ;;
        '+ }') ((nft_closures+=1)) ;;
        *) return 1 ;;
      esac
      continue
    fi
    case "$family:$line" in
      iptables-v4:+\*raw) ((raw_table_count+=1)) ;;
      iptables-v4:+:PREROUTING\ ACCEPT\ \[COUNTERS\]) ((prerouting+=1)) ;;
      iptables-v4:+:OUTPUT\ ACCEPT\ \[COUNTERS\]) ((output+=1)) ;;
      iptables-v4:+COMMIT) ((commit+=1)) ;;
      iptables-v6:-:FORWARD\ ACCEPT\ \[COUNTERS\]) ((forward_old+=1)) ;;
      iptables-v6:+:FORWARD\ DROP\ \[COUNTERS\]) ((forward_new+=1)) ;;
      *) return 1 ;;
    esac
  done < "$file"
  case $family in
    iptables-v4) (( raw_table_count == 1 && prerouting == 1 && output == 1 && commit == 1 )) ;;
    iptables-v6) (( forward_old == 1 && forward_new == 1 )) ;;
    nft) (( nft_drop_old == 1 && nft_drop_new == 1 && nft_raw == 1 && nft_prerouting == 1 && nft_prerouting_policy == 1 && nft_closures == 2 )) ;;
  esac
}

nft_forward_policy_transition_valid() {
  local before=$1 after=$2 strict=${3:-1} before_state after_state
  before_state=$(awk '
    $1 == "table" { table = $2 " " $3; chain = "" }
    $1 == "chain" { chain = $2 }
    /type filter hook forward priority filter; policy/ && table == "ip6 filter" && chain == "FORWARD" {
      if ($0 ~ /policy accept;/) print "accept"
      else if ($0 ~ /policy drop;/) print "drop"
      else print "invalid"
    }
  ' "$before") || return 1
  after_state=$(awk '
    $1 == "table" { table = $2 " " $3; chain = "" }
    $1 == "chain" { chain = $2 }
    /type filter hook forward priority filter; policy/ && table == "ip6 filter" && chain == "FORWARD" {
      if ($0 ~ /policy accept;/) print "accept"
      else if ($0 ~ /policy drop;/) print "drop"
      else print "invalid"
    }
  ' "$after") || return 1
  if (( strict )); then
    [[ $before_state == accept && $after_state == drop ]]
  else
    [[ ( $before_state == accept && ( $after_state == accept || $after_state == drop ) ) ||
       ( $before_state == drop && $after_state == drop ) ]]
  fi
}

review_docker_global_initialization() {
  local from=$1 to=$2 family before after changes
  local required=(iptables-v4 iptables-v6 nft sysctls services listeners test-containers test-networks test-network-details test-volumes .complete)
  local phase snapshot
  for phase in "$from" "$to"; do
    for snapshot in "${required[@]}"; do [[ -r $raw/network-$phase/$snapshot ]] || return 1; done
    [[ $(<"$raw/network-$phase/.complete") == "$phase" ]] || return 1
  done
  for family in iptables-v4 iptables-v6 nft; do
    before="$raw/network-$from/$family"
    after="$raw/network-$to/$family"
    normalize_firewall "$family" "$before" "$raw/$family.$from.init-review" || return 1
    normalize_firewall "$family" "$after" "$raw/$family.$to.init-review" || return 1
    if compare_files "$raw/$family.$from.init-review" "$raw/$family.$to.init-review" "$raw/$family.$from-init.diff"; then
      if [[ $diff_result == CHANGED ]]; then
        docker_initialization_diff_allowed "$family" "$raw/$family.$from-init.diff" || {
          record "DOCKER_GLOBAL_INITIALIZATION_REVIEW=FAIL FAMILY=$family UNEXPECTED_POLICY_DIFF" || return 1
          return 1
        }
        if [[ $family == nft ]]; then
          nft_forward_policy_transition_valid "$before" "$after" || {
            record 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=FAIL NFT_FORWARD_SCOPE_MISMATCH' || return 1
            return 1
          }
        fi
      fi
      record "DOCKER_GLOBAL_INITIALIZATION_${family^^}=$diff_result" || return 1
    else
      record "DOCKER_GLOBAL_INITIALIZATION_${family^^}=ERROR" || return 1
      return 1
    fi
  done

  for snapshot in services listeners; do
    if compare_files "$raw/network-$from/$snapshot" "$raw/network-$to/$snapshot" "$raw/$snapshot.$from-init.diff"; then
      record "DOCKER_GLOBAL_INITIALIZATION_${snapshot^^}=$diff_result" || return 1
      [[ $diff_result == UNCHANGED ]] || return 1
    else
      record "DOCKER_GLOBAL_INITIALIZATION_${snapshot^^}=ERROR" || return 1
      return 1
    fi
  done

  for snapshot in test-containers test-networks test-volumes; do
    if compare_files "$raw/network-$from/$snapshot" "$raw/network-$to/$snapshot" "$raw/$snapshot.$from-init.diff"; then
      record "DOCKER_GLOBAL_INITIALIZATION_${snapshot^^}=$diff_result" || return 1
      [[ $diff_result == UNCHANGED ]] || return 1
    else
      record "DOCKER_GLOBAL_INITIALIZATION_${snapshot^^}=ERROR" || return 1
      return 1
    fi
  done

  if compare_files "$raw/network-$from/sysctls" "$raw/network-$to/sysctls" "$raw/sysctls.$from-init.diff"; then
    if [[ $diff_result == CHANGED ]]; then
      changes=$(sysctl_changes "$raw/network-$from/sysctls" "$raw/network-$to/sysctls") || return 1
      [[ $changes == $'net.ipv6.conf.all.forwarding\t0\t1\nnet.ipv6.conf.default.forwarding\t0\t1' ||
         $changes == $'net.ipv6.conf.default.forwarding\t0\t1\nnet.ipv6.conf.all.forwarding\t0\t1' ]] || {
        record 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=FAIL UNEXPECTED_SYSCTL_DIFF' || return 1
        return 1
      }
      record 'DOCKER_GLOBAL_INITIALIZATION_IPV6_FORWARDING=EXPECTED_0_TO_1' || return 1
    else
      record 'DOCKER_GLOBAL_INITIALIZATION_IPV6_FORWARDING=UNCHANGED' || return 1
    fi
  else
    record 'DOCKER_GLOBAL_INITIALIZATION_SYSCTLS=ERROR' || return 1
    return 1
  fi
  record 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=PASS (known Docker initialization effects only; no rollback claimed)'
}

verify_business_resources_clean() {
  local snapshot_dir="$raw/network-after-cleanup" snapshot inventory_state
  for snapshot in .complete test-containers test-networks test-volumes; do
    [[ -f $snapshot_dir/$snapshot && -r $snapshot_dir/$snapshot ]] || return 1
  done
  [[ $(<"$snapshot_dir/.complete") == after-cleanup ]] || return 1
  inventory_state=$(test_resource_inventory "$snapshot_dir/test-containers" "$snapshot_dir/test-networks" "$snapshot_dir/test-volumes") || {
    record 'BUSINESS_TEST_RESOURCE_RESIDUE=ERROR' || return 1
    return 1
  }
  if [[ $inventory_state == PRESENT ]]; then
    record 'BUSINESS_TEST_RESOURCE_RESIDUE=DETECTED' || return 1
    return 1
  else
    local grep_rc=$?
    (( grep_rc == 1 )) || { record 'BUSINESS_TEST_RESOURCE_RESIDUE=ERROR'; return 1; }
  fi
  record 'BUSINESS_TEST_RESOURCE_RESIDUE=NONE' || return 1
}
