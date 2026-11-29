#!/usr/bin/env bash
set -Eeuo pipefail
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
printf '*filter\n:INPUT ACCEPT [0:0]\nCOMMIT\n'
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
  : > "$path/test-volumes"
}

make_network_fixture postinstall '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' 'table ip6 filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy accept;\n }\n}' 0 0
make_network_fixture first-network-init '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' 'table ip6 filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy accept;\n }\n}' 0 0
printf 'deploy-01c-mock-1\n' > "$raw/network-first-network-init/test-networks"
make_network_fixture pre-business '*raw\n:PREROUTING ACCEPT [COUNTERS]\n:OUTPUT ACCEPT [COUNTERS]\nCOMMIT\n*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT' '*filter\n:FORWARD DROP [COUNTERS]\nCOMMIT' 'table ip6 filter {\n chain FORWARD {\n  type filter hook forward priority filter; policy drop;\n }\n}\ntable ip raw {\n chain PREROUTING {\n  type filter hook prerouting priority raw; policy accept;\n }\n}' 1 1
cp -a "$raw/network-pre-business" "$raw/network-after-cleanup"
printf '%s\n' after-cleanup > "$raw/network-after-cleanup/.complete"
initialization_output=$(review_docker_global_initialization postinstall pre-business)
grep -q 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=PASS' <<< "$initialization_output"
grep -q 'DOCKER_GLOBAL_INITIALIZATION_TEST-VOLUMES=UNCHANGED' <<< "$initialization_output"
compare_network_state postinstall first-network-init 1 >/dev/null
compare_network_state postinstall pre-business 1 >/dev/null
cp -a "$raw/network-pre-business" "$raw/network-before-ipv6-network"
printf 'before-ipv6-network\n' > "$raw/network-before-ipv6-network/.complete"
cp -a "$raw/network-before-ipv6-network" "$raw/network-ipv6-network-created"
printf 'ipv6-network-created\n' > "$raw/network-ipv6-network-created/.complete"
printf 'deploy-01c-mock-1\n' > "$raw/network-ipv6-network-created/test-networks"
printf '%s\n' '[COUNTERS] -A DOCKER-FORWARD -i br-0123456789ab -o br-0123456789ab -j ACCEPT' >> "$raw/network-ipv6-network-created/iptables-v4"
printf '%s\n' '[COUNTERS] -A DOCKER-INTERNAL ! -s 172.18.0.0/16 -o br-0123456789ab -j DROP' >> "$raw/network-ipv6-network-created/iptables-v4"
printf '%s\n' '[COUNTERS] -A DOCKER-FORWARD -i br-0123456789ab -o br-0123456789ab -j ACCEPT' >> "$raw/network-ipv6-network-created/iptables-v6"
printf '%s\n' '[COUNTERS] -A DOCKER-INTERNAL ! -s <IPV6>/64 ! -i br-0123456789ab -o br-0123456789ab -j DROP' >> "$raw/network-ipv6-network-created/iptables-v6"
printf '%s\n' '        iifname "br-0123456789ab" oifname "br-0123456789ab" counter packets COUNTER bytes COUNTER accept' >> "$raw/network-ipv6-network-created/nft"
printf '%s\n' \
  '        ip saddr != 172.18.0.0/16 oifname "br-0123456789ab" counter packets COUNTER bytes COUNTER drop' \
  '        ip daddr != 172.18.0.0/16 iifname "br-0123456789ab" counter packets COUNTER bytes COUNTER drop' \
  '        ip6 saddr != fd42:1c::/64 iifname != "br-0123456789ab" oifname "br-0123456789ab" counter packets COUNTER bytes COUNTER drop' \
  '        ip6 daddr != fd42:1c::/64 iifname "br-0123456789ab" oifname != "br-0123456789ab" counter packets COUNTER bytes COUNTER drop' >> "$raw/network-ipv6-network-created/nft"
compare_network_state before-ipv6-network ipv6-network-created 1 >/dev/null
compare_network_state ipv6-network-created pre-business 1 >/dev/null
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
echo "RUNNER_ACCEPTANCE_HELPERS=PASS JQ_CASES=$jq_cases"
