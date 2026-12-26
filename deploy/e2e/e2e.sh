#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# The end-to-end environment. See deploy/e2e/README.md.
#
#   deploy/e2e/e2e.sh up      fresh database, application built from this tree
#   deploy/e2e/e2e.sh smoke   place one AI outbound call and check the result
#   deploy/e2e/e2e.sh campaign  run the campaign scenarios, probes and invariants (#245, #246)
#   deploy/e2e/e2e.sh capacity  run the capacity scenarios K1, K2 and K3, each in an application start of its own (#247, #459)
#   deploy/e2e/e2e.sh dailycap   the daily dial cap case: one number dialled to the cap of 3 and no further, in an application start with that cap (#577)
#   deploy/e2e/e2e.sh refusedrun  the carrier-refusal breaker case: a list whose first three numbers the callee refuses with a 404 pauses its campaign as CARRIER_REFUSED_NUMBERS, in an application start with the breaker at 3; a resume dials them again (#804)
#   deploy/e2e/e2e.sh frequency  the test-number case: two campaigns in a row on a listed number, then a hold's release reported from the first read, in an application start with a 24 h frequency window (#578, #593)
#   deploy/e2e/e2e.sh carrier-timeout  the carrier's 408 case: a campaign of its own (ring 45 s, the default 2 h NO_ANSWER interval) whose callee rings, then answers 408 after 25 s (#576)
#   deploy/e2e/e2e.sh callerfirst  the caller-first case: AI outbound calls on flows with global.isCallerFirst to callees that greet at 800 ms, at 2.6 s, never, and late, plus a flow with callerFirstWaitMs 1000 (#594, #603)
#   deploy/e2e/e2e.sh assistant  the call assistant that plays the customer: a Chinese campaign whose scripted callee repeats a question word for word, and a control that rewords it (#743)
#   deploy/e2e/e2e.sh greeting-cut  the greeting-cut case: AI outbound calls whose callee says "喂" over the opening, on an engine that cuts by itself (gateway, the mock in VAD mode), and words and silence as controls (#596)
#   deploy/e2e/e2e.sh conversation  the conversation case: one AI outbound call whose callee's turns follow the bot, on gateway and the mock in VAD mode (#853)
#   deploy/e2e/e2e.sh transcriptlag  the late-transcript case: the mock completes the caller's transcription 500 ms after the tool call it caused; the caller line is marked and keeps its speaking time (#587)
#   deploy/e2e/e2e.sh multi-up    the two-instance overlay: two aicc and two switches, one database, S3 recordings
#   deploy/e2e/e2e.sh multi-smoke run the smoke against instance 1 and instance 2 of the overlay
#   deploy/e2e/e2e.sh multi-start-together  start both instances together on an empty database and check the startup lock and refusals
#   deploy/e2e/e2e.sh multi-kill  kill instance 2 while instance 1 has a call up, restart it, and check the post-call reset boundary
#   deploy/e2e/e2e.sh multi-campaign [case]  run the #982 campaign-ownership cases on the overlay (all when no case is named)
#   deploy/e2e/e2e.sh multi-waiting  run the #984 cases on the overlay: each instance's waiting line, and a resume point of the other instance
#   deploy/e2e/e2e.sh multi-queues  the #985 cases on the overlay: a queue written through instance 1 reaches switch 2 when POST /queues/reload is called on instance 2; and the #1000 cases: a queue disabled through instance 2 under its waiting caller
#   deploy/e2e/e2e.sh multi-agents  the #983 cases on the overlay: an agent signed in, changed and signed out through either instance reads the same on both
#   deploy/e2e/e2e.sh multi-hold  the #980 cases on the overlay: an agent in a queue call on switch 1 is not offered a second call after switch 2 loads mod_callcenter
#   deploy/e2e/e2e.sh down    collect logs, remove containers, volumes, network
#   deploy/e2e/e2e.sh config  print the resolved compose configuration
#
# E2E_OUTBOUND_DIAL_FORM (E164, E164_NO_PLUS or NATIONAL; default E164) is the
# application's AICC_OUTBOUND_DIAL_FORM and picks the simulator's scenario file.
# `up` fixes it for the environment: every later command uses the form `up`
# recorded, and refuses a different explicit value (README.md, "Dial forms").
#
# COMPOSE_PROJECT_NAME picks the project (default: derived from this checkout's
# path, so two worktrees get two environments). E2E_NET_PREFIX picks the /24
# (default: derived from the project name, 10.64-127.x.y).
set -eEuo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
E2E="$ROOT/deploy/e2e"

h="$(printf '%s' "$ROOT" | cksum | cut -d' ' -f1)"
PROJECT="${COMPOSE_PROJECT_NAME:-aice2e-$h}"
if [ -n "${COMPOSE_PROJECT_NAME:-}" ]; then h="$(printf '%s' "$PROJECT" | cksum | cut -d' ' -f1)"; fi
NET="${E2E_NET_PREFIX:-10.$((64 + h % 64)).$(((h / 64) % 256))}"

WORK="$ROOT/bin/e2e/$PROJECT"
RUN="$WORK/run"
TOOLS="$WORK/tools"
APP_IP="$NET.10"; FS_IP="$NET.11"; MOCK_IP="$NET.12"; CALLEE_IP="$NET.13"
APP2_IP="$NET.14"; FS2_IP="$NET.15"
MULTI_OVERLAY=docker-compose.multi.yml
# Set by commands that use the two-instance overlay; empty for the plain
# environment, so make e2e-up and make e2e-smoke keep their configuration.
COMPOSE_OVERLAY=""
TO_NUMBER=13800000001
# The called-number prefix of the one gateway (destination-prefix, #531): the
# simulator expects it on every INVITE and the smoke checks it never reaches
# the application's records. Lower case, letters and digits mixed; the value
# is defined here and nowhere else.
CALLED_PREFIX=a1b2cc
# The dial form the environment was started with, written by `up` and removed
# by `down`.
FORM_FILE="$WORK/dial-form"
DIAL_FORM=E164
SCENARIO_FILE=scenario.json

# The application's bot capacity, overflow hold and bot RTP range for its next
# start; empty is the application's default. Only cmd_capacity changes them,
# and nothing from the caller's shell reaches them.
APP_BOT_MAX_CALLS=""; APP_BOT_INBOUND_RESERVE=""; APP_OVERFLOW_HOLD=""
APP_BOT_RTP_PORT_LOW=""; APP_BOT_RTP_PORT_HIGH=""
# The cross-campaign frequency window for the application's next start; empty
# is the environment's 0 (off). Only cmd_frequency sets it.
APP_FREQUENCY_WINDOW=""
# The daily dial cap per number for the application's next start; empty is
# the environment's 0 (off). Only cmd_dailycap sets it.
APP_DAILY_CAP=""
# The carrier-refusal breaker's count for the application's next start; empty
# is the application's default. Only cmd_refusedrun and cmd_multi_campaign's
# breaker case set it.
APP_REFUSAL_BREAKER=""

# The application's provider profile and the mock provider's mode for their
# next start; empty is the environment's openai and scenario mode. Only
# cmd_greeting_cut and cmd_conversation set them.
APP_PROVIDER=""; MOCK_MODE=""

# Post-call transcription on instance 2 for its next start in the multi
# overlay; empty is off. Only cmd_multi_kill's boundary case sets them.
APP2_POSTCALL_ENABLED=""; APP2_POSTCALL_ENDPOINT=""; APP2_ALIYUN_KEY=""

# The multi overlay's instance 1 id; empty starts it without one for the
# turning-ids-on case (#982). The overlay's default is sw1.
MULTI_AICC1_ID="sw1"
# The log line count of instance 1 taken before a case kills it, so the
# post-restart lines can be checked (#982).
MULTI_AICC1_LOG_BEFORE=0

# Compose runs with a scrubbed environment: nothing from the caller's shell
# (provider keys, AICC_* settings, a stray .env) can reach an interpolation.
# Only the Docker client's own variables and the harness's are passed.
compose() {
  local files=(-f "$ROOT/deploy/docker-compose.yml" -f "$E2E/docker-compose.yml")
  if [ -n "$COMPOSE_OVERLAY" ]; then files+=(-f "$E2E/$COMPOSE_OVERLAY"); fi
  env -i PATH="$PATH" HOME="$HOME" \
    ${DOCKER_HOST:+DOCKER_HOST="$DOCKER_HOST"} ${DOCKER_CONTEXT:+DOCKER_CONTEXT="$DOCKER_CONTEXT"} \
    ${DOCKER_CONFIG:+DOCKER_CONFIG="$DOCKER_CONFIG"} ${AICC_FS_IMAGE:+AICC_FS_IMAGE="$AICC_FS_IMAGE"} \
    E2E_PROJECT="$PROJECT" E2E_RUN_DIR="$RUN" E2E_SUBNET="$NET.0/24" \
    E2E_APP_IP="$APP_IP" E2E_FS_IP="$FS_IP" E2E_MOCK_IP="$MOCK_IP" E2E_CALLEESIM_IP="$CALLEE_IP" \
    E2E_APP2_IP="$APP2_IP" E2E_FS2_IP="$FS2_IP" \
    E2E_UID="$(id -u)" E2E_GID="$(id -g)" FS_EXTERNAL_IP="$FS_IP" \
    E2E_AICC1_INSTANCE_ID="$MULTI_AICC1_ID" \
    ${E2E_OUTBOUND_ENDPOINT:+E2E_OUTBOUND_ENDPOINT="$E2E_OUTBOUND_ENDPOINT"} \
    E2E_OUTBOUND_DIAL_FORM="$DIAL_FORM" E2E_SCENARIO_FILE="$SCENARIO_FILE" E2E_CALLED_PREFIX="$CALLED_PREFIX" \
    E2E_BOT_MAX_CALLS="$APP_BOT_MAX_CALLS" E2E_BOT_INBOUND_RESERVE="$APP_BOT_INBOUND_RESERVE" \
    E2E_OVERFLOW_HOLD="$APP_OVERFLOW_HOLD" \
    E2E_BOT_RTP_PORT_LOW="$APP_BOT_RTP_PORT_LOW" E2E_BOT_RTP_PORT_HIGH="$APP_BOT_RTP_PORT_HIGH" \
    E2E_CAMPAIGN_FREQUENCY_WINDOW="$APP_FREQUENCY_WINDOW" \
    E2E_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY="$APP_DAILY_CAP" \
    E2E_CARRIER_REFUSAL_BREAKER_COUNT="$APP_REFUSAL_BREAKER" \
    E2E_PROVIDER="$APP_PROVIDER" E2E_MOCK_MODE="$MOCK_MODE" \
    E2E_AICC2_POSTCALL_ENABLED="$APP2_POSTCALL_ENABLED" \
    E2E_AICC2_POSTCALL_ENDPOINT="$APP2_POSTCALL_ENDPOINT" \
    E2E_AICC2_ALIYUN_API_KEY="$APP2_ALIYUN_KEY" \
    docker compose -p "$PROJECT" --project-directory "$ROOT/deploy" \
    --env-file "$E2E/e2e.env" "${files[@]}" "$@"
}

# resolve_dial_form sets DIAL_FORM and SCENARIO_FILE. The caller's
# E2E_OUTBOUND_DIAL_FORM must be a form (empty is unset); `up` and `multi-up`
# take it (E164 when unset), every other command takes the form `up` recorded
# and refuses a different explicit one, since the application was started in the
# recorded form and the scenario file the simulator mounted follows it. `down`
# never refuses: it has to be able to clean up whatever is there.
resolve_dial_form() {
  local cmd="$1" want="${E2E_OUTBOUND_DIAL_FORM:-}" rec=""
  case "$want" in
    ""|E164|E164_NO_PLUS|NATIONAL) ;;
    *) echo "E2E_OUTBOUND_DIAL_FORM must be one of E164, E164_NO_PLUS, NATIONAL, got \"$want\"" >&2; exit 2 ;;
  esac
  [ ! -f "$FORM_FILE" ] || rec="$(cat "$FORM_FILE")"
  case "$rec" in
    ""|E164|E164_NO_PLUS|NATIONAL) ;;
    *) echo "$FORM_FILE holds \"$rec\", not a dial form; run: make e2e-down" >&2; exit 1 ;;
  esac
  if [ "$cmd" = up ] || [ "$cmd" = multi-up ] || [ -z "$rec" ]; then
    DIAL_FORM="${want:-E164}"
  else
    if [ -n "$want" ] && [ "$want" != "$rec" ] && [ "$cmd" != down ]; then
      echo "E2E_OUTBOUND_DIAL_FORM=$want, but the environment is up with $rec; run: make e2e-down, then start it again with the form you want" >&2
      exit 2
    fi
    DIAL_FORM="$rec"
  fi
  if [ "$DIAL_FORM" = E164 ]; then SCENARIO_FILE=scenario.json; else SCENARIO_FILE="scenario.$DIAL_FORM.json"; fi
}

env_value() { sed -n "s/^$1=//p" "$E2E/e2e.env"; }
say() { printf '[e2e] %s\n' "$*" >&2; }

daemon_arch() {
  case "$(docker info --format '{{.Architecture}}')" in
    aarch64|arm64) echo arm64 ;;
    x86_64|amd64) echo amd64 ;;
    *) echo "unsupported daemon architecture" >&2; exit 1 ;;
  esac
}

build_tools() {
  local arch; arch="$(daemon_arch)"
  mkdir -p "$TOOLS"
  say "building the harness binaries for linux/$arch"
  for cmd in aicc-calleesim aicc-mockprovider aicc-e2e; do
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags '-s -w' -o "$TOOLS/$cmd" "./cmd/$cmd")
  done
  # The campaign tests are Go tests under the build tag e2e, compiled into a
  # static test binary that runs inside the network like the smoke driver.
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go test -c -tags e2e -trimpath -ldflags '-s -w' -o "$TOOLS/aicc-e2e-campaign.test" ./internal/e2e)
  docker build -q -t "aicc-e2e-tools:$PROJECT" -f "$E2E/Dockerfile.tools" "$TOOLS" >/dev/null
  # The guard runs on the host, before anything starts.
  (cd "$ROOT" && go build -o "$WORK/aicc-e2e-host" ./cmd/aicc-e2e)
}

# render writes the resolved configuration and the one gateway file, then
# refuses to go on when the configuration is not the isolated environment.
render() {
  mkdir -p "$RUN"
  sed -e "s/@CALLEESIM_IP@/$CALLEE_IP/" -e "s/@CALLED_PREFIX@/$CALLED_PREFIX/" "$E2E/calleesim-gateway.xml.in" > "$RUN/e2e_calleesim.xml"
  compose config --format json > "$RUN/compose.json"
  "$WORK/aicc-e2e-host" guard -compose-config "$RUN/compose.json" >&2
}

collect_logs() {
  mkdir -p "$RUN/logs"
  local svc
  for svc in aicc aicc2 freeswitch freeswitch2 calleesim mockprovider postgres lua-role seaweedfs; do
    compose logs --no-color --timestamps "$svc" > "$RUN/logs/$svc.log" 2>&1 || true
  done
  compose exec -T freeswitch fs_cli -p "$(env_value ESL_PASSWORD)" -P 18021 -x 'sofia status' > "$RUN/logs/sofia-status.txt" 2>&1 || true
  compose exec -T freeswitch2 fs_cli -p "$(env_value ESL_PASSWORD)" -P 18021 -x 'sofia status' > "$RUN/logs/sofia-status-2.txt" 2>&1 || true
  # The switch's own log file prefixes each line of a call with its channel
  # uuid (the leg id), which the console output does not: the failure bundles
  # are sliced from it.
  compose exec -T freeswitch cat /usr/local/freeswitch/log/freeswitch.log > "$RUN/logs/freeswitch-file.log" 2>/dev/null || true
  compose exec -T freeswitch2 cat /usr/local/freeswitch/log/freeswitch.log > "$RUN/logs/freeswitch2-file.log" 2>/dev/null || true
}

# slice_bundles copies, into every failure bundle of a campaign run, the lines
# of the application log and the switch log that name one of the bundle's ids
# (call id, leg id, SIP Call-ID; ids.txt, written by the driver).
slice_bundles() {
  local ids dir
  for ids in "$1"/bundles/*/ids.txt; do
    [ -f "$ids" ] || continue
    dir="$(dirname "$ids")"
    grep -F -f "$ids" "$RUN/logs/aicc.log" > "$dir/aicc.log" 2>/dev/null || true
    grep -F -f "$ids" "$RUN/logs/freeswitch-file.log" > "$dir/freeswitch.log" 2>/dev/null || true
  done
}

cmd_up() {
  build_tools
  say "project $PROJECT, network $NET.0/24, dial form $DIAL_FORM (scenario $SCENARIO_FILE)"
  # Refuse first, before anything of a running environment is touched.
  render
  compose down -v --remove-orphans >&2
  rm -rf "$RUN"
  render
  # From here the environment is in this form, whatever happens next.
  mkdir -p "$WORK"
  printf '%s\n' "$DIAL_FORM" > "$FORM_FILE"
  # A start that fails leaves its logs in the run directory.
  trap 'collect_logs' ERR
  say "building the application from this tree"
  local t0=$SECONDS
  compose build aicc >&2
  say "application build took $((SECONDS - t0)) s"
  say "starting"
  compose up -d --wait --wait-timeout 300 postgres lua-role aicc freeswitch mockprovider calleesim >&2
  compose exec -T aicc /usr/local/bin/aicc useradd -username admin -password "$(env_value E2E_PASSWORD)" -role ADMIN >&2
  say "up. Run directory: $RUN"
}

# smoke_instance runs the smoke against one application service at its own
# address and switch. suffix names the result directory (empty keeps the plain
# environment's smoke-<time> name).
smoke_instance() {
  local svc="$1" api_ip="$2" fs_ip="$3" suffix="$4" id out
  [ -n "$(compose ps -q "$svc" 2>/dev/null)" ] || { say "$svc is not up; run the environment's up target"; exit 1; }
  id="smoke-$(date -u +%Y%m%dT%H%M%SZ)${suffix:+-$suffix}"
  out="/run/e2e/$id"
  if compose run --rm -T --no-deps driver smoke \
      -api "http://$api_ip:8080" -ready "http://$api_ip:9090/readyz" \
      -calleesim "http://$CALLEE_IP:8771" -esl "$fs_ip:18021" \
      -compose-config /run/e2e/compose.json -username admin \
      -flow /etc/e2e/flow.json -to "$TO_NUMBER" -called-prefix "$CALLED_PREFIX" -out "$out" >&2; then
    cat "$RUN/$id/smoke.json"
    say "smoke passed${suffix:+ on instance $suffix}. Results: $RUN/$id"
  else
    local rc=$?
    collect_logs
    [ -f "$RUN/$id/smoke.json" ] && cat "$RUN/$id/smoke.json"
    say "smoke${suffix:+ on instance $suffix} FAILED. Results and logs: $RUN"
    exit "$rc"
  fi
}

cmd_smoke() {
  render
  smoke_instance aicc "$APP_IP" "$FS_IP" ""
}

cmd_campaign() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  render
  local id out t0=$SECONDS
  id="campaign-$(date -u +%Y%m%dT%H%M%SZ)"
  out="/run/e2e/$id"
  # The simulator answers a number's n-th INVITE with the n-th behaviour of
  # its scenario, counting from its start, so a case whose attempts behave
  # differently (C04: busy, then answered) needs one that has not seen the
  # number yet. The driver waits for it and refuses a simulator that has.
  compose restart calleesim >&2
  if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestCampaigns$' -test.timeout 20m \
      -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
      -e2e.metrics "http://$APP_IP:9090/metrics" \
      -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
      -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
      -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
      -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "$out" >&2; then
    [ -f "$RUN/$id/probes.md" ] && cat "$RUN/$id/probes.md"
    say "campaign tests passed in $((SECONDS - t0)) s. Results: $RUN/$id"
  else
    local rc=$?
    collect_logs
    slice_bundles "$RUN/$id"
    [ -f "$RUN/$id/probes.md" ] && cat "$RUN/$id/probes.md"
    say "campaign tests FAILED after $((SECONDS - t0)) s. Report, bundles and logs: $RUN"
    exit "$rc"
  fi
}

# restart_app recreates the application with the APP_* settings in effect, so
# a scenario runs in an application start of its own. The configuration is
# rendered (and refused by the guard) first: the driver checks the scenario's
# settings in that same file. Every step's failure is returned: callers run it
# under `if` or `||`, where `set -e` does not stop a function.
restart_app() {
  render || return 1
  local t=$SECONDS
  compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc >&2 || return 1
  say "application restarted for $1 in $((SECONDS - t)) s (AICC_BOT_MAX_CALLS='$APP_BOT_MAX_CALLS' AICC_BOT_INBOUND_RESERVE='$APP_BOT_INBOUND_RESERVE' AICC_OVERFLOW_HOLD='$APP_OVERFLOW_HOLD' AICC_BOT_RTP_PORT_LOW='$APP_BOT_RTP_PORT_LOW' AICC_BOT_RTP_PORT_HIGH='$APP_BOT_RTP_PORT_HIGH')"
}

run_capacity() {
  local sc="$1" dir="$2" t=$SECONDS
  if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestCapacity$' -test.timeout 10m -e2e.capacity "$sc" \
      -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
      -e2e.metrics "http://$APP_IP:9090/metrics" \
      -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
      -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
      -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
      -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$dir/$sc" >&2; then
    say "$sc passed in $((SECONDS - t)) s"
  else
    say "$sc FAILED after $((SECONDS - t)) s"
    return 1
  fi
}

# judge_switch_log is K3's second half. The switch's log is in its container,
# so it is copied out and the test binary judges it against the probes the run
# wrote into its report (the lines of each refused call's leg).
judge_switch_log() {
  local dir="$1" t=$SECONDS
  collect_logs
  if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestRefusalSwitchLog$' -test.timeout 2m \
      -e2e.out "/run/e2e/$dir/K3" -e2e.switchlog /run/e2e/logs/freeswitch-file.log >&2; then
    say "K3 switch log checks passed in $((SECONDS - t)) s"
  else
    say "K3 switch log checks FAILED after $((SECONDS - t)) s"
    return 1
  fi
}

cmd_capacity() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  local id rc=0 sc t0=$SECONDS
  id="capacity-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator counts a number's INVITEs from its start.
  compose restart calleesim >&2
  # K1 lowers the bot capacity, K2 keeps the defaults and K3 narrows the bot's
  # RTP range to one pair; each gets an application start of its own, and the
  # application is recreated on the defaults last, as e2e.sh up started it.
  for sc in K1 K2 K3; do
    APP_BOT_MAX_CALLS=""; APP_BOT_INBOUND_RESERVE=""; APP_OVERFLOW_HOLD=""
    APP_BOT_RTP_PORT_LOW=""; APP_BOT_RTP_PORT_HIGH=""
    case "$sc" in
      K1) APP_BOT_MAX_CALLS=3; APP_BOT_INBOUND_RESERVE=0; APP_OVERFLOW_HOLD=1500ms ;;
      K2) ;;
      K3) APP_BOT_RTP_PORT_LOW=26000; APP_BOT_RTP_PORT_HIGH=26001 ;;
    esac
    if ! restart_app "$sc"; then rc=1; break; fi
    run_capacity "$sc" "$id" || rc=1
    if [ "$sc" = K3 ] && [ -f "$RUN/$id/K3/report.json" ]; then judge_switch_log "$id" || rc=1; fi
  done
  if [ -n "$APP_BOT_MAX_CALLS$APP_BOT_INBOUND_RESERVE$APP_OVERFLOW_HOLD$APP_BOT_RTP_PORT_LOW$APP_BOT_RTP_PORT_HIGH" ]; then
    APP_BOT_MAX_CALLS=""; APP_BOT_INBOUND_RESERVE=""; APP_OVERFLOW_HOLD=""
    APP_BOT_RTP_PORT_LOW=""; APP_BOT_RTP_PORT_HIGH=""
    restart_app defaults || rc=1
  fi
  for sc in K1 K2 K3; do
    if [ -f "$RUN/$id/$sc/capacity.md" ]; then cat "$RUN/$id/$sc/capacity.md"; fi
  done
  if [ "$rc" -ne 0 ]; then
    collect_logs
    say "capacity tests FAILED after $((SECONDS - t0)) s. Reports and logs: $RUN"
    exit 1
  fi
  say "capacity tests passed in $((SECONDS - t0)) s. Results: $RUN/$id"
}

cmd_frequency() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  local id rc=0 t0=$SECONDS
  id="frequency-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator answers a number's n-th INVITE with the
  # n-th behaviour, counted from its start.
  compose restart calleesim >&2
  APP_FREQUENCY_WINDOW=24h
  if restart_app frequency; then
    if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
        -test.v -test.run '^TestFrequency$' -test.timeout 15m \
        -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
        -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
        -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
        -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
        -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2; then
      say "frequency case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
    else
      rc=1
    fi
  else
    rc=1
  fi
  # The application goes back to the window of the environment (off), so the
  # other cases are never held by the numbers this one touched.
  APP_FREQUENCY_WINDOW=""
  restart_app defaults || rc=1
  if [ "$rc" -ne 0 ]; then
    collect_logs
    say "frequency case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
}

cmd_dailycap() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  local id rc=0 t0=$SECONDS
  id="dailycap-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator answers a number's n-th INVITE with the
  # n-th behaviour, counted from its start.
  compose restart calleesim >&2
  APP_DAILY_CAP=3
  if restart_app dailycap; then
    if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
        -test.v -test.run '^TestDailyCap$' -test.timeout 15m \
        -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
        -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
        -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
        -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
        -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2; then
      say "dailycap case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
    else
      rc=1
    fi
  else
    rc=1
  fi
  # The application goes back to the environment's cap (off), so the other
  # cases are never held by the numbers this one dialled.
  APP_DAILY_CAP=""
  restart_app defaults || rc=1
  if [ "$rc" -ne 0 ]; then
    collect_logs
    say "dailycap case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
}

cmd_refusedrun() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  local id rc=0 t0=$SECONDS
  id="refusedrun-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator answers a number's n-th INVITE with the
  # n-th behaviour, counted from its start.
  compose restart calleesim >&2
  APP_REFUSAL_BREAKER=3
  if restart_app refusedrun; then
    if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
        -test.v -test.run '^TestRefusedRun$' -test.timeout 12m \
        -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
        -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
        -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
        -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
        -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2; then
      say "refusedrun case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
    else
      rc=1
    fi
  else
    rc=1
  fi
  # The application goes back to its default breaker count.
  APP_REFUSAL_BREAKER=""
  restart_app defaults || rc=1
  if [ "$rc" -ne 0 ]; then
    collect_logs
    say "refusedrun case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
}

cmd_carrier_timeout() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  render
  local id t0=$SECONDS
  id="carrier-timeout-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator answers a number's n-th INVITE with the n-th
  # behaviour, counted from its start, and the driver refuses one that has
  # seen the number.
  compose restart calleesim >&2
  if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestCarrierTimeout$' -test.timeout 10m \
      -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
      -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
      -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
      -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
      -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2; then
    say "carrier-timeout case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
  else
    local rc=$?
    collect_logs
    say "carrier-timeout case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit "$rc"
  fi
}

cmd_callerfirst() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  render
  local id t0=$SECONDS
  id="callerfirst-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the driver reads the simulator's dialogs from its own
  # start on, and wants no session of the mock provider still open.
  compose restart calleesim >&2
  if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestCallerFirst$' -test.timeout 10m \
      -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
      -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
      -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
      -e2e.scenario /etc/e2e/scenario.json \
      -e2e.flow /etc/e2e/flow.callerfirst.json -e2e.flow-wait /etc/e2e/flow.callerfirstwait.json \
      -e2e.username admin -e2e.out "/run/e2e/$id" >&2; then
    say "caller-first case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
  else
    local rc=$?
    collect_logs
    say "caller-first case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit "$rc"
  fi
}

cmd_assistant() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  render
  local id t0=$SECONDS
  id="assistant-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator answers a number's n-th INVITE with the n-th
  # behaviour, counted from its start, and the driver refuses one that has
  # seen the numbers.
  compose restart calleesim >&2
  local rc=0
  compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestAssistant$' -test.timeout 10m \
      -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
      -e2e.metrics "http://$APP_IP:9090/metrics" \
      -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
      -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
      -e2e.scenario /etc/e2e/scenario.json -e2e.provider-scenario /etc/e2e/provider-scenario.json \
      -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2 || rc=$?
  # The application's own account of the recognition, which the driver, on
  # the API alone, cannot read: printed, not asserted.
  say "the application's log lines of the recognition and the ending:"
  compose logs --no-color aicc 2>/dev/null | grep -F -e 'a call assistant playing the customer' -e 'lead withdrawn' >&2 || say "(none)"
  if [ "$rc" -eq 0 ]; then
    say "assistant case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
  else
    collect_logs
    say "assistant case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit "$rc"
  fi
}

cmd_transcriptlag() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  render
  local id t0=$SECONDS
  id="transcriptlag-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the simulator answers a number's n-th INVITE with the n-th
  # behaviour, counted from its start, and the driver refuses one that has
  # seen the number.
  compose restart calleesim >&2
  if compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestTranscriptLag$' -test.timeout 10m \
      -e2e.api "http://$APP_IP:8080" -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
      -e2e.scenario /etc/e2e/scenario.json \
      -e2e.flow /etc/e2e/flow.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2; then
    say "transcript-lag case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
  else
    local rc=$?
    collect_logs
    say "transcript-lag case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit "$rc"
  fi
}

cmd_greeting_cut() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  local id rc=0 t0=$SECONDS
  id="greeting-cut-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the driver reads the simulator's dialogs from its own
  # start on. The application restarts as gateway, and the mock in VAD mode
  # with its utterance queue from the first.
  compose restart calleesim >&2
  APP_PROVIDER=gateway; MOCK_MODE=-vad=/etc/e2e/provider-vad.json
  if restart_app greeting-cut && compose up -d --no-deps --force-recreate --wait mockprovider >&2; then
    compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
        -test.v -test.run '^TestGreetingCut$' -test.timeout 10m \
        -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
        -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
        -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
        -e2e.scenario /etc/e2e/scenario.json \
        -e2e.flow /etc/e2e/flow.greetingcut.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2 || rc=1
  else
    rc=1
  fi
  # The logs now: the restarts below replace the containers that hold them.
  [ "$rc" -eq 0 ] || collect_logs
  # Back to openai and scenario mode, which every other case runs on.
  APP_PROVIDER=""; MOCK_MODE=""
  restart_app defaults || rc=1
  compose up -d --no-deps --force-recreate --wait mockprovider >&2 || rc=1
  if [ "$rc" -ne 0 ]; then
    say "greeting-cut case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
  say "greeting-cut case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
}

cmd_conversation() {
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the environment is not up; run: make e2e-up"; exit 1; }
  local id rc=0 t0=$SECONDS
  id="conversation-$(date -u +%Y%m%dT%H%M%SZ)"
  # A fresh record: the driver reads the simulator's dialogs from its own
  # start on. The application restarts as gateway, and the mock in VAD mode
  # with the conversation script's utterance queue from the first.
  compose restart calleesim >&2
  APP_PROVIDER=gateway; MOCK_MODE=-vad=/etc/e2e/provider-vad.conversation.json
  if restart_app conversation && compose up -d --no-deps --force-recreate --wait mockprovider >&2; then
    compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
        -test.v -test.run '^TestConversation$' -test.timeout 10m \
        -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
        -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
        -e2e.esl "$FS_IP:18021" -e2e.compose-config /run/e2e/compose.json \
        -e2e.scenario /etc/e2e/scenario.json \
        -e2e.flow /etc/e2e/flow.greetingcut.json -e2e.username admin -e2e.out "/run/e2e/$id" >&2 || rc=1
  else
    rc=1
  fi
  # The logs now: the restarts below replace the containers that hold them.
  [ "$rc" -eq 0 ] || collect_logs
  # Back to openai and scenario mode, which every other case runs on.
  APP_PROVIDER=""; MOCK_MODE=""
  restart_app defaults || rc=1
  compose up -d --no-deps --force-recreate --wait mockprovider >&2 || rc=1
  if [ "$rc" -ne 0 ]; then
    say "conversation case FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
  say "conversation case passed in $((SECONDS - t0)) s. Results: $RUN/$id"
}

wait_ready() {
  local ip="$1" label="$2" attempt=0
  until compose exec -T seaweedfs wget -q -O /dev/null "http://$ip:9090/readyz" >/dev/null 2>&1; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 120 ]; then
      say "$label did not become ready in 120s"
      return 1
    fi
    sleep 1
  done
}

# wait_switch_up waits until a switch's ESL answers status UP.
wait_switch_up() {
  local svc="$1" i=0
  until compose exec -T "$svc" fs_cli -p "$(env_value ESL_PASSWORD)" -P 18021 -x 'status' 2>/dev/null | grep -q '^UP'; do
    i=$((i + 1))
    if [ "$i" -ge 120 ]; then
      say "$svc did not come up in 120s"
      return 1
    fi
    sleep 1
  done
}

# switch_image prints one switch service's resolved image from the rendered
# compose.json. Both switches extend the base freeswitch service, so this also
# checks they share one image.
switch_image() {
  awk -v key="    \"$1\": {" '
    $0 == key { inside = 1; next }
    inside && /^    "/ { exit }
    inside && /"image":/ {
      line = $0
      sub(/^.*"image": "/, "", line)
      sub(/".*$/, "", line)
      print line
      exit
    }
  ' "$RUN/compose.json"
}

# check_multi_switch_image refuses an image whose entrypoint does not understand
# FS_CALLCENTER_INSTANCE_ID. v0.9.9 ignores it without a message, so both
# switches would run as single_box; the first release with support is v0.9.10
# (#922). The probe has no database, so its DSNs are not pgsql:// ones, which
# the entrypoint would try to log in with (#1081).
check_multi_switch_image() {
  local one two probe
  one="$(switch_image freeswitch)"
  two="$(switch_image freeswitch2)"
  if [ -z "$one" ] || [ "$one" != "$two" ]; then
    say "the two switches must use one image, got freeswitch='$one' and freeswitch2='$two'"
    return 1
  fi
  if ! probe="$(docker run --rm --network none --entrypoint /bin/bash \
      -e AICC_LUA_DSN=unchecked \
      -e AICC_CC_DSN=unchecked \
      -e FS_CALLCENTER_INSTANCE_ID=probe \
      "$one" -c '/usr/local/bin/docker-entrypoint.sh true >/dev/null 2>&1 && grep -Fq "<param name=\"cc-instance-id\" value=\"probe\"/>" /usr/local/freeswitch/conf/autoload_configs/callcenter.conf.xml' 2>&1)"; then
    say "switch image $one does not support FS_CALLCENTER_INSTANCE_ID (or could not be run); both switches inherit it from deploy/docker-compose.yml. Images before v0.9.10 do not: pass v0.9.10 or later as AICC_FS_IMAGE, or build the switch from this tree (for example: make fs-image; AICC_FS_IMAGE=aicc-freeswitch:dev make e2e-multi-up)"
    [ -z "$probe" ] || printf '%s\n' "$probe" >&2
    return 1
  fi
}

# effective_switch_cc_instance_id prints the cc-instance-id from the callcenter
# configuration the switch's XML handler renders now. An image without support
# leaves it out, and mod_callcenter runs as single_box.
effective_switch_cc_instance_id() {
  compose exec -T "$1" fs_cli -p "$(env_value ESL_PASSWORD)" -P 18021 \
    -x 'xml_locate configuration configuration name callcenter.conf' 2>/dev/null |
    sed -n 's/.*<param name="cc-instance-id" value="\([^"]*\)".*/\1/p' | head -n1
}

check_multi_switch_instance_ids() {
  local one two
  one="$(effective_switch_cc_instance_id freeswitch || true)"
  two="$(effective_switch_cc_instance_id freeswitch2 || true)"
  if [ "$one" != sw1 ] || [ "$two" != sw2 ]; then
    say "switches do not have their own effective cc-instance-id: freeswitch='$one' (want sw1), freeswitch2='$two' (want sw2); the switch image must support FS_CALLCENTER_INSTANCE_ID"
    return 1
  fi
  say "switch effective cc-instance-id: freeswitch=$one, freeswitch2=$two"
}

# generate_multi_scenario writes the deterministic 5,000-number #982
# scenario, merged with deploy/e2e/scenario.json, into the run directory the
# overlay mounts over /etc/e2e/scenario.json.
generate_multi_scenario() {
  mkdir -p "$RUN"
  (cd "$ROOT" && go run ./internal/e2e/scengen -base deploy/e2e/scenario.json -out "$RUN/multi-scenario.json") >&2
}

cmd_multi_up() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  build_tools
  say "project $PROJECT, network $NET.0/24, dial form $DIAL_FORM (scenario $SCENARIO_FILE), two-instance overlay"
  render
  check_multi_switch_image || exit 1
  compose down -v --remove-orphans >&2
  rm -rf "$RUN"
  render
  mkdir -p "$WORK"
  printf '%s\n' "$DIAL_FORM" > "$FORM_FILE"
  trap 'collect_logs' ERR
  generate_multi_scenario
  say "building the application from this tree"
  local t0=$SECONDS
  compose build aicc >&2
  say "application build took $((SECONDS - t0)) s"
  say "starting both instances"
  compose up -d --wait --wait-timeout 300 postgres lua-role seaweedfs aicc aicc2 freeswitch freeswitch2 mockprovider calleesim >&2
  wait_ready "$APP_IP" "aicc (sw1)" || { collect_logs; exit 1; }
  wait_ready "$APP2_IP" "aicc2 (sw2)" || { collect_logs; exit 1; }
  check_multi_switch_instance_ids || { collect_logs; exit 1; }
  compose exec -T aicc /usr/local/bin/aicc useradd -username admin -password "$(env_value E2E_PASSWORD)" -role ADMIN >&2
  say "multi up. Run directory: $RUN"
}

cmd_multi_smoke() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  render
  check_multi_switch_instance_ids || { collect_logs; exit 1; }
  smoke_instance aicc "$APP_IP" "$FS_IP" 1
  smoke_instance aicc2 "$APP2_IP" "$FS2_IP" 2
}

refuse_third_instance() {
  local id="$1" out
  # A plain one-off container on the project network, not compose run on aicc:
  # the aicc service has a fixed address that is already taken.
  if out="$(docker run --rm --network "${PROJECT}_default" \
      -e "AICC_DATABASE_URL=host=postgres port=5432 dbname=aicc user=aicc password='$(env_value POSTGRES_PASSWORD)' sslmode=disable" \
      -e "AICC_RECORDING_BACKEND=S3" \
      -e "AICC_S3_ENDPOINT=seaweedfs:8333" \
      -e "AICC_INSTANCE_ID=$id" \
      "aicc-e2e:$PROJECT" 2>&1)"; then
    say "a third aicc with AICC_INSTANCE_ID='$id' started while sw2 was running"
    exit 1
  fi
  if ! grep -q 'another aicc instance is already running' <<<"$out"; then
    say "a third aicc with AICC_INSTANCE_ID='$id' was refused without the instance lock message: $out"
    exit 1
  fi
  if [ -n "$id" ] && ! grep -q "$id" <<<"$out"; then
    say "the refusal for AICC_INSTANCE_ID='$id' does not name the id: $out"
    exit 1
  fi
  mkdir -p "$RUN/logs"
  printf '%s\n' "$out" > "$RUN/logs/refusal-${id:-noid}.log"
}

cmd_multi_start_together() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  cmd_multi_up
  local log1 log2 applied waiters
  log1="$(compose logs --no-color aicc 2>/dev/null)"
  log2="$(compose logs --no-color aicc2 2>/dev/null)"
  if ! grep -q '"instanceId":"sw1"' <<<"$log1"; then
    say "instance 1's log does not show its id sw1"; exit 1
  fi
  if ! grep -q '"instanceId":"sw2"' <<<"$log2"; then
    say "instance 2's log does not show its id sw2"; exit 1
  fi
  applied="$(printf '%s\n%s\n' "$log1" "$log2" | grep -c 'applying database migrations' || true)"
  waiters="$(printf '%s\n%s\n' "$log1" "$log2" | grep -c 'waiting for the database startup lock' || true)"
  if [ "$applied" -ne 1 ]; then
    say "want exactly one instance applying the migrations, saw $applied"; exit 1
  fi
  if [ "$waiters" -ne 1 ]; then
    say "want exactly one instance logging that it waited for the startup lock, saw $waiters"; exit 1
  fi
  refuse_third_instance sw2
  refuse_third_instance ""
  say "start-together case passed: both instances ready, each logged its own id, one migrated, the other waited, each switch's effective cc-instance-id matched its pair, and third processes with id sw2 and no id were refused"
}

row_state() {
  compose exec -T postgres psql -U aicc -d aicc -v ON_ERROR_STOP=1 -Atc \
    "SELECT status || ':' || attempts || ':' || started_at::text FROM call_transcriptions WHERE call_id = '$1'" | tr -d '\r'
}

cmd_multi_kill() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  render
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  [ -n "$(compose ps -q aicc2 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  check_multi_switch_instance_ids || { collect_logs; exit 1; }

  local id smoke_out smoke_pid placed_before attempt=0
  id="multi-kill-smoke-$(date -u +%Y%m%dT%H%M%SZ)"
  smoke_out="$RUN/$id.out"
  placed_before="$(compose logs --no-color aicc 2>/dev/null | grep -c 'ai outbound placed' || true)"
  compose run --rm -T --no-deps driver smoke \
      -api "http://$APP_IP:8080" -ready "http://$APP_IP:9090/readyz" \
      -calleesim "http://$CALLEE_IP:8771" -esl "$FS_IP:18021" \
      -compose-config /run/e2e/compose.json -username admin \
      -flow /etc/e2e/flow.json -to "$TO_NUMBER" -called-prefix "$CALLED_PREFIX" \
      -out "/run/e2e/$id" > "$smoke_out" 2>&1 &
  smoke_pid=$!
  until [ "$(compose logs --no-color aicc 2>/dev/null | grep -c 'ai outbound placed' || true)" -gt "$placed_before" ]; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 120 ]; then
      say "instance 1 did not place the call"
      kill "$smoke_pid" 2>/dev/null || true
      exit 1
    fi
    if ! kill -0 "$smoke_pid" 2>/dev/null; then
      say "smoke exited before the call was placed:"; cat "$smoke_out" || true; exit 1
    fi
    sleep 0.25
  done
  # Let the call answer and the bot bridge before killing the other instance.
  sleep 1
  local cid log_lines_before
  cid="$(compose ps -q aicc2)"
  log_lines_before="$(compose logs --no-color aicc 2>/dev/null | wc -l | tr -d ' ')"
  say "killing instance 2 ($cid) while the call on instance 1 is up"
  docker kill -s KILL "$cid" >/dev/null
  compose up -d --no-deps --wait --wait-timeout 180 aicc2 >&2
  wait_ready "$APP2_IP" "aicc2 (sw2) after restart" || { collect_logs; exit 1; }
  if ! wait "$smoke_pid"; then
    cat "$smoke_out" || true
    collect_logs
    say "multi-kill: the call on instance 1 did not end normally"; exit 1
  fi
  if ! grep -q '"passed": true' "$RUN/$id/smoke.json"; then
    cat "$smoke_out" || true
    collect_logs
    say "multi-kill: the smoke on instance 1 failed"; exit 1
  fi
  local newlog
  newlog="$(compose logs --no-color aicc 2>/dev/null | tail -n +$((log_lines_before + 1)))"
  if grep -Eq '"level":"(ERROR|FATAL)"|panic|fatal error' <<<"$newlog"; then
    say "instance 1 logged an error or panic while instance 2 was killed and restarted:"
    grep -E '"level":"(ERROR|FATAL)"|panic|fatal error' <<<"$newlog" >&2 || true
    collect_logs
    exit 1
  fi

  # The post-call reset boundary: a RUNNING row started now belongs to another
  # instance and is untouched when instance 2 restarts with an id.
  local row_id before after
  row_id="$(compose exec -T postgres psql -U aicc -d aicc -v ON_ERROR_STOP=1 -qAtc \
    "INSERT INTO call_transcriptions (call_id, recording_id, run, status, attempts, started_at) VALUES (gen_random_uuid(), gen_random_uuid(), 1, 'RUNNING', 3, now()) RETURNING call_id" | head -n1 | tr -d '\r')"
  before="$(row_state "$row_id")"
  APP2_POSTCALL_ENABLED=true
  APP2_POSTCALL_ENDPOINT="https://$MOCK_IP:9"
  APP2_ALIYUN_KEY=not-a-key
  render
  compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc2 >&2
  if ! wait_ready "$APP2_IP" "aicc2 (sw2) with post-call transcription"; then
    collect_logs; exit 1
  fi
  if ! compose logs --no-color aicc2 2>/dev/null | grep 'post-call transcription enabled' >/dev/null; then
    say "post-call boundary: instance 2 restarted without post-call transcription enabled"
    collect_logs; exit 1
  fi
  after="$(row_state "$row_id")"
  if [ "$before" != "$after" ]; then
    say "post-call boundary: RUNNING row changed from '$before' to '$after'"
    collect_logs; exit 1
  fi
  compose exec -T postgres psql -U aicc -d aicc -v ON_ERROR_STOP=1 -Atc \
    "DELETE FROM call_transcriptions WHERE call_id = '$row_id'" >/dev/null
  APP2_POSTCALL_ENABLED=""; APP2_POSTCALL_ENDPOINT=""; APP2_ALIYUN_KEY=""
  render
  compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc2 >&2
  wait_ready "$APP2_IP" "aicc2 (sw2) restored" || { collect_logs; exit 1; }
  say "multi-kill case passed: instance 2 restarted and served, the call on instance 1 ended with its CDR, instance 1 logged nothing out of order, and the fresh RUNNING transcription row was untouched"
}

# multi_owner_of prints a campaign's owner_instance_id as <NULL> or the id.
multi_owner_of() {
  compose exec -T postgres psql -U aicc -d aicc -v ON_ERROR_STOP=1 -Atc \
    "SELECT coalesce(owner_instance_id, '<NULL>') FROM campaigns WHERE id = '$1'" 2>/dev/null | tr -d '\r' | head -n1
}

# verify_multi_owners checks every campaign owner the driver wrote to
# owners.txt, with psql inside the network.
verify_multi_owners() {
  local dir="$1" f="$RUN/$1/owners.txt" cid want got
  [ -f "$f" ] || return 0
  while IFS=' ' read -r cid want; do
    [ -n "$cid" ] || continue
    got="$(multi_owner_of "$cid")"
    if [ "$got" != "$want" ]; then
      say "campaign $cid has owner '$got', want '$want'"
      return 1
    fi
  done < "$f"
}

# multi_case_action performs one container action the driver asks for through
# its run directory's request/ack files.
multi_case_action() {
  local case="$1" action="$2" dir="$3" cid campid owner
  case "$action" in
    kill-restart-aicc)
      MULTI_AICC1_LOG_BEFORE="$(compose logs --no-color aicc 2>/dev/null | wc -l | tr -d ' ')"
      cid="$(compose ps -q aicc)"
      [ -n "$cid" ] || { say "multi-campaign $case: no aicc container to kill"; return 1; }
      say "multi-campaign $case: docker kill -s KILL aicc ($cid), then start it again"
      docker kill -s KILL "$cid" >/dev/null
      compose up -d --no-deps --wait --wait-timeout 180 aicc >&2 || return 1
      wait_ready "$APP_IP" "aicc (sw1) after crash restart" || return 1
      ;;
    kill-aicc)
      MULTI_AICC1_LOG_BEFORE="$(compose logs --no-color aicc 2>/dev/null | wc -l | tr -d ' ')"
      cid="$(compose ps -q aicc)"
      [ -n "$cid" ] || { say "multi-campaign $case: no aicc container to kill"; return 1; }
      say "multi-campaign $case: docker kill -s KILL aicc ($cid)"
      docker kill -s KILL "$cid" >/dev/null
      ;;
    stop-aicc-start-both)
      [ -f "$RUN/$dir/campaign_id" ] || { say "multi-campaign $case: driver wrote no campaign_id"; return 1; }
      campid="$(tr -d '\r\n' < "$RUN/$dir/campaign_id")"
      owner="$(multi_owner_of "$campid")"
      if [ "$owner" != "<NULL>" ]; then
        say "multi-campaign $case: campaign $campid has owner '$owner' before the id is set, want <NULL>"
        return 1
      fi
      say "multi-campaign $case: campaign $campid has no owner; stopping the id-less aicc and starting both with ids"
      compose stop -t 10 aicc >&2 || return 1
      MULTI_AICC1_ID="sw1"
      render || return 1
      compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc aicc2 >&2 || return 1
      wait_ready "$APP_IP" "aicc (sw1) with ids" || return 1
      wait_ready "$APP2_IP" "aicc2 (sw2) with ids" || return 1
      ;;
    *)
      say "multi-campaign $case: unknown driver action '$action'"
      return 1
      ;;
  esac
}

multi_parse_log_count() {
  local _tag="$1" line="$2" key="$3"
  sed -n "s/.*\"$key\":\([0-9][0-9]*\).*/\1/p" <<<"$line" | head -n1
}

cmd_multi_campaign() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  [ -n "$(compose ps -q postgres 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  render
  generate_multi_scenario
  compose up -d --no-deps --force-recreate --wait --wait-timeout 180 calleesim >&2

  local cases=()
  if [ -n "${2:-}" ]; then
    case "$2" in
      two-campaigns|move|crash-restarted|crash-not-restarted|breaker|turning-ids-on) cases=("$2") ;;
      *) say "unknown multi-campaign case '$2' (want two-campaigns, move, crash-restarted, crash-not-restarted, breaker, turning-ids-on)"; exit 2 ;;
    esac
  else
    cases=(two-campaigns move crash-restarted crash-not-restarted breaker turning-ids-on)
  fi

  local id t0=$SECONDS case dir rc since log1 log2 action line action_failed=0
  local adopted fromcdr unknown expected settled n
  id="multi-campaign-$(date -u +%Y%m%dT%H%M%SZ)"
  local driver_pid
  for case in "${cases[@]}"; do
    dir="$id/$case"
    mkdir -p "$RUN/$dir"
    MULTI_AICC1_LOG_BEFORE=0
    MULTI_AICC1_ID="sw1"
    APP_REFUSAL_BREAKER=""
    if [ "$case" = "two-campaigns" ]; then
      # The switch's event clock can differ from the VM wall clock after a
      # long uptime; restart both switches so the 60 s retry schedule is
      # measured on a fresh clock.
      say "multi-campaign two-campaigns: restarting both switches"
      compose restart freeswitch freeswitch2 >&2 || { collect_logs; exit 1; }
      wait_switch_up freeswitch || { collect_logs; exit 1; }
      wait_switch_up freeswitch2 || { collect_logs; exit 1; }
    fi
    if [ "$case" = "turning-ids-on" ]; then
      MULTI_AICC1_ID=""
      render || { collect_logs; exit 1; }
      compose stop -t 10 aicc2 >&2 || true
      say "multi-campaign $case: starting aicc without an instance id (aicc2 stopped)"
      compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc >&2 || { collect_logs; exit 1; }
      wait_ready "$APP_IP" "aicc without an id" || { collect_logs; exit 1; }
    else
      if [ "$case" = "breaker" ]; then
        APP_REFUSAL_BREAKER=3
      fi
      render || { collect_logs; exit 1; }
      say "multi-campaign $case: starting both instances fresh"
      compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc aicc2 >&2 || { collect_logs; exit 1; }
      wait_ready "$APP_IP" "aicc (sw1)" || { collect_logs; exit 1; }
      wait_ready "$APP2_IP" "aicc2 (sw2)" || { collect_logs; exit 1; }
    fi
    since="$(date +%s)"
    compose restart calleesim >&2 || { collect_logs; exit 1; }
    say "multi-campaign $case: running the driver"
    compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
        -test.v -test.run '^TestMultiCampaign$' -test.timeout 55m \
        -e2e.case "$case" \
        -e2e.api "http://$APP_IP:8080" -e2e.api2 "http://$APP2_IP:8080" \
        -e2e.ready "http://$APP_IP:9090/readyz" -e2e.ready2 "http://$APP2_IP:9090/readyz" \
        -e2e.metrics "http://$APP_IP:9090/metrics" -e2e.metrics2 "http://$APP2_IP:9090/metrics" \
        -e2e.calleesim "http://$CALLEE_IP:8771" -e2e.mockprovider "http://$MOCK_IP:9099" \
        -e2e.compose-config /run/e2e/compose.json \
        -e2e.scenario /run/e2e/multi-scenario.json \
        -e2e.flow /etc/e2e/flow.json -e2e.username admin \
        -e2e.switch1-ip "$FS_IP" -e2e.switch2-ip "$FS2_IP" \
        -e2e.safety-scan 60s -e2e.wait 4m -e2e.since-unix "$since" \
        -e2e.out "/run/e2e/$dir" > "$RUN/$dir/driver.log" 2>&1 &
    driver_pid=$!
    action_failed=0
    while kill -0 "$driver_pid" 2>/dev/null; do
      if [ -f "$RUN/$dir/request" ]; then
        action="$(tr -d '\r\n' < "$RUN/$dir/request")"
        if ! multi_case_action "$case" "$action" "$dir"; then
          action_failed=1
          break
        fi
        rm -f "$RUN/$dir/request"
        printf '%s\n' "$action" > "$RUN/$dir/ack"
      fi
      sleep 0.2
    done
    rc=0
    if [ "$action_failed" -ne 0 ]; then
      kill "$driver_pid" 2>/dev/null || true
      wait "$driver_pid" 2>/dev/null || true
      rc=1
    else
      wait "$driver_pid" || rc=$?
    fi
    if [ "$rc" -ne 0 ]; then
      say "multi-campaign $case FAILED (driver exit $rc); driver log: $RUN/$dir/driver.log"
      tail -n 160 "$RUN/$dir/driver.log" >&2 || true
      collect_logs
      exit 1
    fi
    if ! grep -q '"passed": true' "$RUN/$dir/report.json" 2>/dev/null; then
      say "multi-campaign $case wrote no passed report; driver log: $RUN/$dir/driver.log"
      tail -n 160 "$RUN/$dir/driver.log" >&2 || true
      collect_logs
      exit 1
    fi
    if ! verify_multi_owners "$dir"; then
      collect_logs
      exit 1
    fi
    case "$case" in
      move)
        log1="$(compose logs --no-color aicc 2>/dev/null)"
        log2="$(compose logs --no-color aicc2 2>/dev/null)"
        if grep -Fq 'an attempt left no trace' <<<"$log1$log2"; then
          say "multi-campaign move: an instance logged an attempt left no trace:"
          grep -F 'an attempt left no trace' <<<"$log1$log2" >&2 || true
          collect_logs
          exit 1
        fi
        ;;
      crash-restarted)
        log1="$(compose logs --no-color aicc 2>/dev/null | tail -n +$((MULTI_AICC1_LOG_BEFORE + 1)))"
        line="$(grep -F '"msg":"dialer: attempts in flight reconciled after start"' <<<"$log1" | tail -n1 || true)"
        expected="$(tr -d '\r\n' < "$RUN/$dir/expected-own-attempts")"
        adopted="$(multi_parse_log_count a "$line" "adopted" || true)"
        fromcdr="$(multi_parse_log_count a "$line" "finishedFromCDR" || true)"
        unknown="$(multi_parse_log_count a "$line" "unknown" || true)"
        if [ -z "$line" ] || [ -z "$adopted" ] || [ -z "$fromcdr" ] || [ -z "$unknown" ] || \
           [ "$unknown" -ne 0 ] || [ $((adopted + fromcdr)) -ne "$expected" ]; then
          say "multi-campaign crash-restarted: instance 1's reconcile log after restart does not count exactly its $expected attempts (line: $line)"
          collect_logs
          exit 1
        fi
        log2="$(compose logs --no-color aicc2 2>/dev/null)"
        if grep -Eq '"level":"(ERROR|FATAL)"|panic|fatal error|an attempt left no trace|stale attempts of its own campaigns settled' <<<"$log2"; then
          say "multi-campaign crash-restarted: instance 2's log shows something out of order:"
          grep -E '"level":"(ERROR|FATAL)"|panic|fatal error|an attempt left no trace|stale attempts of its own campaigns settled' <<<"$log2" >&2 || true
          collect_logs
          exit 1
        fi
        ;;
      crash-not-restarted)
        log2="$(compose logs --no-color aicc2 2>/dev/null)"
        settled=0
        while IFS= read -r line; do
          [ -n "$line" ] || continue
          n="$(multi_parse_log_count a "$line" "attempts" || true)"
          [ -n "$n" ] && settled=$((settled + n))
        done < <(grep -F '"msg":"dialer: stale attempts of its own campaigns settled"' <<<"$log2" || true)
        if [ "$settled" -ne 20 ]; then
          say "multi-campaign crash-not-restarted: instance 2's sweep log counts $settled lost attempts, want 20"
          grep -F 'stale attempts of its own campaigns settled' <<<"$log2" >&2 || true
          collect_logs
          exit 1
        fi
        ;;
    esac
    say "multi-campaign $case passed in $((SECONDS - t0)) s; report: $RUN/$dir/report.json"
  done

  # Put the overlay back on its defaults for whatever runs next.
  MULTI_AICC1_ID="sw1"
  APP_REFUSAL_BREAKER=""
  MULTI_AICC1_LOG_BEFORE=0
  render || exit 1
  compose up -d --no-deps --force-recreate --wait --wait-timeout 180 aicc aicc2 >&2 || { collect_logs; exit 1; }
  wait_ready "$APP_IP" "aicc (sw1) restored" || { collect_logs; exit 1; }
  wait_ready "$APP2_IP" "aicc2 (sw2) restored" || { collect_logs; exit 1; }
  say "multi-campaign cases passed: ${cases[*]} (total $((SECONDS - t0)) s). Results: $RUN/$id"
}

# queue_caller puts one caller into a queue on one switch: it calls a number
# the callee simulator answers, from that same number, and sends the answered
# leg to the queue's extension. A fifth argument is the caller's display name,
# which for a leg the switch originates is its callee id name.
queue_caller() {
  local svc="$1" number="$2" ext="$3" call_id="$4" name="${5:-}" vars reply
  vars="aicc_call_id=$call_id,aicc_call_type=INBOUND,origination_caller_id_number=$number"
  [ -z "$name" ] || vars="$vars,origination_callee_id_name=$name"
  reply="$(compose exec -T "$svc" fs_cli -p "$(env_value ESL_PASSWORD)" -P 18021 -x \
    "bgapi originate {$vars}sofia/gateway/e2e_calleesim/$number $ext XML aicc" </dev/null)"
  case "$reply" in
    +OK*) ;;
    *) say "queue_caller on $svc: $reply"; return 1 ;;
  esac
}

reconcile_count() {
  compose logs --no-color "$1" 2>/dev/null | grep -c 'waiting line reconciled' || true
}

# wait_reconciled waits until an application logged one more waiting-line
# reconcile than the count given.
wait_reconciled() {
  local svc="$1" before="$2" i=0
  until [ "$(reconcile_count "$svc")" -gt "$before" ]; do
    i=$((i + 1))
    if [ "$i" -ge 120 ]; then
      say "$svc did not rebuild its waiting line in 120s"
      return 1
    fi
    sleep 1
  done
}

waiting_case_action() {
  local action="$1" dir="$2" svc number ext call_id one two
  case "$action" in
    queue-callers)
      while read -r svc number ext call_id; do
        queue_caller "$svc" "$number" "$ext" "$call_id" || return 1
      done < "$RUN/$dir/callers"
      ;;
    restart-apps)
      one="$(reconcile_count aicc)"; two="$(reconcile_count aicc2)"
      say "multi-waiting: restarting both applications, not the switches"
      compose restart aicc aicc2 >&2 || return 1
      wait_ready "$APP_IP" "aicc (sw1) after restart" || return 1
      wait_ready "$APP2_IP" "aicc2 (sw2) after restart" || return 1
      wait_reconciled aicc "$one" || return 1
      wait_reconciled aicc2 "$two" || return 1
      ;;
    *)
      say "multi-waiting: unknown driver action '$action'"
      return 1
      ;;
  esac
}

cmd_multi_waiting() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  [ -n "$(compose ps -q aicc2 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  render
  check_multi_switch_instance_ids || { collect_logs; exit 1; }
  local dir t0=$SECONDS driver_pid action rc=0
  dir="multi-waiting-$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -p "$RUN/$dir"
  compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestMultiWaiting$' -test.timeout 15m \
      -e2e.api "http://$APP_IP:8080" -e2e.api2 "http://$APP2_IP:8080" \
      -e2e.ready "http://$APP_IP:9090/readyz" -e2e.ready2 "http://$APP2_IP:9090/readyz" \
      -e2e.esl "$FS_IP:18021" -e2e.esl2 "$FS2_IP:18021" \
      -e2e.compose-config /run/e2e/compose.json -e2e.username admin \
      -e2e.wait 4m -e2e.out "/run/e2e/$dir" > "$RUN/$dir/driver.log" 2>&1 &
  driver_pid=$!
  while kill -0 "$driver_pid" 2>/dev/null; do
    if [ -f "$RUN/$dir/request" ]; then
      action="$(tr -d '\r\n' < "$RUN/$dir/request")"
      if ! waiting_case_action "$action" "$dir"; then
        kill "$driver_pid" 2>/dev/null || true
        rc=1
        break
      fi
      rm -f "$RUN/$dir/request"
      printf '%s\n' "$action" > "$RUN/$dir/ack"
    fi
    sleep 0.2
  done
  wait "$driver_pid" || rc=$?
  if [ "$rc" -ne 0 ] || ! grep -q '"passed": true' "$RUN/$dir/report.json" 2>/dev/null; then
    collect_logs
    tail -n 80 "$RUN/$dir/driver.log" >&2 || true
    say "multi-waiting FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
  say "multi-waiting cases passed in $((SECONDS - t0)) s; report: $RUN/$dir/report.json"
}

# multi_queues_action performs one action the queue driver asks for.
multi_queues_action() {
  local -a words
  read -r -a words <<<"$1"
  case "${words[0]}" in
    queue-caller) queue_caller "${words[1]}" "${words[2]}" "${words[3]}" "${words[4]}" "${words[5]:-}" ;;
    stop-aicc2)
      say "multi-queues: stopping instance 2's application"
      compose stop -t 10 aicc2 >&2
      ;;
    start-aicc2)
      say "multi-queues: starting instance 2's application"
      compose up -d --no-deps --wait --wait-timeout 180 aicc2 >&2 || return 1
      wait_ready "$APP2_IP" "aicc2 (sw2) started again"
      ;;
    *) say "multi-queues: unknown driver action '$1'"; return 1 ;;
  esac
}

cmd_multi_queues() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  [ -n "$(compose ps -q aicc2 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  render
  check_multi_switch_instance_ids || { collect_logs; exit 1; }

  local id dir driver_pid action rc=0 t0=$SECONDS queue how
  id="multi-queues-$(date -u +%Y%m%dT%H%M%SZ)"
  dir="$RUN/$id"
  mkdir -p "$dir"
  compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestMultiQueues$' -test.timeout 15m \
      -e2e.api "http://$APP_IP:8080" -e2e.api2 "http://$APP2_IP:8080" \
      -e2e.ready "http://$APP_IP:9090/readyz" -e2e.ready2 "http://$APP2_IP:9090/readyz" \
      -e2e.esl "$FS_IP:18021" -e2e.esl2 "$FS2_IP:18021" \
      -e2e.compose-config /run/e2e/compose.json -e2e.username admin \
      -e2e.out "/run/e2e/$id" > "$dir/driver.log" 2>&1 &
  driver_pid=$!
  while kill -0 "$driver_pid" 2>/dev/null; do
    if [ -f "$dir/request" ]; then
      action="$(tr -d '\r\n' < "$dir/request")"
      if ! multi_queues_action "$action"; then
        rc=1
        kill "$driver_pid" 2>/dev/null || true
        break
      fi
      rm -f "$dir/request"
      printf '%s\n' "$action" > "$dir/ack"
    fi
    sleep 0.2
  done
  wait "$driver_pid" || rc=1
  cat "$dir/driver.log" >&2
  collect_logs
  # The overflow of the callers of the deleted and the disabled queues, in the
  # switch's own words. disabled-here is the one disabled through instance 2.
  if [ "$rc" -eq 0 ]; then
    for how in deleted disabled disabled-here; do
      queue="$(cat "$dir/overflow-queue-$how")"
      if ! grep -F "aicc_queue: queue $queue exit cause=cancel reason=TIMEOUT" "$RUN/logs/freeswitch2-file.log" >&2; then
        say "multi-queues: switch 2's log does not show $queue overflowing on the maximum wait"
        rc=1
      fi
    done
  fi
  if [ "$rc" -ne 0 ]; then
    say "multi-queues FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
  say "multi-queues passed in $((SECONDS - t0)) s. Report: $dir/report.json"
}

# mirror_count is how many times an application has mirrored its agents to its
# switch, which it does once at every switch connect.
mirror_count() {
  compose logs --no-color "$1" 2>/dev/null | grep -c 'agent presence mirrored to the switch' || true
}

# wait_mirrored waits until an application did so once more than the count given.
wait_mirrored() {
  local svc="$1" before="$2" i=0
  until [ "$(mirror_count "$svc")" -gt "$before" ]; do
    i=$((i + 1))
    if [ "$i" -ge 60 ]; then
      say "$svc did not mirror its agents to its switch in 60s"
      return 1
    fi
    sleep 1
  done
}

# multi_agents_action performs one action the agent driver asks for.
multi_agents_action() {
  local before
  case "$1" in
    restart-aicc)
      before="$(mirror_count aicc)"
      say "multi-agents: restarting instance 1's application"
      compose restart aicc >&2 || return 1
      wait_ready "$APP_IP" "aicc (sw1) after restart" || return 1
      wait_mirrored aicc "$before"
      ;;
    *) say "multi-agents: unknown driver action '$1'"; return 1 ;;
  esac
}

cmd_multi_agents() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  [ -n "$(compose ps -q aicc2 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  render
  check_multi_switch_instance_ids || { collect_logs; exit 1; }
  local dir driver_pid action rc=0 t0=$SECONDS
  # Presence is mirrored only once an application is connected to its switch.
  { wait_mirrored aicc 0 && wait_mirrored aicc2 0; } || { collect_logs; exit 1; }
  dir="multi-agents-$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -p "$RUN/$dir"
  compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestMultiAgents$' -test.timeout 10m \
      -e2e.api "http://$APP_IP:8080" -e2e.api2 "http://$APP2_IP:8080" \
      -e2e.ready "http://$APP_IP:9090/readyz" -e2e.ready2 "http://$APP2_IP:9090/readyz" \
      -e2e.esl "$FS_IP:18021" -e2e.esl2 "$FS2_IP:18021" \
      -e2e.compose-config /run/e2e/compose.json -e2e.username admin \
      -e2e.out "/run/e2e/$dir" > "$RUN/$dir/driver.log" 2>&1 &
  driver_pid=$!
  while kill -0 "$driver_pid" 2>/dev/null; do
    if [ -f "$RUN/$dir/request" ]; then
      action="$(tr -d '\r\n' < "$RUN/$dir/request")"
      if ! multi_agents_action "$action"; then
        rc=1
        kill "$driver_pid" 2>/dev/null || true
        break
      fi
      rm -f "$RUN/$dir/request"
      printf '%s\n' "$action" > "$RUN/$dir/ack"
    fi
    sleep 0.2
  done
  wait "$driver_pid" || rc=1
  cat "$RUN/$dir/driver.log" >&2
  collect_logs
  if [ "$rc" -ne 0 ]; then
    say "multi-agents FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
  say "multi-agents passed in $((SECONDS - t0)) s. Report: $RUN/$dir/report.json"
}

# multi_hold_action performs one action the driver of #980's cases asks for;
# queue callers and instance 2's application are multi-queues' actions. $2 is
# the run directory.
multi_hold_action() {
  local before i=0
  case "$1" in
    restart-freeswitch2)
      say "multi-hold: restarting switch 2"
      compose restart freeswitch2 >&2 || return 1
      wait_switch_up freeswitch2
      ;;
    restart-aicc)
      before="$(compose logs --no-color aicc 2>/dev/null | grep -c 'live channels reconciled' || true)"
      say "multi-hold: restarting instance 1's application"
      compose restart aicc >&2 || return 1
      wait_ready "$APP_IP" "aicc (sw1) after restart" || return 1
      until [ "$(compose logs --no-color aicc 2>/dev/null | grep -c 'live channels reconciled' || true)" -gt "$before" ]; do
        i=$((i + 1))
        if [ "$i" -ge 60 ]; then
          say "aicc did not reconcile its switch's channels in 60s"
          return 1
        fi
        sleep 1
      done
      ;;
    dump-aicc-log) compose logs --no-color aicc > "$2/aicc.log" 2>&1 ;;
    *) multi_queues_action "$1" ;;
  esac
}

cmd_multi_hold() {
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  [ -n "$(compose ps -q aicc 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  [ -n "$(compose ps -q aicc2 2>/dev/null)" ] || { say "the multi environment is not up; run: make e2e-multi-up"; exit 1; }
  render
  check_multi_switch_instance_ids || { collect_logs; exit 1; }

  local id dir driver_pid action rc=0 t0=$SECONDS
  id="multi-hold-$(date -u +%Y%m%dT%H%M%SZ)"
  dir="$RUN/$id"
  mkdir -p "$dir"
  compose run --rm -T --no-deps --entrypoint /usr/local/bin/aicc-e2e-campaign.test driver \
      -test.v -test.run '^TestMultiHold$' -test.timeout 15m \
      -e2e.api "http://$APP_IP:8080" -e2e.ready "http://$APP_IP:9090/readyz" \
      -e2e.esl "$FS_IP:18021" -e2e.esl2 "$FS2_IP:18021" \
      -e2e.compose-config /run/e2e/compose.json -e2e.username admin \
      -e2e.out "/run/e2e/$id" > "$dir/driver.log" 2>&1 &
  driver_pid=$!
  while kill -0 "$driver_pid" 2>/dev/null; do
    if [ -f "$dir/request" ]; then
      action="$(tr -d '\r\n' < "$dir/request")"
      if ! multi_hold_action "$action" "$dir"; then
        rc=1
        kill "$driver_pid" 2>/dev/null || true
        break
      fi
      rm -f "$dir/request"
      printf '%s\n' "$action" > "$dir/ack"
    fi
    sleep 0.2
  done
  wait "$driver_pid" || rc=1
  cat "$dir/driver.log" >&2
  collect_logs
  if [ "$rc" -ne 0 ]; then
    say "multi-hold FAILED after $((SECONDS - t0)) s. Report and logs: $RUN"
    exit 1
  fi
  say "multi-hold passed in $((SECONDS - t0)) s. Report: $dir/report.json"
}

cmd_down() {
  # Include the overlay so volumes and services only it declares are removed
  # too; with the plain environment up the extra services have no containers.
  COMPOSE_OVERLAY="$MULTI_OVERLAY"
  if [ -n "$(compose ps -aq 2>/dev/null)" ]; then collect_logs; fi
  compose down -v --remove-orphans >&2
  local left
  left="$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT"; \
          docker volume ls -q --filter "label=com.docker.compose.project=$PROJECT"; \
          docker network ls -q --filter "label=com.docker.compose.project=$PROJECT")"
  [ -z "$left" ] || { say "left behind: $left"; exit 1; }
  rm -f "$FORM_FILE"
  say "down: no container, volume or network of $PROJECT remains. Logs: $RUN/logs"
}

resolve_dial_form "${1:-}"

case "${1:-}" in
  up) cmd_up ;;
  smoke) cmd_smoke ;;
  campaign) cmd_campaign ;;
  capacity) cmd_capacity ;;
  frequency) cmd_frequency ;;
  dailycap) cmd_dailycap ;;
  refusedrun) cmd_refusedrun ;;
  carrier-timeout) cmd_carrier_timeout ;;
  callerfirst) cmd_callerfirst ;;
  assistant) cmd_assistant ;;
  greeting-cut) cmd_greeting_cut ;;
  conversation) cmd_conversation ;;
  transcriptlag) cmd_transcriptlag ;;
  multi-up) cmd_multi_up ;;
  multi-smoke) cmd_multi_smoke ;;
  multi-start-together) cmd_multi_start_together ;;
  multi-kill) cmd_multi_kill ;;
  multi-campaign) cmd_multi_campaign "$@" ;;
  multi-waiting) cmd_multi_waiting ;;
  multi-queues) cmd_multi_queues ;;
  multi-agents) cmd_multi_agents ;;
  multi-hold) cmd_multi_hold ;;
  down) cmd_down ;;
  config) build_tools; render; cat "$RUN/compose.json" ;;
  *) echo "usage: $0 up|smoke|campaign|capacity|frequency|dailycap|refusedrun|carrier-timeout|callerfirst|assistant|greeting-cut|conversation|transcriptlag|multi-up|multi-smoke|multi-start-together|multi-kill|multi-campaign|multi-waiting|multi-queues|multi-agents|multi-hold|down|config" >&2; exit 2 ;;
esac
