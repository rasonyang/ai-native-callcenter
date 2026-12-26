#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Unit tests for install.sh's functions, fed with fixtures, and whole runs of
# its main with the outside world stubbed (install_run, near the end):
#
#   sh deploy/install_test.sh
#
# POSIX sh, so it runs under dash, bash, busybox and macOS's /bin/sh alike. It
# sources install.sh with AICC_INSTALL_LIB=1, which defines the functions
# without running main, and touches nothing outside a temporary directory: no
# network, and no real docker (a stub keeps the daemon's state in files).

here=$(cd "$(dirname "$0")" && pwd)
AICC_INSTALL_LIB=1
# shellcheck source=deploy/install.sh
. "$here/install.sh"

failures=0
tests=0
TMP=$(mktemp -d "${TMPDIR:-/tmp}/aicc-install-test.XXXXXX")
trap 'rm -rf "$TMP"' EXIT

eq() { # name got want
    tests=$((tests + 1))
    if [ "$2" = "$3" ]; then
        printf 'ok   %s\n' "$1"
    else
        failures=$((failures + 1))
        printf 'FAIL %s\n  got:  %s\n  want: %s\n' "$1" "$2" "$3"
    fi
}

ok() { # name command...
    _name=$1
    shift
    if "$@"; then eq "$_name" yes yes; else eq "$_name" no yes; fi
}

notok() {
    _name=$1
    shift
    if "$@"; then eq "$_name" yes no; else eq "$_name" no no; fi
}

# ------------------------------------------------------------ versions ----

ok 'engine 24.0.7 >= 24' version_ge 24.0.7 24
ok 'engine 24 >= 24.0.0' version_ge 24 24.0.0
notok 'engine 23.0.6 < 24' version_ge 23.0.6 24.0.0
ok 'engine 29.8.0 >= 24' version_ge 29.8.0 24.0.0
notok 'compose 2.24.3 < 2.24.4' version_ge 2.24.3 2.24.4
ok 'compose 2.24.4 >= 2.24.4' version_ge 2.24.4 2.24.4
ok 'compose v2.29.1 >= 2.24.4' version_ge v2.29.1 2.24.4
ok 'compose 5.1.4 >= 2.24.4' version_ge 5.1.4 2.24.4
ok 'compose v5.5.1 >= 2.24.4' version_ge v5.5.1 2.24.4
notok 'compose 2.3.10 < 2.24.4 (numeric, not lexical)' version_ge 2.3.10 2.24.4
ok 'colima 0.10.3 >= 0.9.0 (numeric, not lexical)' version_ge 0.10.3 0.9.0
notok 'colima 0.8.4 < 0.9.0' version_ge 0.8.4 0.9.0
ok 'tag v0.2.0 >= v0.1.1' version_ge v0.2.0 v0.1.1
notok 'tag v0.1.0 < v0.1.1 (downgrade)' version_ge v0.1.0 v0.1.1
ok 'prerelease suffix ignored' version_ge v0.0.1-dev v0.0.0-dev
eq 'version_norm strips v and suffix' "$(version_norm v1.2.3-rc.1+meta)" 1.2.3

# ------------------------------------------------------ Linux address ----

# The test VM: a DHCP LAN route and mihomo's TUN device Meta on 198.18.0.1/30.
vm_routes='default via 192.168.31.1 dev enp0s1 proto dhcp src 192.168.31.111 metric 100'
vm_addrs='2: enp0s1    inet 192.168.31.111/24 metric 100 brd 192.168.31.255 scope global dynamic enp0s1\       valid_lft 3000sec preferred_lft 3000sec
3: docker0    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0\       valid_lft forever preferred_lft forever
5: Meta    inet 198.18.0.1/30 brd 198.18.0.3 scope global Meta\       valid_lft forever preferred_lft forever'
eq 'linux: VM default route' "$(linux_pick_address "$vm_routes" "$vm_addrs")" 192.168.31.111

# A TUN proxy that also installs a default route with a lower metric, and one
# without src: both must be passed over for the LAN.
tun_routes='default dev Meta scope link metric 1
default via 198.18.0.2 dev Meta src 198.18.0.1
default via 192.168.31.1 dev enp0s1 proto dhcp src 192.168.31.111 metric 100'
eq 'linux: TUN default routes skipped' "$(linux_pick_address "$tun_routes" "$vm_addrs")" 192.168.31.111

# No src on the route: the device's global address.
nosrc_routes='default via 10.0.0.1 dev eth0 proto static'
nosrc_addrs='2: eth0    inet 10.0.0.5/24 brd 10.0.0.255 scope global eth0\       valid_lft forever preferred_lft forever'
eq 'linux: no src, device address' "$(linux_pick_address "$nosrc_routes" "$nosrc_addrs")" 10.0.0.5

# Two uplinks: the lower metric wins.
two_routes='default via 10.0.0.1 dev eth1 src 10.0.0.9 metric 600
default via 192.168.1.1 dev eth0 src 192.168.1.20 metric 100'
eq 'linux: lowest metric' "$(linux_pick_address "$two_routes" '')" 192.168.1.20
eq 'linux: nothing usable' "$(linux_pick_address 'default dev Meta scope link' "$vm_addrs")" ''

# ------------------------------------------------------ macOS address ----

hwports='Hardware Port: Ethernet
Device: en0
Ethernet Address: 00:00:00:00:00:01

Hardware Port: Wi-Fi
Device: en1
Ethernet Address: 00:00:00:00:00:02

Hardware Port: Thunderbolt Bridge
Device: bridge0
Ethernet Address: 00:00:00:00:00:03'
utun_route='   route to: default
destination: default
       mask: default
  interface: utun4
      flags: <UP,DONE,CLONING,STATIC>'
eq 'macos: utun default falls back to hardware ports' \
    "$(macos_candidate_ifaces "$utun_route" "$hwports" | tr '\n' ' ')" 'en0 en1 bridge0 '
wifi_route='   route to: default
    gateway: 192.168.31.1
  interface: en1'
eq 'macos: a hardware default goes first, once' \
    "$(macos_candidate_ifaces "$wifi_route" "$hwports" | tr '\n' ' ')" 'en1 en0 bridge0 '

# ------------------------------------------------------- host address ----

lo_addrs='127.0.0.1,::1,192.168.31.111,10.0.0.5,127.0.0.0/8,10.0.0.0/24'
ok 'ip_on_host: exact address' ip_on_host 192.168.31.111 "$lo_addrs"
ok 'ip_on_host: 127.0.0.2 in 127.0.0.0/8' ip_on_host 127.0.0.2 "$lo_addrs"
notok 'ip_on_host: 127.0.0.2 against 127.0.0.1 only' ip_on_host 127.0.0.2 127.0.0.1,::1
notok 'ip_on_host: a NAT address' ip_on_host 203.0.113.9 "$lo_addrs"
ok 'ip_on_host: last address of a /24' ip_on_host 10.0.0.255 10.0.0.0/24
ok 'ip_on_host: first address of a /24' ip_on_host 10.0.0.0 10.0.0.0/24
notok 'ip_on_host: next /24 is outside' ip_on_host 10.0.1.0 10.0.0.0/24
notok 'ip_on_host: previous /24 is outside' ip_on_host 9.255.255.255 10.0.0.0/8
ok 'ip_on_host: a /32 is its address' ip_on_host 10.0.0.7 10.0.0.7/32
notok 'ip_on_host: a /32 is only its address' ip_on_host 10.0.0.8 10.0.0.7/32
ok 'ip_on_host: /0 is everything' ip_on_host 203.0.113.9 0.0.0.0/0
notok 'ip_on_host: empty list' ip_on_host 127.0.0.2 ''
notok 'ip_on_host: an IPv6 range is ignored' ip_on_host 127.0.0.2 ::1/128

# resolve_address with the host stubbed: a default route on 192.168.31.111.
infer_address() { printf '192.168.31.111\n'; }
host_addrs() { printf '%s\n' "$lo_addrs"; }
ENV_FILE="$TMP/resolve.env"
rm -f "$ENV_FILE"
MODE=install
OS=linux
resolve_with() { # flag-value -> "EXTERNAL LOCAL"
    EXTERNAL_IP_FLAG=$1
    resolve_address >/dev/null 2>&1
    printf '%s %s\n' "$EXTERNAL_IP" "$LOCAL_IP"
}
eq 'resolve: no flag takes the inferred address twice' "$(resolve_with '')" '192.168.31.111 192.168.31.111'
eq 'resolve: --external-ip 127.0.0.2 binds it too' "$(resolve_with 127.0.0.2)" '127.0.0.2 127.0.0.2'
eq 'resolve: --external-ip on an interface binds it too' "$(resolve_with 10.0.0.5)" '10.0.0.5 10.0.0.5'
# An address that is not the host's is refused before anything is set.
resolve_refused=$( (
    EXTERNAL_IP_FLAG=203.0.113.9
    resolve_address
    printf 'reached=after\n'
) 2>&1) && _rr=0 || _rr=$?
eq 'resolve: an address that is not on the host exits 1' "$_rr" 1
case $resolve_refused in *PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST*) _f=yes ;; *) _f=no ;; esac
eq 'resolve: an address that is not on the host names the tag' "$_f" yes
case $resolve_refused in *reached=after*) _f=yes ;; *) _f=no ;; esac
eq 'resolve: a refusal sets nothing' "$_f" no
notok 'resolve: a refusal writes no .env' test -e "$TMP/resolve-refused.env"
# A prompted address is judged the same way.
can_prompt() { return 0; }
ask() { REPLY=$PROMPT_REPLY; }
resolve_prompted() { # reply -> output; no default route to infer from
    (
        infer_address() { :; }
        PROMPT_REPLY=$1
        EXTERNAL_IP_FLAG=''
        resolve_address
        printf 'result %s %s\n' "$EXTERNAL_IP" "${LOCAL_IP:-}"
    ) 2>&1
}
case $(resolve_prompted 203.0.113.9) in *PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST*) _f=yes ;; *) _f=no ;; esac
eq 'resolve: a prompted address that is not on the host is refused' "$_f" yes
case $(resolve_prompted 127.0.0.2) in *'result 127.0.0.2 127.0.0.2'*) _f=yes ;; *) _f=no ;; esac
eq 'resolve: a prompted loopback address is taken and bound' "$_f" yes
unset -f can_prompt ask
# A host whose addresses cannot be listed: warn and accept.
case $( (
    host_addrs() { :; }
    EXTERNAL_IP_FLAG=203.0.113.9
    resolve_address
) 2>&1) in *'accepting 203.0.113.9'*) _f=yes ;; *) _f=no ;; esac
eq 'resolve: unlistable host addresses warn and accept' "$_f" yes
OS=macos
eq 'resolve: macOS never follows' "$(resolve_with 127.0.0.2)" '127.0.0.2 192.168.31.111'
OS=linux
printf 'FS_EXTERNAL_IP=10.0.0.5\nFS_LOCAL_IP=10.0.0.5\n' >"$ENV_FILE"
eq 'resolve: a rerun without a flag keeps .env' "$(resolve_with '')" '10.0.0.5 10.0.0.5'
# Drop the stubs: sourcing again restores the real functions.
unset -f infer_address host_addrs can_prompt ask
EXTERNAL_IP_FLAG=''
# shellcheck source=deploy/install.sh
. "$here/install.sh"

# -------------------------------------------------------------- images ----

# A stubbed docker. preflight_fail exits, so each case runs in a subshell and
# reports what it printed and how it ended.
ARCH=arm64
image_run() {
    # shellcheck disable=SC2317
    docker() {
        case $1 in
        image) [ -n "$IMG_LOCAL" ] && printf '%s\n' "$IMG_LOCAL" ;;
        manifest)
            [ -n "$MANIFEST_OUT" ] || return 0
            printf '%s\n' "$MANIFEST_OUT"
            return "$MANIFEST_RC"
            ;;
        esac
    }
    DEFERRED_IMAGES=
    image_arch_ok example/app:v1
    printf 'deferred=[%s]\n' "$DEFERRED_IMAGES"
}
image_case() { # name want-status want-text-in-output
    _ic_out=$( (image_run) 2>&1) && _ic_rc=0 || _ic_rc=$?
    eq "image: $1 (status)" "$_ic_rc" "$2"
    case $_ic_out in *"$3"*) _ic_has=yes ;; *) _ic_has=no ;; esac
    eq "image: $1 (output has '$3')" "$_ic_has" yes
}
IMG_LOCAL='linux/arm64' MANIFEST_OUT='' MANIFEST_RC=0
image_case 'a local image of this architecture' 0 'image example/app:v1 (local'
IMG_LOCAL='linux/amd64'
image_case 'a local image of another architecture' 1 'PREFLIGHT_IMAGE_ARCH'
IMG_LOCAL='' MANIFEST_OUT='{"manifests":[{"platform":{"architecture":"arm64","os":"linux"}}]}' MANIFEST_RC=0
image_case 'a manifest with the architecture' 0 'image example/app:v1 (linux/arm64)'
MANIFEST_OUT='{"manifests":[{"platform":{"architecture":"amd64","os":"linux"}}]}'
image_case 'a manifest without it' 1 'PREFLIGHT_IMAGE_ARCH'
MANIFEST_OUT='no such manifest: docker.io/example/app:v1' MANIFEST_RC=1
image_case 'no such manifest' 1 'PREFLIGHT_IMAGE_UNAVAILABLE'
MANIFEST_OUT='failed to configure transport: error pinging v2 registry: Get "https://registry-1.docker.io/v2/": read tcp 10.0.0.2:1->1.2.3.4:443: read: connection reset by peer' MANIFEST_RC=1
image_case 'a network error defers the image' 0 'deferred=[example/app:v1]'
image_case 'a network error warns about registry-mirrors' 0 'registry-mirrors'
unset IMG_LOCAL MANIFEST_OUT MANIFEST_RC

# After the pull, a deferred image is judged as a local one.
recheck_case() { # local-answer
    (
        # shellcheck disable=SC2317
        docker() { [ -n "$IMG_LOCAL" ] && printf '%s\n' "$IMG_LOCAL"; }
        DEFERRED_IMAGES='example/app:v1'
        recheck_deferred_images
    ) >/dev/null 2>&1
}
IMG_LOCAL='linux/arm64'
ok 'recheck: pulled with this architecture' recheck_case
IMG_LOCAL='linux/amd64'
notok 'recheck: pulled with another architecture' recheck_case
IMG_LOCAL=''
notok 'recheck: not local after the pull' recheck_case
unset IMG_LOCAL

# The post-pull failure must not claim nothing was written.
recheck_out=$( (
    # shellcheck disable=SC2317
    docker() { return 1; }
    DIR=/opt/aicc
    DEFERRED_IMAGES='example/app:v1'
    recheck_deferred_images
) 2>&1) || true
case $recheck_out in *'files and .env are in /opt/aicc; no container was created'*) _f=yes ;; *) _f=no ;; esac
eq 'recheck failure prints the honest footer' "$_f" yes
case $recheck_out in *'Nothing was installed or started.'*) _f=yes ;; *) _f=no ;; esac
eq 'recheck failure does not print the preflight footer' "$_f" no

# ---------------------------------------------------------- exclusions ----

ok 'excluded: TUN 198.18.0.1' ip_excluded 198.18.0.1
ok 'excluded: 198.19.255.1' ip_excluded 198.19.255.1
ok 'excluded: loopback' ip_excluded 127.0.0.1
ok 'excluded: link-local' ip_excluded 169.254.10.2
notok 'kept: 198.20.0.1' ip_excluded 198.20.0.1
notok 'kept: 192.168.31.111' ip_excluded 192.168.31.111
ok 'ipv4 ok' is_ipv4 192.168.31.111
notok 'ipv4 octet > 255' is_ipv4 192.168.31.256
notok 'ipv4 hostname' is_ipv4 pbx.example.com

# ------------------------------------------------------------- secrets ----

s1=$(random_secret)
s2=$(random_secret)
eq 'secret is 32 characters' "${#s1}" 32
eq 'secret charset is [A-Za-z0-9]' "$(printf '%s' "$s1" | tr -d 'A-Za-z0-9')" ''
notok 'two secrets differ' [ "$s1" = "$s2" ]
ok 'value_ok plain key' value_ok 'sk-abc_DEF.123'
notok 'value_ok space' value_ok 'a b'
notok 'value_ok dollar' value_ok "a\$b"
notok 'value_ok quote' value_ok "a'b"
notok 'value_ok hash' value_ok 'a#b'
notok 'value_ok empty' value_ok ''

# -------------------------------------------------------------- colima ----

cat >"$TMP/colima.yaml" <<'EOF'
# Number of CPUs to be allocated to the virtual machine.
cpu: 8
memory: 12
# portForwarder: grpc
network:
  address: false
portForwarder: "ssh"   # the old default
EOF
eq 'colima.yaml forwarder ssh (quoted, commented)' "$(yaml_top portForwarder "$TMP/colima.yaml")" ssh
eq 'colima.yaml cpu' "$(yaml_top cpu "$TMP/colima.yaml")" 8
eq 'colima.yaml nested key is not top level' "$(yaml_top address "$TMP/colima.yaml")" ''
printf 'portForwarder: grpc\n' >"$TMP/grpc.yaml"
eq 'colima.yaml forwarder grpc' "$(yaml_top portForwarder "$TMP/grpc.yaml")" grpc
eq 'colima.yaml missing file' "$(yaml_top portForwarder "$TMP/none.yaml")" ''
status='{"display_name":"colima","arch":"aarch64","runtime":"docker","cpu":8,"memory":12884901888,"disk":107374182400}'
eq 'colima status cpu' "$(json_field cpu "$status")" 8
eq 'colima status memory' "$(json_field memory "$status")" 12884901888
eq 'colima status no address' "$(json_field address "$status")" ''
eq 'colima status address' "$(json_field address '{"cpu":4,"address":"192.168.106.2"}')" 192.168.106.2

# --------------------------------------------------------------- ports ----

LINUX_TCP_PORTS='8080 5060 5066 5080 7443 8090 9090 18021 15432'
LINUX_UDP_PORTS='5060 5080 6060 20000-25999 26000-29999'
ss_out='tcp   LISTEN 0      4096         0.0.0.0:22        0.0.0.0:*
tcp   LISTEN 0      5            0.0.0.0:8080      0.0.0.0:*
tcp   LISTEN 0      4096            [::]:5066         [::]:*
udp   UNCONN 0      0          127.0.0.53%lo:53    0.0.0.0:*
udp   UNCONN 0      0            0.0.0.0:20000     0.0.0.0:*
udp   UNCONN 0      0            0.0.0.0:40000     0.0.0.0:*'
eq 'ports in use' "$(linux_port_conflicts "$ss_out" | tr '\n' ' ')" 'tcp/5066@* tcp/8080@* udp/20000@* '
eq 'ports free' "$(linux_port_conflicts 'tcp LISTEN 0 4096 0.0.0.0:22 0.0.0.0:*')" ''

# A stack on 127.0.0.2: the switch's ports bind that address, the web port, the
# bot and 5066/7443 too, metrics/ESL/PostgreSQL loopback.
LINUX_TCP_PORTS='8080 5060@127.0.0.2 5066@127.0.0.2 5080@127.0.0.2 7443@127.0.0.2 8090@127.0.0.1 9090@127.0.0.1 18021@127.0.0.1 15432@127.0.0.1'
LINUX_UDP_PORTS='5060@127.0.0.2 5080@127.0.0.2 6060 20000-25999@127.0.0.2 26000-29999@127.0.0.2'
conflicts() { linux_port_conflicts "$1" | tr '\n' ' '; }
eq 'sbc on another address' "$(conflicts 'udp UNCONN 0 0 127.0.0.3:5060 0.0.0.0:*')" ''
eq 'wildcard 0.0.0.0' "$(conflicts 'udp UNCONN 0 0 0.0.0.0:5060 0.0.0.0:*')" 'udp/5060@* '
eq 'wildcard star' "$(conflicts 'udp UNCONN 0 0 *:5060 *:*')" 'udp/5060@* '
eq 'wildcard v6' "$(conflicts 'udp UNCONN 0 0 [::]:5060 [::]:*')" 'udp/5060@* '
eq 'same address' "$(conflicts 'udp UNCONN 0 0 127.0.0.2:5060 0.0.0.0:*')" 'udp/5060@127.0.0.2 '
eq 'tcp 5060 other address' "$(conflicts 'tcp LISTEN 0 4096 127.0.0.3:5060 0.0.0.0:*')" ''
eq 'v6 specific address' "$(conflicts 'udp UNCONN 0 0 [2001:db8::1]:5060 [::]:*')" ''
eq 'v4-mapped same address' "$(conflicts 'udp UNCONN 0 0 [::ffff:127.0.0.2]:5060 [::]:*')" 'udp/5060@127.0.0.2 '
eq 'interface suffix other' "$(conflicts 'udp UNCONN 0 0 192.0.2.5%eth0:5060 0.0.0.0:*')" ''
eq 'interface suffix same' "$(conflicts 'udp UNCONN 0 0 127.0.0.2%lo:5060 0.0.0.0:*')" 'udp/5060@127.0.0.2 '
eq 'v6 interface suffix' "$(conflicts 'udp UNCONN 0 0 [fe80::1]%eth0:5060 [::]:*')" ''
eq 'resolver stub' "$(conflicts 'udp UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:*')" ''
eq 'media range other address' "$(conflicts 'udp UNCONN 0 0 127.0.0.3:20100 0.0.0.0:*')" ''
eq 'media range wildcard' "$(conflicts 'udp UNCONN 0 0 0.0.0.0:20100 0.0.0.0:*')" 'udp/20100@* '
eq 'media range same address' "$(conflicts 'udp UNCONN 0 0 127.0.0.2:20100 0.0.0.0:*')" 'udp/20100@127.0.0.2 '
eq 'web port wildcard bind, loopback listener' "$(conflicts 'tcp LISTEN 0 5 127.0.0.1:8080 0.0.0.0:*')" 'tcp/8080@127.0.0.1 '
eq 'bot rtp on another address' "$(conflicts 'udp UNCONN 0 0 192.0.2.5:26500 0.0.0.0:*')" ''
eq 'metrics on loopback' "$(conflicts 'tcp LISTEN 0 5 127.0.0.1:9090 0.0.0.0:*')" 'tcp/9090@127.0.0.1 '
eq 'metrics port on another loopback address' "$(conflicts 'tcp LISTEN 0 5 127.0.0.3:9090 0.0.0.0:*')" ''
eq 'metrics port on a LAN address' "$(conflicts 'tcp LISTEN 0 5 192.0.2.5:9090 0.0.0.0:*')" ''
eq 'wss on a public address' "$(conflicts 'tcp LISTEN 0 4096 203.0.113.7:7443 0.0.0.0:*')" ''
eq 'wss wildcard' "$(conflicts 'tcp LISTEN 0 4096 *:7443 *:*')" 'tcp/7443@* '
eq 'wss same address' "$(conflicts 'tcp LISTEN 0 4096 127.0.0.2:7443 0.0.0.0:*')" 'tcp/7443@127.0.0.2 '
eq 'ws other address' "$(conflicts 'tcp LISTEN 0 4096 203.0.113.7:5066 0.0.0.0:*')" ''
eq 'bot rtp wildcard' "$(conflicts 'udp UNCONN 0 0 0.0.0.0:26500 0.0.0.0:*')" 'udp/26500@* '
eq 'bot sip any address' "$(conflicts 'udp UNCONN 0 0 192.0.2.5:6060 0.0.0.0:*')" 'udp/6060@192.0.2.5 '
# linux_port_specs: the strings the preflight builds.
linux_port_specs 8080 15432 20000 25999 '' 127.0.0.2
eq 'specs tcp' "$LINUX_TCP_PORTS" '8080 5060@127.0.0.2 5066@127.0.0.2 5080@127.0.0.2 7443@127.0.0.2 8090@127.0.0.1 9090@127.0.0.1 18021@127.0.0.1 15432@127.0.0.1'
eq 'specs udp' "$LINUX_UDP_PORTS" '5060@127.0.0.2 5080@127.0.0.2 6060 20000-25999@127.0.0.2 26000-29999@127.0.0.2'
eq 'specs: sbc beside the switch' "$(conflicts 'udp UNCONN 0 0 127.0.0.3:5060 0.0.0.0:*')" ''
linux_port_specs 9000 15433 30000 30999 192.0.2.9 192.0.2.5
eq 'specs HTTP_BIND, range, port' "$LINUX_TCP_PORTS $LINUX_UDP_PORTS" '9000@192.0.2.9 5060@192.0.2.5 5066@192.0.2.5 5080@192.0.2.5 7443@192.0.2.5 8090@127.0.0.1 9090@127.0.0.1 18021@127.0.0.1 15433@127.0.0.1 5060@192.0.2.5 5080@192.0.2.5 6060 30000-30999@192.0.2.5 26000-29999@192.0.2.5'
linux_port_specs 8080 15432 20000 25999 0.0.0.0 ''
eq 'specs without an address' "$LINUX_TCP_PORTS" '8080 5060 5066 5080 7443 8090@127.0.0.1 9090@127.0.0.1 18021@127.0.0.1 15432@127.0.0.1'
LINUX_TCP_PORTS='8080 5060@127.0.0.2 5066@127.0.0.2 5080@127.0.0.2 7443@127.0.0.2 8090@127.0.0.1 9090@127.0.0.1 18021@127.0.0.1 15432@127.0.0.1'
LINUX_UDP_PORTS='5060@127.0.0.2 5080@127.0.0.2 6060 20000-25999@127.0.0.2 26000-29999@127.0.0.2'
# The switch's address unknown: a port without @ADDRESS is port-only.
eq 'port only' "$(LINUX_UDP_PORTS='5060' conflicts 'udp UNCONN 0 0 127.0.0.3:5060 0.0.0.0:*')" 'udp/5060@127.0.0.3 '
# This stack's own listeners (a rerun skips the check while it runs).
eq 'own listeners' "$(conflicts 'tcp LISTEN 0 5 0.0.0.0:8080 0.0.0.0:*
tcp LISTEN 0 5 127.0.0.2:5060 0.0.0.0:*
udp UNCONN 0 0 127.0.0.2:5060 0.0.0.0:*')" 'tcp/5060@127.0.0.2 tcp/8080@* udp/5060@127.0.0.2 '

# ---------------------------------------------------------------- .env ----

OS=linux
COMPOSE_FILE_WANT=docker-compose.yml:compose.release.yml:compose.linux.yml
EXTERNAL_IP=192.168.31.111
LOCAL_IP=192.168.31.111
SEED=demo
PROVIDER=qwen
PROVIDER_KEY_VAR=ALIYUN_API_KEY
PROVIDER_KEY=sk-test
PROVIDER_ENDPOINT=''
RTP_START_WANT=20000
RTP_END_WANT=25999
RTP_START_OLD=16384
RTP_END_OLD=29999
REWRITE_ADDRESS=0
REWRITE_COMPOSE=0
REWRITE_PROVIDER=0
PROVIDER_KEY_REPLACE=0
PROVIDER_ENDPOINT_REPLACE=0
PROVIDER_SWITCH=0
PROVIDER_STORED=''
PROVIDER_ENDPOINT_KNOWN=0

env="$TMP/fresh.env"
env_merge "$env"
eq 'fresh .env mode 0600' "$(find "$env" -perm 600)" "$env"
for key in COMPOSE_FILE FS_EXTERNAL_IP FS_LOCAL_IP POSTGRES_PASSWORD ESL_PASSWORD LUA_PASSWORD \
    AICC_SEED_PASSWORD AICC_SEED RTP_START RTP_END PG_HOST_PORT AICC_PROVIDER ALIYUN_API_KEY; do
    eq "fresh .env has $key once" "$(grep -c "^$key=" "$env")" 1
done
eq 'fresh .env seed password is 32 characters' "$(env_get "$env" AICC_SEED_PASSWORD | awk '{ print length }')" 32
notok 'fresh .env never ClueCon' grep -q ClueCon "$env"
notok 'fresh .env no transcription line' grep -q AICC_TRANSCRIPTION_ENABLED "$env"
notok 'fresh .env no bot switch for a provider' grep -q AICC_BOT_ENABLED "$env"

before=$(cat "$env")
env_merge "$env"
eq 'rerun leaves .env byte-identical' "$(cat "$env")" "$before"

# A moved host on a plain rerun: .env keeps its address.
EXTERNAL_IP=10.9.9.9
LOCAL_IP=10.9.9.9
env_merge "$env"
eq 'plain rerun keeps the address' "$(env_get "$env" FS_EXTERNAL_IP)" 192.168.31.111

# An operator's file: their lines stay, missing keys are added, secrets kept.
env="$TMP/operator.env"
cat >"$env" <<'EOF'
# mine
POSTGRES_PASSWORD=keepme123
AICC_LOG_LEVEL=debug
FS_EXTERNAL_IP=192.168.31.111
ALIYUN_API_KEY=
AICC_SEED=
EOF
EXTERNAL_IP=192.168.31.111
LOCAL_IP=192.168.31.111
env_merge "$env"
eq 'existing secret kept' "$(env_get "$env" POSTGRES_PASSWORD)" keepme123
eq 'operator line kept' "$(env_get "$env" AICC_LOG_LEVEL)" debug
eq 'operator comment kept' "$(head -n 1 "$env")" '# mine'
eq 'missing secret added' "$(env_get "$env" LUA_PASSWORD | awk '{ print length }')" 32
eq 'empty provider key filled' "$(env_get "$env" ALIYUN_API_KEY)" sk-test
eq 'empty AICC_SEED (no demo) kept' "$(grep -c '^AICC_SEED=$' "$env")" 1

has_text() { printf '%s' "$1" | grep -q -- "$2"; }
env_merge_says_moved() { env_merge "$1" | grep -q moved; }

# The media range. A fresh install gets the current defaults.
eq 'fresh linux .env: RTP_START' "$(env_get "$TMP/fresh.env" RTP_START)" 20000
eq 'fresh linux .env: RTP_END' "$(env_get "$TMP/fresh.env" RTP_END)" 25999
notok 'fresh install prints no range note' env_merge_says_moved "$TMP/fresh.env"

# v0.2.0 to v0.7.1 wrote 16384/29999 (Linux) and 16384/16583 (macOS) into .env.
env="$TMP/v071-linux.env"
printf 'RTP_START=16384\nRTP_END=29999\nPOSTGRES_PASSWORD=keepme123\n' >"$env"
ENV_FILE=$env rtp_effective_range
eq 'v0.7.1 linux: preflight sees the new range' "$RTP_RANGE_START-$RTP_RANGE_END" 20000-25999
note=$(env_merge "$env")
eq 'v0.7.1 linux: RTP_START moved' "$(env_get "$env" RTP_START)" 20000
eq 'v0.7.1 linux: RTP_END moved' "$(env_get "$env" RTP_END)" 25999
eq 'v0.7.1 linux: one key each' "$(grep -c '^RTP_START=' "$env")$(grep -c '^RTP_END=' "$env")" 11
eq 'v0.7.1 linux: secret kept' "$(env_get "$env" POSTGRES_PASSWORD)" keepme123
ok 'v0.7.1 linux: note names the old range' has_text "$note" 16384-29999
ok 'v0.7.1 linux: note names the new range' has_text "$note" 20000-25999
ok 'v0.7.1 linux: note mentions the firewall' has_text "$note" firewall
note=$(env_merge "$env")
eq 'v0.7.1 linux: second run is silent' "$note" ''

# Hand-set ranges stay, silently: one that is not the old default, and one that
# is clear of both the switch's and the bot's defaults.
for pair in 18000:27000 30000:30999 16384:16583; do
    env="$TMP/hand-${pair%:*}.env"
    printf 'RTP_START=%s\nRTP_END=%s\n' "${pair%:*}" "${pair#*:}" >"$env"
    note=$(env_merge "$env")
    eq "hand-set linux $pair kept" "$(env_get "$env" RTP_START):$(env_get "$env" RTP_END)" "$pair"
    eq "hand-set linux $pair: no note" "$note" ''
done
env="$TMP/half.env"
printf 'RTP_START=16384\n' >"$env"
note=$(env_merge "$env")
eq 'only RTP_START set: kept as is' "$(env_get "$env" RTP_START)" 16384
eq 'only RTP_START set: no note' "$note" ''

# macOS: the old default is 16384/16583 and the new one 20000/20199.
OS=macos
RTP_START_WANT=20000
RTP_END_WANT=20199
RTP_START_OLD=16384
RTP_END_OLD=16583
env="$TMP/v071-macos.env"
printf 'RTP_START=16384\nRTP_END=16583\n' >"$env"
note=$(env_merge "$env")
eq 'v0.7.1 macos: moved' "$(env_get "$env" RTP_START)-$(env_get "$env" RTP_END)" 20000-20199
ok 'v0.7.1 macos: note' has_text "$note" 16384-16583
env="$TMP/linux-range-on-macos.env"
printf 'RTP_START=16384\nRTP_END=29999\n' >"$env"
note=$(env_merge "$env")
eq 'macos: the Linux old default is a hand-set range here' "$(env_get "$env" RTP_START)-$(env_get "$env" RTP_END)" 16384-29999
eq 'macos: no note for it' "$note" ''
env="$TMP/fresh-macos.env"
env_merge "$env" >/dev/null
eq 'fresh macos .env: range' "$(env_get "$env" RTP_START)-$(env_get "$env" RTP_END)" 20000-20199
OS=linux
RTP_START_WANT=20000
RTP_END_WANT=25999
RTP_START_OLD=16384
RTP_END_OLD=29999
env="$TMP/operator.env"

# An explicit --external-ip rewrites the address keys and nothing else.
cp "$env" "$TMP/before.env"
EXTERNAL_IP=203.0.113.7
LOCAL_IP=192.168.31.112
REWRITE_ADDRESS=1
REWRITE_COMPOSE=1
env_merge "$env"
eq 'explicit address rewrites FS_EXTERNAL_IP' "$(env_get "$env" FS_EXTERNAL_IP)" 203.0.113.7
eq 'explicit address rewrites FS_LOCAL_IP' "$(env_get "$env" FS_LOCAL_IP)" 192.168.31.112
eq 'explicit address: only the address lines changed' \
    "$(diff "$TMP/before.env" "$env" | grep '^[<>]' | cut -c3- | cut -d= -f1 | sort -u | tr '\n' ' ')" \
    'FS_EXTERNAL_IP FS_LOCAL_IP '
eq 'explicit address keeps the secret' "$(env_get "$env" POSTGRES_PASSWORD)" keepme123
eq '.env stays 0600 after a rewrite' "$(find "$env" -perm 600)" "$env"
REWRITE_ADDRESS=0
REWRITE_COMPOSE=0

# The carrier overlay (and any other entry the installer never writes) survives
# every rewrite of COMPOSE_FILE: --external-ip, --upgrade.
env="$TMP/carrier.env"
printf 'COMPOSE_FILE=docker-compose.yml:compose.release.yml:compose.linux.yml:compose.carrier.yml:mine.yml\n' >"$env"
COMPOSE_FILE_WANT=docker-compose.yml:compose.release.yml:compose.linux.yml
REWRITE_COMPOSE=1
env_merge "$env"
eq 'a rewrite keeps the carrier overlay and an operator entry' "$(env_get "$env" COMPOSE_FILE)" \
    docker-compose.yml:compose.release.yml:compose.linux.yml:compose.carrier.yml:mine.yml
env_merge "$env"
eq 'a second rewrite changes nothing' "$(env_get "$env" COMPOSE_FILE)" \
    docker-compose.yml:compose.release.yml:compose.linux.yml:compose.carrier.yml:mine.yml
printf 'COMPOSE_FILE=docker-compose.yml:compose.carrier.yml:compose.linux.yml\n' >"$env"
env_merge "$env"
eq 'the installer own files come from the installer, in its order' "$(env_get "$env" COMPOSE_FILE)" \
    docker-compose.yml:compose.release.yml:compose.linux.yml:compose.carrier.yml
printf 'COMPOSE_FILE=docker-compose.yml:compose.release.yml:compose.macos.yml\n' >"$env"
env_merge "$env"
eq 'a rewrite still corrects the platform overlay' "$(env_get "$env" COMPOSE_FILE)" \
    docker-compose.yml:compose.release.yml:compose.linux.yml
REWRITE_COMPOSE=0
printf 'COMPOSE_FILE=docker-compose.yml:compose.carrier.yml\n' >"$env"
env_merge "$env"
eq 'a plain rerun leaves COMPOSE_FILE alone' "$(env_get "$env" COMPOSE_FILE)" docker-compose.yml:compose.carrier.yml

# An upgrade refreshes what the bundle ships and never touches carrier/, the
# operator's own copies of the trunk files.
src="$TMP/stage"
dst="$TMP/installdir"
mkdir -p "$src/freeswitch/examples" "$dst/freeswitch/examples" "$dst/carrier/dialplan"
printf 'new\n' >"$src/freeswitch/examples/pstn_gateway.xml"
printf 'old\n' >"$dst/freeswitch/examples/pstn_gateway.xml"
printf 'mine\n' >"$dst/carrier/pstn_gateway.xml"
printf 'mine\n' >"$dst/carrier/dialplan/00_pstn_gateway.xml"
sync_tree "$src" "$dst"
eq 'an upgrade refreshes the shipped example' "$(cat "$dst/freeswitch/examples/pstn_gateway.xml")" new
eq 'an upgrade keeps the operator gateway file' "$(cat "$dst/carrier/pstn_gateway.xml")" mine
eq 'an upgrade keeps the operator dialplan file' "$(cat "$dst/carrier/dialplan/00_pstn_gateway.xml")" mine

# Provider none: the bot is switched off and AICC_PROVIDER is never "none".
env="$TMP/none.env"
PROVIDER=none
OS=macos
env_merge "$env"
eq 'none: bot disabled' "$(env_get "$env" AICC_BOT_ENABLED)" false
notok 'none: no AICC_PROVIDER line' grep -q '^AICC_PROVIDER=' "$env"
notok 'macos: no FS_LOCAL_IP' grep -q '^FS_LOCAL_IP=' "$env"
notok 'macos: no PG_HOST_PORT' grep -q '^PG_HOST_PORT=' "$env"

# gateway: key and endpoint.
env="$TMP/gw.env"
PROVIDER=gateway
PROVIDER_KEY_VAR=REALTIME_API_KEY
PROVIDER_ENDPOINT=wss://gw.example.com/v1/realtime
env_merge "$env"
eq 'gateway: endpoint' "$(env_get "$env" AICC_PROVIDER_ENDPOINT)" wss://gw.example.com/v1/realtime
eq 'gateway: key' "$(env_get "$env" REALTIME_API_KEY)" sk-test

# The provider block of an explicit --provider: a switch rewrites the provider
# line and replaces a key it carries, and the old provider keeps its own key.
env="$TMP/switch.env"
printf 'AICC_PROVIDER=qwen\nALIYUN_API_KEY=sk-old\nDOUBAO_API_KEY=\n' >"$env"
PROVIDER=doubao
PROVIDER_KEY_VAR=DOUBAO_API_KEY
PROVIDER_KEY=sk-new
PROVIDER_ENDPOINT=''
REWRITE_PROVIDER=1
PROVIDER_KEY_REPLACE=1
env_merge "$env"
eq 'switch: AICC_PROVIDER rewritten in place' "$(env_get "$env" AICC_PROVIDER)" doubao
eq 'switch: one AICC_PROVIDER line' "$(grep -c '^AICC_PROVIDER=' "$env")" 1
eq 'switch: the empty key replaced' "$(env_get "$env" DOUBAO_API_KEY)" sk-new
eq 'switch: the provider .env had keeps its key' "$(env_get "$env" ALIYUN_API_KEY)" sk-old
REWRITE_PROVIDER=0
PROVIDER_KEY_REPLACE=0

# none switches the bot off in place and leaves the provider line as it was;
# a provider after it takes the AICC_BOT_ENABLED=false line away.
env="$TMP/switch-none.env"
printf 'AICC_PROVIDER=qwen\nALIYUN_API_KEY=sk-old\n' >"$env"
PROVIDER=none
PROVIDER_KEY_VAR=''
PROVIDER_KEY=''
REWRITE_PROVIDER=1
env_merge "$env"
eq 'switch to none: the bot off' "$(env_get "$env" AICC_BOT_ENABLED)" false
eq 'switch to none: the provider line stays' "$(env_get "$env" AICC_PROVIDER)" qwen
PROVIDER=qwen
PROVIDER_KEY_VAR=ALIYUN_API_KEY
PROVIDER_KEY=sk-old
REWRITE_PROVIDER=1
env_merge "$env"
notok 'switch from none: the AICC_BOT_ENABLED line is gone' grep -q '^AICC_BOT_ENABLED=' "$env"
eq 'switch from none: the key .env had is kept' "$(env_get "$env" ALIYUN_API_KEY)" sk-old
REWRITE_PROVIDER=0
PROVIDER_STORED=''
PROVIDER_SWITCH=0
PROVIDER=qwen
PROVIDER_KEY_VAR=ALIYUN_API_KEY
PROVIDER_KEY=sk-test
PROVIDER_ENDPOINT=''

# A switch must not hand the old provider's settings to the new one: they pick
# the host it dials, the model it runs and the quota it is paced by. They are
# commented out behind one marker, named in the output, and their values are
# never printed. The dial timeout and the breaker count are deployment-wide.
env="$TMP/switch-scope.env"
cat >"$env" <<'EOF'
AICC_PROVIDER=gateway
REALTIME_API_KEY=sk-gw-kept
AICC_PROVIDER_ENDPOINT=wss://gw.example.net/v1/realtime
AICC_PROVIDER_MODEL=gateway-model-x
AICC_PROVIDER_TRANSCRIBE_MODEL=gateway-asr-x
AICC_PROVIDER_DIAL_TIMEOUT=4s
AICC_PROVIDER_BREAKER_COUNT=7
EOF
PROVIDER=openai
PROVIDER_KEY_VAR=OPENAI_API_KEY
PROVIDER_KEY=sk-openai-new
PROVIDER_ENDPOINT=''
PROVIDER_STORED=gateway
PROVIDER_SWITCH=1
REWRITE_PROVIDER=1
PROVIDER_KEY_REPLACE=1
note=$(env_merge "$env")
eq 'switch, gateway to openai: .env names openai' "$(env_get "$env" AICC_PROVIDER)" openai
eq 'switch, gateway to openai: the exported key is written' "$(env_get "$env" OPENAI_API_KEY)" sk-openai-new
eq 'switch, gateway to openai: the gateway key line stays' "$(env_get "$env" REALTIME_API_KEY)" sk-gw-kept
eq 'switch, gateway to openai: no active endpoint line' "$(grep -c '^AICC_PROVIDER_ENDPOINT=' "$env")" 0
eq 'switch, gateway to openai: the endpoint line is commented, not dropped' \
    "$(grep -c '^#AICC_PROVIDER_ENDPOINT=wss://gw.example.net/v1/realtime$' "$env")" 1
eq 'switch, gateway to openai: the model is commented' "$(grep -c '^#AICC_PROVIDER_MODEL=gateway-model-x$' "$env")" 1
eq 'switch, gateway to openai: the transcribe model is commented' \
    "$(grep -c '^#AICC_PROVIDER_TRANSCRIBE_MODEL=gateway-asr-x$' "$env")" 1
eq 'switch, gateway to openai: one marker naming both providers' \
    "$(grep -c '^# set for gateway; the installer switched to openai:$' "$env")" 1
eq 'switch, gateway to openai: the dial timeout survives' "$(env_get "$env" AICC_PROVIDER_DIAL_TIMEOUT)" 4s
eq 'switch, gateway to openai: the breaker count survives' "$(env_get "$env" AICC_PROVIDER_BREAKER_COUNT)" 7
eq 'switch, gateway to openai: the note names the lines, never a value' "$note" \
    "note: commented out the settings for gateway in $env; the installer switched to openai: AICC_PROVIDER_ENDPOINT AICC_PROVIDER_MODEL AICC_PROVIDER_TRANSCRIBE_MODEL"
eq 'switch, gateway to openai: .env is 0600' "$(find "$env" -perm 600)" "$env"

# The same with a quota override and a qwen workspace endpoint.
env="$TMP/switch-quota.env"
cat >"$env" <<'EOF'
AICC_PROVIDER=qwen
ALIYUN_API_KEY=sk-qwen-kept
AICC_PROVIDER_ENDPOINT=wss://ws-workspace.cn-beijing.maas.aliyuncs.com/api-ws/v1/inference
AICC_PROVIDER_MODEL=qwen-audio-3.1-realtime-flash
AICC_PROVIDER_SESSION_LIMIT=42
AICC_PROVIDER_TOKEN_RPM=99
AICC_PROVIDER_DIAL_TIMEOUT=5s
AICC_PROVIDER_BREAKER_COUNT=3
EOF
PROVIDER=doubao
PROVIDER_KEY_VAR=DOUBAO_API_KEY
PROVIDER_KEY=sk-doubao-new
PROVIDER_ENDPOINT=''
PROVIDER_STORED=qwen
PROVIDER_SWITCH=1
REWRITE_PROVIDER=1
PROVIDER_KEY_REPLACE=1
note=$(env_merge "$env")
eq 'switch, qwen to doubao: the marker' "$(grep -c '^# set for qwen; the installer switched to doubao:$' "$env")" 1
eq 'switch, qwen to doubao: the model is commented' \
    "$(grep -c '^#AICC_PROVIDER_MODEL=qwen-audio-3.1-realtime-flash$' "$env")" 1
eq 'switch, qwen to doubao: the quota line is commented' "$(grep -c '^#AICC_PROVIDER_SESSION_LIMIT=42$' "$env")" 1
eq 'switch, qwen to doubao: no active quota line' "$(env_get "$env" AICC_PROVIDER_SESSION_LIMIT)" ''
eq 'switch, qwen to doubao: the dial timeout survives' "$(env_get "$env" AICC_PROVIDER_DIAL_TIMEOUT)" 5s
eq 'switch, qwen to doubao: the breaker count survives' "$(env_get "$env" AICC_PROVIDER_BREAKER_COUNT)" 3
eq 'switch, qwen to doubao: the note names the lines, never a value' "$note" \
    "note: commented out the settings for qwen in $env; the installer switched to doubao: AICC_PROVIDER_ENDPOINT AICC_PROVIDER_MODEL AICC_PROVIDER_SESSION_LIMIT AICC_PROVIDER_TOKEN_RPM"

# A second switch comments nothing twice and writes no second marker.
PROVIDER=openai
PROVIDER_KEY_VAR=OPENAI_API_KEY
PROVIDER_KEY=sk-openai-two
PROVIDER_STORED=doubao
PROVIDER_SWITCH=1
note=$(env_merge "$env")
eq 'a second switch: no second marker' "$(grep -c '^# set for' "$env")" 1
eq 'a second switch: no note' "$note" ''

# --provider X where .env already names X touches none of these lines.
env="$TMP/switch-same.env"
PROVIDER=qwen
PROVIDER_KEY_VAR=ALIYUN_API_KEY
PROVIDER_KEY=sk-qwen
PROVIDER_ENDPOINT=''
PROVIDER_STORED=qwen
PROVIDER_SWITCH=0
REWRITE_PROVIDER=0
PROVIDER_KEY_REPLACE=0
env_merge "$env" >/dev/null
printf 'AICC_PROVIDER_ENDPOINT=wss://ws-qwen.example/\nAICC_PROVIDER_MODEL=qwen-model\nAICC_PROVIDER_SESSION_LIMIT=10\n' >>"$env"
cp "$env" "$TMP/switch-same.before"
REWRITE_PROVIDER=1
note=$(env_merge "$env")
eq 'switch, qwen to qwen: no note' "$note" ''
ok 'switch, qwen to qwen: .env is byte-identical' cmp -s "$env" "$TMP/switch-same.before"

# none, then the same provider: the bot line goes, the settings stay as they
# were (the provider did not change).
env="$TMP/switch-none-same.env"
PROVIDER=qwen
PROVIDER_KEY_VAR=ALIYUN_API_KEY
PROVIDER_KEY=sk-qwen
PROVIDER_ENDPOINT=''
PROVIDER_STORED=qwen
PROVIDER_SWITCH=0
REWRITE_PROVIDER=0
PROVIDER_KEY_REPLACE=0
env_merge "$env" >/dev/null
printf 'AICC_BOT_ENABLED=false\nAICC_PROVIDER_MODEL=qwen-model\nAICC_PROVIDER_SESSION_LIMIT=10\n' >>"$env"
REWRITE_PROVIDER=1
note=$(env_merge "$env")
notok 'none then the same provider: the AICC_BOT_ENABLED line is gone' grep -q '^AICC_BOT_ENABLED=' "$env"
eq 'none then the same provider: the model line stays active' "$(env_get "$env" AICC_PROVIDER_MODEL)" qwen-model
eq 'none then the same provider: the quota line stays active' "$(env_get "$env" AICC_PROVIDER_SESSION_LIMIT)" 10
notok 'none then the same provider: no marker' grep -q '^# set for' "$env"
eq 'none then the same provider: no note' "$note" ''

# .env does not say which provider the settings were set for: they cannot be
# attributed, so they stay and are named in a warning.
env="$TMP/switch-unknown.env"
PROVIDER=none
PROVIDER_KEY_VAR=''
PROVIDER_KEY=''
PROVIDER_ENDPOINT=''
PROVIDER_STORED=''
PROVIDER_SWITCH=0
REWRITE_PROVIDER=0
env_merge "$env" >/dev/null
env_unset_value "$env" AICC_BOT_ENABLED false
printf 'AICC_PROVIDER_MODEL=someone-model\nAICC_PROVIDER_TOKEN_LIMIT=7\n' >>"$env"
PROVIDER=doubao
PROVIDER_KEY_VAR=DOUBAO_API_KEY
PROVIDER_KEY=sk-doubao
REWRITE_PROVIDER=1
warning=$(env_merge "$env" 2>&1)
eq 'switch, unknown provenance: the model line stays active' "$(env_get "$env" AICC_PROVIDER_MODEL)" someone-model
eq 'switch, unknown provenance: the quota line stays active' "$(env_get "$env" AICC_PROVIDER_TOKEN_LIMIT)" 7
notok 'switch, unknown provenance: no marker' grep -q '^# set for' "$env"
eq 'switch, unknown provenance: the warning names them, never a value' "$warning" \
    "warning: $env holds provider settings that do not say which provider they were set for; check them for doubao: AICC_PROVIDER_MODEL AICC_PROVIDER_TOKEN_LIMIT"
REWRITE_PROVIDER=0
PROVIDER_STORED=''
PROVIDER_SWITCH=0
PROVIDER=qwen
PROVIDER_KEY_VAR=ALIYUN_API_KEY
PROVIDER_KEY=sk-test
PROVIDER_ENDPOINT=''

# resolve_provider without a terminal: the error for a missing gateway value
# names every variable a sudo rerun has to keep, and only the ones .env does
# not hold yet. Other providers keep their one-name advice (#736).
resolve_case() { # name env-file provider-flag exports want-status want-text
    _rc_out=$(sh -c "AICC_INSTALL_LIB=1; . '$here/install.sh'; can_prompt() { return 1; }; ENV_FILE='$2'; PROVIDER_FLAG='$3'; $4 resolve_provider" 2>&1) && _rc_status=0 || _rc_status=$?
    eq "$1: status" "$_rc_status" "$5"
    case $_rc_out in
    *"$6"*) _rc_has=yes ;;
    *) _rc_has=no ;;
    esac
    eq "$1: says '$6'" "$_rc_has" yes
}
env="$TMP/gw-resolve.env"
: >"$env"
unset REALTIME_API_KEY AICC_PROVIDER_ENDPOINT ALIYUN_API_KEY
resolve_case 'gateway, neither variable' "$env" gateway '' 1 \
    'no key for gateway: export REALTIME_API_KEY (with sudo, use sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT) or run at a terminal'
resolve_case 'gateway, only the key' "$env" gateway 'REALTIME_API_KEY=sk-test' 1 \
    'gateway needs its URL: export AICC_PROVIDER_ENDPOINT=ws://... or wss://... (with sudo, use sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT) or run at a terminal'
resolve_case 'gateway, only the endpoint' "$env" gateway 'AICC_PROVIDER_ENDPOINT=wss://gw.example.com/v1/realtime' 1 \
    'no key for gateway: export REALTIME_API_KEY (with sudo, use sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT) or run at a terminal'
resolve_case 'gateway, both' "$env" gateway 'REALTIME_API_KEY=sk-test AICC_PROVIDER_ENDPOINT=wss://gw.example.com/v1/realtime' 0 ''
resolve_case 'gateway, a URL that is not ws' "$env" gateway 'REALTIME_API_KEY=sk-test AICC_PROVIDER_ENDPOINT=https://gw.example.com' 1 \
    'gateway needs its URL: export AICC_PROVIDER_ENDPOINT=ws://... or wss://...'
resolve_case 'qwen without its key names one variable' "$env" qwen '' 1 \
    'no key for qwen: export ALIYUN_API_KEY (with sudo, use sudo --preserve-env=ALIYUN_API_KEY) or run at a terminal'
# A rerun: .env already holds one of the two, the advice names the other.
printf 'AICC_PROVIDER=gateway\nREALTIME_API_KEY=sk-kept\n' >"$env"
resolve_case 'gateway rerun, .env has the key' "$env" '' '' 1 \
    'gateway needs its URL: export AICC_PROVIDER_ENDPOINT=ws://... or wss://... (with sudo, use sudo --preserve-env=AICC_PROVIDER_ENDPOINT) or run at a terminal'
printf 'AICC_PROVIDER=gateway\nAICC_PROVIDER_ENDPOINT=wss://gw.example.com/v1/realtime\n' >"$env"
resolve_case 'gateway rerun, .env has the endpoint' "$env" '' '' 1 \
    'no key for gateway: export REALTIME_API_KEY (with sudo, use sudo --preserve-env=REALTIME_API_KEY) or run at a terminal'

# env_set on a value with a slash, an @ and an =.
env_set "$env" X 'a/b@c=d'
eq 'env_set keeps the value verbatim' "$(env_get "$env" X)" 'a/b@c=d'

# env_unset_value: the line a switch names, and only that line.
env="$TMP/unset.env"
printf 'AICC_BOT_ENABLED=false\nAICC_BOT_ENABLED=true\nAICC_PROVIDER=qwen\n' >"$env"
env_unset_value "$env" AICC_BOT_ENABLED false
eq 'env_unset_value: the named line is gone' "$(grep -c '^AICC_BOT_ENABLED=false$' "$env")" 0
eq 'env_unset_value: another value of the key stays' "$(grep -c '^AICC_BOT_ENABLED=true$' "$env")" 1
eq 'env_unset_value: the other lines stay' "$(env_get "$env" AICC_PROVIDER)" qwen
eq 'env_unset_value: the file stays 0600' "$(find "$env" -perm 600)" "$env"

# A commented line is dead: nothing reads it, and nothing revives it.
env="$TMP/commented.env"
printf '#AICC_PROVIDER_MODEL=commented-model\nAICC_PROVIDER_ENDPOINT=wss://active.example/\n' >"$env"
eq 'env_get ignores a commented line' "$(env_get "$env" AICC_PROVIDER_MODEL)" ''
notok 'env_has ignores a commented line' env_has "$env" AICC_PROVIDER_MODEL
env_add_missing "$env" AICC_PROVIDER_MODEL added-model
eq 'env_add_missing appends below a commented line' "$(grep -c '^#AICC_PROVIDER_MODEL=commented-model$' "$env")" 1
eq 'env_add_missing writes an active line' "$(env_get "$env" AICC_PROVIDER_MODEL)" added-model
env_set "$env" AICC_PROVIDER_MODEL set-model
eq 'env_set rewrites the active line, not the comment' "$(grep -c '^AICC_PROVIDER_MODEL=set-model$' "$env")" 1
eq 'env_set leaves the commented line as it was' "$(grep -c '^#AICC_PROVIDER_MODEL=commented-model$' "$env")" 1

# provider_scoped_present: active provider-scoped lines, in one fixed order.
env="$TMP/scoped.env"
printf 'AICC_PROVIDER_MODEL=m\n#AICC_PROVIDER_ENDPOINT=wss://x/\nAICC_PROVIDER_TOKEN_RPM=5\nAICC_PROVIDER_DIAL_TIMEOUT=3s\n' >"$env"
eq 'provider_scoped_present: active lines only, in list order' \
    "$(provider_scoped_present "$env")" 'AICC_PROVIDER_MODEL AICC_PROVIDER_TOKEN_RPM'
eq 'provider_scoped_present: a key to leave out' \
    "$(provider_scoped_present "$env" AICC_PROVIDER_MODEL)" AICC_PROVIDER_TOKEN_RPM
eq 'provider_scoped_present: the deployment-wide lines are not on the list' \
    "$(provider_scoped_present "$env" | grep -c DIAL_TIMEOUT)" 0

# --------------------------------------------------------------- arguments ----

eq 'parse_args: --provider=' "$(parse_args --provider=none --yes && echo "$PROVIDER_FLAG $ASSUME_YES")" 'none 1'
eq 'parse_args: --provider doubao' "$(parse_args --provider doubao && echo "$PROVIDER_FLAG")" doubao
eq 'parse_args: --provider grok' "$(parse_args --provider grok && echo "$PROVIDER_FLAG")" grok
eq 'provider_key_var: grok' "$(provider_key_var grok)" XAI_API_KEY
eq 'provider_key_var: doubao' "$(provider_key_var doubao)" DOUBAO_API_KEY
eq 'parse_args: --provider gemini' "$(parse_args --provider gemini && echo "$PROVIDER_FLAG")" gemini
eq 'provider_key_var: gemini' "$(provider_key_var gemini)" GEMINI_API_KEY

# A kept .env naming gemini is accepted: the rerun keeps it.
env="$TMP/kept-gemini.env"
printf 'AICC_PROVIDER=gemini\nGEMINI_API_KEY=kept-key\n' >"$env"
out=$(sh -c "AICC_INSTALL_LIB=1; . '$here/install.sh'; ENV_FILE='$env'; PROVIDER_FLAG=''; resolve_provider; echo \"\$PROVIDER\"" 2>&1) && status=0 || status=$?
eq 'kept .env naming gemini: the rerun keeps it' "$status" 0
eq 'kept .env naming gemini: the provider is gemini' "$(printf '%s\n' "$out" | tail -1)" gemini

# A kept .env naming a provider this release does not run stops the rerun with
# the accepted values rather than starting a broken stack.
env="$TMP/kept-removed.env"
printf 'AICC_PROVIDER=cascade\n' >"$env"
out=$(sh -c "AICC_INSTALL_LIB=1; . '$here/install.sh'; ENV_FILE='$env'; PROVIDER_FLAG=''; resolve_provider" 2>&1) && status=0 || status=$?
eq 'kept .env naming an unknown provider: the rerun stops' "$status" 1
case $out in
*'accepted: openai, grok, qwen, gateway, doubao, gemini'*) accepted=yes ;;
*) accepted=no ;;
esac
eq 'kept .env naming an unknown provider: names the accepted values' "$accepted" yes
# An explicit --provider repairs a stored value this release does not run: the
# installer alone can put such an install right.
printf 'AICC_PROVIDER=cascade\n' >"$env"
resolve_case 'unknown provider in .env, --provider qwen' "$env" qwen 'ALIYUN_API_KEY=sk-test' 0 ''
notok 'parse_args: bad provider' sh -c "AICC_INSTALL_LIB=1; . '$here/install.sh'; parse_args --provider bogus" 2>/dev/null
notok 'parse_args: bad address' sh -c "AICC_INSTALL_LIB=1; . '$here/install.sh'; parse_args --external-ip 1.2.3" 2>/dev/null
notok 'parse_args: --purge alone' sh -c "AICC_INSTALL_LIB=1; . '$here/install.sh'; parse_args --purge" 2>/dev/null

# ---------------------------------------------------------------- output ----

# The closing message: with demo data it names the seeded admin; without it,
# it says how to create the first administrator instead of printing a password
# that was never seeded.
env="$TMP/output-no-demo.env"
cat >"$env" <<'EOF'
AICC_SEED=
AICC_SEED_PASSWORD=secret
HTTP_PORT=8080
EOF
ENV_FILE="$env"
DIR=/tmp/aicc
TAG=v0.0.0
PROVIDER=none
EXTERNAL_IP=192.0.2.1
START=0
FIRST_INSTALL=1
OS=linux
final_output >"$TMP/output-no-demo.txt"
# The whole command: the password goes to aicc on stdin, never on a command line.
first_admin="cd /tmp/aicc && printf 'Admin password: ' && IFS= read -rs PW && echo && printf '%s' \"\$PW\" | sudo docker compose exec -T aicc aicc useradd -username admin -password-stdin -role ADMIN; unset PW"
ok 'final_output: no demo names the first-admin command' grep -qxF "              $first_admin" "$TMP/output-no-demo.txt"
notok 'final_output: no demo prints no seeded password' grep -q secret "$TMP/output-no-demo.txt"
notok 'final_output: no demo drops the demo dial line' grep -q 'dial 95001' "$TMP/output-no-demo.txt"
FIRST_INSTALL=0
final_output >"$TMP/output-no-demo-rerun.txt"
ok 'final_output: no demo rerun keeps the hint' grep -qxF "              $first_admin" "$TMP/output-no-demo-rerun.txt"
OS=macos
final_output >"$TMP/output-no-demo-macos.txt"
ok 'final_output: macOS names the first-admin command' grep -qxF "              $(printf '%s' "$first_admin" | sed 's/sudo //')" "$TMP/output-no-demo-macos.txt"
notok 'final_output: macOS first-admin command has no sudo' grep -q 'sudo docker' "$TMP/output-no-demo-macos.txt"

env="$TMP/output-demo.env"
cat >"$env" <<'EOF'
AICC_SEED=demo
AICC_SEED_PASSWORD=secret
HTTP_PORT=8080
EOF
ENV_FILE="$env"
FIRST_INSTALL=1
final_output >"$TMP/output-demo.txt"
ok 'final_output: demo prints the admin password' grep -q 'admin / secret' "$TMP/output-demo.txt"
ok 'final_output: demo keeps the dial line' grep -q 'dial 95001' "$TMP/output-demo.txt"

# The hint names where the password lives, and prints the command that reads
# it. On Linux .env is root-owned mode 0600 and the stack runs with sudo, so
# everything the message prints must carry sudo; on macOS it must not, or the
# hint cannot be pasted as it is. Both seeds, first install and rerun.
for _os in linux macos; do
    OS=$_os
    for _seed in demo no-demo; do
        for _first in 1 0; do
            FIRST_INSTALL=$_first
            ENV_FILE="$TMP/output-$_seed.env"
            _out="$TMP/output-$_os-$_seed-$_first.txt"
            _case="$_os $_seed first-install=$_first"
            _want="grep AICC_SEED_PASSWORD $ENV_FILE"
            [ "$_os" = linux ] && _want="sudo $_want"
            final_output >"$_out"
            if [ "$_seed" = demo ]; then
                ok "final_output: $_case prints the read command" grep -q "$_want" "$_out"
            fi
            if [ "$_os" = linux ]; then
                eq "final_output: $_case runs no command without sudo" \
                    "$(grep -E 'grep AICC_SEED_PASSWORD|docker compose' "$_out" | grep -v 'sudo ')" ''
            else
                notok "final_output: $_case prints no sudo" grep -q sudo "$_out"
            fi
        done
    done
done

# The switch on a loopback address, behind an edge SBC on the same host
# (#727): 127.0.0.2 is where the switch listens, not an address to open or to
# put in Allow Sites, so the message names the host's own address and the
# setting a browser phone needs instead.
OS=linux
FIRST_INSTALL=0
ENV_FILE="$TMP/output-demo.env"
EXTERNAL_IP=127.0.0.2
INFERRED=192.0.2.9
final_output >"$TMP/output-loopback.txt"
ok 'final_output: loopback switch names the host address for the web' grep -q 'http://192.0.2.9:8080' "$TMP/output-loopback.txt"
notok 'final_output: loopback switch prints no loopback URL' grep -q 'http://127.0.0.2' "$TMP/output-loopback.txt"
notok 'final_output: loopback switch does not put loopback in Allow Sites' grep -q 'add 127.0.0.2' "$TMP/output-loopback.txt"
ok 'final_output: loopback switch asks for SIP_WSS_URL' grep -q 'set SIP_WSS_URL=wss://' "$TMP/output-loopback.txt"
env="$TMP/output-loopback-wss.env"
cat >"$env" <<'EOF'
AICC_SEED=demo
AICC_SEED_PASSWORD=secret
HTTP_PORT=8080
SIP_WSS_URL=wss://cc.example.com:7443/
EOF
ENV_FILE="$env"
final_output >"$TMP/output-loopback-wss.txt"
ok 'final_output: loopback switch reports a SIP_WSS_URL that is set' grep -q 'SIP_WSS_URL is wss://cc.example.com:7443/' "$TMP/output-loopback-wss.txt"
notok 'final_output: loopback switch with SIP_WSS_URL set asks for nothing' grep -q 'set SIP_WSS_URL' "$TMP/output-loopback-wss.txt"
INFERRED=''
final_output >"$TMP/output-loopback-noinfer.txt"
ok 'final_output: loopback switch without an inferred address says so' grep -q "http://<this host's address>:8080" "$TMP/output-loopback-noinfer.txt"
EXTERNAL_IP=192.0.2.1
final_output >"$TMP/output-lan-again.txt"
ok 'final_output: a LAN address is still the URL and the Allow Sites entry' grep -q 'add 192.0.2.1 in' "$TMP/output-lan-again.txt"

# An HTTP_BIND on loopback keeps the web port off the LAN address (#814): the
# web interface is at the switch's domain, or on loopback without one.
_web_env() {
    env="$TMP/output-web-$1.env"
    {
        printf 'AICC_SEED=demo\nAICC_SEED_PASSWORD=secret\n'
        [ -z "$2" ] || printf 'HTTP_BIND=%s\n' "$2"
        [ -z "$3" ] || printf 'SWITCH_DOMAIN=%s\n' "$3"
        [ -z "$4" ] || printf 'HTTP_PORT=%s\n' "$4"
    } >"$env"
    ENV_FILE="$env"
}
INFERRED=10.77.0.2
EXTERNAL_IP=10.77.0.2
_web_env 1 '' '' ''
final_output >"$TMP/output-web-1.txt"
ok 'final_output: no HTTP_BIND keeps the LAN web URL' grep -q 'Web:        http://10.77.0.2:8080$' "$TMP/output-web-1.txt"
EXTERNAL_IP=127.0.0.2
_web_env 2 '' '' ''
final_output >"$TMP/output-web-2.txt"
ok 'final_output: no HTTP_BIND, loopback switch keeps the inferred address' grep -q 'Web:        http://10.77.0.2:8080$' "$TMP/output-web-2.txt"
_web_env 3 127.0.0.1 cc.example.com ''
final_output >"$TMP/output-web-3.txt"
ok 'final_output: loopback HTTP_BIND with a domain names the https address' grep -q 'Web:        https://cc.example.com$' "$TMP/output-web-3.txt"
notok 'final_output: loopback HTTP_BIND prints no LAN address' grep -q '10.77.0.2' "$TMP/output-web-3.txt"
_web_env 4 127.0.0.1 '' 8081
final_output >"$TMP/output-web-4.txt"
ok 'final_output: loopback HTTP_BIND without a domain names the loopback URL' grep -q 'Web:        http://127.0.0.1:8081$' "$TMP/output-web-4.txt"
ok 'final_output: loopback HTTP_BIND without a domain says it is loopback only' grep -q 'loopback only' "$TMP/output-web-4.txt"
EXTERNAL_IP=192.0.2.1
_web_env 5 0.0.0.0 cc.example.com ''
final_output >"$TMP/output-web-5.txt"
ok 'final_output: a wildcard HTTP_BIND keeps the address URL' grep -q 'Web:        http://192.0.2.1:8080$' "$TMP/output-web-5.txt"

# ----------------------------------------------- anonymous volumes ----

A64=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
B64=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
C64=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
# Three containers of the stack, as `docker inspect` reports them: the one-shot
# job and the switch each with an anonymous volume, postgres with a named one
# at the same path as the job's, and the switch's log volume anonymous at a
# path the installer does not own.
anon_stub() {
    # shellcheck disable=SC2317
    dc() { printf '%s\n' c-job c-fs c-pg; }
    # shellcheck disable=SC2317
    docker() {
        case "$*" in
        *Config.Image*)
            case $4 in c-fs) echo example/fs:v1 ;; *) echo example/pg:18 ;; esac
            ;;
        inspect*)
            case $4 in
            c-job) printf '%s /var/lib/postgresql\n' "$A64" ;;
            c-fs) printf '%s /usr/local/freeswitch/storage\nfs-db /usr/local/freeswitch/db\n%s /usr/local/freeswitch/log\n' "$B64" "$C64" ;;
            c-pg) printf 'aicc_postgres-data /var/lib/postgresql\n' ;;
            esac
            ;;
        esac
    }
}
anon_got=$( (anon_stub; anon_volumes_of_stack) )
eq 'anon volumes: the job and the switch storage are found' "$anon_got" "$A64 /var/lib/postgresql example/pg:18
$B64 /usr/local/freeswitch/storage example/fs:v1"
case $anon_got in *"$C64"* | *aicc_postgres-data* | *fs-db*) _f=yes ;; *) _f=no ;; esac
eq 'anon volumes: named volumes and other paths are never listed' "$_f" no
anon_none=$( (
    # shellcheck disable=SC2317
    dc() { :; }
    anon_volumes_of_stack
) )
eq 'anon volumes: no containers, nothing listed' "$anon_none" ''

# reap: an empty switch storage goes, one with files stays and the note names
# the move; the job's volume goes either way.
reap_case() { # storage-empty(yes|no)
    (
        # shellcheck disable=SC2317
        docker() {
            case $1 in
            volume)
                case $2 in
                inspect) return 0 ;;
                rm) echo "rm $3" >>"$TMP/rm.log" ;;
                esac
                ;;
            run) [ "$STORAGE_EMPTY" = yes ] ;;
            esac
        }
        STORAGE_EMPTY=$1
        reap_anon_volumes "$A64 /var/lib/postgresql example/pg:18
$B64 /usr/local/freeswitch/storage example/fs:v1"
    ) 2>&1
}
: >"$TMP/rm.log"
reap_case yes
reap_empty=$(cat "$TMP/rm.log")
eq 'reap: the job volume and an empty storage volume are removed' "$reap_empty" "rm $A64
rm $B64"
: >"$TMP/rm.log"
reap_note=$(reap_case no)
reap_full=$(cat "$TMP/rm.log")
case $reap_full in *"rm $A64"*) _f=yes ;; *) _f=no ;; esac
eq 'reap: the job volume is removed beside a kept storage' "$_f" yes
case $reap_full in *"rm $B64"*) _f=yes ;; *) _f=no ;; esac
eq 'reap: a storage volume with files is not removed' "$_f" no
case $reap_note in *"-v $B64:/from:ro -v aicc_fs-storage:/to"*) _f=yes ;; *) _f=no ;; esac
eq 'reap: a kept storage volume gets its move command' "$_f" yes
reap_gone=$( (
    # shellcheck disable=SC2317
    docker() { [ "$1 $2" = 'volume inspect' ] && return 1; echo "unexpected docker $*"; }
    reap_anon_volumes "$A64 /var/lib/postgresql example/pg:18"
) 2>&1)
eq 'reap: a volume that no longer exists is skipped' "$reap_gone" ''
reap_nothing=$( (
    # shellcheck disable=SC2317
    docker() { echo called; }
    reap_anon_volumes ''
) 2>&1)
eq 'reap: an empty list does nothing' "$reap_nothing" ''

# The purge's note: unattached anonymous volumes are reported, never removed.
orphan_out=$( (
    # shellcheck disable=SC2317
    docker() { printf 'v1\nv2\n'; }
    orphan_anon_note
) 2>&1)
case $orphan_out in *'2 unattached anonymous volume'*'left alone'*) _f=yes ;; *) _f=no ;; esac
eq 'orphan note: counts the unattached anonymous volumes' "$_f" yes
orphan_none=$( (
    # shellcheck disable=SC2317
    docker() { :; }
    orphan_anon_note
) 2>&1)
eq 'orphan note: silent when there are none' "$orphan_none" ''

# ------------------------------------------------- --check closing line ----

# --check with --install-docker (#815): the closing line says when the preflight
# installed Docker Engine. The real install_docker runs with its download, its
# prompt and get-docker.sh stubbed; get-docker.sh "installs" the docker stub.
# PATH holds no docker, whatever this host has.
mkdir -p "$TMP/nodocker"
for _t in awk head sed mkdir; do ln -s "$(command -v "$_t")" "$TMP/nodocker/$_t"; done
check_close_run() { # docker-present(0|1) install-docker(0|1) get-docker-rc [daemon-down(0|1)]
    (
        # shellcheck disable=SC2123 # on purpose: no docker on the search path
        PATH=$TMP/nodocker
        OS=linux DIR=$TMP/aicc INSTALL_DOCKER=$2 DOCKER_INSTALLED=0
        # shellcheck disable=SC2317
        docker_stub() {
            docker() {
                case "$1 $2" in
                'version --format') [ "$DAEMON_DOWN" = 1 ] && return 1; echo 29.0.0 ;;
                'compose version') echo 'Docker Compose version v2.29.1' ;;
                esac
            }
        }
        # shellcheck disable=SC2317
        curl() { :; }
        # shellcheck disable=SC2317
        confirm() { return 0; }
        # shellcheck disable=SC2317
        sh() { [ "$GET_DOCKER_RC" = 0 ] && docker_stub; return "$GET_DOCKER_RC"; }
        GET_DOCKER_RC=$3 DAEMON_DOWN=${4:-0}
        [ "$1" = 1 ] && docker_stub
        preflight_docker
        preflight_passed_line
    ) 2>&1
}
check_close_case() { # name want-status want-last-line docker-present install-docker get-docker-rc [daemon-down]
    _cc_out=$(check_close_run "$4" "$5" "$6" "${7:-0}") && _cc_rc=0 || _cc_rc=$?
    eq "check close: $1 (status)" "$_cc_rc" "$2"
    eq "check close: $1 (last line)" "$(printf '%s\n' "$_cc_out" | sed -n '$p')" "$3"
}
check_close_case 'docker present' 0 'Preflight passed. Nothing was changed.' 1 0 0
check_close_case 'docker present, --install-docker' 0 'Preflight passed. Nothing was changed.' 1 1 0
check_close_case 'docker installed by --install-docker' 0 \
    "Preflight passed. Docker Engine was installed ($TMP/aicc/get-docker.sh); nothing else was changed." 0 1 0
check_close_case 'docker missing without --install-docker' 1 'Nothing was installed or started.' 0 0 0
case $(check_close_run 0 0 0) in *'FAIL PREFLIGHT_DOCKER_MISSING'*) _f=yes ;; *) _f=no ;; esac
eq 'check close: docker missing names PREFLIGHT_DOCKER_MISSING' "$_f" yes
check_close_case 'daemon down after --install-docker' 1 \
    "Docker Engine was installed ($TMP/aicc/get-docker.sh); nothing else was installed or started." 0 1 0 1
case $(check_close_run 0 1 0 1) in *'FAIL PREFLIGHT_DOCKER_DAEMON_DOWN'*) _f=yes ;; *) _f=no ;; esac
eq 'check close: daemon down after install names PREFLIGHT_DOCKER_DAEMON_DOWN' "$_f" yes
check_close_case 'get-docker.sh fails' 1 'error: get-docker.sh failed' 0 1 1

# ------------------------------------------ first install: marker, hints ----

# is_first_install: .env alone does not say a first install is over.
fi_dir="$TMP/fi"
mkdir -p "$fi_dir"
fi_case() { # volume(0|1) env(0|1) marker(0|1)
    (
        ENV_FILE="$fi_dir/env-$1$2$3" FIRST_INSTALL_MARK="$fi_dir/mark-$1$2$3"
        rm -f "$ENV_FILE" "$FIRST_INSTALL_MARK"
        if [ "$2" = 1 ]; then : >"$ENV_FILE"; fi
        if [ "$3" = 1 ]; then : >"$FIRST_INSTALL_MARK"; fi
        _vol=$1
        # shellcheck disable=SC2317
        docker() { [ "$1 $2 $3" = 'volume inspect aicc_postgres-data' ] && [ "$_vol" = 1 ]; }
        is_first_install
    )
}
ok 'first install: no .env is a first install' fi_case 0 0 0
ok 'first install: no .env, whatever else is left behind' fi_case 1 0 1
ok 'first install: .env and the marker is a first install (an earlier attempt never completed)' fi_case 0 1 1
ok 'first install: the marker wins over a database volume (the attempt failed after up)' fi_case 1 1 1
notok 'first install: .env, no marker, volume present is an existing install (a v0.9.5 install rerun)' fi_case 1 1 0
ok 'first install: .env, no marker, no volume is a first install (an older installer died before up)' fi_case 0 1 0

# sudo in the commands a message prints: Linux runs the installer as root, so
# the operator's own shell needs sudo there; on macOS it must not have it.
out=$( (OS=linux DIR=/opt/aicc logs_hint) 2>&1)
eq 'logs_hint: linux prints sudo docker compose logs' "$out" 'Logs: cd /opt/aicc && sudo docker compose logs --tail 100 aicc freeswitch lua-role postgres'
out=$( (OS=macos DIR=/home/x/.aicc logs_hint) 2>&1)
eq 'logs_hint: macOS prints docker compose logs without sudo' "$out" 'Logs: cd /home/x/.aicc && docker compose logs --tail 100 aicc freeswitch lua-role postgres'
bd_run() { # os
    (
        OS=$1 DIR=/opt/aicc INSTALLED=v0.9.5
        # shellcheck disable=SC2317
        dc() { return 1; }
        backup_database
    ) 2>&1
}
case $(bd_run linux) in *'start it with cd /opt/aicc && sudo docker compose up -d'*) _f=yes ;; *) _f=no ;; esac
eq 'backup_database: linux die message carries sudo' "$_f" yes
case $(bd_run macos) in *'start it with cd /opt/aicc && docker compose up -d'*) _f=yes ;; *) _f=no ;; esac
eq 'backup_database: macOS die message carries no sudo' "$_f" yes
rd_run() {
    (
        OS=linux DEFERRED_IMAGES=img:1
        # shellcheck disable=SC2317
        image_local_arch_ok() { return 1; }
        recheck_deferred_images
    ) 2>&1
}
case $(rd_run) in *'fix: sudo docker pull img:1'*) _f=yes ;; *) _f=no ;; esac
eq 'recheck_deferred_images: linux fix line carries sudo' "$_f" yes

# install_run: the real main, with the outside world stubbed. The platform, the
# privileges, the preflight and the bundle download are stubbed; the provider
# choice, env_merge, install_bundle, compose_up, run_doctor, the provider
# session decision, final_output and the first-install decision are the real
# ones. docker is a stub whose daemon state lives in files under the scenario's
# directory, so the runs of one scenario share an install directory and a
# daemon. A provider key is exported where the test assigned it, exactly as
# `sudo --preserve-env=<KEY_NAME>` hands it to the real run.
#
#   install_run SCENARIO PULL-FAIL-IMAGE|- DOCTOR-RC RELEASE [installer args...]
#
# Sets IR_RC (the exit status), IR_OUT (the output file), IR_DOCTOR (what aicc
# received for doctor, empty if it never ran), IR_DIR (the install directory)
# and IR_MARK. The stack's images are ir/app, ir/switch and ir/db, pulled in
# that order; a failing pull has pulled the images before the failing one.
install_run() {
    _ir_sb="$TMP/ir-$1/daemon"
    IR_DIR="$TMP/ir-$1/dir"
    IR_MARK="$IR_DIR/.first-install-pending"
    mkdir -p "$_ir_sb" "$TMP/ir-$1"
    _ir_n=$(find "$TMP/ir-$1" -maxdepth 1 -name 'out-*' | wc -l | tr -d ' ')
    IR_OUT="$TMP/ir-$1/out-$((_ir_n + 1))"
    : >"$_ir_sb/doctor-args"
    _ir_fail=$2 _ir_drc=$3 _ir_rel=$4
    shift 4
    IR_RC=0
    (
        SB=$_ir_sb PULL_FAIL=$_ir_fail DOCTOR_RC=$_ir_drc
        AICC_RELEASE=$_ir_rel
        # shellcheck disable=SC2317
        detect_platform() {
            OS=linux ARCH=amd64 DIR=$IR_DIR
            ENV_FILE="$DIR/.env" FIRST_INSTALL_MARK="$DIR/.first-install-pending"
            PROVIDER_FP_FILE="$DIR/.provider-fingerprint"
            COMPOSE_FILE_WANT=docker-compose.yml:compose.release.yml:compose.linux.yml
            RTP_START_WANT=20000 RTP_END_WANT=25999 RTP_START_OLD=16384 RTP_END_OLD=29999
        }
        # shellcheck disable=SC2317
        check_privileges() { return 0; }
        # shellcheck disable=SC2317
        preflight() {
            DEFERRED_IMAGES='' INFERRED=192.0.2.10 EXTERNAL_IP=192.0.2.10 LOCAL_IP=192.0.2.10
            REWRITE_ADDRESS=0 REWRITE_COMPOSE=0
            if [ "$MODE" = upgrade ]; then REWRITE_COMPOSE=1; fi
            return 0
        }
        # A prompt is a terminal answering IR_PROMPT_REPLY, which a test sets
        # for the run; without one there is no terminal, as under --yes.
        # shellcheck disable=SC2317
        can_prompt() { [ -n "${IR_PROMPT_REPLY:-}" ]; }
        # shellcheck disable=SC2317
        ask() { REPLY=${IR_PROMPT_REPLY:-}; }
        # shellcheck disable=SC2317
        ask_secret() { REPLY=${IR_PROMPT_REPLY:-}; }
        # shellcheck disable=SC2317
        fetch_bundle() {
            WORK="$SB/work"
            rm -rf "$WORK"
            mkdir -p "$WORK/stage"
            : >"$WORK/stage/docker-compose.yml"
            : >"$WORK/stage/compose.release.yml"
        }
        # shellcheck disable=SC2317
        host_addrs() { printf '192.0.2.10\n'; }
        # shellcheck disable=SC2317
        sleep() { :; }
        # shellcheck disable=SC2317
        docker() {
            case $1 in
            volume) [ -f "$SB/volume" ] ;;
            image) grep -qx "$3" "$SB/images" 2>/dev/null ;;
            compose)
                shift
                case $1 in
                config) printf 'ir/app\nir/switch\nir/db\nir/app\n' ;;
                pull)
                    : >"$SB/images"
                    for _img in ir/app ir/switch ir/db; do
                        if [ "$_img" = "$PULL_FAIL" ]; then
                            printf ' Image %s Error context deadline exceeded\n' "$_img" >&2
                            return 1
                        fi
                        printf '%s\n' "$_img" >>"$SB/images"
                    done
                    ;;
                up) : >"$SB/volume" ;;
                ps) case "$*" in *--services*) printf 'aicc\npostgres\n' ;; esac ;;
                exec)
                    case $* in
                    *pg_dump*) printf 'dump\n' ;;
                    *)
                        printf '%s\n' "$*" >"$SB/doctor-args"
                        return "$DOCTOR_RC"
                        ;;
                    esac
                    ;;
                esac
                ;;
            esac
        }
        main "$@"
    ) >"$IR_OUT" 2>&1 || IR_RC=$?
    IR_DOCTOR=$(cat "$_ir_sb/doctor-args")
}
ir_has() { grep -q -- "$1" "$IR_OUT"; }
ir_pw() { env_get "$IR_DIR/.env" AICC_SEED_PASSWORD; }
ir_skip() { case $IR_DOCTOR in *--skip-provider*) return 0 ;; *) return 1 ;; esac; }
ir_ran() { [ -n "$IR_DOCTOR" ]; }
ir_fp() { cat "$IR_DIR/.provider-fingerprint" 2>/dev/null; }
ir_has_fp() { test -s "$IR_DIR/.provider-fingerprint"; }

# a-c: a pull that fails after .env is written, the run that completes the
# install, and a rerun of the completed install. A first install chooses the
# provider, so it names one and hands its key over the way sudo does.
export OPENAI_API_KEY=sk-test
install_run resume ir/db 0 v0.9.6 --provider openai
eq 'first install, pull fails: exit status is non-zero' "$((IR_RC != 0))" 1
ok 'first install, pull fails: .env was written' test -s "$IR_DIR/.env"
ok 'first install, pull fails: the output names the image it stopped on' ir_has 'Not pulled yet: ir/db'
ok 'first install, pull fails: the hint says the pull resumes on a rerun' ir_has 'Rerun the same command to resume the pull'
notok 'first install, pull fails: an image already pulled is not listed' ir_has 'ir/app'
notok 'first install, pull fails: no docker compose logs hint' ir_has 'docker compose logs'
ok 'first install, pull fails: the marker is left' test -f "$IR_MARK"
notok 'first install, pull fails: no provider digest is written' ir_has_fp
cp "$IR_DIR/.env" "$TMP/ir-resume/env-run1"
install_run resume - 0 v0.9.6 --provider openai
eq 'first install, resumed: exit status is zero' "$IR_RC" 0
ok 'first install, resumed: prints admin / <the password in .env>' ir_has "admin / $(ir_pw)"
ok 'first install, resumed: doctor ran' ir_ran
notok 'first install, resumed: doctor ran without --skip-provider' ir_skip
ok 'first install, resumed: .env is byte-identical to the failed run' cmp -s "$IR_DIR/.env" "$TMP/ir-resume/env-run1"
ok 'first install, resumed: the marker is gone' test ! -e "$IR_MARK"
ok 'first install, completed: the provider digest is written' ir_has_fp
eq 'the provider digest is a sha256' "$(awk '{ print length }' "$IR_DIR/.provider-fingerprint")" 64
eq 'the provider digest is 0600' "$(find "$IR_DIR/.provider-fingerprint" -perm 600)" "$IR_DIR/.provider-fingerprint"
install_run resume - 0 v0.9.6 --provider openai
eq 'completed install, rerun: exit status is zero' "$IR_RC" 0
ok 'completed install, rerun: says the password is in .env' ir_has 'the password is AICC_SEED_PASSWORD in'
notok 'completed install, rerun: does not print the password' ir_has "admin / $(ir_pw)"
ok 'completed install, rerun: doctor skips the provider session' ir_skip
ok 'completed install, rerun: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-resume/env-run1"
ok 'completed install, rerun: no marker is written' test ! -e "$IR_MARK"
unset OPENAI_API_KEY

# d: an install made by v0.9.5, which wrote no marker, rerun with this installer.
mkdir -p "$TMP/ir-v095/dir" "$TMP/ir-v095/daemon"
cat >"$TMP/ir-v095/dir/.env" <<'ENVEOF'
POSTGRES_PASSWORD=pg
ESL_PASSWORD=esl
LUA_PASSWORD=lua
AICC_SEED_PASSWORD=oldseed
AICC_SEED=demo
AICC_PROVIDER=openai
OPENAI_API_KEY=sk-old
COMPOSE_FILE=docker-compose.yml:compose.release.yml:compose.linux.yml
FS_EXTERNAL_IP=192.0.2.10
FS_LOCAL_IP=192.0.2.10
RTP_START=20000
RTP_END=25999
PG_HOST_PORT=15432
ENVEOF
printf 'v0.9.5\n' >"$TMP/ir-v095/dir/VERSION"
: >"$TMP/ir-v095/dir/docker-compose.yml"
: >"$TMP/ir-v095/daemon/volume"
cp "$TMP/ir-v095/dir/.env" "$TMP/ir-v095/env-before"
install_run v095 - 0 v0.9.5
eq 'install made before the digest, rerun: exit status is zero' "$IR_RC" 0
notok 'install made before the digest, rerun: counts as installed, no password printed' ir_has 'admin / oldseed'
ok 'install made before the digest, rerun: says the password is in .env' ir_has 'the password is AICC_SEED_PASSWORD in'
ok 'install made before the digest, rerun: no digest is known, so it opens a provider session' ir_ran
notok 'install made before the digest, rerun: doctor ran without --skip-provider' ir_skip
ok 'install made before the digest, rerun: .env is unchanged' cmp -s "$IR_DIR/.env" "$TMP/ir-v095/env-before"
ok 'install made before the digest, rerun: no marker is written' test ! -e "$IR_MARK"
ok 'install made before the digest, rerun: the digest is written' ir_has_fp
install_run v095 - 0 v0.9.5
ok 'install made before the digest, second rerun: doctor skips the provider session' ir_skip

# e: a first attempt that fails at doctor, after the stack is up.
export OPENAI_API_KEY=sk-test
install_run doctorfail - 1 v0.9.6 --provider openai
eq 'first install, doctor fails: exit status is non-zero' "$((IR_RC != 0))" 1
ok 'first install, doctor fails: the marker is left' test -f "$IR_MARK"
notok 'first install, doctor fails: no password printed yet' ir_has 'admin / '
cp "$IR_DIR/.env" "$TMP/ir-doctorfail/env-run1"
install_run doctorfail - 0 v0.9.6
eq 'first install, doctor fixed: exit status is zero' "$IR_RC" 0
ok 'first install, doctor fixed: prints admin / <the password in .env>' ir_has "admin / $(ir_pw)"
notok 'first install, doctor fixed: doctor ran without --skip-provider' ir_skip
ok 'first install, doctor fixed: the marker is gone' test ! -e "$IR_MARK"
ok 'first install, doctor fixed: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-doctorfail/env-run1"

# f: a pull that fails under --upgrade.
mkdir -p "$TMP/ir-upgrade/dir" "$TMP/ir-upgrade/daemon"
cp "$TMP/ir-v095/dir/.env" "$TMP/ir-upgrade/dir/.env"
printf 'v0.9.5\n' >"$TMP/ir-upgrade/dir/VERSION"
: >"$TMP/ir-upgrade/dir/docker-compose.yml"
: >"$TMP/ir-upgrade/daemon/volume"
install_run upgrade ir/switch 0 v0.9.6 --upgrade
eq 'upgrade, pull fails: exit status is non-zero' "$((IR_RC != 0))" 1
ok 'upgrade, pull fails: names the images not pulled yet' ir_has 'Not pulled yet: ir/db ir/switch'
ok 'upgrade, pull fails: says the old containers are still running' ir_has 'the old containers are still running'
ok 'upgrade, pull fails: says to rerun without --upgrade' ir_has 'Rerun the installer without --upgrade'
notok 'upgrade, pull fails: no docker compose logs hint' ir_has 'docker compose logs'
ok 'upgrade, pull fails: VERSION already names the new release' grep -qx v0.9.6 "$IR_DIR/VERSION"
install_run upgrade ir/switch 0 v0.9.6 --upgrade
ok 'upgrade, pull fails: a second --upgrade is refused, as the hint says' ir_has 'is already installed; rerun without --upgrade'
install_run upgrade - 0 v0.9.6
eq 'upgrade, resumed without --upgrade: exit status is zero' "$IR_RC" 0
ok 'upgrade, resumed without --upgrade: runs doctor' ir_ran
notok 'upgrade, resumed without --upgrade: prints no password (an existing install)' ir_has 'admin / '

# ---------------------------------------------- --provider on a rerun ----

# g: --provider on an existing install, and the digest over the provider, its
# key variable, its key, the endpoint and the model that decides whether a
# rerun opens a provider session at all. Every scenario below starts from an
# install an earlier release left: .env, the database volume, and no digest.
ir_existing() { # scenario provider [LINE...]
    _ie_name=$1
    IR_DIR="$TMP/ir-$_ie_name/dir"
    mkdir -p "$IR_DIR" "$TMP/ir-$_ie_name/daemon"
    {
        printf 'POSTGRES_PASSWORD=pg\nESL_PASSWORD=esl\nLUA_PASSWORD=lua\n'
        printf 'AICC_SEED_PASSWORD=oldseed\nAICC_SEED=demo\n'
        printf 'COMPOSE_FILE=docker-compose.yml:compose.release.yml:compose.linux.yml\n'
        printf 'FS_EXTERNAL_IP=192.0.2.10\nFS_LOCAL_IP=192.0.2.10\n'
        printf 'RTP_START=20000\nRTP_END=25999\nPG_HOST_PORT=15432\n'
        if [ "$2" = none ]; then
            printf 'AICC_BOT_ENABLED=false\n'
        else
            printf 'AICC_PROVIDER=%s\n' "$2"
        fi
        shift 2
        for _ie_line in "$@"; do printf '%s\n' "$_ie_line"; done
    } >"$IR_DIR/.env"
    printf 'v0.9.6\n' >"$IR_DIR/VERSION"
    : >"$IR_DIR/docker-compose.yml"
    : >"$TMP/ir-$_ie_name/daemon/volume"
}

# ir_files_with VALUE: every file of the install directory that holds VALUE,
# except .env, which is the one file a key belongs in.
ir_files_with() {
    grep -rl -- "$1" "$IR_DIR" 2>/dev/null | grep -v '/\.env$'
}

unset OPENAI_API_KEY XAI_API_KEY ALIYUN_API_KEY DOUBAO_API_KEY GEMINI_API_KEY \
    REALTIME_API_KEY AICC_PROVIDER_ENDPOINT

# The digest itself: a sha256 of all five values, so a change in any of them is
# a different digest.
eq 'provider_fingerprint: the same values give the same digest' \
    "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' '')" \
    "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' '')"
eq 'provider_fingerprint: a sha256 in hex' \
    "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' '' | awk '{ print length }')" 64
eq 'provider_fingerprint: the key changes it' \
    "$([ "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' '')" != "$(provider_fingerprint qwen ALIYUN_API_KEY sk-b '' '')" ] && echo yes)" yes
eq 'provider_fingerprint: the provider and its key variable change it' \
    "$([ "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' '')" != "$(provider_fingerprint doubao DOUBAO_API_KEY sk-a '' '')" ] && echo yes)" yes
eq 'provider_fingerprint: the endpoint changes it, gateway or not' \
    "$([ "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a wss://one/ '')" != "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a wss://two/ '')" ] && echo yes)$([ "$(provider_fingerprint gateway REALTIME_API_KEY sk-a wss://one/ '')" != "$(provider_fingerprint gateway REALTIME_API_KEY sk-a wss://two/ '')" ] && echo yes)" yesyes
eq 'provider_fingerprint: the model changes it' \
    "$([ "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' model-one)" != "$(provider_fingerprint qwen ALIYUN_API_KEY sk-a '' model-two)" ] && echo yes)" yes

# A digest nobody wrote (an install made before it existed) means one provider
# session; after it, a rerun that changes nothing opens none.
ir_existing same qwen ALIYUN_API_KEY=sk-qwen
install_run same - 0 v0.9.6
eq 'install with no digest: exit status is zero' "$IR_RC" 0
ok 'install with no digest: the rerun opens a provider session' ir_ran
notok 'install with no digest: doctor ran without --skip-provider' ir_skip
ok 'install with no digest: the digest is written' ir_has_fp
eq 'the digest is a sha256' "$(awk '{ print length }' "$IR_DIR/.provider-fingerprint")" 64
eq 'the digest is 0600' "$(find "$IR_DIR/.provider-fingerprint" -perm 600)" "$IR_DIR/.provider-fingerprint"
notok 'the digest holds no key value' grep -q sk-qwen "$IR_DIR/.provider-fingerprint"
cp "$IR_DIR/.env" "$TMP/ir-same/env-before"
_fp=$(ir_fp)
install_run same - 0 v0.9.6
eq 'same provider and key: exit status is zero' "$IR_RC" 0
ok 'same provider and key: doctor skips the provider session' ir_skip
ok 'same provider and key: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-same/env-before"
eq 'same provider and key: the digest is unchanged' "$(ir_fp)" "$_fp"

# --provider with its key exported switches the install and replaces the key,
# and the provider .env had keeps its own key line.
export DOUBAO_API_KEY=sk-doubao-241
install_run same - 0 v0.9.6 --provider doubao
unset DOUBAO_API_KEY
eq 'switch, key exported: exit status is zero' "$IR_RC" 0
eq 'switch, key exported: .env names the new provider' "$(env_get "$IR_DIR/.env" AICC_PROVIDER)" doubao
eq 'switch, key exported: .env holds the exported key' "$(env_get "$IR_DIR/.env" DOUBAO_API_KEY)" sk-doubao-241
eq 'switch, key exported: the old provider keeps its key line' "$(env_get "$IR_DIR/.env" ALIYUN_API_KEY)" sk-qwen
ok 'switch, key exported: doctor runs provider_session' ir_ran
notok 'switch, key exported: doctor ran without --skip-provider' ir_skip
notok 'switch, key exported: no "keeping it" warning' ir_has 'keeping it'
ok 'switch, key exported: the digest changed' test "$(ir_fp)" != "$_fp"
eq 'switch, key exported: the key reached no file but .env' "$(ir_files_with sk-doubao-241)" ''
_fp=$(ir_fp)

# The same provider with a different key exported replaces it: how an operator
# fixes a wrong key with the installer alone.
export DOUBAO_API_KEY=sk-doubao-fixed
install_run same - 0 v0.9.6 --provider doubao
unset DOUBAO_API_KEY
eq 'fixed key: .env holds the new key' "$(env_get "$IR_DIR/.env" DOUBAO_API_KEY)" sk-doubao-fixed
notok 'fixed key: the old key is gone from .env' grep -q sk-doubao-241 "$IR_DIR/.env"
ok 'fixed key: doctor runs provider_session' ir_ran
notok 'fixed key: doctor ran without --skip-provider' ir_skip
ok 'fixed key: the digest changed' test "$(ir_fp)" != "$_fp"
eq 'fixed key: the key reached no file but .env' "$(ir_files_with sk-doubao-fixed)" ''
cp "$IR_DIR/.env" "$TMP/ir-same/env-fixed"
install_run same - 0 v0.9.6 --provider doubao
ok 'fixed key, rerun without the export: doctor skips the provider session' ir_skip
ok 'fixed key, rerun without the export: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-same/env-fixed"

# A different --provider whose key .env already holds, left there by an earlier
# install, keeps it and switches.
ir_existing keptkey qwen ALIYUN_API_KEY=sk-qwen DOUBAO_API_KEY=sk-doubao-old
install_run keptkey - 0 v0.9.6
ok 'key already in .env: the first run proves qwen' ir_ran
_fp=$(ir_fp)
install_run keptkey - 0 v0.9.6 --provider doubao
eq 'switch keeping the key in .env: exit status is zero' "$IR_RC" 0
eq 'switch keeping the key in .env: .env names doubao' "$(env_get "$IR_DIR/.env" AICC_PROVIDER)" doubao
eq 'switch keeping the key in .env: the key .env had is kept' "$(env_get "$IR_DIR/.env" DOUBAO_API_KEY)" sk-doubao-old
notok 'switch keeping the key in .env: doctor runs provider_session' ir_skip
ok 'switch keeping the key in .env: the digest changed' test "$(ir_fp)" != "$_fp"

# A different --provider with no key anywhere writes nothing: .env keeps every
# byte, and the bundle is not even applied.
ir_existing nokey qwen ALIYUN_API_KEY=sk-qwen
printf 'mine\n' >"$IR_DIR/docker-compose.yml"
cp "$IR_DIR/.env" "$TMP/ir-nokey/env-before"
install_run nokey - 0 v0.9.6 --provider doubao --yes
eq 'switch with no key: exit status is non-zero' "$((IR_RC != 0))" 1
ok 'switch with no key: the message names the key variable and --preserve-env' \
    ir_has 'no key for doubao: export DOUBAO_API_KEY (with sudo, use sudo --preserve-env=DOUBAO_API_KEY)'
ok 'switch with no key: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-nokey/env-before"
eq 'switch with no key: the install directory was not touched' "$(cat "$IR_DIR/docker-compose.yml")" mine
notok 'switch with no key: no doctor ran' ir_ran
notok 'switch with no key: no digest is written' ir_has_fp

# Provider none: the bot off and no session; back to a provider, the bot on and
# the key proved again.
ir_existing noneprov qwen ALIYUN_API_KEY=sk-qwen
install_run noneprov - 0 v0.9.6
ok 'provider to none: the first run proves qwen' ir_ran
ok 'provider to none: the digest is written' ir_has_fp
install_run noneprov - 0 v0.9.6 --provider none
eq 'provider to none: exit status is zero' "$IR_RC" 0
eq 'provider to none: the bot is off in .env' "$(env_get "$IR_DIR/.env" AICC_BOT_ENABLED)" false
eq 'provider to none: the provider key line stays' "$(env_get "$IR_DIR/.env" ALIYUN_API_KEY)" sk-qwen
ok 'provider to none: doctor skips the provider session' ir_skip
notok 'provider to none: the digest is gone' ir_has_fp
install_run noneprov - 0 v0.9.6 --provider qwen
eq 'none to provider: exit status is zero' "$IR_RC" 0
notok 'none to provider: the AICC_BOT_ENABLED line is gone' grep -q '^AICC_BOT_ENABLED=' "$IR_DIR/.env"
eq 'none to provider: .env names qwen' "$(env_get "$IR_DIR/.env" AICC_PROVIDER)" qwen
eq 'none to provider: the key .env had is kept' "$(env_get "$IR_DIR/.env" ALIYUN_API_KEY)" sk-qwen
notok 'none to provider: doctor runs provider_session' ir_skip
ok 'none to provider: the digest is written' ir_has_fp

# An install made with none, turned on with its key exported.
ir_existing fromnone none
export ALIYUN_API_KEY=sk-qwen-new
install_run fromnone - 0 v0.9.6 --provider qwen
unset ALIYUN_API_KEY
eq 'none install, --provider: exit status is zero' "$IR_RC" 0
notok 'none install, --provider: no AICC_BOT_ENABLED line' grep -q '^AICC_BOT_ENABLED=' "$IR_DIR/.env"
eq 'none install, --provider: .env names qwen' "$(env_get "$IR_DIR/.env" AICC_PROVIDER)" qwen
eq 'none install, --provider: .env holds the exported key' "$(env_get "$IR_DIR/.env" ALIYUN_API_KEY)" sk-qwen-new
notok 'none install, --provider: doctor runs provider_session' ir_skip
eq 'none install, --provider: the key reached no file but .env' "$(ir_files_with sk-qwen-new)" ''

# A .env the operator edited by hand: only what changed proves the provider.
ir_existing handedit qwen ALIYUN_API_KEY=sk-qwen
install_run handedit - 0 v0.9.6
ok 'hand-edited .env: the first run proves the key' ir_ran
install_run handedit - 0 v0.9.6
ok 'hand-edited .env, nothing changed: doctor skips the provider session' ir_skip
_fp=$(ir_fp)
env_set "$IR_DIR/.env" ALIYUN_API_KEY sk-qwen-edited
install_run handedit - 0 v0.9.6
notok 'hand-edited .env, only the key: doctor runs provider_session' ir_skip
ok 'hand-edited .env, only the key: the digest changed' test "$(ir_fp)" != "$_fp"
_fp=$(ir_fp)
env_set "$IR_DIR/.env" AICC_PROVIDER doubao
env_set "$IR_DIR/.env" DOUBAO_API_KEY sk-doubao-edited
install_run handedit - 0 v0.9.6
notok 'hand-edited .env, the provider: doctor runs provider_session' ir_skip
ok 'hand-edited .env, the provider: the digest changed' test "$(ir_fp)" != "$_fp"
eq 'hand-edited .env, the provider: the old key line stays' "$(env_get "$IR_DIR/.env" ALIYUN_API_KEY)" sk-qwen-edited

# A doctor that fails records nothing, so the next run proves the key again.
ir_existing faildigest qwen ALIYUN_API_KEY=sk-qwen
install_run faildigest - 0 v0.9.6
_fp=$(ir_fp)
env_set "$IR_DIR/.env" ALIYUN_API_KEY sk-qwen-changed
install_run faildigest - 1 v0.9.6
eq 'changed key, doctor fails: exit status is non-zero' "$((IR_RC != 0))" 1
eq 'changed key, doctor fails: the digest still names the proved key' "$(ir_fp)" "$_fp"
install_run faildigest - 0 v0.9.6
notok 'changed key, doctor passes: doctor runs provider_session' ir_skip
ok 'changed key, doctor passes: the digest changed' test "$(ir_fp)" != "$_fp"
install_run faildigest - 0 v0.9.6
ok 'changed key, rerun: doctor skips the provider session' ir_skip

# gateway: the endpoint follows the key's rule, and an edited endpoint is a
# change the session proves too.
ir_existing gwswitch qwen ALIYUN_API_KEY=sk-qwen AICC_PROVIDER_ENDPOINT=wss://old.example/v1
install_run gwswitch - 0 v0.9.6
export REALTIME_API_KEY=sk-gw-new
export AICC_PROVIDER_ENDPOINT=wss://new.example/v1
install_run gwswitch - 0 v0.9.6 --provider gateway
unset REALTIME_API_KEY AICC_PROVIDER_ENDPOINT
eq 'switch to gateway: .env names gateway' "$(env_get "$IR_DIR/.env" AICC_PROVIDER)" gateway
eq 'switch to gateway: the exported key is written' "$(env_get "$IR_DIR/.env" REALTIME_API_KEY)" sk-gw-new
eq 'switch to gateway: the exported endpoint replaces the one in .env' \
    "$(env_get "$IR_DIR/.env" AICC_PROVIDER_ENDPOINT)" wss://new.example/v1
eq 'switch to gateway: one endpoint line' "$(grep -c '^AICC_PROVIDER_ENDPOINT=' "$IR_DIR/.env")" 1
notok 'switch to gateway: doctor runs provider_session' ir_skip
cp "$IR_DIR/.env" "$TMP/ir-gwswitch/env-before"
install_run gwswitch - 0 v0.9.6 --provider gateway
ok 'gateway, rerun without the exports: the endpoint in .env is kept' \
    grep -qx 'AICC_PROVIDER_ENDPOINT=wss://new.example/v1' "$IR_DIR/.env"
ok 'gateway, rerun without the exports: doctor skips the provider session' ir_skip
ok 'gateway, rerun without the exports: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-gwswitch/env-before"
env_set "$IR_DIR/.env" AICC_PROVIDER_ENDPOINT wss://edited.example/v1
install_run gwswitch - 0 v0.9.6
notok 'gateway, the endpoint edited in .env: doctor runs provider_session' ir_skip

# A switch comments out the old provider's settings, so the new provider does
# not dial the old one's host or run its model, and the output names the lines
# without ever printing their values.
ir_existing scope-gw gateway REALTIME_API_KEY=sk-gw-kept \
    AICC_PROVIDER_ENDPOINT=wss://gw.example.net/v1/realtime \
    AICC_PROVIDER_MODEL=gateway-model-x \
    AICC_PROVIDER_DIAL_TIMEOUT=4s AICC_PROVIDER_BREAKER_COUNT=7
export OPENAI_API_KEY=sk-openai-new
install_run scope-gw - 0 v0.9.6 --provider openai
unset OPENAI_API_KEY
eq 'switch, gateway to openai: exit status is zero' "$IR_RC" 0
eq 'switch, gateway to openai: .env names openai' "$(env_get "$IR_DIR/.env" AICC_PROVIDER)" openai
eq 'switch, gateway to openai: the exported key is written' "$(env_get "$IR_DIR/.env" OPENAI_API_KEY)" sk-openai-new
eq 'switch, gateway to openai: the gateway key line stays' "$(env_get "$IR_DIR/.env" REALTIME_API_KEY)" sk-gw-kept
eq 'switch, gateway to openai: no active endpoint line' "$(grep -c '^AICC_PROVIDER_ENDPOINT=' "$IR_DIR/.env")" 0
eq 'switch, gateway to openai: the endpoint is commented, not dropped' \
    "$(grep -c '^#AICC_PROVIDER_ENDPOINT=wss://gw.example.net/v1/realtime$' "$IR_DIR/.env")" 1
eq 'switch, gateway to openai: the model is commented' \
    "$(grep -c '^#AICC_PROVIDER_MODEL=gateway-model-x$' "$IR_DIR/.env")" 1
eq 'switch, gateway to openai: one marker naming both providers' \
    "$(grep -c '^# set for gateway; the installer switched to openai:$' "$IR_DIR/.env")" 1
eq 'switch, gateway to openai: the dial timeout survives' "$(env_get "$IR_DIR/.env" AICC_PROVIDER_DIAL_TIMEOUT)" 4s
eq 'switch, gateway to openai: the breaker count survives' "$(env_get "$IR_DIR/.env" AICC_PROVIDER_BREAKER_COUNT)" 7
eq 'switch, gateway to openai: the note names the lines and no value' "$(grep '^note: commented out' "$IR_OUT")" \
    "note: commented out the settings for gateway in $IR_DIR/.env; the installer switched to openai: AICC_PROVIDER_ENDPOINT AICC_PROVIDER_MODEL"
notok 'switch, gateway to openai: the old endpoint value is never printed' ir_has 'wss://gw.example.net'
notok 'switch, gateway to openai: the old model value is never printed' ir_has 'gateway-model-x'

# The same from qwen with a workspace endpoint, a transcribe model and a quota.
ir_existing scope-qwen qwen ALIYUN_API_KEY=sk-qwen-kept \
    AICC_PROVIDER_ENDPOINT=wss://ws-workspace.cn-beijing.maas.aliyuncs.com/api-ws/v1/inference \
    AICC_PROVIDER_MODEL=qwen-audio-3.1-realtime-flash \
    AICC_PROVIDER_TRANSCRIBE_MODEL=qwen-asr-x \
    AICC_PROVIDER_SESSION_LIMIT=42 AICC_PROVIDER_TOKEN_RPM=99 \
    AICC_PROVIDER_DIAL_TIMEOUT=5s AICC_PROVIDER_BREAKER_COUNT=3
export DOUBAO_API_KEY=sk-doubao-new
install_run scope-qwen - 0 v0.9.6 --provider doubao
unset DOUBAO_API_KEY
eq 'switch, qwen to doubao: exit status is zero' "$IR_RC" 0
eq 'switch, qwen to doubao: no active model line' "$(env_get "$IR_DIR/.env" AICC_PROVIDER_MODEL)" ''
eq 'switch, qwen to doubao: no active endpoint line' "$(env_get "$IR_DIR/.env" AICC_PROVIDER_ENDPOINT)" ''
eq 'switch, qwen to doubao: the quota line is commented' \
    "$(grep -c '^#AICC_PROVIDER_SESSION_LIMIT=42$' "$IR_DIR/.env")" 1
eq 'switch, qwen to doubao: the note names them, never a value' "$(grep '^note: commented out' "$IR_OUT")" \
    "note: commented out the settings for qwen in $IR_DIR/.env; the installer switched to doubao: AICC_PROVIDER_ENDPOINT AICC_PROVIDER_MODEL AICC_PROVIDER_TRANSCRIBE_MODEL AICC_PROVIDER_SESSION_LIMIT AICC_PROVIDER_TOKEN_RPM"
notok 'switch, qwen to doubao: the old endpoint value is never printed' ir_has 'ws-workspace'
notok 'switch, qwen to doubao: the old model value is never printed' ir_has 'qwen-audio-3.1-realtime-flash'

# A switch to gateway takes its URL from the exported variable or the prompt,
# never from an earlier provider's endpoint line: under --yes it stops before
# writing anything.
ir_existing scope-gw-nourl qwen ALIYUN_API_KEY=sk-qwen-kept REALTIME_API_KEY=sk-gw-old \
    AICC_PROVIDER_ENDPOINT=wss://ws-workspace.cn-beijing.maas.aliyuncs.com/api-ws/v1/inference
printf 'mine\n' >"$IR_DIR/docker-compose.yml"
cp "$IR_DIR/.env" "$TMP/ir-scope-gw-nourl/env-before"
install_run scope-gw-nourl - 0 v0.9.6 --provider gateway --yes
eq 'switch to gateway with no URL: exit status is non-zero' "$((IR_RC != 0))" 1
ok 'switch to gateway with no URL: the message names the URL' \
    ir_has 'gateway needs its URL: export AICC_PROVIDER_ENDPOINT=ws://... or wss://...'
ok 'switch to gateway with no URL: the advice names the endpoint for sudo' \
    ir_has 'sudo --preserve-env=AICC_PROVIDER_ENDPOINT'
ok 'switch to gateway with no URL: .env is byte-identical' cmp -s "$IR_DIR/.env" "$TMP/ir-scope-gw-nourl/env-before"
eq 'switch to gateway with no URL: the install directory was not touched' "$(cat "$IR_DIR/docker-compose.yml")" mine
notok 'switch to gateway with no URL: no doctor ran' ir_ran
notok 'switch to gateway with no URL: no digest is written' ir_has_fp

# The digest covers the endpoint of every provider and the model, because both
# change what the session opens against; an unchanged rerun still skips.
ir_existing fp qwen ALIYUN_API_KEY=sk-qwen AICC_PROVIDER_MODEL=qwen-model-a
install_run fp - 0 v0.9.6
ok 'fingerprint, the first run proves the key' ir_ran
install_run fp - 0 v0.9.6
ok 'fingerprint, nothing changed: doctor skips the provider session' ir_skip
env_set "$IR_DIR/.env" AICC_PROVIDER_MODEL qwen-model-b
install_run fp - 0 v0.9.6
notok 'fingerprint, the model edited on qwen: doctor runs provider_session' ir_skip
env_set "$IR_DIR/.env" AICC_PROVIDER_ENDPOINT wss://ws-edited.cn-beijing.maas.aliyuncs.com/api-ws/v1/inference
install_run fp - 0 v0.9.6
notok 'fingerprint, the endpoint edited on qwen: doctor runs provider_session' ir_skip
install_run fp - 0 v0.9.6
ok 'fingerprint, the endpoint and model unchanged: doctor skips the provider session' ir_skip

# A gateway URL this run obtains is written even when .env holds an endpoint
# line for nobody (no AICC_PROVIDER): typed at the prompt, or exported.
ir_existing gw-typed none REALTIME_API_KEY=sk-gw-kept AICC_PROVIDER_ENDPOINT=wss://old.example/v1
cp "$IR_DIR/.env" "$TMP/ir-gw-typed/env-before"
IR_PROMPT_REPLY=wss://new.example/v1
install_run gw-typed - 0 v0.9.6 --provider gateway
unset IR_PROMPT_REPLY
eq 'gateway URL typed, .env names no provider: exit status is zero' "$IR_RC" 0
eq 'gateway URL typed: one active endpoint line' "$(grep -c '^AICC_PROVIDER_ENDPOINT=' "$IR_DIR/.env")" 1
eq 'gateway URL typed: it holds the typed URL' "$(env_get "$IR_DIR/.env" AICC_PROVIDER_ENDPOINT)" wss://new.example/v1
notok 'gateway URL typed: the old URL is gone from .env' grep -q 'wss://old.example/v1' "$IR_DIR/.env"
notok 'gateway URL typed: the URL value is never printed' ir_has 'wss://new.example/v1'
notok 'gateway URL typed: the old URL value is never printed' ir_has 'wss://old.example/v1'

ir_existing gw-exported none REALTIME_API_KEY=sk-gw-kept AICC_PROVIDER_ENDPOINT=wss://old.example/v2
export AICC_PROVIDER_ENDPOINT=wss://new.example/v2
install_run gw-exported - 0 v0.9.6 --provider gateway
unset AICC_PROVIDER_ENDPOINT
eq 'gateway URL exported, .env names no provider: exit status is zero' "$IR_RC" 0
eq 'gateway URL exported: one active endpoint line' "$(grep -c '^AICC_PROVIDER_ENDPOINT=' "$IR_DIR/.env")" 1
eq 'gateway URL exported: it holds the exported URL' "$(env_get "$IR_DIR/.env" AICC_PROVIDER_ENDPOINT)" wss://new.example/v2
notok 'gateway URL exported: the old URL is gone from .env' grep -q 'wss://old.example/v2' "$IR_DIR/.env"
notok 'gateway URL exported: the URL value is never printed' ir_has 'wss://new.example/v2'
notok 'gateway URL exported: the old URL value is never printed' ir_has 'wss://old.example/v2'

# --provider with the key .env holds and the variable not exported: the key is
# kept, and one note says so and names --preserve-env. The value never appears.
ir_existing kept-note qwen ALIYUN_API_KEY=sk-qwen-kept
install_run kept-note - 0 v0.9.6 --provider qwen
eq '--provider keeping the key: exit status is zero' "$IR_RC" 0
eq '--provider keeping the key: one note, the variable and the sudo way' \
    "$(grep '^note: kept the' "$IR_OUT")" \
    'note: kept the ALIYUN_API_KEY already in .env (ALIYUN_API_KEY was not exported; with sudo, use sudo --preserve-env=ALIYUN_API_KEY)'
eq '--provider keeping the key: exactly one note' "$(grep -c '^note: kept the' "$IR_OUT")" 1
notok '--provider keeping the key: the key value is never printed' ir_has 'sk-qwen-kept'
eq '--provider keeping the key: the key line is unchanged' "$(env_get "$IR_DIR/.env" ALIYUN_API_KEY)" sk-qwen-kept
install_run kept-note - 0 v0.9.6
notok 'a rerun without --provider: no kept-key note' ir_has 'note: kept the'

printf '\n%d tests, %d failed\n' "$tests" "$failures"
[ "$failures" = 0 ]
