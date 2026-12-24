#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# One-line installer for the AI-native call center.
#
#   Linux:  curl -fsSL <release>/install.sh | sudo sh -s -- --provider qwen
#   macOS:  curl -fsSL <release>/install.sh | sh -s -- --provider openai
#
# where <release> is https://github.com/rasonyang/ai-native-callcenter/
# releases/download/<tag>. It checks the host, downloads the release's deploy
# bundle and verifies its checksum, writes .env with generated secrets, starts
# the stack with the published images and runs `aicc doctor` inside it. A
# failed check stops it before anything is started or written. It sends
# nothing anywhere except the downloads it names.
#
# Run it again to repair or restart: it adds only what .env lacks, never
# regenerates a secret, and leaves unchanged containers alone. --provider on a
# rerun switches the install to that provider, and its exported key replaces
# the one in .env, so an operator changes the provider or fixes a key with the
# installer alone. --help lists the rest. POSIX sh, so that `| sh` works
# wherever sh is dash, bash or busybox.

AICC_RELEASE='@RELEASE_TAG@'

REPO_URL='https://github.com/rasonyang/ai-native-callcenter'
EXTENSION_URL='https://chromewebstore.google.com/detail/dkhaojcfjdcdpldokeokajkmambkbacp'
MIN_ENGINE='24.0.0'
MIN_COMPOSE='2.24.4'
MIN_COLIMA='0.9.0'
# 4 GiB as a runtime reports it: the VM's kernel keeps some for itself, so a
# 4 GiB Docker Desktop shows a little less in `docker info`.
MIN_MEM_BYTES=3972844748
MIN_CPUS=4

# Keys the installer owns in .env. Everything else in the file is the
# operator's and is never touched.
SECRET_KEYS='POSTGRES_PASSWORD ESL_PASSWORD LUA_PASSWORD AICC_SEED_PASSWORD'

# ---------------------------------------------------------------- output ----

say() { printf '%s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
    printf 'error: %s\n' "$*" >&2
    exit 1
}

pass() { printf 'PASS %s\n' "$*"; }

# preflight_fail TAG message [fix...]: a stable tag an operator can search for,
# what is wrong, and each command that fixes it. Nothing has been written or
# started when this runs, except after install_docker (Docker Engine is on the
# host) and in the check after the pull (recheck_deferred_images); each sets
# FAIL_FOOTER to say what is on disk.
FAIL_FOOTER="Nothing was installed or started."
preflight_fail() {
    printf 'FAIL %s: %s\n' "$1" "$2" >&2
    shift 2
    for _pf_fix in "$@"; do
        printf '  fix: %s\n' "$_pf_fix" >&2
    done
    say "$FAIL_FOOTER" >&2
    exit 1
}

usage() {
    cat <<'EOF'
Install, upgrade or remove the AI-native call center on this host.

Usage: install.sh [options]

  --provider P        the voice provider: openai, grok, qwen, gateway, doubao, gemini
                      or none (none: the bot never answers; the human path works).
                      On a rerun it switches the install to P, and with P's key
                      exported it replaces the key already in .env
  --external-ip IP    this host's own address the switch binds and advertises:
                      its LAN address (default: the address of the default
                      route's interface) or a loopback address an edge SBC on
                      this host forwards to, e.g. 127.0.0.2; anything else is
                      refused. On a rerun, rewrites the address in .env
  --version TAG       the release to install (default: this script's release)
  --no-demo           do not seed the demo dataset (AICC_SEED empty)
  --upgrade           back up the database, then move an install to --version
  --uninstall         stop and remove the containers; keep data, .env, backups
  --purge             with --uninstall: also delete the data and the install
                      directory
  --check             run the preflight checks only; change nothing
  --install-docker    Linux: install Docker Engine with get.docker.com first
  --yes               never prompt: accept confirmations, fail on a missing value
  -h, --help          this text

The provider key comes from the environment (OPENAI_API_KEY, XAI_API_KEY
for grok, ALIYUN_API_KEY for qwen, DOUBAO_API_KEY, GEMINI_API_KEY, REALTIME_API_KEY for gateway, which
also needs AICC_PROVIDER_ENDPOINT) or a prompt. With sudo, keep it with
`sudo --preserve-env=<KEY_NAME>`; gateway needs both names,
`sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT` (sudo-rs ignores
`sudo -E`).

Installs into /opt/aicc on Linux (as root) and ~/.aicc on macOS (not as root).
EOF
}

# ----------------------------------------------------------------- input ----

# can_prompt: a terminal is there to ask and --yes was not given. Input is read
# from /dev/tty because under `curl | sh` stdin is the script.
can_prompt() {
    [ "$ASSUME_YES" = 0 ] || return 1
    (exec </dev/tty) 2>/dev/null
}

ask() {
    printf '%s' "$1" >/dev/tty
    REPLY=''
    IFS= read -r REPLY </dev/tty || true
}

ask_secret() {
    printf '%s' "$1" >/dev/tty
    REPLY=''
    stty -echo </dev/tty 2>/dev/null || true
    trap 'stty echo </dev/tty 2>/dev/null; exit 130' INT TERM
    IFS= read -r REPLY </dev/tty || true
    stty echo </dev/tty 2>/dev/null || true
    trap - INT TERM
    printf '\n' >/dev/tty
}

# confirm question hint: yes under --yes, the answer at a terminal, and a
# failure that names --yes without one.
confirm() {
    [ "$ASSUME_YES" = 1 ] && return 0
    can_prompt || die "$1: no terminal to confirm at; rerun with --yes"
    ask "$1 [y/N] "
    case $REPLY in
    y | Y | yes | YES) return 0 ;;
    esac
    return 1
}

# value_ok: a value compose's .env parser and the stack take unchanged. No
# quoting, so no whitespace, quotes, $, backslash, backtick or #.
value_ok() {
    [ -n "$1" ] || return 1
    case $1 in
    *[[:space:]\'\"\$\\\`\#]*) return 1 ;;
    esac
    return 0
}

is_ipv4() {
    printf '%s\n' "$1" | awk -F. 'NF != 4 { exit 1 }
        { for (i = 1; i <= 4; i++) if ($i !~ /^[0-9]+$/ || $i > 255) exit 1 }'
}

# ---------------------------------------------------------- pure helpers ----
# These take their input as arguments and print their answer, so that
# install_test.sh can feed them fixtures.

# version_norm: v1.2.3-rc.1+x -> 1.2.3
version_norm() {
    printf '%s\n' "$1" | sed -e 's/^[vV]//' -e 's/[-+].*$//'
}

# version_ge A B: A >= B, numerically on up to three components; missing ones
# are 0, so 24 == 24.0.0.
version_ge() {
    awk -v a="$(version_norm "$1")" -v b="$(version_norm "$2")" 'BEGIN {
        na = split(a, x, "."); nb = split(b, y, ".")
        for (i = 1; i <= 3; i++) {
            p = (i <= na) ? x[i] + 0 : 0; q = (i <= nb) ? y[i] + 0 : 0
            if (p > q) exit 0
            if (p < q) exit 1
        }
        exit 0
    }'
}

# ip_excluded: addresses that are never the one phones reach: loopback,
# link-local, and 198.18.0.0/15, where TUN proxies (mihomo's Meta) live.
ip_excluded() {
    case $1 in
    127.* | 169.254.* | 198.18.* | 198.19.* | '') return 0 ;;
    esac
    return 1
}

# linux_pick_address ROUTES ADDRS: the host's LAN address from
# `ip -4 route show default table main` and `ip -4 -o addr show scope global`.
# Default routes in metric order; the route's src, else its device's first
# global address; anything ip_excluded is skipped. Never `ip route get`: a TUN
# proxy captures it and answers with its own address.
linux_pick_address() {
    printf '%s\n' "$1" | awk '$1 == "default" {
        dev = ""; src = ""; metric = 0
        for (i = 2; i < NF; i++) {
            if ($i == "dev") dev = $(i + 1)
            if ($i == "src") src = $(i + 1)
            if ($i == "metric") metric = $(i + 1) + 0
        }
        if (dev != "") print metric, NR, dev, (src == "" ? "-" : src)
    }' | sort -n -k1,1 -k2,2 | while read -r _lp_metric _lp_nr _lp_dev _lp_src; do
        if [ "$_lp_src" != "-" ] && ! ip_excluded "$_lp_src"; then
            printf '%s\n' "$_lp_src"
            continue
        fi
        printf '%s\n' "$2" | awk -v d="$_lp_dev" '$2 == d && $3 == "inet" {
            split($4, a, "/"); print a[1] }' | while read -r _lp_a; do
            ip_excluded "$_lp_a" || printf '%s\n' "$_lp_a"
        done
    done | head -n 1
}

# macos_candidate_ifaces ROUTE HWPORTS: interfaces to take the address of, in
# order, from `route -n get default` and `networksetup -listallhardwareports`.
# A default route through a tunnel (a VPN or a TUN proxy) is not the LAN, so
# the hardware ports follow it.
macos_candidate_ifaces() {
    _mc_if=$(printf '%s\n' "$1" | awk '$1 == "interface:" { print $2; exit }')
    case $_mc_if in
    '' | utun* | ipsec* | ppp* | gif* | stf* | tun* | tap*) ;;
    *) printf '%s\n' "$_mc_if" ;;
    esac
    printf '%s\n' "$2" | awk '$1 == "Device:" { print $2 }' | grep -vx "${_mc_if:-/}" || true
}

# yaml_top VALUE-OF KEY FILE: a top-level scalar from a flat YAML file such as
# colima.yaml, without quotes or a trailing comment.
yaml_top() {
    [ -f "$2" ] || return 0
    awk -v k="$1" 'index($0, k ":") == 1 {
        v = substr($0, length(k) + 2); sub(/[ \t]+#.*$/, "", v)
        gsub(/^[ \t]+|[ \t]+$/, "", v); print v; exit }' "$2" | tr -d "\"'"
}

# json_field KEY JSON: a string or number field of flat JSON, as colima prints.
json_field() {
    printf '%s\n' "$2" | tr -d '\n' |
        sed -n "s/.*\"$1\"[[:space:]]*:[[:space:]]*\"\{0,1\}\([^\",}]*\).*/\1/p"
}

# random_secret: 32 characters of [A-Za-z0-9]. The switch writes passwords
# into XML and the database URL quotes them, so the charset stays plain.
random_secret() {
    LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom 2>/dev/null | dd bs=32 count=1 2>/dev/null
    printf '\n'
}

# linux_port_specs HTTP_PORT PG_PORT RTP_START RTP_END HTTP_BIND LOCAL_IP: sets
# LINUX_TCP_PORTS and LINUX_UDP_PORTS for linux_port_conflicts, each port with
# the address the stack binds it on (compose.linux.yml, the sip profiles):
# the switch's SIP, WS/WSS and media on FS_LOCAL_IP (sip-ip, rtp-ip, which the
# 5066/7443 bindings follow); the bot's RTP on the address its INVITE was sent
# to (internal/voice/uas.go allocateRTPPort), which is FS_LOCAL_IP; the web
# port on HTTP_BIND; metrics, audio ingest, ESL and PostgreSQL on loopback.
# Only the bot's SIP port (a wildcard socket) has no address. An empty
# LOCAL_IP leaves its ports without one, so any listener on them collides.
linux_port_specs() {
    _ps_sw=${6:+@$6}
    case ${5:-0.0.0.0} in 0.0.0.0 | '*' | '::') _ps_bind='' ;; *) _ps_bind=@$5 ;; esac
    LINUX_TCP_PORTS="$1$_ps_bind 5060$_ps_sw 5066$_ps_sw 5080$_ps_sw 7443$_ps_sw 8090@127.0.0.1 9090@127.0.0.1 18021@127.0.0.1 $2@127.0.0.1"
    LINUX_UDP_PORTS="5060$_ps_sw 5080$_ps_sw 6060 $3-$4$_ps_sw 26000-29999$_ps_sw"
}

# linux_port_conflicts SS: the listeners in `ss -Hltnu` text that would collide
# with what this stack binds, as proto/port@address (address as ss prints it,
# `*` for any wildcard). LINUX_TCP_PORTS and LINUX_UDP_PORTS are lists of
# PORT, PORT-PORT or either followed by @ADDRESS: the address the stack binds
# the port on. Without @ADDRESS the stack binds the wildcard, so any listener
# on the port collides. With one, a listener collides only when it is on a
# wildcard (0.0.0.0, *, [::]) or on that very address; a listener on another
# address (127.0.0.3 beside a stack on 127.0.0.2, an IPv6 address) does not.
linux_port_conflicts() {
    printf '%s\n' "$1" | awk -v tcp="$LINUX_TCP_PORTS" -v udp="$LINUX_UDP_PORTS" '
        function load(list, kind,    n, i, f, a, r, m) {
            n = split(list, f, " ")
            for (i = 1; i <= n; i++) {
                m = split(f[i], a, "@")
                split(a[1], r, "-")
                cnt++
                K[cnt] = kind; LO[cnt] = r[1] + 0; HI[cnt] = (r[2] != "") ? r[2] + 0 : r[1] + 0
                BIND[cnt] = (m > 1) ? a[2] : ""
            }
        }
        function wild(a) { return a == "*" || a == "0.0.0.0" || a == "::" || a == "" }
        BEGIN { load(tcp, "tcp"); load(udp, "udp") }
        NF >= 5 && ($1 == "tcp" || $1 == "udp") {
            l = $5
            p = l; sub(/.*:/, "", p); p += 0
            a = l; sub(/:[^:]*$/, "", a)
            gsub(/[][]/, "", a)
            sub(/%.*/, "", a)
            sub(/^::[fF][fF][fF][fF]:/, "", a)
            for (i = 1; i <= cnt; i++) {
                if (K[i] != $1 || p < LO[i] || p > HI[i]) continue
                if (BIND[i] == "" || wild(a) || a == BIND[i])
                    hit[$1 "/" p "@" (wild(a) ? "*" : a)] = 1
            }
        }
        END { for (k in hit) print k }' | sort
}

# ------------------------------------------------------------------ .env ----

env_has() { [ -f "$1" ] && grep -q "^$2=" "$1"; }

env_get() {
    [ -f "$1" ] || return 0
    sed -n "s/^$2=//p" "$1" | tail -n 1
}

# env_set FILE KEY VALUE: one line for KEY, in place of any it had; appended
# when there was none. The file stays 0600.
env_set() {
    _es_tmp="$1.tmp.$$"
    (
        umask 077
        [ -f "$1" ] || : >"$1"
        awk -v k="$2" -v v="$3" 'BEGIN { done = 0 }
            index($0, k "=") == 1 { if (!done) { print k "=" v; done = 1 }; next }
            { print }
            END { if (!done) print k "=" v }' "$1" >"$_es_tmp"
    ) && mv "$_es_tmp" "$1" && chmod 600 "$1"
}

env_add_missing() {
    env_has "$1" "$2" || env_set "$1" "$2" "$3"
}

# env_unset_value FILE KEY VALUE: drops every line that is exactly KEY=VALUE,
# and only those. AICC_BOT_ENABLED=false is what --provider removes to turn the
# bot back on; a `true` the operator wrote is left alone. The file stays 0600.
env_unset_value() {
    [ -f "$1" ] || return 0
    _ev_tmp="$1.tmp.$$"
    (
        umask 077
        awk -v l="$2=$3" '$0 != l' "$1" >"$_ev_tmp"
    ) && mv "$_ev_tmp" "$1" && chmod 600 "$1"
}

# The provider-scoped settings of .env: the ones that change what the next
# provider dials, which model it runs or how its quota is read, so a switch
# must not hand them over. AICC_PROVIDER_DIAL_TIMEOUT and
# AICC_PROVIDER_BREAKER_COUNT are deployment-wide and stay.
PROVIDER_SCOPED_KEYS='AICC_PROVIDER_ENDPOINT AICC_PROVIDER_MODEL AICC_PROVIDER_TRANSCRIBE_MODEL AICC_PROVIDER_SESSION_LIMIT AICC_PROVIDER_SESSION_PERIOD AICC_PROVIDER_TOKEN_LIMIT AICC_PROVIDER_TOKEN_PERIOD AICC_PROVIDER_SESSION_RPM AICC_PROVIDER_TOKEN_RPM'

# provider_scoped_present FILE [KEY]: the keys above FILE holds an active line
# for, space-separated, minus KEY. A commented line does not count: env_has
# reads `^KEY=` only.
provider_scoped_present() {
    _pp_out=''
    # shellcheck disable=SC2086 # the key list is meant to split into words
    for _pp_k in $PROVIDER_SCOPED_KEYS; do
        [ "$_pp_k" = "${2:-}" ] && continue
        if env_has "$1" "$_pp_k"; then _pp_out="${_pp_out:+$_pp_out }$_pp_k"; fi
    done
    printf '%s' "$_pp_out"
}

# env_comment_provider_scoped FILE MARKER: comments out, where they are, the
# lines provider_scoped_present names, behind one MARKER line above the first,
# and prints the names. Their values are left where they were and never
# printed. Prints nothing when FILE holds none of them, so a second switch
# writes no second marker and comments nothing twice.
env_comment_provider_scoped() {
    _cp_names=$(provider_scoped_present "$1")
    [ -n "$_cp_names" ] || return 0
    _cp_tmp="$1.tmp.$$"
    (
        umask 077
        awk -v marker="$2" -v keys="$_cp_names" '
            BEGIN {
                n = split(keys, K, " ")
                for (i = 1; i <= n; i++) want[K[i]] = 1
                marked = 0
            }
            {
                eq = index($0, "=")
                key = (eq > 0) ? substr($0, 1, eq - 1) : ""
                if (key != "" && (key in want)) {
                    if (!marked) { print marker; marked = 1 }
                    print "#" $0
                    next
                }
                print
            }' "$1" >"$_cp_tmp"
    ) && mv "$_cp_tmp" "$1" && chmod 600 "$1" || return 1
    printf '%s\n' "$_cp_names"
}

# rtp_effective_range: sets RTP_RANGE_START and RTP_RANGE_END to the range the
# stack will run with. A range in .env wins, except one equal to the previous
# installer default (RTP_START_OLD/RTP_END_OLD, v0.2.0 to v0.7.1 wrote it),
# which env_merge moves to the current default; a hand-set range is left alone.
rtp_effective_range() {
    RTP_RANGE_START=$(env_get "$ENV_FILE" RTP_START)
    RTP_RANGE_END=$(env_get "$ENV_FILE" RTP_END)
    if [ "$RTP_RANGE_START" = "$RTP_START_OLD" ] && [ "$RTP_RANGE_END" = "$RTP_END_OLD" ]; then
        RTP_RANGE_START=$RTP_START_WANT
        RTP_RANGE_END=$RTP_END_WANT
    fi
    RTP_RANGE_START=${RTP_RANGE_START:-$RTP_START_WANT}
    RTP_RANGE_END=${RTP_RANGE_END:-$RTP_END_WANT}
}

# compose_file_keep WANT CURRENT: the compose file list a rewrite writes. WANT is
# what this installer names; CURRENT is what .env holds. Every entry of CURRENT
# that the installer never writes (compose.carrier.yml, an operator's own
# override) stays, after WANT's, in its order. The four files the installer has
# named in some release (docker-compose.yml, compose.release.yml and the two
# platform overlays) come from WANT alone, so a bundle that renames one still
# takes effect. Prints the list.
compose_file_keep() {
    _ck_out=$1
    _ck_old_ifs=$IFS
    IFS=:
    # shellcheck disable=SC2086 # splitting on ':' is the point
    set -- $2
    IFS=$_ck_old_ifs
    for _ck_e in "$@"; do
        case $_ck_e in
        '' | docker-compose.yml | compose.release.yml | compose.linux.yml | compose.macos.yml) ;;
        *)
            case ":$_ck_out:" in
            *":$_ck_e:"*) ;;
            *) _ck_out=$_ck_out:$_ck_e ;;
            esac
            ;;
        esac
    done
    printf '%s\n' "$_ck_out"
}

# env_merge FILE: writes what this run decided into .env. A missing key is
# added; an existing one is kept, secrets above all. The addresses are
# rewritten only when REWRITE_ADDRESS=1 (an explicit --external-ip), the
# compose file list only when REWRITE_COMPOSE=1 (that, or an --upgrade, whose
# bundle may name other files). The provider block is rewritten only when
# REWRITE_PROVIDER=1 (an explicit --provider, which may switch the install);
# PROVIDER_KEY_REPLACE and PROVIDER_ENDPOINT_REPLACE are set when that
# provider's key or endpoint arrived in an exported variable and replaces the
# one in .env; PROVIDER_SWITCH=1 (with PROVIDER_STORED, the provider .env
# names) comments out the old provider's settings. Reads OS, COMPOSE_FILE_WANT,
# EXTERNAL_IP, LOCAL_IP, SEED, PROVIDER, PROVIDER_KEY_VAR, PROVIDER_KEY,
# PROVIDER_ENDPOINT, RTP_START_WANT, RTP_END_WANT.
env_merge() {
    (
        umask 077
        [ -f "$1" ] || printf '# Written by install.sh. Secrets are generated once and never rewritten.\n' >"$1"
    )
    chmod 600 "$1"
    if [ "$REWRITE_COMPOSE" = 1 ]; then
        _em_compose=$(compose_file_keep "$COMPOSE_FILE_WANT" "$(env_get "$1" COMPOSE_FILE)")
        [ "$(env_get "$1" COMPOSE_FILE)" = "$_em_compose" ] || env_set "$1" COMPOSE_FILE "$_em_compose"
    fi
    if [ "$REWRITE_ADDRESS" = 1 ]; then
        [ "$(env_get "$1" FS_EXTERNAL_IP)" = "$EXTERNAL_IP" ] || env_set "$1" FS_EXTERNAL_IP "$EXTERNAL_IP"
        if [ "$OS" = linux ] && [ "$(env_get "$1" FS_LOCAL_IP)" != "$LOCAL_IP" ]; then
            env_set "$1" FS_LOCAL_IP "$LOCAL_IP"
        fi
    fi
    env_add_missing "$1" COMPOSE_FILE "$COMPOSE_FILE_WANT"
    env_add_missing "$1" FS_EXTERNAL_IP "$EXTERNAL_IP"
    if [ "$OS" = linux ]; then env_add_missing "$1" FS_LOCAL_IP "$LOCAL_IP"; fi
    for _em_key in $SECRET_KEYS; do
        if ! env_has "$1" "$_em_key"; then
            _em_secret=$(random_secret)
            [ "${#_em_secret}" = 32 ] || die "could not generate a secret from /dev/urandom"
            env_set "$1" "$_em_key" "$_em_secret"
        fi
    done
    env_add_missing "$1" AICC_SEED "$SEED"
    if [ -n "${RTP_START_OLD:-}" ] && [ "$(env_get "$1" RTP_START)" = "$RTP_START_OLD" ] &&
        [ "$(env_get "$1" RTP_END)" = "$RTP_END_OLD" ]; then
        env_set "$1" RTP_START "$RTP_START_WANT"
        env_set "$1" RTP_END "$RTP_END_WANT"
        say "note: the media port range moved from $RTP_START_OLD-$RTP_END_OLD (the previous installer default) to $RTP_START_WANT-$RTP_END_WANT, the new installer default, clear of the bot's 26000-29999." \
            "A firewall rule for $RTP_START_OLD-$RTP_END_OLD/udp has to move to $RTP_START_WANT-$RTP_END_WANT/udp. A range you set yourself is never changed."
    fi
    env_add_missing "$1" RTP_START "$RTP_START_WANT"
    env_add_missing "$1" RTP_END "$RTP_END_WANT"
    if [ "$OS" = linux ]; then env_add_missing "$1" PG_HOST_PORT 15432; fi
    if [ "$PROVIDER" = none ]; then
        if [ "$REWRITE_PROVIDER" = 1 ]; then
            env_set "$1" AICC_BOT_ENABLED false
        else
            env_add_missing "$1" AICC_BOT_ENABLED false
        fi
    else
        if [ "$REWRITE_PROVIDER" = 1 ]; then
            env_set "$1" AICC_PROVIDER "$PROVIDER"
            # From none to a provider: AICC_BOT_ENABLED=false would keep the
            # bot off, so the line goes.
            env_unset_value "$1" AICC_BOT_ENABLED false
            # A switch must not hand the old provider's settings to the new
            # one: they change what it dials, which model it runs and how its
            # quota is read, and the doctor cannot see that. They are commented
            # out where they are, behind a marker naming the provider they were
            # set for, and named here — never their values.
            if [ "$PROVIDER_SWITCH" = 1 ]; then
                _em_names=$(env_comment_provider_scoped "$1" \
                    "# set for $PROVIDER_STORED; the installer switched to $PROVIDER:") ||
                    die "could not comment out the settings of $PROVIDER_STORED in $1"
                [ -z "$_em_names" ] ||
                    say "note: commented out the settings for $PROVIDER_STORED in $1; the installer switched to $PROVIDER: $_em_names"
            elif [ -z "$PROVIDER_STORED" ]; then
                # .env does not say which provider they were set for, so they
                # cannot be attributed: they stay, and are named. The one a
                # gateway URL arrives in is replaced when one was exported.
                _em_skip=''
                [ "$PROVIDER_ENDPOINT_REPLACE" = 1 ] && _em_skip=AICC_PROVIDER_ENDPOINT
                _em_left=$(provider_scoped_present "$1" "$_em_skip")
                [ -z "$_em_left" ] ||
                    warn "$1 holds provider settings that do not say which provider they were set for; check them for $PROVIDER: $_em_left"
            fi
        else
            env_add_missing "$1" AICC_PROVIDER "$PROVIDER"
        fi
        # An empty key is as good as none, so it is filled like a missing one;
        # a key exported with --provider replaces a non-empty one.
        if [ "$PROVIDER_KEY_REPLACE" = 1 ] || [ -z "$(env_get "$1" "$PROVIDER_KEY_VAR")" ]; then
            env_set "$1" "$PROVIDER_KEY_VAR" "$PROVIDER_KEY"
        fi
        if [ "$PROVIDER" = gateway ]; then
            if [ "$PROVIDER_ENDPOINT_REPLACE" = 1 ] || [ -z "$(env_get "$1" AICC_PROVIDER_ENDPOINT)" ]; then
                env_set "$1" AICC_PROVIDER_ENDPOINT "$PROVIDER_ENDPOINT"
            fi
        fi
    fi
    return 0
}

# ------------------------------------------------------------- arguments ----

parse_args() {
    PROVIDER_FLAG=''
    EXTERNAL_IP_FLAG=''
    VERSION_FLAG=''
    MODE=install
    PURGE=0
    ASSUME_YES=0
    INSTALL_DOCKER=0
    DOCKER_INSTALLED=0
    NO_DEMO=0
    CHECK_ONLY=0
    ORIG_ARGS="$*"
    while [ $# -gt 0 ]; do
        case $1 in
        --provider)
            [ $# -ge 2 ] || die "--provider needs a value"
            PROVIDER_FLAG=$2
            shift
            ;;
        --provider=*) PROVIDER_FLAG=${1#*=} ;;
        --external-ip)
            [ $# -ge 2 ] || die "--external-ip needs a value"
            EXTERNAL_IP_FLAG=$2
            shift
            ;;
        --external-ip=*) EXTERNAL_IP_FLAG=${1#*=} ;;
        --version)
            [ $# -ge 2 ] || die "--version needs a value"
            VERSION_FLAG=$2
            shift
            ;;
        --version=*) VERSION_FLAG=${1#*=} ;;
        --upgrade) MODE=upgrade ;;
        --uninstall) MODE=uninstall ;;
        --purge) PURGE=1 ;;
        --yes | -y) ASSUME_YES=1 ;;
        --install-docker) INSTALL_DOCKER=1 ;;
        --no-demo) NO_DEMO=1 ;;
        --check) CHECK_ONLY=1 ;;
        -h | --help)
            usage
            exit 0
            ;;
        *) die "unknown option: $1 (see --help)" ;;
        esac
        shift
    done
    case $PROVIDER_FLAG in
    '' | openai | grok | qwen | gateway | doubao | gemini | none) ;;
    *) die "--provider must be openai, grok, qwen, gateway, doubao, gemini or none, got '$PROVIDER_FLAG'" ;;
    esac
    if [ -n "$EXTERNAL_IP_FLAG" ] && ! is_ipv4 "$EXTERNAL_IP_FLAG"; then
        die "--external-ip must be an IPv4 address, got '$EXTERNAL_IP_FLAG'"
    fi
    [ "$PURGE" = 0 ] || [ "$MODE" = uninstall ] || die "--purge goes with --uninstall"
    if [ -n "$VERSION_FLAG" ] && ! value_ok "$VERSION_FLAG"; then
        die "--version: '$VERSION_FLAG' is not a tag"
    fi
    return 0
}

# ------------------------------------------------------------------ host ----

detect_platform() {
    case $(uname -s) in
    Linux) OS=linux ;;
    Darwin) OS=macos ;;
    *) die "unsupported operating system: $(uname -s) (Linux and macOS are supported)" ;;
    esac
    case $(uname -m) in
    x86_64 | amd64) ARCH=amd64 ;;
    aarch64 | arm64) ARCH=arm64 ;;
    *) die "unsupported CPU architecture: $(uname -m) (amd64 and arm64 are supported)" ;;
    esac
    if [ "$OS" = linux ]; then
        DIR=/opt/aicc
        COMPOSE_FILE_WANT=docker-compose.yml:compose.release.yml:compose.linux.yml
        RTP_START_WANT=20000
        RTP_END_WANT=25999
        RTP_START_OLD=16384
        RTP_END_OLD=29999
    else
        DIR="$HOME/.aicc"
        COMPOSE_FILE_WANT=docker-compose.yml:compose.release.yml:compose.macos.yml
        RTP_START_WANT=20000
        RTP_END_WANT=20199
        RTP_START_OLD=16384
        RTP_END_OLD=16583
    fi
    ENV_FILE="$DIR/.env"
    # Present from the moment a first install starts until a run completes it.
    FIRST_INSTALL_MARK="$DIR/.first-install-pending"
    # The digest of the provider, its key and the gateway's endpoint whose
    # provider session the last run proved. It is a digest, never the key.
    PROVIDER_FP_FILE="$DIR/.provider-fingerprint"
}

script_url() {
    case $AICC_RELEASE in
    @*) printf '%s/releases/latest/download/install.sh' "$REPO_URL" ;;
    *) printf '%s/releases/download/%s/install.sh' "$REPO_URL" "$AICC_RELEASE" ;;
    esac
}

check_privileges() {
    if [ "$OS" = linux ] && [ "$(id -u)" != 0 ]; then
        die "installing into $DIR needs root; rerun with: curl -fsSL $(script_url) | sudo sh -s -- $ORIG_ARGS"
    fi
    if [ "$OS" = macos ] && [ "$(id -u)" = 0 ]; then
        die "on macOS run this as yourself, not as root: it installs into your home directory (~/.aicc)"
    fi
    return 0
}

# resolve_tag: the release this run installs, and what is installed now.
resolve_tag() {
    INSTALLED=''
    [ -f "$DIR/VERSION" ] && INSTALLED=$(head -n 1 "$DIR/VERSION")
    TAG=$VERSION_FLAG
    if [ -z "$TAG" ]; then
        case $AICC_RELEASE in
        @*) TAG=$INSTALLED ;;
        *) TAG=$AICC_RELEASE ;;
        esac
    fi
    [ -n "$TAG" ] || die "this script is not stamped with a release: pass --version <tag>"
    if [ "$MODE" = upgrade ]; then
        [ -n "$INSTALLED" ] || die "--upgrade needs an existing install; $DIR/VERSION is missing"
        [ "$TAG" != "$INSTALLED" ] || die "$INSTALLED is already installed; rerun without --upgrade to repair it"
        version_ge "$TAG" "$INSTALLED" ||
            die "refusing to downgrade from $INSTALLED to $TAG: the database has migrated past what $TAG knows"
    elif [ -n "$INSTALLED" ] && [ "$TAG" != "$INSTALLED" ]; then
        die "$INSTALLED is installed in $DIR; to move to $TAG rerun with --upgrade --version $TAG"
    fi
    return 0
}

# ------------------------------------------------------------- preflight ----

compose_version() {
    docker compose version 2>/dev/null | head -n 1 |
        sed -n 's/.*[Vv]ersion v\{0,1\}\([0-9][0-9.]*\).*/\1/p'
}

install_docker() {
    [ "$OS" = linux ] || die "--install-docker is for Linux; on macOS install Docker Desktop or Colima yourself"
    command -v curl >/dev/null 2>&1 || die "--install-docker needs curl"
    mkdir -p "$DIR"
    curl -fsSL https://get.docker.com -o "$DIR/get-docker.sh" || die "could not download https://get.docker.com"
    say "Docker's install script is at $DIR/get-docker.sh; read it before it runs."
    confirm "Run $DIR/get-docker.sh as root to install Docker Engine?" || die "Docker Engine was not installed"
    sh "$DIR/get-docker.sh" || die "get-docker.sh failed"
    DOCKER_INSTALLED=1
    FAIL_FOOTER="Docker Engine was installed ($DIR/get-docker.sh); nothing else was installed or started."
}

docker_down_fix() {
    if [ "$OS" = linux ]; then
        printf 'sudo systemctl start docker'
        return
    fi
    _dd_ep=$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null || true)
    case ${DOCKER_HOST:-$_dd_ep} in
    *colima*) printf 'colima start --port-forwarder grpc --cpu 4 --memory 4' ;;
    *) printf 'open Docker Desktop (open -a Docker) and wait until it says it is running' ;;
    esac
}

preflight_docker() {
    if ! command -v docker >/dev/null 2>&1; then
        if [ "$INSTALL_DOCKER" = 1 ]; then
            install_docker
        elif [ "$OS" = linux ]; then
            preflight_fail PREFLIGHT_DOCKER_MISSING "docker is not installed" \
                "install Docker Engine (https://docs.docker.com/engine/install/), or rerun with --install-docker"
        else
            preflight_fail PREFLIGHT_DOCKER_MISSING "docker is not installed" \
                "install Docker Desktop (https://docs.docker.com/desktop/setup/install/mac-install/)" \
                "or Colima: brew install colima docker docker-compose && colima start --port-forwarder grpc --cpu 4 --memory 4"
        fi
    fi
    if [ "$OS" = linux ] && [ "$(command -v docker)" = /snap/bin/docker ]; then
        preflight_fail PREFLIGHT_DOCKER_SNAP "docker is the snap package, whose confinement cannot mount files from $DIR" \
            "sudo snap remove docker, then install Docker Engine from https://docs.docker.com/engine/install/"
    fi
    if ! ENGINE=$(docker version --format '{{.Server.Version}}' 2>/dev/null) || [ -z "$ENGINE" ]; then
        preflight_fail PREFLIGHT_DOCKER_DAEMON_DOWN "the docker daemon is not reachable" "$(docker_down_fix)"
    fi
    version_ge "$ENGINE" "$MIN_ENGINE" ||
        preflight_fail PREFLIGHT_DOCKER_TOO_OLD "Docker Engine $ENGINE is older than $MIN_ENGINE" \
            "upgrade Docker (https://docs.docker.com/engine/install/)"
    pass "docker engine $ENGINE"
    COMPOSE=$(compose_version)
    [ -n "$COMPOSE" ] ||
        preflight_fail PREFLIGHT_COMPOSE_MISSING "the docker compose plugin is not installed" \
            "install docker-compose-plugin (https://docs.docker.com/compose/install/linux/)"
    version_ge "$COMPOSE" "$MIN_COMPOSE" ||
        preflight_fail PREFLIGHT_COMPOSE_TOO_OLD "Docker Compose $COMPOSE is older than $MIN_COMPOSE (needed for !reset)" \
            "upgrade the compose plugin (https://docs.docker.com/compose/install/linux/)"
    pass "docker compose $COMPOSE"
    DOCKER_NAME=$(docker info --format '{{.Name}}' 2>/dev/null || true)
    DOCKER_OSNAME=$(docker info --format '{{.OperatingSystem}}' 2>/dev/null || true)
    if [ "$OS" = linux ]; then
        case $(docker info --format '{{json .SecurityOptions}}' 2>/dev/null) in
        *rootless*)
            preflight_fail PREFLIGHT_DOCKER_ROOTLESS "docker runs rootless: host networking would not bind this host's addresses and SIP needs ports below 1024 on no-one's behalf" \
                "use the rootful daemon: unset DOCKER_HOST and sudo systemctl start docker"
            ;;
        esac
        case $(docker info --format '{{.DockerRootDir}}' 2>/dev/null) in
        */snap/*)
            preflight_fail PREFLIGHT_DOCKER_SNAP "docker is the snap package, whose confinement cannot mount files from $DIR" \
                "sudo snap remove docker, then install Docker Engine from https://docs.docker.com/engine/install/"
            ;;
        esac
    fi
    return 0
}

preflight_macos_runtime() {
    case $DOCKER_OSNAME in
    *"Docker Desktop"*)
            pass "runtime Docker Desktop"
        _pm_cpus=$(docker info --format '{{.NCPU}}' 2>/dev/null || echo 0)
        _pm_mem=$(docker info --format '{{.MemTotal}}' 2>/dev/null || echo 0)
        if [ "$_pm_cpus" -lt "$MIN_CPUS" ] || [ "$_pm_mem" -lt "$MIN_MEM_BYTES" ]; then
            preflight_fail PREFLIGHT_RESOURCES "Docker Desktop has $_pm_cpus CPUs and $((_pm_mem / 1048576)) MiB; the stack needs 4 CPUs and 4 GiB" \
                "Docker Desktop > Settings > Resources: CPU limit 4 or more, Memory limit 4 GB or more, then Apply & restart"
        fi
        pass "resources $_pm_cpus CPUs, $((_pm_mem / 1048576)) MiB"
        return 0
        ;;
    esac
    case $DOCKER_NAME in
    colima) COLIMA_PROFILE=default ;;
    colima-*) COLIMA_PROFILE=${DOCKER_NAME#colima-} ;;
    *)
        preflight_fail PREFLIGHT_RUNTIME_UNSUPPORTED "the container runtime '$DOCKER_OSNAME' ($DOCKER_NAME) is not supported on macOS; Docker Desktop and Colima are" \
            "switch docker to Docker Desktop or Colima (OrbStack, Podman and Rancher Desktop are not supported)"
        ;;
    esac
    if [ "$COLIMA_PROFILE" = default ]; then _pm_p=''; else _pm_p=" -p $COLIMA_PROFILE"; fi
    command -v colima >/dev/null 2>&1 ||
        preflight_fail PREFLIGHT_COLIMA_CLI_MISSING "docker runs on Colima but the colima command is not on PATH" "brew install colima"
    _pm_ver=$(colima version 2>/dev/null | awk 'NR == 1 { print $3 }')
    version_ge "${_pm_ver:-0}" "$MIN_COLIMA" ||
        preflight_fail PREFLIGHT_COLIMA_TOO_OLD "Colima ${_pm_ver:-unknown} is older than $MIN_COLIMA" "brew upgrade colima"
    pass "runtime Colima $_pm_ver (profile $COLIMA_PROFILE)"
    _pm_yaml="${COLIMA_HOME:-$HOME/.colima}/$COLIMA_PROFILE/colima.yaml"
    if [ "$COLIMA_PROFILE" = default ]; then
        _pm_status=$(colima status --json 2>/dev/null || true)
    else
        _pm_status=$(colima status -p "$COLIMA_PROFILE" --json 2>/dev/null || true)
    fi
    _pm_cpus=$(json_field cpu "$_pm_status")
    _pm_mem=$(json_field memory "$_pm_status")
    [ -n "$_pm_cpus" ] || _pm_cpus=$(yaml_top cpu "$_pm_yaml")
    if [ -z "$_pm_mem" ]; then
        _pm_mem=$(yaml_top memory "$_pm_yaml")
        if [ -n "$_pm_mem" ]; then _pm_mem=$((_pm_mem * 1073741824)); fi
    fi
    _pm_cpus=${_pm_cpus:-0}
    _pm_mem=${_pm_mem:-0}
    # The fix keeps whichever of the user's values is already larger.
    _pm_fcpu=$MIN_CPUS
    if [ "$_pm_cpus" -gt "$_pm_fcpu" ]; then _pm_fcpu=$_pm_cpus; fi
    _pm_fmem=4
    if [ "$((_pm_mem / 1073741824))" -gt "$_pm_fmem" ]; then _pm_fmem=$((_pm_mem / 1073741824)); fi
    _pm_restart="colima stop$_pm_p && colima start$_pm_p --port-forwarder grpc --cpu $_pm_fcpu --memory $_pm_fmem"
    _pm_fwd=$(yaml_top portForwarder "$_pm_yaml")
    [ "$_pm_fwd" = grpc ] ||
        preflight_fail PREFLIGHT_COLIMA_PORT_FORWARDER "Colima forwards ports with '${_pm_fwd:-ssh}' ($_pm_yaml): it does not forward UDP, so SIP and RTP never reach the switch" \
            "$_pm_restart"
    pass "colima port forwarder grpc"
    if [ -n "$(json_field address "$_pm_status")" ]; then
        preflight_fail PREFLIGHT_COLIMA_NETWORK_ADDRESS "Colima was started with --network-address, which this stack does not support" \
            "colima stop$_pm_p && colima start$_pm_p --network-address=false --port-forwarder grpc --cpu $_pm_fcpu --memory $_pm_fmem"
    fi
    if [ "$_pm_cpus" -lt "$MIN_CPUS" ] || [ "$_pm_mem" -lt "$MIN_MEM_BYTES" ]; then
        preflight_fail PREFLIGHT_RESOURCES "Colima has $_pm_cpus CPUs and $((_pm_mem / 1048576)) MiB; the stack needs 4 CPUs and 4 GiB" \
            "$_pm_restart"
    fi
    pass "resources $_pm_cpus CPUs, $((_pm_mem / 1048576)) MiB"
}

# image_local_arch_ok IMAGE: 0 when the image is in the local daemon and runs
# natively here, 1 when it is not local; a local image of another architecture
# fails the preflight.
image_local_arch_ok() {
    _il_have=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$1" 2>/dev/null) || return 1
    [ "$_il_have" = "linux/$ARCH" ] ||
        preflight_fail PREFLIGHT_IMAGE_ARCH "$1 on this host is $_il_have, not linux/$ARCH" \
            "docker image rm $1 (it is pulled again for linux/$ARCH)"
    pass "image $1 (local, linux/$ARCH)"
}

# image_arch_ok IMAGE: the image runs natively here. A local image (an
# override built on this host, or one already pulled) is judged by itself;
# otherwise the registry's manifest list must name this architecture. Never
# emulated: an amd64 switch under Rosetta or QEMU is not something to debug a
# call on. `docker manifest inspect` talks to the registry directly and does
# not use the daemon's registry-mirrors, so only the registry's definite "no
# such manifest" fails here; any other failure (network, TLS, auth) defers the
# image to DEFERRED_IMAGES, which compose_up checks once the pull has put it
# in the local daemon.
image_arch_ok() {
    image_local_arch_ok "$1" && return 0
    if ! _ia_manifest=$(docker manifest inspect "$1" 2>&1); then
        case $_ia_manifest in
        *'no such manifest'*)
            preflight_fail PREFLIGHT_IMAGE_UNAVAILABLE "$1 is not published: the registry has no such manifest" \
                "check the tag (docker manifest inspect $1)"
            ;;
        esac
        warn "could not read the manifest of $1 from its registry ($(printf '%s' "$_ia_manifest" | head -n 1)); docker manifest inspect does not use the daemon's registry-mirrors. Its architecture is checked after the pull."
        DEFERRED_IMAGES="${DEFERRED_IMAGES:+$DEFERRED_IMAGES }$1"
        return 0
    fi
    if printf '%s\n' "$_ia_manifest" | tr -d ' \t\n' | grep -q "\"architecture\":\"$ARCH\""; then
        pass "image $1 (linux/$ARCH)"
        return 0
    fi
    preflight_fail PREFLIGHT_IMAGE_ARCH "$1 is not published for linux/$ARCH" \
        "run on an amd64 or arm64 host the release is built for"
}

# recheck_deferred_images: after the pull, the images the preflight could not
# read a manifest for are local, and are judged as local images are.
recheck_deferred_images() {
    _rd_footer=$FAIL_FOOTER
    FAIL_FOOTER="The release's files and .env are in $DIR; no container was created or changed (on an upgrade the old containers are still running)."
    for _rd_image in $DEFERRED_IMAGES; do
        image_local_arch_ok "$_rd_image" ||
            preflight_fail PREFLIGHT_IMAGE_UNAVAILABLE "$_rd_image is not in the local daemon after the pull" \
                "$(sudo_prefix)docker pull $_rd_image"
    done
    DEFERRED_IMAGES=
    FAIL_FOOTER=$_rd_footer
}

preflight_images() {
    APP_IMAGE=${AICC_IMAGE:-$(env_get "$ENV_FILE" AICC_IMAGE)}
    APP_IMAGE=${APP_IMAGE:-rasonyang/ai-native-callcenter:$TAG}
    FS_IMAGE=${AICC_FS_IMAGE:-$(env_get "$ENV_FILE" AICC_FS_IMAGE)}
    FS_IMAGE=${FS_IMAGE:-rasonyang/freeswitch-aicc:$TAG}
    DEFERRED_IMAGES=
    for _pi_image in "$APP_IMAGE" "$FS_IMAGE" postgres:18; do
        image_arch_ok "$_pi_image"
    done
}

# preflight_collision: another stack named aicc would be taken over by ours:
# compose keys containers and volumes on the project name, not the directory.
preflight_collision() {
    _pc_other=$(docker ps -a --filter label=com.docker.compose.project=aicc \
        --format '{{.Label "com.docker.compose.project.working_dir"}}' 2>/dev/null |
        sort -u | grep -vx "$DIR" || true)
    if [ -n "$_pc_other" ]; then
        preflight_fail PREFLIGHT_STACK_COLLISION "a compose project named aicc already exists here, from $_pc_other; installing would take over its containers and its database" \
            "stop it there: cd $_pc_other && docker compose down (add -v only if its data can go)"
    fi
    if docker volume inspect aicc_postgres-data >/dev/null 2>&1 && [ ! -f "$ENV_FILE" ]; then
        preflight_fail PREFLIGHT_STACK_COLLISION "the volume aicc_postgres-data exists but $DIR holds no install: it belongs to another aicc stack, and its database has other passwords" \
            "if its data can go: docker volume rm aicc_postgres-data; otherwise remove that stack first"
    fi
    pass "no other aicc stack"
}

our_stack_running() {
    [ -n "$(docker ps --filter label=com.docker.compose.project=aicc \
        --filter "label=com.docker.compose.project.working_dir=$DIR" -q 2>/dev/null)" ]
}

preflight_ports() {
    if our_stack_running; then
        pass "ports (this install is running; not checked)"
        return 0
    fi
    _pp_http=$(env_get "$ENV_FILE" HTTP_PORT)
    _pp_http=${_pp_http:-8080}
    rtp_effective_range
    _pp_rs=$RTP_RANGE_START
    _pp_re=$RTP_RANGE_END
    if [ "$OS" = linux ]; then
        _pp_pg=$(env_get "$ENV_FILE" PG_HOST_PORT)
        linux_port_specs "$_pp_http" "${_pp_pg:-15432}" "$_pp_rs" "$_pp_re" "$(env_get "$ENV_FILE" HTTP_BIND)" "$LOCAL_IP"
        command -v ss >/dev/null 2>&1 || die "ss (iproute2) is needed to check ports"
        _pp_busy=$(linux_port_conflicts "$(ss -Hltnu 2>/dev/null)")
        _pp_ports=$(printf '%s\n' "$_pp_busy" | sed 's|@.*||; s|.*/||' | sort -u | paste -s -d'|' -)
        _pp_busy=$(printf '%s\n' "$_pp_busy" | sed 's|@\(.*\)| (held on \1)|' | paste -s -d' ' -)
        _pp_fix="stop what holds them (sudo ss -Hltnup | grep -E ':($_pp_ports)[[:space:]]'), then rerun"
    else
        _pp_busy=''
        for _pp_spec in "TCP:$_pp_http" TCP:5060 TCP:5066 UDP:5060 "UDP:$_pp_rs-$_pp_re"; do
            if [ -n "$(lsof -nP -i"$_pp_spec" -t 2>/dev/null)" ]; then
                _pp_busy="$_pp_busy $_pp_spec"
            fi
        done
        _pp_busy=${_pp_busy# }
        _pp_fix="stop what holds them (lsof -nP -i<one of the above>), then rerun"
    fi
    if [ -n "$_pp_busy" ]; then
        preflight_fail PREFLIGHT_PORT_IN_USE "ports this stack binds are in use: $_pp_busy" "$_pp_fix"
    fi
    pass "ports free"
}

# preflight_firewall: with host networking the switch's ports are the host's,
# so an active ufw or firewalld drops phones' SIP and media unless it allows
# them. Owner decision: this is not skippable, --yes included.
FIREWALL_RULES='8080/tcp 5060/tcp 5060/udp 5066/tcp 5080/tcp 5080/udp 7443/tcp'
preflight_firewall() {
    [ "$OS" = linux ] || return 0
    rtp_effective_range
    _pf_rtp=$RTP_RANGE_START
    _pf_rtp_end=$RTP_RANGE_END
    _pf_missing=''
    if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | head -n 1 | grep -q 'Status: active'; then
        _pf_status=$(ufw status 2>/dev/null)
        for _pf_rule in $FIREWALL_RULES "$_pf_rtp:$_pf_rtp_end/udp"; do
            _pf_port=${_pf_rule%/*}
            if ! printf '%s\n' "$_pf_status" | grep -Eq "^($_pf_rule|$_pf_port)[[:space:]]+ALLOW"; then
                _pf_missing="$_pf_missing ufw allow $_pf_rule;"
            fi
        done
        [ -z "$_pf_missing" ] ||
            preflight_fail PREFLIGHT_FIREWALL "ufw is active and does not allow the stack's ports" "sudo sh -c '$_pf_missing'"
        pass "firewall (ufw allows the stack's ports)"
    fi
    if command -v firewall-cmd >/dev/null 2>&1 && [ "$(firewall-cmd --state 2>/dev/null)" = running ]; then
        for _pf_rule in $FIREWALL_RULES "$_pf_rtp-$_pf_rtp_end/udp"; do
            firewall-cmd --query-port="$_pf_rule" >/dev/null 2>&1 ||
                _pf_missing="$_pf_missing --add-port=$_pf_rule"
        done
        [ -z "$_pf_missing" ] ||
            preflight_fail PREFLIGHT_FIREWALL "firewalld is active and does not allow the stack's ports" \
                "sudo firewall-cmd --permanent$_pf_missing && sudo firewall-cmd --reload"
        pass "firewall (firewalld allows the stack's ports)"
    fi
    return 0
}

infer_address() {
    if [ "$OS" = linux ]; then
        linux_pick_address "$(ip -4 route show default table main 2>/dev/null)" \
            "$(ip -4 -o addr show scope global 2>/dev/null)"
        return 0
    fi
    for _ia_if in $(macos_candidate_ifaces "$(route -n get default 2>/dev/null)" \
        "$(networksetup -listallhardwareports 2>/dev/null)"); do
        _ia_addr=$(ipconfig getifaddr "$_ia_if" 2>/dev/null || true)
        if [ -n "$_ia_addr" ] && ! ip_excluded "$_ia_addr"; then
            printf '%s\n' "$_ia_addr"
            return 0
        fi
    done
}

# host_addrs: this host's addresses, comma-separated, for doctor's
# --host-addrs. On Linux also the IPv4 ranges of the kernel's local table
# (127.0.0.0/8 for lo): the whole prefix is local though `ip addr` lists only
# 127.0.0.1/8. macOS does not route 127.0.0.2 to lo0 without an alias, and
# ifconfig lists aliases, so it needs nothing more.
host_addrs() {
    if [ "$OS" = linux ]; then
        ip -o addr show 2>/dev/null | awk '{ split($4, a, "/"); print a[1] }'
        ip -4 -o route show table local type local 2>/dev/null | awk '$2 ~ /\// { print $2 }'
    else
        ifconfig 2>/dev/null | awk '$1 == "inet" || $1 == "inet6" { print $2 }' | sed 's/%.*//'
    fi | paste -s -d, -
}

# ip_on_host IP ADDRS: IP is one of the comma-separated ADDRS (host_addrs'
# output) or inside one of its IPv4 ranges (a/b/c/d/len). Pure, so the tests
# feed it fixtures.
ip_on_host() {
    awk -v ip="$1" -v list="$2" '
        function num(s,   p) {
            if (split(s, p, ".") != 4) return -1
            for (i = 1; i <= 4; i++) if (p[i] !~ /^[0-9]+$/ || p[i] > 255) return -1
            return ((p[1] * 256 + p[2]) * 256 + p[3]) * 256 + p[4]
        }
        BEGIN {
            want = num(ip)
            n = split(list, e, ",")
            for (k = 1; k <= n; k++) {
                if (e[k] == ip) exit 0
                if (index(e[k], "/") == 0 || want < 0) continue
                split(e[k], c, "/")
                base = num(c[1])
                if (base < 0 || c[2] !~ /^[0-9]+$/ || c[2] > 32) continue
                size = 2 ^ (32 - c[2])
                if (int(want / size) == int(base / size)) exit 0
            }
            exit 1
        }'
}

# resolve_address: what goes into FS_EXTERNAL_IP (and FS_LOCAL_IP on Linux).
# The switch stays on the LAN and public traffic reaches it through an edge
# SBC, so the address is always one of this host's own: its LAN address, or a
# loopback address an SBC on the same host forwards to (127.0.0.2). An address
# given by --external-ip or at the prompt must be one (a host whose addresses
# cannot be listed gets a warning instead). It wins and is written; otherwise
# .env's value stands on a rerun even when the host's address has moved
# (doctor then says so), and a first install takes the inferred one. On Linux
# FS_LOCAL_IP, where the switch and the bot bind, is a given address, else the
# inferred one, else (a plain rerun) what .env says.
resolve_address() {
    INFERRED=$(infer_address)
    REWRITE_ADDRESS=0
    REWRITE_COMPOSE=0
    ADDRESS_GIVEN=0
    if [ "$MODE" = upgrade ]; then REWRITE_COMPOSE=1; fi
    if [ -n "$EXTERNAL_IP_FLAG" ]; then
        EXTERNAL_IP=$EXTERNAL_IP_FLAG
        REWRITE_ADDRESS=1
        REWRITE_COMPOSE=1
        ADDRESS_GIVEN=1
    elif env_has "$ENV_FILE" FS_EXTERNAL_IP; then
        EXTERNAL_IP=$(env_get "$ENV_FILE" FS_EXTERNAL_IP)
        if [ -n "$INFERRED" ] && [ "$INFERRED" != "$EXTERNAL_IP" ]; then
            warn "this host's address looks like $INFERRED but .env says $EXTERNAL_IP; leaving .env alone (rerun with --external-ip $INFERRED to change it)"
        fi
    else
        EXTERNAL_IP=$INFERRED
    fi
    if [ -z "$EXTERNAL_IP" ]; then
        if can_prompt; then
            ask "This host's LAN address (the one the switch binds): "
            EXTERNAL_IP=$REPLY
            ADDRESS_GIVEN=1
        fi
        [ -n "$EXTERNAL_IP" ] || die "could not work out this host's address; pass --external-ip <ip>"
    fi
    is_ipv4 "$EXTERNAL_IP" || die "'$EXTERNAL_IP' is not an IPv4 address; pass --external-ip <ip>"
    if [ "$ADDRESS_GIVEN" = 1 ]; then
        _ra_addrs=$(host_addrs)
        if [ -z "$_ra_addrs" ]; then
            warn "could not list this host's addresses; accepting $EXTERNAL_IP without checking it is one of them"
        elif ! ip_on_host "$EXTERNAL_IP" "$_ra_addrs"; then
            preflight_fail PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST "$EXTERNAL_IP is not one of this host's own addresses" \
                "the switch stays on the LAN and public traffic reaches it through the edge SBC: pass this host's LAN address${INFERRED:+ ($INFERRED)}" \
                "or the loopback address an SBC on this host forwards to, e.g. --external-ip 127.0.0.2"
        fi
    fi
    LOCAL_IP=${INFERRED:-$EXTERNAL_IP}
    if [ "$OS" = linux ]; then
        if [ "$ADDRESS_GIVEN" = 1 ]; then
            LOCAL_IP=$EXTERNAL_IP
        elif [ "$REWRITE_ADDRESS" = 0 ] && env_has "$ENV_FILE" FS_LOCAL_IP; then
            LOCAL_IP=$(env_get "$ENV_FILE" FS_LOCAL_IP)
        fi
    fi
    pass "address $EXTERNAL_IP${INFERRED:+ (inferred $INFERRED)}"
}

# The closing line of --check. With --install-docker, the preflight may have
# installed Docker Engine, so the line says so instead of claiming that nothing
# was changed.
preflight_passed_line() {
    if [ "${DOCKER_INSTALLED:-0}" = 1 ]; then
        say "Preflight passed. Docker Engine was installed ($DIR/get-docker.sh); nothing else was changed."
    else
        say "Preflight passed. Nothing was changed."
    fi
}

preflight() {
    for _pr_tool in tar awk sed; do
        command -v "$_pr_tool" >/dev/null 2>&1 || preflight_fail PREFLIGHT_TOOL_MISSING "$_pr_tool is not installed" "install $_pr_tool"
    done
    command -v curl >/dev/null 2>&1 || [ -n "${AICC_INSTALL_BUNDLE_DIR:-}" ] ||
        preflight_fail PREFLIGHT_TOOL_MISSING "curl is not installed" "install curl"
    command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 ||
        preflight_fail PREFLIGHT_TOOL_MISSING "neither sha256sum nor shasum is installed" "install coreutils"
    preflight_docker
    if [ "$OS" = macos ]; then preflight_macos_runtime; fi
    preflight_images
    preflight_collision
    resolve_address
    preflight_ports
    preflight_firewall
}

# ---------------------------------------------------------------- inputs ----

provider_key_var() {
    case $1 in
    openai) printf OPENAI_API_KEY ;;
    grok) printf XAI_API_KEY ;;
    qwen) printf ALIYUN_API_KEY ;;
    gateway) printf REALTIME_API_KEY ;;
    doubao) printf DOUBAO_API_KEY ;;
    gemini) printf GEMINI_API_KEY ;;
    esac
}

# preserve_env_names: the variables a sudo rerun has to keep for this
# provider, comma-separated: its key, and for gateway also the endpoint, each
# left out once this run has it (PROVIDER_ENDPOINT_KNOWN for the endpoint, so
# an earlier provider's line does not count). sudo drops every exported
# variable it is not told to keep, so the advice names all of them at once.
preserve_env_names() {
    _pen=''
    [ -n "$(env_get "$ENV_FILE" "$PROVIDER_KEY_VAR")" ] || _pen=$PROVIDER_KEY_VAR
    if [ "$PROVIDER" = gateway ] && [ "$PROVIDER_ENDPOINT_KNOWN" != 1 ]; then
        _pen="${_pen:+$_pen,}AICC_PROVIDER_ENDPOINT"
    fi
    printf '%s' "$_pen"
}

# resolve_provider: the provider this install runs, and its key.
#
# Without --provider the install keeps the provider its .env names (none when
# it says AICC_BOT_ENABLED=false), and a key already in .env is never replaced.
# --provider names the provider to run: another one switches the install, and
# the key its variable is exported with replaces the one in .env, so that a
# wrong key is fixed with the installer alone. The key comes from .env, from
# the exported variable or from a terminal, and with none of the three the run
# stops before anything is written. REWRITE_PROVIDER, PROVIDER_KEY_REPLACE and
# PROVIDER_ENDPOINT_REPLACE say what env_merge writes; PROVIDER_STORED (the
# provider .env names, empty when it names none this release runs) and
# PROVIDER_SWITCH (the flag names another provider than that) say what it
# comments out; PROVIDER_ENDPOINT_KNOWN says whether .env's endpoint is the
# running provider's own.
resolve_provider() {
    _rp_stored=''
    _rp_have=''
    if env_has "$ENV_FILE" AICC_PROVIDER; then
        _rp_stored=$(env_get "$ENV_FILE" AICC_PROVIDER)
    fi
    if [ "$(env_get "$ENV_FILE" AICC_BOT_ENABLED)" = false ]; then
        _rp_have=none
    else
        _rp_have=$_rp_stored
    fi
    case $_rp_stored in
    openai | grok | qwen | gateway | doubao | gemini) ;;
    *) _rp_stored='' ;;
    esac
    REWRITE_PROVIDER=0
    PROVIDER_KEY_REPLACE=0
    PROVIDER_ENDPOINT_REPLACE=0
    PROVIDER_STORED=$_rp_stored
    PROVIDER_SWITCH=0
    if [ -n "$PROVIDER_FLAG" ]; then
        PROVIDER=$PROVIDER_FLAG
        REWRITE_PROVIDER=1
        # A switch, for what env_merge comments out: the flag names a provider
        # and .env names another. A bot that was off for the same provider is
        # not one, and neither is --provider none, which keeps them for when
        # the bot comes back.
        if [ "$PROVIDER" != none ] && [ -n "$PROVIDER_STORED" ] && [ "$PROVIDER_STORED" != "$PROVIDER" ]; then
            PROVIDER_SWITCH=1
        fi
    elif [ -n "$_rp_have" ]; then
        case $_rp_have in
        openai | grok | qwen | gateway | doubao | gemini | none) ;;
        *) die "$ENV_FILE names AICC_PROVIDER=$_rp_have, which is not a provider this release runs (accepted: openai, grok, qwen, gateway, doubao, gemini). Pass --provider with the one to run, or edit $ENV_FILE" ;;
        esac
        PROVIDER=$_rp_have
    else
        PROVIDER=''
        if can_prompt; then
            ask "Voice provider (openai, grok, qwen, gateway, doubao, gemini, none): "
            PROVIDER=$REPLY
        fi
        case $PROVIDER in
        openai | grok | qwen | gateway | doubao | gemini | none) ;;
        '') die "no provider chosen: pass --provider openai|grok|qwen|gateway|doubao|gemini|none" ;;
        *) die "unknown provider '$PROVIDER': pass --provider openai|grok|qwen|gateway|doubao|gemini|none" ;;
        esac
    fi
    PROVIDER_KEY_VAR=$(provider_key_var "$PROVIDER")
    PROVIDER_KEY=''
    PROVIDER_ENDPOINT=''
    # .env's endpoint is the running provider's own unless a flag names another
    # provider: then the line was that provider's, and env_merge comments it
    # out. A gateway's URL is never taken from an earlier provider's line.
    _rp_endpoint=$(env_get "$ENV_FILE" AICC_PROVIDER_ENDPOINT)
    PROVIDER_ENDPOINT_KNOWN=0
    if [ -n "$_rp_endpoint" ] && { [ "$REWRITE_PROVIDER" != 1 ] || [ "$PROVIDER_STORED" = gateway ]; }; then
        PROVIDER_ENDPOINT_KNOWN=1
    fi
    [ "$PROVIDER" = none ] && return 0
    [ -n "$PROVIDER_KEY_VAR" ] || die "$ENV_FILE names provider '$PROVIDER', which this installer does not manage"
    _rp_env_key=$(env_get "$ENV_FILE" "$PROVIDER_KEY_VAR")
    _rp_exported=''
    eval "_rp_exported=\${$PROVIDER_KEY_VAR:-}"
    if [ "$REWRITE_PROVIDER" = 1 ] && [ -n "$_rp_exported" ]; then
        PROVIDER_KEY=$_rp_exported
        PROVIDER_KEY_REPLACE=1
        value_ok "$PROVIDER_KEY" || die "$PROVIDER_KEY_VAR holds whitespace, a quote, \$, \\, \` or #, which .env cannot carry unquoted"
    elif [ -z "$_rp_env_key" ]; then
        PROVIDER_KEY=$_rp_exported
        if [ -z "$PROVIDER_KEY" ] && can_prompt; then
            ask_secret "$PROVIDER_KEY_VAR (input hidden): "
            PROVIDER_KEY=$REPLY
        fi
        [ -n "$PROVIDER_KEY" ] ||
            die "no key for $PROVIDER: export $PROVIDER_KEY_VAR (with sudo, use sudo --preserve-env=$(preserve_env_names)) or run at a terminal"
        value_ok "$PROVIDER_KEY" || die "$PROVIDER_KEY_VAR holds whitespace, a quote, \$, \\, \` or #, which .env cannot carry unquoted"
    elif [ "$REWRITE_PROVIDER" = 1 ]; then
        # --provider names the provider and .env holds its key, but the variable
        # is not exported: the key is kept, and that is said, because sudo drops
        # an export that --preserve-env did not name.
        say "note: kept the $PROVIDER_KEY_VAR already in .env ($PROVIDER_KEY_VAR was not exported; with sudo, use sudo --preserve-env=$PROVIDER_KEY_VAR)"
    fi
    if [ "$PROVIDER" = gateway ]; then
        # The URL is the endpoint .env holds for the gateway itself, else the
        # exported variable, which replaces the line, else the prompt.
        if [ "$PROVIDER_ENDPOINT_KNOWN" = 1 ]; then PROVIDER_ENDPOINT=$_rp_endpoint; fi
        if [ "$REWRITE_PROVIDER" = 1 ] && [ -n "${AICC_PROVIDER_ENDPOINT:-}" ]; then
            PROVIDER_ENDPOINT=${AICC_PROVIDER_ENDPOINT}
            PROVIDER_ENDPOINT_REPLACE=1
        fi
        if [ "$PROVIDER_ENDPOINT_REPLACE" = 1 ] || [ "$PROVIDER_ENDPOINT_KNOWN" = 0 ]; then
            if [ -z "$PROVIDER_ENDPOINT" ] && can_prompt; then
                ask "The gateway's Realtime URL (ws:// or wss://): "
                PROVIDER_ENDPOINT=$REPLY
            fi
            case $PROVIDER_ENDPOINT in
            ws://* | wss://*) value_ok "$PROVIDER_ENDPOINT" || die "AICC_PROVIDER_ENDPOINT cannot be carried in .env unquoted" ;;
            '') die "gateway needs its URL: export AICC_PROVIDER_ENDPOINT=ws://... or wss://... (with sudo, use sudo --preserve-env=$(preserve_env_names)) or run at a terminal" ;;
            *) die "gateway needs its URL: export AICC_PROVIDER_ENDPOINT=ws://... or wss://..." ;;
            esac
            # A URL this run obtained is written: with .env's endpoint not the
            # gateway's own, the line .env holds is not its URL, typed or
            # exported alike.
            PROVIDER_ENDPOINT_REPLACE=1
        fi
    fi
    return 0
}

# ------------------------------------------------------- provider session ----

# The provider session opens a real session with the provider, and it is paid
# for by the call or the tokens: not part of every rerun. It runs on a first
# install (which lasts until a run completes it), an upgrade and an address
# change, as it always has, and whenever what .env now holds differs from what
# the last passing run proved: the provider, its key variable, the key's value,
# the endpoint (whichever provider, a workspace host for qwen for example) or
# the model. That proof is one digest in a 0600 file beside the install
# (root-owned on Linux); the key itself is in .env and nowhere else. An install
# made before the digest existed has none, so it proves its provider once.

# sha256_hex: the SHA-256 of standard input in hex, with either tool the
# preflight accepts.
sha256_hex() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum | cut -d' ' -f1
    else
        shasum -a 256 | cut -d' ' -f1
    fi
}

provider_fingerprint() { # provider key-var key-value endpoint model
    printf '%s\n%s\n%s\n%s\n%s\n' "$1" "$2" "$3" "$4" "$5" | sha256_hex
}

# resolve_provider_session: says whether this run opens a provider session
# (SKIP_PROVIDER=0, which run_doctor turns into the absence of
# --skip-provider) and keeps the digest of what .env holds in PROVIDER_FP. A
# `none` install opens none.
resolve_provider_session() {
    SKIP_PROVIDER=1
    PROVIDER_FP=''
    [ "$PROVIDER" = none ] && return 0
    PROVIDER_FP=$(provider_fingerprint "$PROVIDER" "$PROVIDER_KEY_VAR" \
        "$(env_get "$ENV_FILE" "$PROVIDER_KEY_VAR")" \
        "$(env_get "$ENV_FILE" AICC_PROVIDER_ENDPOINT)" \
        "$(env_get "$ENV_FILE" AICC_PROVIDER_MODEL)")
    if [ "$FIRST_INSTALL" = 1 ] || [ "$REWRITE_COMPOSE" = 1 ]; then
        SKIP_PROVIDER=0
    else
        _ps_proved=$(cat "$PROVIDER_FP_FILE" 2>/dev/null || true)
        [ "$_ps_proved" = "$PROVIDER_FP" ] || SKIP_PROVIDER=0
    fi
    return 0
}

# record_provider_session: after doctor passed, remembers what it proved. A run
# that opened no session writes nothing (doctor exits before this on a
# failure), so the file only ever names a provider and key that worked. A
# `none` install drops an earlier digest, so that turning the bot back on
# proves the key again.
record_provider_session() {
    if [ "$PROVIDER" = none ]; then
        rm -f "$PROVIDER_FP_FILE"
        return 0
    fi
    if [ "$SKIP_PROVIDER" != 0 ] || [ -z "$PROVIDER_FP" ]; then return 0; fi
    if ! (umask 077 && printf '%s\n' "$PROVIDER_FP" >"$PROVIDER_FP_FILE"); then
        warn "could not write $PROVIDER_FP_FILE: the next run proves the provider key again"
        return 0
    fi
    chmod 600 "$PROVIDER_FP_FILE"
    return 0
}

# ---------------------------------------------------------------- bundle ----

sha256_check() {
    if command -v sha256sum >/dev/null 2>&1; then
        (cd "$1" && sha256sum -c "$2")
    else
        (cd "$1" && shasum -a 256 -c "$2")
    fi
}

fetch() {
    if [ -n "${AICC_INSTALL_BUNDLE_DIR:-}" ]; then
        cp "$AICC_INSTALL_BUNDLE_DIR/$1" "$2"
    else
        curl -fsSL --retry 3 -o "$2" "$BUNDLE_BASE/$1"
    fi
}

# fetch_bundle: downloads the tag's bundle and its checksums into a temporary
# directory and verifies the bundle before anything is extracted.
fetch_bundle() {
    BUNDLE_BASE=${AICC_INSTALL_BUNDLE_URL_BASE:-$REPO_URL/releases/download/$TAG}
    BUNDLE="aicc-deploy-$TAG.tar.gz"
    WORK=$(mktemp -d "${TMPDIR:-/tmp}/aicc-install.XXXXXX") || die "mktemp failed"
    trap 'rm -rf "$WORK"' EXIT
    say "Downloading $BUNDLE from ${AICC_INSTALL_BUNDLE_DIR:-$BUNDLE_BASE}"
    fetch checksums.txt "$WORK/checksums.txt" || die "could not download checksums.txt"
    fetch "$BUNDLE" "$WORK/$BUNDLE" || die "could not download $BUNDLE"
    grep "[[:space:]]\*\{0,1\}$BUNDLE\$" "$WORK/checksums.txt" >"$WORK/bundle.sha256" ||
        die "checksums.txt does not list $BUNDLE"
    sha256_check "$WORK" bundle.sha256 >/dev/null 2>&1 ||
        die "$BUNDLE does not match its checksum; nothing was extracted"
    say "Checksum verified."
    mkdir -p "$WORK/stage"
    tar -xzf "$WORK/$BUNDLE" -C "$WORK/stage" || die "could not extract $BUNDLE"
    if [ ! -f "$WORK/stage/docker-compose.yml" ] || [ ! -f "$WORK/stage/compose.release.yml" ]; then
        die "$BUNDLE is not a deploy bundle"
    fi
}

# sync_tree SRC DST: copies what differs, in place, and removes files the new
# bundle dropped from the directories it owns. In place, because the running
# containers bind-mount these files and directories: a replaced inode would
# leave them looking at the old one.
sync_tree() {
    (cd "$1" && find . -type f) | while IFS= read -r _st_f; do
        _st_f=${_st_f#./}
        mkdir -p "$2/$(dirname "$_st_f")"
        cmp -s "$1/$_st_f" "$2/$_st_f" || cp "$1/$_st_f" "$2/$_st_f"
    done
    for _st_d in postgres sql freeswitch; do
        [ -d "$2/$_st_d" ] || continue
        (cd "$2" && find "$_st_d" -type f) | while IFS= read -r _st_f; do
            [ -e "$1/$_st_f" ] || rm -f "$2/$_st_f"
        done
    done
}

install_bundle() {
    mkdir -p "$DIR"
    chmod 755 "$DIR"
    sync_tree "$WORK/stage" "$DIR"
    printf '%s\n' "$TAG" >"$DIR/VERSION"
}

# ---------------------------------------------------------------- compose ----

# dc: docker compose in the install directory, with .env deciding. The shell's
# own values for the keys the installer owns would otherwise win over .env.
dc() {
    (
        unset COMPOSE_FILE COMPOSE_PROJECT_NAME FS_EXTERNAL_IP FS_LOCAL_IP AICC_SEED \
            POSTGRES_PASSWORD ESL_PASSWORD LUA_PASSWORD AICC_SEED_PASSWORD \
            RTP_START RTP_END PG_HOST_PORT AICC_PROVIDER \
            PSTN_GATEWAY_HOST PSTN_GATEWAY_PORT PSTN_GATEWAY_PROXY PSTN_GATEWAY_CALLER_ID
        cd "$DIR" && docker compose "$@"
    )
}

# sudo_prefix: "sudo " on Linux, where the installer runs as root and the
# operator's own shell needs it for a docker command a message prints; nothing
# on macOS. Always returns 0, so $(sudo_prefix) is safe under set -e.
sudo_prefix() {
    if [ "$OS" = linux ]; then printf 'sudo '; fi
    return 0
}

logs_hint() {
    say "Logs: cd $DIR && $(sudo_prefix)docker compose logs --tail 100 aicc freeswitch lua-role postgres" >&2
}

# pull_hint: after a failed pull no container exists, so there are no logs to
# read. Name the images this host still lacks (compose stopped at one and
# interrupted the rest) and say how to resume.
pull_hint() {
    _ph_missing=''
    if _ph_images=$(dc config --images 2>/dev/null); then
        for _ph_image in $(printf '%s\n' "$_ph_images" | sort -u); do
            docker image inspect "$_ph_image" >/dev/null 2>&1 || _ph_missing="$_ph_missing $_ph_image"
        done
    fi
    if [ -n "$_ph_missing" ]; then say "Not pulled yet:$_ph_missing" >&2; fi
    if [ "$MODE" = upgrade ]; then
        say "No container was created or changed: the old containers are still running." >&2
        say "Rerun the installer without --upgrade to resume the pull ($DIR/VERSION already names the new release); images already pulled are kept." >&2
    else
        say "No container was created. Rerun the same command to resume the pull; images already pulled are kept." >&2
    fi
    return 0
}

# is_first_install: true until a run completes the install. .env alone cannot
# tell: a first run can write it and die before the stack is up (a pull that
# times out), and the rerun that completes the install is still the first one:
# it prints the admin password and proves the provider key. The marker says an
# earlier attempt of this installer never finished. An install made before the
# marker existed (v0.9.5 and older) has none; its attempt that never brought
# the stack up left no database volume, a completed one has it, so the volume
# decides there. Needs a working docker daemon.
is_first_install() {
    [ -f "$ENV_FILE" ] || return 0
    [ ! -f "$FIRST_INSTALL_MARK" ] || return 0
    if docker volume inspect aicc_postgres-data >/dev/null 2>&1; then return 1; fi
    return 0
}

backup_database() {
    dc ps --status running --services 2>/dev/null | grep -qx postgres ||
        die "--upgrade backs up the database first, but its postgres is not running: start it with cd $DIR && $(sudo_prefix)docker compose up -d"
    mkdir -p "$DIR/backups"
    chmod 700 "$DIR/backups"
    _bd_file="$DIR/backups/aicc-$INSTALLED-$(date -u +%Y%m%dT%H%M%SZ).dump"
    say "Backing up the database to $_bd_file"
    if ! dc exec -T postgres pg_dump -U aicc -Fc aicc >"$_bd_file" || [ ! -s "$_bd_file" ]; then
        rm -f "$_bd_file"
        die "the database backup failed; nothing was upgraded"
    fi
    chmod 600 "$_bd_file"
}

# Anonymous volumes. Up to v0.9.3 the stack gave two containers a volume nobody
# named: lua-role (postgres:18 declares /var/lib/postgresql; the job uses only
# the client) and the switch (its image declares storage). Docker labels such a
# volume only as anonymous, with no compose project, and `down` leaves it behind
# when it removes the container, so an --uninstall orphaned two per install and
# a later --purge could not attribute them. They are found through the
# containers, while those still exist: only a volume mounted by a container of
# this project, with a 64-hex name, at one of the two paths above.
#
# anon_volumes_of_stack prints "<volume> <path> <image>" per such mount.
anon_volumes_of_stack() {
    dc ps -aq 2>/dev/null | while read -r _av_id; do
        [ -n "$_av_id" ] || continue
        _av_img=$(docker inspect --format '{{.Config.Image}}' "$_av_id" 2>/dev/null) || continue
        docker inspect --format '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}} {{.Destination}}{{"\n"}}{{end}}{{end}}' "$_av_id" 2>/dev/null |
            while read -r _av_name _av_path; do
                case $_av_path in /var/lib/postgresql | /usr/local/freeswitch/storage) ;; *) continue ;; esac
                case $_av_name in *[!0-9a-f]* | '') continue ;; esac
                [ "${#_av_name}" = 64 ] || continue
                printf '%s %s %s\n' "$_av_name" "$_av_path" "$_av_img"
            done
    done
}

# reap_anon_volumes: removes what anon_volumes_of_stack listed before the
# containers were recreated or removed. A volume still mounted somewhere is
# refused by docker and left. The switch's storage is data (voicemail): it is
# removed only if empty, otherwise kept and named with the command that moves
# it into the stack's own fs-storage volume.
reap_anon_volumes() { # list
    [ -n "$1" ] || return 0
    printf '%s\n' "$1" | while read -r _ra_name _ra_path _ra_img; do
        [ -n "$_ra_name" ] || continue
        docker volume inspect "$_ra_name" >/dev/null 2>&1 || continue
        if [ "$_ra_path" = /usr/local/freeswitch/storage ]; then
            if ! docker run --rm --pull never --entrypoint sh -v "$_ra_name:/v:ro" "$_ra_img" -c 'test -z "$(ls -A /v)"' >/dev/null 2>&1; then
                say "Kept the switch's old storage volume $_ra_name: it holds files (voicemail). To move them into the stack's volume:"
                say "  docker run --rm --entrypoint sh -v $_ra_name:/from:ro -v aicc_fs-storage:/to $_ra_img -c 'cp -a /from/. /to/' && docker volume rm $_ra_name"
                continue
            fi
        fi
        docker volume rm "$_ra_name" >/dev/null 2>&1 || true
    done
}

# orphan_anon_note: volumes an older install left behind when its containers
# were removed cannot be attributed, so they are counted and named, not removed.
orphan_anon_note() {
    _oa_n=$(docker volume ls -q --filter dangling=true --filter label=com.docker.volume.anonymous 2>/dev/null | wc -l | tr -d ' ')
    [ "${_oa_n:-0}" != 0 ] || return 0
    say "This host has $_oa_n unattached anonymous volume(s). Docker does not record which stack made one, so they are left alone."
    say "An earlier install (v0.9.3 and older left two per uninstall) may have made some, and they are empty: list them with"
    say "  docker volume ls --filter dangling=true --filter label=com.docker.volume.anonymous"
    say "and remove the ones you recognise with docker volume rm (deploy/README.md)."
}

compose_up() {
    say "Pulling images"
    # missing: the tags are exact and never move, so what is here is right.
    dc pull --policy missing --quiet || {
        pull_hint
        die "docker compose pull failed"
    }
    recheck_deferred_images
    _cu_anon=$(anon_volumes_of_stack)
    say "Starting the stack"
    # -V: a recreated container takes a new anonymous volume instead of the old
    # one's, so the old ones are detached and reap_anon_volumes can remove them.
    dc up -d --no-build --remove-orphans ${_cu_anon:+--renew-anon-volumes} || {
        logs_hint
        die "docker compose up failed"
    }
    _cu_n=0
    until dc ps --status running --services 2>/dev/null | grep -qx aicc; do
        _cu_n=$((_cu_n + 1))
        if [ "$_cu_n" -ge 60 ]; then
            logs_hint
            die "the aicc container is not running"
        fi
        sleep 2
    done
    reap_anon_volumes "$_cu_anon"
}

run_doctor() {
    set -- doctor --wait 5m --host-addrs "$(host_addrs)"
    if [ "$SKIP_PROVIDER" = 1 ]; then set -- "$@" --skip-provider; fi
    say "Running aicc doctor (waits up to 5 minutes for the app and the switch)"
    if ! dc exec -T aicc aicc "$@"; then
        say "" >&2
        say "aicc doctor reported a failure above; each FAIL line is followed by its fix." >&2
        logs_hint
        exit 1
    fi
}

# ---------------------------------------------------------------- modes ----

do_uninstall() {
    [ -f "$DIR/docker-compose.yml" ] || die "no install in $DIR"
    if [ "$PURGE" = 1 ]; then
        confirm "Delete the database, the recordings and $DIR for good?" || die "nothing was removed"
        dc down -v --remove-orphans || die "docker compose down -v failed"
        rm -rf "$DIR"
        say "Removed the stack, its volumes and $DIR."
        orphan_anon_note
    else
        _du_anon=$(anon_volumes_of_stack)
        dc down --remove-orphans || die "docker compose down failed"
        reap_anon_volumes "$_du_anon"
        say "Stopped and removed the containers. The data volumes, $ENV_FILE and $DIR/backups are kept."
        say "Start it again by rerunning the installer; remove everything with --uninstall --purge."
    fi
}

final_output() {
    _fo_seed=$(env_get "$ENV_FILE" AICC_SEED)
    _fo_dc="$(sudo_prefix)docker compose"
    # .env is root-owned mode 0600 on Linux, so the operator's own shell needs
    # sudo to read the password out of it; on macOS the file is theirs. The
    # hints below print the commands, so they work when pasted as they are.
    _fo_read="$(sudo_prefix)grep AICC_SEED_PASSWORD $ENV_FILE"
    say ""
    say "The call center is running."
    say ""
    _fo_port=$(env_get "$ENV_FILE" HTTP_PORT | grep . || echo 8080)
    # With the switch on a loopback address (an edge SBC on this host forwards
    # to it, deploy/single-host-sbc.md) EXTERNAL_IP is where the switch
    # listens, not an address a browser or a phone can open. The web interface
    # still listens on the host's own address.
    _fo_loopback=0
    case $EXTERNAL_IP in 127.*) _fo_loopback=1 ;; esac
    # An HTTP_BIND on loopback keeps the web port off every other address, so
    # no LAN address opens it: the edge's TLS proxy reaches it there, and the
    # web interface is at the switch's domain.
    _fo_web_host=''
    case $(env_get "$ENV_FILE" HTTP_BIND) in
    127.*) _fo_web_host=$(env_get "$ENV_FILE" HTTP_BIND) ;;
    ::1 | '[::1]') _fo_web_host='[::1]' ;;
    localhost) _fo_web_host=localhost ;;
    esac
    _fo_domain=$(env_get "$ENV_FILE" SWITCH_DOMAIN)
    if [ -n "$_fo_web_host" ] && [ -n "$_fo_domain" ]; then
        say "  Web:        https://$_fo_domain"
        say "              (the web port is on $_fo_web_host only; the TLS proxy in front of it serves this address)"
    elif [ -n "$_fo_web_host" ]; then
        say "  Web:        http://$_fo_web_host:$_fo_port"
        say "              (the web port is on loopback only: it is opened through the TLS proxy in front of it)"
    elif [ "$_fo_loopback" = 1 ]; then
        _fo_host=${INFERRED:-}
        [ -n "$_fo_host" ] || _fo_host="<this host's address>"
        say "  Web:        http://$_fo_host:$_fo_port"
        say "              (the switch is on $EXTERNAL_IP, behind the edge SBC on this host)"
    else
        say "  Web:        http://$EXTERNAL_IP:$_fo_port"
    fi
    if [ "$_fo_seed" = demo ]; then
        if [ "$FIRST_INSTALL" = 1 ]; then
            say "  Sign in:    admin / $(env_get "$ENV_FILE" AICC_SEED_PASSWORD)"
            say "              (also the password of the demo's agents; kept in $ENV_FILE)"
        else
            say "  Sign in:    admin; the password is AICC_SEED_PASSWORD in $ENV_FILE"
        fi
        say "              read it with: $_fo_read"
    else
        say "  Sign in:    no demo accounts were seeded; create the first one. In a bash"
        say "              or zsh terminal, run this and type the new admin password (8"
        say "              characters or more, not shown), then press Enter:"
        say "              cd $DIR && printf 'Admin password: ' && IFS= read -rs PW && echo && printf '%s' \"\$PW\" | $_fo_dc exec -T aicc aicc useradd -username admin -password-stdin -role ADMIN; unset PW"
    fi
    say "  Phone:      install the browser phone, $EXTENSION_URL"
    if [ "$_fo_loopback" = 1 ]; then
        say "              and add the name agents open the web interface at in the"
        say "              extension's Allow Sites. A browser phone reaches the switch"
        say "              through the SBC's WSS listener only:"
        if [ -n "$(env_get "$ENV_FILE" SIP_WSS_URL)" ]; then
            say "              SIP_WSS_URL is $(env_get "$ENV_FILE" SIP_WSS_URL)"
        else
            say "              set SIP_WSS_URL=wss://<name>:<port>/ in $ENV_FILE and rerun"
            say "              this installer (deploy/single-host-sbc.md)."
        fi
    else
        say "              and add $EXTERNAL_IP in the extension's Allow Sites"
    fi
    # `aicc doctor` already printed a WARN; this says what it means for the
    # first thing an operator tries to do. A stack has no trunk of its own, so
    # campaigns would dial nothing until a gateway is configured.
    if [ -z "$(env_get "$ENV_FILE" AICC_OUTBOUND_ENDPOINT)" ]; then
        say "  Campaigns:  none yet: with no AICC_OUTBOUND_ENDPOINT a campaign cannot"
        say "              place a call. Connect a carrier (deploy/carrier.md), set"
        say "              AICC_OUTBOUND_ENDPOINT in $ENV_FILE and rerun this installer."
    fi
    if [ "$_fo_seed" = demo ]; then
        say ""
        say "Next: sign in as an agent, then dial 95001 (English) / 95002 (Chinese)."
    fi
    if [ "$PROVIDER" = none ]; then
        say "No provider: the bot will not answer; calls to 95001/95002 go to the support queues; the human path works."
    fi
    say "Installed $TAG in $DIR in $(($(date +%s) - START))s."
}

main() {
    START=$(date +%s)
    umask 022
    set -eu
    parse_args "$@"
    detect_platform
    check_privileges
    if [ "$MODE" = uninstall ]; then
        do_uninstall
        return 0
    fi
    resolve_tag
    say "Checking this host for $TAG ($OS/$ARCH)"
    preflight
    if [ "$CHECK_ONLY" = 1 ]; then
        preflight_passed_line
        return 0
    fi
    FIRST_INSTALL=0
    if is_first_install; then FIRST_INSTALL=1; fi
    resolve_provider
    SEED=demo
    [ "$NO_DEMO" = 1 ] && SEED=''
    if [ "$MODE" = upgrade ]; then backup_database; fi
    fetch_bundle
    install_bundle
    # Before .env exists, so on a first install .env never exists without it.
    if [ "$FIRST_INSTALL" = 1 ]; then printf '%s\n' "$TAG" >"$FIRST_INSTALL_MARK"; fi
    env_merge "$ENV_FILE"
    # What .env now holds, against what the last passing run proved: the
    # decision to open a provider session (resolve_provider_session).
    resolve_provider_session
    compose_up
    run_doctor
    record_provider_session
    final_output
    # The password has been printed: this install is complete.
    rm -f "$FIRST_INSTALL_MARK"
}

[ -n "${AICC_INSTALL_LIB:-}" ] || main "$@"
