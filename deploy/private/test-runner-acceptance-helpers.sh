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
snapshot_output=$(snapshot_network_state good)
grep -q '^NETWORK_TEST_RESOURCES_AT_good=NONE$' <<< "$snapshot_output"
grep -q '^NETWORK_STATE_SNAPSHOT=good$' <<< "$snapshot_output"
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
printf '*filter\n:INPUT ACCEPT [0:0]\n:DOCKER-USER - [0:0]\n-A DOCKER-USER -i br-test -j RETURN\nCOMMIT\n' > "$raw/network-transient/iptables-v4"
compare_network_state good network-transient 1 >/dev/null 2>&1 && {
  echo 'unexpected Docker firewall policy change was accepted' >&2
  exit 1
}
printf '*filter\n:INPUT ACCEPT [0:0]\n-A INPUT -p tcp -j DROP\nCOMMIT\n' > "$raw/network-transient/iptables-v4"
if compare_network_state good network-transient 1 >/dev/null 2>&1; then
  echo 'unexpected non-Docker firewall policy transition was accepted' >&2
  exit 1
fi

for phase in init-before init-after; do mkdir -p "$raw/network-$phase"; printf '%s\n' "$phase" > "$raw/network-$phase/.complete"; done
printf '*raw\nCOMMIT\n*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT\n' > "$raw/network-init-before/iptables-v4"
printf '*raw\n:PREROUTING ACCEPT [0:0]\n:OUTPUT ACCEPT [0:0]\nCOMMIT\n*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT\n' > "$raw/network-init-after/iptables-v4"
printf '*filter\n:FORWARD ACCEPT [0:0]\nCOMMIT\n' > "$raw/network-init-before/iptables-v6"
printf '*filter\n:FORWARD DROP [0:0]\nCOMMIT\n' > "$raw/network-init-after/iptables-v6"
printf 'table inet filter { chain input { policy accept; } }\n' > "$raw/network-init-before/nft"
cp "$raw/network-init-before/nft" "$raw/network-init-after/nft"
printf 'net.ipv6.conf.all.forwarding=0\nnet.ipv6.conf.default.forwarding=0\n' > "$raw/network-init-before/sysctls"
printf 'net.ipv6.conf.all.forwarding=1\nnet.ipv6.conf.default.forwarding=1\n' > "$raw/network-init-after/sysctls"
for file in services listeners test-containers test-networks test-volumes; do : > "$raw/network-init-before/$file"; : > "$raw/network-init-after/$file"; done
initialization_output=$(review_docker_global_initialization init-before init-after)
grep -q 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=PASS' <<< "$initialization_output"
printf '%s\n' '-A INPUT -p tcp -j ACCEPT' >> "$raw/network-init-after/iptables-v4"
if review_docker_global_initialization init-before init-after >/dev/null 2>&1; then
  echo 'unexpected Docker initialization policy change was accepted' >&2
  exit 1
fi
sed -i '$d' "$raw/network-init-after/iptables-v4"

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
