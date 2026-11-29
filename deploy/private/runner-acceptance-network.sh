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

snapshot_network_state() {
  local phase=$1
  local destination="$raw/network-$phase"

  mkdir -m 700 -p -- "$destination" || return 1
  rm -f -- "$destination/.complete" || return 1
  sudo iptables-save -c > "$destination/iptables-v4" || return 1
  sudo ip6tables-save -c > "$destination/iptables-v6" || return 1
  sudo nft list ruleset > "$destination/nft" || return 1
  snapshot_sysctls "$destination/sysctls" || return 1
  snapshot_services "$destination/services" || return 1
  snapshot_listeners "$destination/listeners" || return 1
  docker_local ps -a --format '{{.Names}} {{.Labels}}' | sort > "$destination/test-containers" || return 1
  docker_local network ls --format '{{.Name}} {{.Labels}}' | sort > "$destination/test-networks" || return 1
  docker_local volume ls --format '{{.Name}} {{.Labels}}' | sort > "$destination/test-volumes" || return 1

  inventory_state=$(test_resource_inventory "$destination/test-containers" "$destination/test-networks" "$destination/test-volumes") || {
    record "NETWORK_TEST_RESOURCES_AT_$phase=ERROR"
    return 1
  }
  record "NETWORK_TEST_RESOURCES_AT_$phase=$inventory_state" || return 1
  printf '%s\n' "$phase" > "$destination/.complete" || return 1
  record "NETWORK_STATE_SNAPSHOT=$phase"
}

compare_network_state() {
  local from=$1 to=$2 allow_resource_transition=${3:-0} phase family snapshot before after scope key old_value new_value changes
  local required=(iptables-v4 iptables-v6 nft sysctls services listeners test-containers test-networks test-volumes .complete)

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
        docker_transient_firewall_diff_allowed "$family" "$raw/$family.$from-to-$to.diff" || return 1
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
  local family=$1 line=$2
  case "$family:$line" in
    iptables-v4:+\*raw|iptables-v4:+:PREROUTING\ ACCEPT\ \[COUNTERS\]|iptables-v4:+:OUTPUT\ ACCEPT\ \[COUNTERS\]|iptables-v4:+COMMIT) return 0 ;;
    iptables-v6:-:FORWARD\ ACCEPT\ \[COUNTERS\]|iptables-v6:+:FORWARD\ DROP\ \[COUNTERS\]) return 0 ;;
    iptables-v4:+:DOCKER\ -\ \[COUNTERS\]|iptables-v4:+:DOCKER-BRIDGE\ -\ \[COUNTERS\]|iptables-v4:+:DOCKER-CT\ -\ \[COUNTERS\]|iptables-v4:+:DOCKER-FORWARD\ -\ \[COUNTERS\]|iptables-v4:+:DOCKER-INTERNAL\ -\ \[COUNTERS\]|iptables-v4:+:DOCKER-USER\ -\ \[COUNTERS\]) return 0 ;;
    iptables-v6:+:DOCKER\ -\ \[COUNTERS\]|iptables-v6:+:DOCKER-BRIDGE\ -\ \[COUNTERS\]|iptables-v6:+:DOCKER-CT\ -\ \[COUNTERS\]|iptables-v6:+:DOCKER-FORWARD\ -\ \[COUNTERS\]|iptables-v6:+:DOCKER-INTERNAL\ -\ \[COUNTERS\]|iptables-v6:+:DOCKER-USER\ -\ \[COUNTERS\]) return 0 ;;
    nft:-*[[:space:]]type\ filter\ hook\ forward\ priority\ filter\;\ policy\ accept\;|nft:+*[[:space:]]type\ filter\ hook\ forward\ priority\ filter\;\ policy\ drop\;|nft:+*'table ip raw {'|nft:+[[:space:]]chain\ PREROUTING\ \{|nft:+[[:space:]][[:space:]]type\ filter\ hook\ prerouting\ priority\ raw\;\ policy\ accept\;|nft:+\ \}|nft:+\}) return 0 ;;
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
  local family=$1 file=$2 line rule
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    if docker_initialization_line_allowed "$family" "$line"; then continue; fi
    rule=${line:1}
    rule=${rule#"${rule%%[![:space:]]*}"}
    case $family in
      iptables-v4)
        [[ $rule =~ ^\[COUNTERS\][[:space:]]-A[[:space:]]DOCKER-(FORWARD|INTERNAL|BRIDGE|CT)[[:space:]].*br-[0-9a-f]{12} ]] ||
          [[ $rule =~ ^\[COUNTERS\][[:space:]]-A[[:space:]]POSTROUTING[[:space:]].*br-[0-9a-f]{12}[[:space:]].*-j[[:space:]]MASQUERADE$ ]] || return 1 ;;
      iptables-v6)
        [[ $rule =~ ^\[COUNTERS\][[:space:]]-A[[:space:]]DOCKER-(FORWARD|INTERNAL|BRIDGE|CT)[[:space:]].*br-[0-9a-f]{12} ]] || return 1 ;;
      nft)
        [[ $rule =~ ^iifname[[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]oifname[[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]counter[[:space:]]packets[[:space:]]COUNTER[[:space:]]bytes[[:space:]]COUNTER[[:space:]]accept$ ]] ||
          [[ $rule =~ ^ip[[:space:]]saddr[[:space:]]\![=][[:space:]][0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]+[[:space:]]oifname[[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]counter[[:space:]]packets[[:space:]]COUNTER[[:space:]]bytes[[:space:]]COUNTER[[:space:]]drop$ ]] ||
          [[ $rule =~ ^ip[[:space:]]daddr[[:space:]]\![=][[:space:]][0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]+[[:space:]]iifname[[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]counter[[:space:]]packets[[:space:]]COUNTER[[:space:]]bytes[[:space:]]COUNTER[[:space:]]drop$ ]] ||
          [[ $rule =~ ^ip6[[:space:]]saddr[[:space:]]\![=][[:space:]][0-9a-fA-F:]+/[0-9]+[[:space:]]iifname[[:space:]]\![=][[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]oifname[[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]counter[[:space:]]packets[[:space:]]COUNTER[[:space:]]bytes[[:space:]]COUNTER[[:space:]]drop$ ]] ||
          [[ $rule =~ ^ip6[[:space:]]daddr[[:space:]]\![=][[:space:]][0-9a-fA-F:]+/[0-9]+[[:space:]]iifname[[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]oifname[[:space:]]\![=][[:space:]]\"br-[0-9a-f]{12}\"[[:space:]]counter[[:space:]]packets[[:space:]]COUNTER[[:space:]]bytes[[:space:]]COUNTER[[:space:]]drop$ ]] || return 1 ;;
      *) return 1 ;;
    esac
  done < "$file"
}

docker_initialization_diff_allowed() {
  local family=$1 file=$2 line raw=0 prerouting=0 output=0 commit=0 forward_old=0 forward_new=0 nft_drop_old=0 nft_drop_new=0 nft_raw=0 nft_prerouting=0 nft_prerouting_policy=0 nft_chain_end=0 nft_table_end=0
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    case "$family:$line" in
      iptables-v4:+\*raw) ((raw+=1)) ;;
      iptables-v4:+:PREROUTING\ ACCEPT\ \[COUNTERS\]) ((prerouting+=1)) ;;
      iptables-v4:+:OUTPUT\ ACCEPT\ \[COUNTERS\]) ((output+=1)) ;;
      iptables-v4:+COMMIT) ((commit+=1)) ;;
      iptables-v6:-:FORWARD\ ACCEPT\ \[COUNTERS\]) ((forward_old+=1)) ;;
      iptables-v6:+:FORWARD\ DROP\ \[COUNTERS\]) ((forward_new+=1)) ;;
      nft:-*[[:space:]]type\ filter\ hook\ forward\ priority\ filter\;\ policy\ accept\; ) ((nft_drop_old+=1)) ;;
      nft:+*[[:space:]]type\ filter\ hook\ forward\ priority\ filter\;\ policy\ drop\; ) ((nft_drop_new+=1)) ;;
      nft:+*'table ip raw {' ) ((nft_raw+=1)) ;;
      nft:+[[:space:]]chain\ PREROUTING\ \{ ) ((nft_prerouting+=1)) ;;
      nft:+[[:space:]][[:space:]]type\ filter\ hook\ prerouting\ priority\ raw\;\ policy\ accept\; ) ((nft_prerouting_policy+=1)) ;;
      nft:+\ \}) ((nft_chain_end+=1)) ;;
      nft:+\}) ((nft_table_end+=1)) ;;
      *) return 1 ;;
    esac
  done < "$file"
  case $family in
    iptables-v4) (( raw == 1 && prerouting == 1 && output == 1 && commit == 1 )) ;;
    iptables-v6) (( forward_old == 1 && forward_new == 1 )) ;;
    nft) (( nft_drop_old == 1 && nft_drop_new == 1 && nft_raw == 1 && nft_prerouting == 1 && nft_prerouting_policy == 1 && nft_chain_end == 1 && nft_table_end == 1 )) ;;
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
  local required=(iptables-v4 iptables-v6 nft sysctls services listeners test-containers test-networks test-volumes .complete)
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
