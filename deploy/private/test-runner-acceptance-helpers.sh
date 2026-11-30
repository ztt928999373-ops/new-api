#!/usr/bin/env bash
set -Eeuo pipefail
test_case=initialization
trap 'rc=$?; printf "HELPER_TEST_FAILED case=%s line=%s exit=%s\n" "${test_case:-unknown}" "$LINENO" "$rc" >&2' ERR
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
source "$here/runner-acceptance-helpers.sh"
source "$here/runner-acceptance-network.sh"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

printf 'same\n' > "$tmp/left"
printf 'same\n' > "$tmp/right"
compare_files "$tmp/left" "$tmp/right" "$tmp/diff.out"
[[ $diff_result == UNCHANGED ]]

printf '%s\n' ':FORWARD ACCEPT [0:0]' ':DOCKER - [0:0]' ':DOCKER-USER - [0:0]' '-A DOCKER -d 198.51.100.8 -j ACCEPT' '-A INPUT -d fd42:1c::10 -j DROP' > "$tmp/rule.diff"
sanitize_rule_diff "$tmp/rule.diff" > "$tmp/rule.sanitized"
grep -q '^:FORWARD ACCEPT \[0:0\]$' "$tmp/rule.sanitized"
grep -q '^:DOCKER - \[0:0\]$' "$tmp/rule.sanitized"
grep -q '^:DOCKER-USER - \[0:0\]$' "$tmp/rule.sanitized"
grep -q -- '-A DOCKER -d <IPV4> -j ACCEPT' "$tmp/rule.sanitized"
grep -q -- '-A INPUT -d <IPV6> -j DROP' "$tmp/rule.sanitized"
! grep -Eq '198\.51\.100\.8|fd42:1c::10' "$tmp/rule.sanitized"
printf 'net.ipv4.ip_forward=0\nnet.ipv6.conf.all.forwarding=0\n' > "$tmp/sysctls.before"
printf 'net.ipv4.ip_forward=1\nnet.ipv6.conf.all.forwarding=0\n' > "$tmp/sysctls.after"
sysctl_changes "$tmp/sysctls.before" "$tmp/sysctls.after" > "$tmp/sysctls.diff"
[[ $(<"$tmp/sysctls.diff") == $'net.ipv4.ip_forward\t0\t1' ]]

printf 'different\n' > "$tmp/right"
compare_files "$tmp/left" "$tmp/right" "$tmp/diff.out"
[[ $diff_result == CHANGED ]]
grep -q '^[-]same$' "$tmp/diff.out"

mkdir "$tmp/bin"
cat > "$tmp/bin/diff" <<'EOF'
#!/usr/bin/env bash
exit 2
EOF
chmod +x "$tmp/bin/diff"
if PATH="$tmp/bin:$PATH" compare_files "$tmp/left" "$tmp/right" "$tmp/diff.out"; then
  echo 'diff execution error was accepted' >&2
  exit 1
else
  [[ $diff_result == ERROR ]]
fi

test_case=daemon-settings-jq
jq_cases=NOT_RUN
if command -v jq >/dev/null 2>&1; then
  jq_cases=PASS
  printf '{}\n' > "$tmp/settings.json"
  validate_daemon_network_settings "$tmp/settings.json"
  printf '{"iptables":true,"ip6tables":true,"allow-direct-routing":false}\n' > "$tmp/settings.json"
  validate_daemon_network_settings "$tmp/settings.json"
  for invalid in \
    '{"iptables":false}' \
    '{"ip6tables":false}' \
    '{"allow-direct-routing":true}' \
    '{"iptables":"false"}' \
    '{"ip6tables":null}' \
    '{"allow-direct-routing":0}'; do
    printf '%s\n' "$invalid" > "$tmp/settings.json"
    if validate_daemon_network_settings "$tmp/settings.json"; then
      echo "unsafe daemon settings were accepted: $invalid" >&2
      exit 1
    fi
  done
else
  [[ ${ALLOW_MISSING_JQ_TESTS:-0} == 1 ]] || { echo 'jq is required for daemon-settings test cases.' >&2; exit 1; }
  echo 'DOCKER_DAEMON_JQ_CASES=NOT_RUN (jq unavailable)'
fi

test_case=apt-source-parsing
line='deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable'
parse_one_line_docker_source "$line"
[[ $parsed_source_type == deb &&
   $parsed_source_arch == amd64 &&
   $parsed_source_signed_by == /etc/apt/keyrings/docker.asc &&
   $parsed_source_uri == https://download.docker.com/linux/ubuntu &&
   $parsed_source_suite == noble &&
   $parsed_source_component == stable ]]
line='deb [signed-by=/etc/apt/keyrings/docker.asc,arch=amd64] https://download.docker.com/linux/ubuntu noble stable'
parse_one_line_docker_source "$line"
[[ $parsed_source_arch == amd64 && $parsed_source_signed_by == /etc/apt/keyrings/docker.asc ]]
for invalid in \
  'deb https://download.docker.com/linux/ubuntu noble stable' \
  'deb [arch=arm64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable' \
  'deb [arch=amd64 arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable' \
  'deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc trusted=yes] https://download.docker.com/linux/ubuntu noble stable' \
  'deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable extra'; do
  if parse_one_line_docker_source "$invalid"; then
    echo "invalid Docker APT source was accepted: $invalid" >&2
    exit 1
  fi
done

policy='docker-ce:
  Installed: (none)
  Candidate: 5:30.0.0-1~ubuntu.24.04~noble
  Version table:
     5:30.0.0-1~ubuntu.24.04~noble 500
        500 https://download.docker.com/linux/ubuntu noble/stable amd64 Packages
     5:29.0.0-1~ubuntu.24.04~noble 500
        500 https://archive.ubuntu.com/ubuntu noble-updates/universe amd64 Packages'
origins=$(candidate_origins "$policy" '5:30.0.0-1~ubuntu.24.04~noble')
[[ $origins == '500 https://download.docker.com/linux/ubuntu noble/stable amd64 Packages' ]]
test_case=nftables-normalization
printf '# Generation ID: 15\ntable inet filter { chain input { counter packets 1 bytes 64 accept comment "policy" } } # handle 11\n' > "$tmp/nft.before"
printf '# Generation ID: 99\ntable inet filter { chain input { counter packets 90 bytes 800 accept comment "policy" } } # handle 27\n' > "$tmp/nft.after"
normalize_firewall nft "$tmp/nft.before" "$tmp/nft.before.normalized"
normalize_firewall nft "$tmp/nft.after" "$tmp/nft.after.normalized"
compare_files "$tmp/nft.before.normalized" "$tmp/nft.after.normalized" "$tmp/firewall.diff"
[[ $diff_result == UNCHANGED ]]
printf '# Generated by iptables-save v1 on 2026-01-01\n-A INPUT -p tcp -m conntrack --ctstate NEW -j ACCEPT [1:64]\n# Completed on 2026-01-01\n' > "$tmp/iptables.before"
printf '# Generated by iptables-save v1 on 2026-01-02\n-A INPUT -p tcp -m conntrack --ctstate NEW -j ACCEPT [90:800]\n# Completed on 2026-01-02\n' > "$tmp/iptables.after"
normalize_firewall iptables-v4 "$tmp/iptables.before" "$tmp/iptables.before.normalized"
normalize_firewall iptables-v4 "$tmp/iptables.after" "$tmp/iptables.after.normalized"
compare_files "$tmp/iptables.before.normalized" "$tmp/iptables.after.normalized" "$tmp/firewall.diff"
[[ $diff_result == UNCHANGED ]]

mkdir "$tmp/mock-bin"
cat > "$tmp/mock-bin/mkdir" <<'EOF'
#!/usr/bin/env bash
if [[ $1 == -m ]]; then shift 2; fi
exec /usr/bin/mkdir "$@"
EOF
cat > "$tmp/mock-bin/sudo" <<'EOF'
#!/usr/bin/env bash
if [[ $1 == iptables-save && ${MOCK_IPTABLES_FAIL:-0} == 1 ]]; then exit 31; fi
exec "$@"
EOF
cat > "$tmp/mock-bin/iptables-save" <<'EOF'
#!/usr/bin/env bash
printf '*filter\n:INPUT ACCEPT [0:0]\n:DOCKER-FORWARD - [0:0]\nCOMMIT\n'
EOF
cat > "$tmp/mock-bin/ip6tables-save" <<'EOF'
#!/usr/bin/env bash
printf '*filter\n:INPUT ACCEPT [0:0]\nCOMMIT\n'
EOF
cat > "$tmp/mock-bin/nft" <<'EOF'
#!/usr/bin/env bash
[[ ${MOCK_NFT_FAIL:-0} != 1 ]] || exit 32
printf 'table inet filter { chain input { type filter hook input priority 0; policy accept; } }\n'
EOF
cat > "$tmp/mock-bin/sysctl" <<'EOF'
#!/usr/bin/env bash
printf '0\n'
EOF
cat > "$tmp/mock-bin/systemctl" <<'EOF'
#!/usr/bin/env bash
printf 'LoadState=loaded\nActiveState=inactive\n'
EOF
cat > "$tmp/mock-bin/ss" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
cat > "$tmp/mock-bin/sed" <<'EOF'
#!/usr/bin/env bash
[[ ${MOCK_SED_FAIL:-0} != 1 ]] || exit 33
exec /usr/bin/sed "$@"
EOF
cat > "$tmp/mock-bin/sort" <<'EOF'
#!/usr/bin/env bash
[[ ${MOCK_SORT_FAIL:-0} != 1 ]] || exit 34
exec /usr/bin/sort "$@"
EOF
cat > "$tmp/mock-bin/comm" <<'EOF'
#!/usr/bin/env bash
[[ ${MOCK_COMM_FAIL:-0} != 1 ]] || exit 35
exec /usr/bin/comm "$@"
EOF
cat > "$tmp/mock-bin/ip" <<'EOF'
#!/usr/bin/env bash
[[ ${MOCK_IP_FAIL:-0} != 1 ]] || exit 36
default_json='[{"ifname":"br-a1b2c3d4e5f6","linkinfo":{"info_kind":"bridge"},"addr_info":[{"local":"172.18.0.1"}]}]'
printf '%s\n' "${MOCK_IP_LINK_JSON:-$default_json}"
EOF
cat > "$tmp/mock-bin/docker" <<'EOF'
#!/usr/bin/env bash
case $1 in
  --host) shift 2 ;;
esac
case $1 in
  ps)
    [[ ${MOCK_DOCKER_RESIDUE:-0} != 1 ]] || printf 'suanjie-private-deadbeef-app\n'
    exit 0
    ;;
  network)
    shift
    if [[ $1 == ls && " $* " == *" --no-trunc "* ]]; then
      [[ ${MOCK_DOCKER_NETWORK_LS_FAIL:-0} != 1 ]] || exit 41
      [[ ${MOCK_DOCKER_DETAIL_NETWORKS:-0} != 1 ]] || printf '%s\n' 'a1b2c3d4e5f60000000000000000000000000000000000000000000000000000 deploy-01c-mock-1'
      exit 0
    fi
    if [[ $1 == inspect ]]; then
      [[ ${MOCK_DOCKER_INSPECT_FAIL:-0} != 1 ]] || exit 42
      default_json='[{"Id":"a1b2c3d4e5f60000000000000000000000000000000000000000000000000000","Name":"deploy-01c-mock-1","Driver":"bridge","IPAM":{"Config":[{"Subnet":"172.18.0.0/16","Gateway":"172.18.0.1"}]}}]'
      printf '%s\n' "${MOCK_NETWORK_INSPECT_JSON:-$default_json}"
      exit 0
    fi
    [[ ${MOCK_DOCKER_RESIDUE:-0} != 1 ]] || printf 'suanjie-private-deadbeef_default\n'
    exit 0
    ;;
  volume)
    [[ ${MOCK_DOCKER_RESIDUE:-0} != 1 ]] || printf 'suanjie-private-deadbeef_app-data\n'
    exit 0
    ;;
  *) exit 40 ;;
esac
EOF
chmod +x "$tmp/mock-bin/"*
PATH="$tmp/mock-bin:$PATH"
mock_json_cases=NOT_RUN
if command -v jq >/dev/null 2>&1; then
  mock_json_cases=PASS
  test_case=mock-json-defaults
  command ip -j link | jq -e 'type == "array" and length == 1 and .[0].ifname == "br-a1b2c3d4e5f6"' >/dev/null
  command docker network inspect deploy-01c-mock-1 | jq -e 'type == "array" and length == 1 and .[0].Name == "deploy-01c-mock-1"' >/dev/null
  test_case=mock-json-custom
  MOCK_IP_LINK_JSON='[{"ifname":"custombr0"}]' command ip -j link | jq -e '.[0].ifname == "custombr0"' >/dev/null
  MOCK_NETWORK_INSPECT_JSON='[{"Id":"custom","Name":"custom-network"}]' command docker network inspect custom-network | jq -e '.[0].Name == "custom-network"' >/dev/null
else
  echo 'MOCK_JSON_CASES=NOT_RUN (jq unavailable)'
fi
raw="$tmp/network-tests"
GITHUB_RUN_ID=mock
GITHUB_RUN_ATTEMPT=1
mkdir -p "$raw"
docker_local() { docker --host unix:///var/run/docker.sock "$@"; }
record() { printf '%s\n' "$*"; }
record_sanitized_rule_diff() { record "SANITIZED_DIFF=$1"; sanitize_rule_diff "$2"; }
snapshot_output=$(snapshot_network_state good)
grep -q '^NETWORK_TEST_RESOURCES_AT_good=NONE$' <<< "$snapshot_output"
grep -q '^NETWORK_STATE_SNAPSHOT=good$' <<< "$snapshot_output"
if network_output=$(MOCK_DOCKER_NETWORK_LS_FAIL=1 snapshot_test_network_details "$tmp/network-details-failed" 2>&1); then
  echo 'Docker network list failure was accepted as an empty network inventory' >&2
  exit 1
fi
[[ ! -s $tmp/network-details-failed ]]
if network_output=$(MOCK_DOCKER_DETAIL_NETWORKS=1 MOCK_DOCKER_INSPECT_FAIL=1 snapshot_test_network_details "$tmp/network-inspect-failed" 2>&1); then
  echo 'Docker network inspect failure was accepted' >&2
  exit 1
fi
grep -q '^NETWORK_INSPECT_FAILED EXIT=42$' <<< "$network_output"
test_case=network-json-mocks
network_metadata_cases=NOT_RUN
if command -v jq >/dev/null 2>&1; then
  network_metadata_cases=PASS
  metadata_id=a1b2c3d4e5f60000000000000000000000000000000000000000000000000000
  for options in omitted empty missing-name; do
    case $options in
      omitted) option_json= ;;
      empty) option_json=',"Options":{}' ;;
      missing-name) option_json=',"Options":{"com.docker.network.bridge.enable_icc":"true"}' ;;
    esac
    json="[{\"Id\":\"$metadata_id\",\"Name\":\"deploy-01c-mock-1\",\"Driver\":\"bridge\",\"IPAM\":{\"Config\":[{\"Subnet\":\"172.18.0.0/16\",\"Gateway\":\"172.18.0.1\"}]}$option_json}]"
    parsed=$(MOCK_IP_LINK_JSON='[{"ifname":"br-a1b2c3d4e5f6","linkinfo":{"info_kind":"bridge"},"addr_info":[{"local":"172.18.0.1"}] }]' test_network_metadata "$metadata_id" deploy-01c-mock-1 "$json")
    [[ $parsed == *$'\tbr-a1b2c3d4e5f6\t'* ]]
  done
  json="[{\"Id\":\"$metadata_id\",\"Name\":\"deploy-01c-mock-1\",\"Driver\":\"bridge\",\"Options\":{\"com.docker.network.bridge.name\":\"custombr0\"},\"IPAM\":{\"Config\":[{\"Subnet\":\"172.18.0.0/16\",\"Gateway\":\"172.18.0.1\"}]}}]"
  parsed=$(MOCK_IP_LINK_JSON='[{"ifname":"custombr0","linkinfo":{"info_kind":"bridge"},"addr_info":[{"local":"172.18.0.1"}] }]' test_network_metadata "$metadata_id" deploy-01c-mock-1 "$json")
  [[ $parsed == *$'\tcustombr0\t'* ]]
  if MOCK_IP_LINK_JSON='[{"ifname":"wrongbr0","linkinfo":{"info_kind":"bridge"},"addr_info":[{"local":"172.18.0.1"}] }]' test_network_metadata "$metadata_id" deploy-01c-mock-1 "$json" >/dev/null 2>&1; then
    echo 'network metadata accepted an unrelated bridge interface' >&2
    exit 1
  fi
  if MOCK_IP_FAIL=1 test_network_metadata "$metadata_id" deploy-01c-mock-1 "$json" >/dev/null 2>&1; then
    echo 'network metadata accepted a failed bridge inspection' >&2
    exit 1
  fi
  if test_network_metadata "$metadata_id" deploy-01c-mock-1 "[{\"Id\":\"$metadata_id\",\"Name\":\"deploy-01c-mock-1\",\"Driver\":\"bridge\",\"IPAM\":{\"Config\":[]}}]" >/dev/null 2>&1; then
    echo 'network metadata accepted invalid IPAM' >&2
    exit 1
  fi
  MOCK_DOCKER_DETAIL_NETWORKS=1 snapshot_test_network_details "$tmp/network-details"
  grep -q $'^a1b2c3d4e5f60000000000000000000000000000000000000000000000000000\tdeploy-01c-mock-1\tbridge\tbr-a1b2c3d4e5f6\t172.18.0.0/16\t$' "$tmp/network-details"
else
  echo 'NETWORK_METADATA_JQ_CASES=NOT_RUN (jq unavailable)'
fi
for inventory in 'deploy-01c-run-1' 'suanjie-private-project' 'suanjie-smoke-run' 'anonymous-volume com.docker.compose.project=suanjie-private-project'; do
  printf '%s\n' "$inventory" > "$tmp/resource-inventory"
  [[ $(test_resource_inventory "$tmp/resource-inventory") == PRESENT ]]
done
grep() { return 2; }
if test_resource_inventory "$tmp/resource-inventory" >/dev/null 2>&1; then echo 'resource grep error was treated as a clean inventory' >&2; exit 1; else [[ $? == 2 ]]; fi
unset -f grep
snapshot_network_state good-after >/dev/null
compare_output=$(compare_network_state good good-after)
grep -q 'NETWORK_PHASE_good_TO_good-after_IPTABLES-V4=UNCHANGED' <<< "$compare_output"
printf '*filter\n:INPUT ACCEPT [0:0]\n-A INPUT -p tcp -j DROP\nCOMMIT\n' > "$raw/network-good-after/iptables-v4"
if compare_network_state good good-after >/dev/null 2>&1; then
  echo 'unexpected persistent firewall policy change was accepted' >&2
  exit 1
fi
printf '*filter\n:INPUT ACCEPT [0:0]\nCOMMIT\n' > "$raw/network-good-after/iptables-v4"
cp -a "$raw/network-good" "$raw/network-transient"
printf 'transient\n' > "$raw/network-transient/.complete"
printf '*filter\n:INPUT ACCEPT [0:0]\n:DOCKER-FORWARD - [0:0]\n[0:0] -A DOCKER-FORWARD -i br-a1b2c3d4e5f6 -o br-a1b2c3d4e5f6 -j ACCEPT\nCOMMIT\n' > "$raw/network-transient/iptables-v4"
printf 'deploy-01c-mock-1\n' > "$raw/network-transient/test-networks"
printf 'a1b2c3d4e5f6%052d\tdeploy-01c-mock-1\tbridge\tbr-a1b2c3d4e5f6\t172.18.0.0/16\t\n' 0 > "$raw/network-transient/test-network-details"
compare_network_state good transient 1 >/dev/null
printf 'unrelated-network\n' > "$raw/network-transient/test-networks"
if compare_network_state good transient 1 >/dev/null 2>&1; then echo 'unrelated transient resource was accepted' >&2; exit 1; fi
printf 'deploy-01c-mock-1\n' > "$raw/network-transient/test-networks"
printf '*filter\n:INPUT ACCEPT [0:0]\n-A INPUT -p tcp -j DROP\nCOMMIT\n' > "$raw/network-transient/iptables-v4"
if compare_network_state good transient 1 >/dev/null 2>&1; then
  echo 'unexpected non-Docker firewall policy transition was accepted' >&2
  exit 1
fi

make_network_fixture() {
  local phase=$1 v4=$2 v6=$3 nft=$4 all_forwarding=$5 default_forwarding=$6
  local path="$raw/network-$phase"
  mkdir -m 700 -p "$path"
  printf '%s\n' "$phase" > "$path/.complete"
  printf '%b\n' "$v4" > "$path/iptables-v4"
  printf '%b\n' "$v6" > "$path/iptables-v6"
  printf '%b\n' "$nft" > "$path/nft"
  printf 'net.ipv4.ip_forward=0\nnet.ipv6.conf.all.forwarding=%s\nnet.ipv6.conf.default.forwarding=%s\nnet.ipv6.conf.all.disable_ipv6=0\nnet.bridge.bridge-nf-call-iptables=UNAVAILABLE\nnet.bridge.bridge-nf-call-ip6tables=UNAVAILABLE\n' "$all_forwarding" "$default_forwarding" > "$path/sysctls"
  printf 'docker=active\ncontainerd=active\nufw=NOT_INSTALLED\nssh=active\naliyun=active\ncloudmonitor=active\n' > "$path/services"
  printf 'tcp LISTEN 127.0.0.1:22\n' > "$path/listeners"
  : > "$path/test-containers"
  : > "$path/test-networks"
  : > "$path/test-network-details"
  : > "$path/test-volumes"
}

write_structured_nft_fixture() {
  local destination=$1 policy=$2 include_network=$3 bridge=$4 ipv4=$5 ipv6=$6 include_raw=${7:-1}
  {
    printf 'table ip nat {\n chain POSTROUTING {\n  type nat hook postrouting priority srcnat; policy accept;\n'
    if [[ $include_network == v4 ]]; then
      printf '  ip saddr %s oifname != "%s" counter packets 7 bytes 512 masquerade\n' "$ipv4" "$bridge"
    fi
    printf ' }\n}\ntable ip filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy accept;\n }\n chain DOCKER-FORWARD {\n'
    if [[ $include_network == v4 ]]; then
      printf '  iifname "%s" counter packets 11 bytes 1024 accept\n' "$bridge"
    elif [[ $include_network == ipv6 ]]; then
      printf '  iifname "%s" oifname "%s" counter packets 13 bytes 2048 accept\n' "$bridge" "$bridge"
    fi
    printf ' }\n chain DOCKER {\n'
    if [[ $include_network == v4 ]]; then
      printf '  iifname != "%s" oifname "%s" counter packets 17 bytes 2560 drop\n' "$bridge" "$bridge"
    fi
    printf ' }\n chain DOCKER-BRIDGE {\n'
    if [[ $include_network == v4 ]]; then
      printf '  oifname "%s" counter packets 19 bytes 3072 jump DOCKER\n' "$bridge"
    fi
    printf ' }\n chain DOCKER-CT {\n'
    if [[ $include_network == v4 ]]; then
      printf '  oifname "%s" ct state related,established counter packets 23 bytes 4096 accept\n' "$bridge"
    fi
    printf ' }\n chain DOCKER-INTERNAL {\n'
    if [[ $include_network == ipv6 ]]; then
      printf '  ip saddr != %s oifname "%s" counter packets 29 bytes 5120 drop\n' "$ipv4" "$bridge"
      printf '  ip daddr != %s iifname "%s" counter packets 31 bytes 6144 drop\n' "$ipv4" "$bridge"
    fi
    printf ' }\n}\ntable ip6 nat {\n chain DOCKER {\n }\n}\ntable ip6 filter {\n chain DOCKER-FORWARD {\n'
    if [[ $include_network == ipv6 ]]; then
      printf '  iifname "%s" oifname "%s" counter packets 37 bytes 7168 accept\n' "$bridge" "$bridge"
    fi
    printf ' }\n chain FORWARD {\n  type filter hook forward priority filter; policy %s;\n }\n chain DOCKER-INTERNAL {\n' "$policy"
    if [[ $include_network == ipv6 ]]; then
      printf '  ip6 saddr != %s iifname != "%s" oifname "%s" counter packets 41 bytes 8192 drop\n' "$ipv6" "$bridge" "$bridge"
      printf '  ip6 daddr != %s iifname "%s" oifname != "%s" counter packets 43 bytes 9216 drop\n' "$ipv6" "$bridge" "$bridge"
    fi
    printf ' }\n}\n'
    if [[ $include_raw == 1 ]]; then
      printf 'table ip raw {\n chain PREROUTING {\n  type filter hook prerouting priority raw; policy accept;\n }\n}\n'
    fi
  } > "$destination"
}

make_network_fixture postinstall '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' 'table ip6 filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy accept;\n }\n}' 0 0
make_network_fixture first-network-init '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' 'table ip6 filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy accept;\n }\n}' 0 0
printf 'deploy-01c-mock-1\n' > "$raw/network-first-network-init/test-networks"
printf 'c407415bf2c0%052d\tdeploy-01c-mock-1\tbridge\tbr-c407415bf2c0\t172.18.0.0/16\t\n' 0 > "$raw/network-first-network-init/test-network-details"
make_network_fixture pre-business '*raw\n:PREROUTING ACCEPT [COUNTERS]\n:OUTPUT ACCEPT [COUNTERS]\nCOMMIT\n*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' '*filter\n:FORWARD DROP [COUNTERS]\nCOMMIT' 'table ip6 filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy drop;\n }\n}\ntable ip raw {\n chain PREROUTING {\n  type filter hook prerouting priority raw; policy accept;\n }\n}' 1 1
write_structured_nft_fixture "$raw/network-postinstall/nft" accept 0 br-c407415bf2c0 172.18.0.0/16 fd42:1c::/64 0
write_structured_nft_fixture "$raw/network-first-network-init/nft" accept v4 br-c407415bf2c0 172.18.0.0/16 fd42:1c::/64 0
write_structured_nft_fixture "$raw/network-pre-business/nft" drop 0 br-1145bfd54216 172.18.0.0/16 fd42:1c::/64
cp -a "$raw/network-pre-business" "$raw/network-after-cleanup"
printf '%s\n' after-cleanup > "$raw/network-after-cleanup/.complete"
initialization_output=$(review_docker_global_initialization postinstall pre-business)
grep -q 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=PASS' <<< "$initialization_output"
grep -q 'DOCKER_GLOBAL_INITIALIZATION_TEST-VOLUMES=UNCHANGED' <<< "$initialization_output"
test_case=r8-real-report-replay
r8_expected="$tmp/r8-expected.rules"
r8_actual_before="$tmp/r8-before.records"
r8_actual_after="$tmp/r8-after.records"
sed -E 's/<IPV4>\/16/172.18.0.0\/16/g; s/br-<ID>/br-c407415bf2c0/g' "$here/testdata/r8-initial-ipv4-nft-rules.txt" | grep '^RULE|' | sort > "$r8_expected"
normalize_firewall nft "$raw/network-postinstall/nft" "$tmp/r8-before.normalized" || exit 1
normalize_firewall nft "$raw/network-first-network-init/nft" "$tmp/r8-after.normalized" || exit 1
nft_state_records "$tmp/r8-before.normalized" | sort > "$r8_actual_before" || exit 1
nft_state_records "$tmp/r8-after.normalized" | sort > "$r8_actual_after" || exit 1
comm -13 "$r8_actual_before" "$r8_actual_after" | sort > "$tmp/r8-actual-added.rules" || exit 1
cmp -s "$r8_expected" "$tmp/r8-actual-added.rules" || { diff -u "$r8_expected" "$tmp/r8-actual-added.rules"; exit 1; }
! grep -q '^TABLE|ip|raw$' "$r8_actual_after"
compare_network_state postinstall first-network-init 1 >/dev/null
{
  cat "$raw/network-first-network-init/nft"
  printf 'table ip raw {\n chain PREROUTING {\n  type filter hook prerouting priority raw; policy accept;\n }\n}\n'
} > "$tmp/r4-first-network.nft"
nft_transient_state_delta_allowed "$raw/network-postinstall/nft" "$tmp/r4-first-network.nft" "$raw/postinstall-to-first-network-init.network-context" postinstall
sed 's/priority raw/priority filter/' "$tmp/r4-first-network.nft" > "$tmp/invalid-raw-init.nft"
if nft_transient_state_delta_allowed "$raw/network-postinstall/nft" "$tmp/invalid-raw-init.nft" "$raw/postinstall-to-first-network-init.network-context" postinstall >/dev/null; then
  echo 'R4 transient comparison accepted a noncanonical raw table initialization' >&2
  exit 1
fi
grep -q '^BEGIN postinstall_TO_first-network-init_nft$' "$here/testdata/r4-firewall-diffs.txt"
cp "$raw/network-pre-business/sysctls" "$tmp/pre-business.sysctls"
cp -a "$raw/network-pre-business" "$raw/network-before-ipv6-network"
printf 'before-ipv6-network\n' > "$raw/network-before-ipv6-network/.complete"
sed -i 's/net.ipv6.conf.all.forwarding=1/net.ipv6.conf.all.forwarding=0/; s/net.ipv6.conf.default.forwarding=1/net.ipv6.conf.default.forwarding=0/' "$raw/network-before-ipv6-network/sysctls"
sed -i 's/:FORWARD DROP \[COUNTERS\]/:FORWARD ACCEPT [COUNTERS]/' "$raw/network-before-ipv6-network/iptables-v6"
write_structured_nft_fixture "$raw/network-before-ipv6-network/nft" accept 0 br-1145bfd54216 172.18.0.0/16 fd42:1c::/64
compare_network_state first-network-init before-ipv6-network 1 >/dev/null
cp -a "$raw/network-before-ipv6-network" "$raw/network-ipv6-network-created"
printf 'ipv6-network-created\n' > "$raw/network-ipv6-network-created/.complete"
sed -i 's/net.ipv6.conf.all.forwarding=0/net.ipv6.conf.all.forwarding=1/; s/net.ipv6.conf.default.forwarding=0/net.ipv6.conf.default.forwarding=1/' "$raw/network-ipv6-network-created/sysctls"
printf 'deploy-01c-mock-1\n' > "$raw/network-ipv6-network-created/test-networks"
printf '1145bfd54216%052d\tdeploy-01c-mock-1-ipv6\tbridge\tbr-1145bfd54216\t172.18.0.0/16\tfd42:1c::/64\n' 0 > "$raw/network-ipv6-network-created/test-network-details"
write_structured_nft_fixture "$raw/network-ipv6-network-created/nft" drop ipv6 br-1145bfd54216 172.18.0.0/16 fd42:1c::/64
sed -i 's/:FORWARD ACCEPT \[COUNTERS\]/:FORWARD DROP [COUNTERS]/' "$raw/network-ipv6-network-created/iptables-v6"
network_transition_context before-ipv6-network ipv6-network-created "$tmp/direct-context" "$raw"
grep -q '^ADD' "$tmp/direct-context"
if MOCK_SORT_FAIL=1 network_transition_context before-ipv6-network ipv6-network-created "$tmp/sort-failed-context" "$raw"; then
  echo 'network context accepted a sort execution error' >&2
  exit 1
fi
if MOCK_COMM_FAIL=1 network_transition_context before-ipv6-network ipv6-network-created "$tmp/comm-failed-context" "$raw"; then
  echo 'network context accepted a comm execution error' >&2
  exit 1
fi
sed -E 's/counter packets [0-9]+ bytes [0-9]+/counter packets 987 bytes 654321/g' "$raw/network-ipv6-network-created/nft" > "$tmp/counter-changed.nft"
nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/counter-changed.nft" "$tmp/direct-context" before-ipv6-network
sed 's/br-1145bfd54216/br-000000000000/g' "$tmp/counter-changed.nft" > "$tmp/wrong-interface.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/wrong-interface.nft" "$tmp/direct-context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted an unexpected bridge interface' >&2
  exit 1
fi
sed 's/172.18.0.0\/16/172.19.0.0\/16/g' "$tmp/counter-changed.nft" > "$tmp/wrong-subnet.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/wrong-subnet.nft" "$tmp/direct-context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted an unexpected subnet' >&2
  exit 1
fi
cp "$raw/network-pre-business/nft" "$raw/network-after-cleanup/nft"
printf '%s\n' '[COUNTERS] -A DOCKER-FORWARD -i br-1145bfd54216 -o br-1145bfd54216 -j ACCEPT' >> "$raw/network-ipv6-network-created/iptables-v4"
printf '%s\n' '[COUNTERS] -A DOCKER-INTERNAL ! -s 172.18.0.0/16 -o br-1145bfd54216 -j DROP' >> "$raw/network-ipv6-network-created/iptables-v4"
printf '%s\n' '[COUNTERS] -A DOCKER-INTERNAL ! -d 172.18.0.0/16 -i br-1145bfd54216 -j DROP' >> "$raw/network-ipv6-network-created/iptables-v4"
printf '%s\n' '[COUNTERS] -A DOCKER-FORWARD -i br-1145bfd54216 -o br-1145bfd54216 -j ACCEPT' >> "$raw/network-ipv6-network-created/iptables-v6"
printf '%s\n' '[COUNTERS] -A DOCKER-INTERNAL ! -s fd42:1c::/64 ! -i br-1145bfd54216 -o br-1145bfd54216 -j DROP' >> "$raw/network-ipv6-network-created/iptables-v6"
printf '%s\n' '[COUNTERS] -A DOCKER-INTERNAL ! -d fd42:1c::/64 -i br-1145bfd54216 ! -o br-1145bfd54216 -j DROP' >> "$raw/network-ipv6-network-created/iptables-v6"
printf '%s\n' '        iifname "br-1145bfd54216" oifname "br-1145bfd54216" counter packets COUNTER bytes COUNTER accept' >> "$raw/network-ipv6-network-created/nft"
printf '%s\n' \
  '        ip saddr != 172.18.0.0/16 oifname "br-1145bfd54216" counter packets COUNTER bytes COUNTER drop' \
  '        ip daddr != 172.18.0.0/16 iifname "br-1145bfd54216" counter packets COUNTER bytes COUNTER drop' \
  '        ip6 saddr != fd42:1c::/64 iifname != "br-1145bfd54216" oifname "br-1145bfd54216" counter packets COUNTER bytes COUNTER drop' \
  '        ip6 daddr != fd42:1c::/64 iifname "br-1145bfd54216" oifname != "br-1145bfd54216" counter packets COUNTER bytes COUNTER drop' >> "$raw/network-ipv6-network-created/nft"
compare_network_state before-ipv6-network ipv6-network-created 1 >/dev/null
test_case=r9-real-ipv6-rule-structure-replay
r9_fixture="$here/testdata/r9-ipv6-network-rules.txt"
sed -E 's/<IPV4>\/16/172.18.0.0\/16/g; s/<IPV6>\/64/fd42:1c::\/64/g; s/br-<ID>/br-1145bfd54216/g' "$r9_fixture" > "$tmp/r9-expanded-fixture"
for family in iptables-v4 iptables-v6; do
  if [[ $family == iptables-v4 ]]; then fixture_key=IPTABLES_V4_ADD; else fixture_key=IPTABLES_V6_ADD; fi
  awk -F '|' -v key="$fixture_key" '$1 == key {sub(/^[^|]*\|/, ""); print}' "$tmp/r9-expanded-fixture" | sort > "$tmp/r9-$family-expected-add"
  grep '^+' "$raw/$family.before-ipv6-network-to-ipv6-network-created.diff" | grep -v '^+++' | grep -v '^+:FORWARD ' | cut -c2- | sort > "$tmp/r9-$family-actual-add"
  cmp -s "$tmp/r9-$family-expected-add" "$tmp/r9-$family-actual-add" || { diff -u "$tmp/r9-$family-expected-add" "$tmp/r9-$family-actual-add"; exit 1; }
done
grep '^IPTABLES_V6_POLICY_ADD|' "$tmp/r9-expanded-fixture" | sed 's/^IPTABLES_V6_POLICY_ADD|//' > "$tmp/r9-iptables-v6-policy-expected-add"
grep '^IPTABLES_V6_POLICY_REMOVE|' "$tmp/r9-expanded-fixture" | sed 's/^IPTABLES_V6_POLICY_REMOVE|//' > "$tmp/r9-iptables-v6-policy-expected-remove"
grep '^+' "$raw/iptables-v6.before-ipv6-network-to-ipv6-network-created.diff" | grep -v '^+++' | grep '^+:FORWARD ' | cut -c2- > "$tmp/r9-iptables-v6-policy-actual-add"
grep '^-' "$raw/iptables-v6.before-ipv6-network-to-ipv6-network-created.diff" | grep -v '^---' | grep '^-:FORWARD ' | cut -c2- > "$tmp/r9-iptables-v6-policy-actual-remove"
cmp -s "$tmp/r9-iptables-v6-policy-expected-add" "$tmp/r9-iptables-v6-policy-actual-add" || exit 1
cmp -s "$tmp/r9-iptables-v6-policy-expected-remove" "$tmp/r9-iptables-v6-policy-actual-remove" || exit 1
for family in iptables-v4 iptables-v6; do
  if [[ $family == iptables-v4 ]]; then fixture_key=IPTABLES_V4_ADD; else fixture_key=IPTABLES_V6_ADD; fi
  awk -F '|' -v key="$fixture_key" '$1 == key {sub(/^[^|]*\|/, ""); print}' "$tmp/r9-expanded-fixture" | sort > "$tmp/r9-$family-expected-remove"
done
grep '^NFT_ADD|' "$tmp/r9-expanded-fixture" | sed 's/^NFT_ADD|//' | sort > "$tmp/r9-nft-expected-add"
normalize_firewall nft "$raw/network-before-ipv6-network/nft" "$tmp/r9-nft-before.normalized" || exit 1
normalize_firewall nft "$raw/network-ipv6-network-created/nft" "$tmp/r9-nft-created.normalized" || exit 1
nft_state_records "$tmp/r9-nft-before.normalized" | sort > "$tmp/r9-nft-before.records" || exit 1
nft_state_records "$tmp/r9-nft-created.normalized" | sort > "$tmp/r9-nft-created.records" || exit 1
comm -13 "$tmp/r9-nft-before.records" "$tmp/r9-nft-created.records" | grep '^RULE|' | sort > "$tmp/r9-nft-actual-add" || exit 1
cmp -s "$tmp/r9-nft-expected-add" "$tmp/r9-nft-actual-add" || { diff -u "$tmp/r9-nft-expected-add" "$tmp/r9-nft-actual-add"; exit 1; }
grep '^NFT_POLICY_REMOVE|' "$tmp/r9-expanded-fixture" | sed 's/^NFT_POLICY_REMOVE|//' > "$tmp/r9-nft-expected-policy-remove"
grep '^NFT_POLICY_ADD|' "$tmp/r9-expanded-fixture" | sed 's/^NFT_POLICY_ADD|//' > "$tmp/r9-nft-expected-policy-add"
comm -23 "$tmp/r9-nft-before.records" "$tmp/r9-nft-created.records" | grep '^POLICY|ip6|filter|FORWARD|' > "$tmp/r9-nft-actual-policy-remove"
comm -13 "$tmp/r9-nft-before.records" "$tmp/r9-nft-created.records" | grep '^POLICY|ip6|filter|FORWARD|' > "$tmp/r9-nft-actual-policy-add"
cmp -s "$tmp/r9-nft-expected-policy-remove" "$tmp/r9-nft-actual-policy-remove" || exit 1
cmp -s "$tmp/r9-nft-expected-policy-add" "$tmp/r9-nft-actual-policy-add" || exit 1
structured_context="$raw/before-ipv6-network-to-ipv6-network-created.network-context"
structured_after="$tmp/structured-nft-after"
cp "$raw/network-ipv6-network-created/nft" "$structured_after"
sed 's/br-1145bfd54216/br-000000000000/' "$structured_after" > "$tmp/wrong-bridge.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/wrong-bridge.nft" "$structured_context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted a rule attached to the wrong bridge' >&2
  exit 1
fi
sed 's/^table ip6 filter {/table ip6 nat {/' "$structured_after" > "$tmp/wrong-table.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/wrong-table.nft" "$structured_context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted a rule in the wrong table' >&2
  exit 1
fi
sed 's/chain DOCKER-FORWARD {/chain DOCKER-OTHER {/' "$structured_after" > "$tmp/wrong-chain.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/wrong-chain.nft" "$structured_context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted a rule in the wrong chain' >&2
  exit 1
fi
sed 's/policy drop;/policy reject;/' "$structured_after" > "$tmp/wrong-policy.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/wrong-policy.nft" "$structured_context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted the wrong chain policy' >&2
  exit 1
fi
sed '/chain DOCKER-FORWARD {/a\  tcp dport 22 counter packets 0 bytes 0 accept' "$structured_after" > "$tmp/unknown-rule.nft"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/unknown-rule.nft" "$structured_context" before-ipv6-network > "$tmp/unknown-rule-diagnostic"; then
  echo 'structured nftables comparison accepted an unknown rule' >&2
  exit 1
fi
grep -q '^STRUCTURED_NFT_DELTA_EXTRA_ADD=RULE|ip|filter|DOCKER-FORWARD|tcp dport 22 ' "$tmp/unknown-rule-diagnostic"
if nft_transient_state_delta_allowed "$raw/network-before-ipv6-network/nft" "$tmp/missing.nft" "$structured_context" before-ipv6-network >/dev/null; then
  echo 'structured nftables comparison accepted a missing snapshot' >&2
  exit 1
fi
compare_network_state ipv6-network-created pre-business 1 >/dev/null
for family in iptables-v4 iptables-v6; do
  grep '^-' "$raw/$family.ipv6-network-created-to-pre-business.diff" | grep -v '^---' | cut -c2- | sort > "$tmp/r9-$family-actual-remove"
  cmp -s "$tmp/r9-$family-expected-remove" "$tmp/r9-$family-actual-remove" || { diff -u "$tmp/r9-$family-expected-remove" "$tmp/r9-$family-actual-remove"; exit 1; }
done
comm -23 "$tmp/r9-nft-created.records" "$tmp/r9-nft-before.records" | grep '^RULE|' | sort > "$tmp/r9-nft-actual-remove"
cmp -s "$tmp/r9-nft-expected-add" "$tmp/r9-nft-actual-remove" || { diff -u "$tmp/r9-nft-expected-add" "$tmp/r9-nft-actual-remove"; exit 1; }
compare_network_state pre-business after-cleanup
verify_business_resources_clean

for family in iptables-v4 iptables-v6 nft; do
  cp "$raw/network-pre-business/$family" "$tmp/$family.expected"
done
printf '%s\n' '-A INPUT -p tcp -j ACCEPT' >> "$raw/network-pre-business/iptables-v4"
if review_docker_global_initialization postinstall pre-business >/dev/null 2>&1; then echo 'unknown IPv4 rule was accepted' >&2; exit 1; fi
cp "$tmp/iptables-v4.expected" "$raw/network-pre-business/iptables-v4"
printf '%s\n' ':INPUT DROP [COUNTERS]' >> "$raw/network-pre-business/iptables-v6"
if review_docker_global_initialization postinstall pre-business >/dev/null 2>&1; then echo 'unknown IPv6 policy was accepted' >&2; exit 1; fi
cp "$tmp/iptables-v6.expected" "$raw/network-pre-business/iptables-v6"
printf '%s\n' '  counter packets COUNTER bytes COUNTER drop' >> "$raw/network-pre-business/nft"
if review_docker_global_initialization postinstall pre-business >/dev/null 2>&1; then echo 'unknown nftables rule was accepted' >&2; exit 1; fi
cp "$tmp/nft.expected" "$raw/network-pre-business/nft"
printf '%s\n' '  type filter hook input priority filter; policy drop;' >> "$raw/network-pre-business/nft"
if review_docker_global_initialization postinstall pre-business >/dev/null 2>&1; then echo 'unknown nftables chain policy was accepted' >&2; exit 1; fi
cp "$tmp/nft.expected" "$raw/network-pre-business/nft"
sed -i 's/net.ipv6.conf.all.forwarding=1/net.ipv6.conf.all.forwarding=2/' "$raw/network-pre-business/sysctls"
if review_docker_global_initialization postinstall pre-business >/dev/null 2>&1; then echo 'unknown sysctl change was accepted' >&2; exit 1; fi
sed -i 's/net.ipv6.conf.all.forwarding=2/net.ipv6.conf.all.forwarding=1/' "$raw/network-pre-business/sysctls"
rm "$raw/network-pre-business/nft"
if review_docker_global_initialization postinstall pre-business >/dev/null 2>&1; then echo 'incomplete initialization snapshot was accepted' >&2; exit 1; fi
cp "$tmp/nft.expected" "$raw/network-pre-business/nft"

if snapshot_output=$(MOCK_IPTABLES_FAIL=1 snapshot_network_state iptables-failed 2>&1); then
  echo 'iptables-save failure was accepted' >&2
  exit 1
fi
! grep -Eq 'NETWORK_TEST_RESOURCE_RESIDUE|NETWORK_STATE_SNAPSHOT' <<< "$snapshot_output"
[[ ! -e $raw/network-iptables-failed/.complete ]]
if snapshot_output=$(MOCK_NFT_FAIL=1 snapshot_network_state nft-failed 2>&1); then
  echo 'nft failure was accepted' >&2
  exit 1
fi
! grep -Eq 'NETWORK_TEST_RESOURCE_RESIDUE|NETWORK_STATE_SNAPSHOT' <<< "$snapshot_output"
[[ ! -e $raw/network-nft-failed/.complete ]]

rm "$raw/network-good-after/nft"
if compare_network_state good good-after >/dev/null 2>&1; then
  echo 'comparison accepted an incomplete snapshot' >&2
  exit 1
fi
snapshot_network_state after-cleanup >/dev/null
verify_business_resources_clean
if MOCK_DOCKER_RESIDUE=1 snapshot_network_state after-cleanup > "$tmp/residue-output"; then
  grep -q 'NETWORK_TEST_RESOURCES_AT_after-cleanup=PRESENT' "$tmp/residue-output"
  if verify_business_resources_clean >/dev/null 2>&1; then
    echo 'business resource residue was accepted' >&2
    exit 1
  fi
else
  echo 'resource snapshot unexpectedly failed' >&2
  exit 1
fi
snapshot_network_state unreadable-source >/dev/null
if MOCK_SED_FAIL=1 compare_network_state good unreadable-source >/dev/null 2>&1; then
  echo 'comparison accepted a snapshot read/normalization failure' >&2
  exit 1
fi

test_case=historical-artifact-replay
fixture="$here/testdata/r4-firewall-diffs.txt"
[[ -r $fixture ]]
replay_dir="$tmp/r4-replay"
mkdir -p "$replay_dir"
extract_fixture_block() {
  local marker=$1 destination=$2
  awk -v marker="BEGIN $marker" '
    $0 == marker { active = 1; next }
    active && $0 == "END" { found = 1; exit }
    active { print }
    END { if (!found) exit 1 }
  ' "$fixture" > "$destination"
}
id_v4="c407415bf2c0$(printf '%052d' 0)"
id_v6="1145bfd54216$(printf '%052d' 0)"
printf 'ADD\t%s\tdeploy-01c-mock-1\tbridge\tbr-c407415bf2c0\t<IPV4>/16\t\n' "$id_v4" > "$replay_dir/v4.context"
printf 'ADD\t%s\tdeploy-01c-mock-1-ipv6\tbridge\tbr-1145bfd54216\t<IPV4>/16\t<IPV6>/64\n' "$id_v6" > "$replay_dir/v6.context"
for marker in \
  postinstall_TO_first-network-init_iptables-v4 \
  first-network-init_TO_pre-business_iptables-v4 \
  before-ipv6-network_TO_ipv6-network-created_iptables-v4 \
  ipv6-network-created_TO_pre-business_iptables-v4; do
  extract_fixture_block "$marker" "$replay_dir/$marker.diff"
  context="$replay_dir/v4.context"
  [[ $marker == before-ipv6-network_TO_ipv6-network-created_iptables-v4 || $marker == ipv6-network-created_TO_pre-business_iptables-v4 ]] && context="$replay_dir/v6.context"
  docker_transient_firewall_diff_allowed iptables-v4 "$replay_dir/$marker.diff" "$context"
done
for marker in \
  first-network-init_TO_pre-business_iptables-v6 \
  before-ipv6-network_TO_ipv6-network-created_iptables-v6 \
  ipv6-network-created_TO_pre-business_iptables-v6; do
  extract_fixture_block "$marker" "$replay_dir/$marker.diff"
  docker_transient_firewall_diff_allowed iptables-v6 "$replay_dir/$marker.diff" "$replay_dir/v6.context"
done
for marker in \
  postinstall_TO_first-network-init_nft \
  first-network-init_TO_pre-business_nft \
  before-ipv6-network_TO_ipv6-network-created_nft \
  ipv6-network-created_TO_pre-business_nft; do
  extract_fixture_block "$marker" "$replay_dir/$marker.diff"
  context="$replay_dir/v4.context"
  [[ $marker == before-ipv6-network_TO_ipv6-network-created_nft || $marker == ipv6-network-created_TO_pre-business_nft ]] && context="$replay_dir/v6.context"
  docker_transient_firewall_diff_allowed nft "$replay_dir/$marker.diff" "$context"
done
extract_fixture_block postinstall_TO_first-network-init_iptables-v4 "$replay_dir/init-v4.source"
awk '/^\+\*raw$|^\+:PREROUTING ACCEPT|^\+:OUTPUT ACCEPT|^\+COMMIT$/' "$replay_dir/init-v4.source" > "$replay_dir/init-v4.diff"
docker_initialization_diff_allowed iptables-v4 "$replay_dir/init-v4.diff"
extract_fixture_block before-ipv6-network_TO_ipv6-network-created_iptables-v6 "$replay_dir/init-v6.source"
awk '/^-:FORWARD ACCEPT|^\+:FORWARD DROP/' "$replay_dir/init-v6.source" > "$replay_dir/init-v6.diff"
docker_initialization_diff_allowed iptables-v6 "$replay_dir/init-v6.diff"
extract_fixture_block postinstall_TO_first-network-init_nft "$replay_dir/init-nft-v4.source"
extract_fixture_block before-ipv6-network_TO_ipv6-network-created_nft "$replay_dir/init-nft-v6.source"
{
  awk '/^\+table ip raw \{|^\+[[:space:]]+chain PREROUTING \{|^\+[[:space:]]+type filter hook prerouting priority raw; policy accept;|^\+[[:space:]]*\}/' "$replay_dir/init-nft-v4.source"
  awk '/^-[[:space:]]+type filter hook forward priority filter; policy accept;|^\+[[:space:]]+type filter hook forward priority filter; policy drop;/' "$replay_dir/init-nft-v6.source"
} > "$replay_dir/init-nft.diff"
docker_initialization_diff_allowed nft "$replay_dir/init-nft.diff"
(
  set -Eeuo pipefail
  readonly raw="$replay_dir"
  readonly acceptance_sentinel='unchanged'
  docker_initialization_diff_allowed iptables-v4 "$replay_dir/init-v4.diff"
  [[ $raw == "$replay_dir" && $acceptance_sentinel == unchanged ]]
  if printf '%s\n' '+[COUNTERS] -A INPUT -p tcp --dport 22 -j ACCEPT' > "$replay_dir/unauthorized-v4.diff"; then
    if docker_initialization_diff_allowed iptables-v4 "$replay_dir/unauthorized-v4.diff"; then
      echo 'readonly runner context accepted an unauthorized IPv4 rule change' >&2
      exit 1
    fi
  fi
  [[ $raw == "$replay_dir" && $acceptance_sentinel == unchanged ]]
)
cp "$replay_dir/postinstall_TO_first-network-init_iptables-v4.diff" "$replay_dir/unexpected.diff"
printf '%s\n' '+[COUNTERS] -A INPUT -p tcp --dport 22 -j ACCEPT' >> "$replay_dir/unexpected.diff"
if docker_transient_firewall_diff_allowed iptables-v4 "$replay_dir/unexpected.diff" "$replay_dir/v4.context"; then
  echo 'artifact replay accepted an unrelated IPv4 rule' >&2
  exit 1
fi
sed 's/br-c407415bf2c0/br-000000000000/g' "$replay_dir/postinstall_TO_first-network-init_iptables-v4.diff" > "$replay_dir/unknown-bridge.diff"
if docker_transient_firewall_diff_allowed iptables-v4 "$replay_dir/unknown-bridge.diff" "$replay_dir/v4.context"; then
  echo 'artifact replay accepted a bridge not tied to the inspected network ID' >&2
  exit 1
fi
if docker_transient_firewall_diff_allowed nft "$replay_dir/postinstall_TO_first-network-init_nft.diff" "$replay_dir/v6.context"; then
  echo 'artifact replay accepted an nft rule set bound to the wrong bridge/subnet context' >&2
  exit 1
fi
grep -q '^NETWORK_PHASE_pre-business_TO_after-cleanup_IPTABLES-V4=UNCHANGED$' "$fixture"
grep -q '^NETWORK_PHASE_pre-business_TO_after-cleanup_IPTABLES-V6=UNCHANGED$' "$fixture"
grep -q '^NETWORK_PHASE_pre-business_TO_after-cleanup_NFT=UNCHANGED$' "$fixture"
grep -q '^NETWORK_PHASE_pre-business_TO_after-cleanup_SYSCTLS=UNCHANGED$' "$fixture"
grep -q '^NETWORK_PHASE_pre-business_TO_after-cleanup_TEST-NETWORKS=UNCHANGED$' "$fixture"
echo 'R4_R8_R9_FIREWALL_ARTIFACT_REPLAY=PASS R4_initial_raw_table R8_deferred_global_initialization R9_IPv6_DOCKER-FORWARD add_remove policy_and_rule_rejections strict_cleanup'
echo "RUNNER_ACCEPTANCE_HELPERS=PASS JQ_CASES=$jq_cases MOCK_JSON_CASES=$mock_json_cases"
