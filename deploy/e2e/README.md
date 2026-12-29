# End-to-end environment

An isolated stack for automated outbound-call tests: PostgreSQL, the switch
image, the application built from this checkout, `aicc-mockprovider` (the voice
provider) and `aicc-calleesim` (the called party). The test drivers
(`cmd/aicc-e2e` for the smoke, a Go test binary for the other cases) run
inside the same network and talk to the application only through the public
API, with a scoped API key.

```sh
make e2e-up        # fresh database, application built from the working tree
make e2e-smoke     # one AI outbound call; checks the callee's record, the CDR, the webhook and the event stream
make e2e-campaign  # two campaigns (US, CN): answered and unanswered outcomes, SIP probes, run-wide invariants
make e2e-capacity  # bot-slot overflow (K1), the DID outbound line limit (K2) and a refused bot leg (K3), each in its own application start
make e2e-frequency # the list of test numbers: two campaigns in a row on a listed number, with a 24 h frequency window; then the hold's release reported from the first read
make e2e-dailycap  # the daily dial cap: one number dialled to the cap of 3 and no further
make e2e-refusedrun # a carrier that refuses the first numbers with a 404: the campaign pauses as CARRIER_REFUSED_NUMBERS, the refused numbers are dialled again on resume
make e2e-carrier-timeout # a carrier that ends an unanswered call with 408: NO_ANSWER, ringSec, the retry interval (own campaign, 2 h interval)
make e2e-callerfirst # AI outbound calls that listen to the callee's greeting before they open (global.isCallerFirst)
make e2e-assistant # a Chinese campaign call whose scripted callee repeats a question word for word: ended early, no lead kept, MACHINE_ANSWERED; and its control
make e2e-greeting-cut # AI outbound calls whose callee says 喂 over the opening, on an engine that cuts by itself: the opening said again, the reply's move refused
make e2e-conversation # one AI outbound call whose callee's turns follow the bot: a tone after the opening, a tone cutting the reply 800 ms in, then a hang-up
make e2e-transcriptlag # a caller's transcription completed 500 ms after the tool call it caused: the line keeps its speaking time and is marked (#587)
make e2e-multi-up  # the two-instance overlay: two aicc and two switches, one database, S3 recordings
make e2e-multi-smoke # run the smoke against instance 1 and instance 2 of the overlay
make e2e-multi-start-together # start both overlay instances together on an empty database and check the startup lock and refusals
make e2e-multi-kill # kill instance 2 while instance 1 has a call up, restart it, and check the post-call reset boundary
make e2e-multi-campaign # the campaign-ownership cases on the overlay (two campaigns, move, crash, breaker, turning ids on)
make e2e-multi-waiting # each instance's waiting line holds its own switch's callers; a resume point of the other instance gets SYSTEM_RESET
make e2e-multi-queues  # a queue written through instance 1 reaches switch 2 through POST /queues/reload on instance 2
make e2e-multi-agents  # an agent signed in, changed and signed out through either instance reads the same on both
make e2e-multi-hold    # an agent in a queue call on switch 1 is put back In a queue call after switch 2 loads mod_callcenter
make e2e-down      # collect logs, remove containers, volumes and the network
```

`E2E_OUTBOUND_DIAL_FORM=NATIONAL make e2e-up` starts the environment with the
application dialling campaign contacts in that form (`E164`, the default,
`E164_NO_PLUS` or `NATIONAL`); see "Dial forms".

Needs Docker with Compose v2.24 or later and Go. Nothing else on the host:
the harness binaries are cross-compiled statically for the Docker daemon's
architecture and run in an image with no shell and no libraries.

## Why it cannot dial a real number

The isolation is a property of the network, not of configuration.

- Every service is on one compose network with `internal: true`
  (`docker-compose.yml`, bottom). A container on it has no route out: no
  container can reach a trunk, a provider, a registry or a name server.
- No service publishes a port, uses host networking or joins another network.
  The `deploy/compose.linux.yml` and `deploy/compose.macos.yml` overlays are not
  used.
- Each switch has one extra gateway, `e2e_calleesim`, whose only peer is the
  simulator's fixed address (`calleesim-gateway.xml.in`, rendered into the run
  directory and mounted as that one file; the directory is never mounted, so
  `aicc_bot.xml` stays). Nothing from `deploy/dev/freeswitch`, the development
  machine's trunk, is mounted.
- That gateway carries `destination-prefix` `a1b2cc`, so every call of every
  run is dialled with the prefix in front of the Request-URI and To users, as a
  carrier that requires one would see it (`deploy/carrier.md`, "A called-number
  prefix"). The prefix is one constant in `e2e.sh` (`CALLED_PREFIX`), rendered
  into the gateway file and passed to the simulator (`-called-prefix`) and the
  driver (`E2E_CALLED_PREFIX`). The dial string has no prefix. One shared
  gateway rather than a second one: the smoke, the campaigns and the capacity
  scenarios, in every dial form, all dial through it, so every check that the
  CDR's dialled number equals the number sent is also a leak check, and
  `AICC_OUTBOUND_ENDPOINT`, which is deployment-wide, stays a single pinned
  value.
- The same gateway carries placeholder credentials. The simulator asks for
  them only where a number's behaviour has a `challenge` (`status` 401 or 407,
  `username`, `password`, `refusalStatus`): the first INVITE gets the status
  with its challenge header and a fresh nonce, and the INVITE that comes back
  is judged by its digest. C15 to C17 refuse the gateway's credentials (401
  twice, 407 twice, 401 then 403) and C18 accepts them.
- `AICC_OUTBOUND_ENDPOINT` is `sofia/gateway/e2e_calleesim/%s`. The provider is
  the mock, reached by endpoint, with the placeholder key `not-a-key`; no real
  key is passed. It plays `provider-scenario.json` (see "The mock provider's
  scripts").
- The base file's `deploy/.env` is not read (`env_file: !reset []`, and
  `e2e.sh` runs Compose with a scrubbed environment and its own
  `--env-file deploy/e2e/e2e.env`).

On top of that the harness refuses a run (`internal/e2e/guard.go`):

- before anything starts, `e2e.sh` resolves the configuration
  (`docker compose config`) and `aicc-e2e guard` rejects it unless the network
  is internal and alone, no service publishes a port, `AICC_OUTBOUND_ENDPOINT`
  is exactly the simulator's gateway and the provider is the mock; the same
  checks apply to both application services of the two-instance overlay;
- the smoke repeats that check from inside, then asks the switch for
  `sofia status` and rejects it unless its only gateways are `aicc_bot` and
  `e2e_calleesim`.

`E2E_OUTBOUND_ENDPOINT=sofia/gateway/other/%s make e2e-up` is the way to see the
refusal.

## Several worktrees at once

The project name is derived from the checkout's path
(`aice2e-<number>`), and so is the `/24` the network uses (`10.64-127.x.y`), so
two worktrees get two environments that share nothing. Volumes, containers and
the network carry the project name; `e2e-down` removes only those and never
touches the `aicc` project of the demo stack. Pin either one yourself with
`COMPOSE_PROJECT_NAME` and `E2E_NET_PREFIX` (for example `10.77.3`).

Addresses on the network, from the prefix: `.10` application, `.11` switch,
`.12` mock provider, `.13` callee simulator; the two-instance overlay adds
`.14` its second application and `.15` its second switch.

## Two instances on one database

`make e2e-multi-up` layers `deploy/e2e/docker-compose.multi.yml` on the plain
environment: a second application (`aicc2` at `.14`) and a second switch
(`freeswitch2` at `.15`), each application driving its own switch, against
the one PostgreSQL and one shared `aicc_fs` call-centre database. Both
applications take `AICC_INSTANCE_ID` and both switches take
`FS_CALLCENTER_INSTANCE_ID`, as `sw1` for the first pair and `sw2` for the
second. Both switches run the one image `deploy/docker-compose.yml` pins
(`AICC_FS_IMAGE` overrides it): `freeswitch2` extends the base `freeswitch`
service, so the release check covers both and their versions cannot drift
apart. Both record through S3 to the overlay's SeaweedFS service on the
internal network, each with its own recordings volume as its spool. The plain
`make e2e-up` and `make e2e-smoke` never include the overlay;
`make e2e-down` removes the overlay's containers, volumes and network too.

Images before v0.9.10 ignore `FS_CALLCENTER_INSTANCE_ID`, so
`make e2e-multi-up` refuses an image whose entrypoint does not write
`cc-instance-id`, and after startup it reads the effective `cc-instance-id` from
the rendered `callcenter.conf` on each switch and requires `sw1` and `sw2`. To
run the overlay on this tree's entrypoint and configuration instead of the
release's, build the switch and pass its image to every target:

```sh
make fs-image                                          # aicc-freeswitch:dev
AICC_FS_IMAGE=aicc-freeswitch:dev make e2e-multi-start-together
```

`make e2e-multi-smoke` runs the smoke test against instance 1 and then
instance 2, each with its own switch, after checking both switches' effective
ids. `make e2e-multi-start-together` starts both on an empty database and
checks both reach ready, each log carries its own id, exactly one applied the
migrations while the other logged that it waited for the startup lock, both
switches report their own effective `cc-instance-id`, and a third process with
`sw2` or with no id is refused while `sw2` runs. `make e2e-multi-kill` checks
the two effective switch ids, places a call through instance 1, kills instance
2 with `docker kill -s KILL` while the call is up, starts it again, and checks
it serves and the call ends normally with its CDR and no error in instance 1's
log; then it leaves a fresh `RUNNING` `call_transcriptions` row, restarts
instance 2 with post-call transcription enabled and an unreachable placeholder
endpoint, and checks the row is untouched.

`make e2e-multi-campaign` (and `deploy/e2e/e2e.sh multi-campaign [case]`) runs
the campaign-ownership cases on the overlay: `two-campaigns`, `move`,
`crash-restarted`, `crash-not-restarted`, `breaker` and `turning-ids-on`. Each
case gets fresh application containers and a fresh simulator; the long
`two-campaigns` case also restarts both switches first so its retry schedule is
measured on a fresh switch clock. The simulator mounts a generated scenario in
the run directory, over `/etc/e2e/scenario.json` in the overlay only: 5,000
synthetic numbers in the fictional NANP `555-01xx` blocks and the
harness-reserved Chinese `+86 139 0000 1000–3499` range, merged with
`scenario.json` so the plain smoke numbers still answer. Both
overlay applications run with the lead judge on, its text model pointed at the
mock provider (`TEXT_LLM_API_KEY=not-a-key`) and `AICC_BOT_MAX_CALL_DURATION`
60 s. The driver asserts the campaign, attempt, CDR, webhook-delivery, lead
judgement, simulator-dialog and concurrency facts; `e2e.sh` performs the
container actions (kill, restart, start without an instance id, swap both
instances in) and checks `campaigns.owner_instance_id` with `psql`. Each case
writes `report.json` under the run directory, with the measured settlement
times in the crash-not-restarted case.

`make e2e-multi-waiting` (issue #984, `internal/e2e/multiwaiting*.go`) runs on
an environment that is up. It creates a queue with no agent staffed, puts two
callers into it on switch 1 and three on switch 2 (`queue_caller` in
`e2e.sh`), restarts both applications and not the switches, and waits for each
to log its waiting-line reconcile. `GET /calls/waiting` on each instance must
list its own switch's callers, by number, each with the call id it was given;
after one hang-up on switch 2, instance 2 lists two and instance 1 still two.
Then it reads an event id from each instance's stream: resuming on the other
instance gets exactly one `SYSTEM_RESET`, in both directions, and resuming on
the same instance replays the later events with none.

`make e2e-multi-queues` runs the queue cases of #985 on a running overlay. The
driver writes queues through instance 1, calls `POST /queues/reload` on
instance 2 with a key that holds only `queues:reload`, and reads both switches'
`callcenter_config` listings over the event socket. `e2e.sh` does what the
driver cannot from inside the network: `queue_caller` puts a caller in a queue
on a switch (an `originate` to a number the simulator answers, sent to the
queue's extension), and instance 2's application is stopped and started. The report is
`multi-queues-<time>/report.json`, beside the driver's `driver.log`.

`make e2e-multi-agents` runs the agent cases of #983 on a running overlay
(`internal/e2e/multiagents.go`). The driver creates an agent account and signs
it in to both applications, then: signs in to presence through instance 1,
changes the state through instance 2, signs out through instance 2, and signs
in through instance 2 while `e2e.sh` restarts instance 1's application. After
each step `GET /agent/presence` and `GET /agents` on both instances must give
the same state, reason, extension and entry time. The call-centre database,
read through each switch, must have the agent `On Break` before the sign-out,
`Logged Out` or not at all after it, and `On Break` after the restart. The two
switches of the overlay do not share a registration table and no phone
registers here, so `READY` is asked for on both instances only to see it
refused; the registration cases are Go tests
(`internal/agents/twoinstances_test.go`, `cmd/aicc/phone_sweep_test.go`). The
report is `multi-agents-<time>/report.json`.

`make e2e-multi-hold` runs the cases of #980 on a running overlay
(`internal/e2e/multihold.go`). The driver creates the agent `e2e-probe` through
instance 1, so that a connect of instance 1 does not delete it from the shared
call-centre database, gives it a wrap-up of 5 s and staffs a queue on switch 1
with it alone. The report is `multi-hold-<time>/report.json`.

## What the smoke checks

1. The driver signs in as the administrator the environment creates, mints an
   API key with only the scopes it needs, and uses that key for everything
   after but the event stream (step 3).
2. It publishes a one-phase flow (`flow.json`) and creates a DID that allows
   outbound calls, then places `POST /calls` with `kind: AI_OUTBOUND` to
   `13800000001`, the number `scenario.json` answers with 200.
3. Before the call it creates a webhook subscription for the DID through the
   public API, pointing at an HTTP receiver the driver runs itself on the
   network (its address is the one the route to the application uses; the
   webhook sender has no destination restriction, and the subscription is
   deleted afterwards), and opens `GET /events` as the administrator, which
   sees every event.
4. It asserts: exactly one new dialog in the simulator's record, for that
   number, answered with 200 and acknowledged, with downlink audio above
   silence; exactly one CDR for the DID, and exactly one more row in the ledger,
   for that call, typed `OUTBOUND` and with an answer time.
5. It asserts the called-number prefix stayed on the wire (the simulator
   removes it before its scenario lookup and fails an INVITE without it):
   the INVITE's Request-URI user and To user are the prefix plus the dialled
   number; the CDR's `toNumber`, and the `toNumber` of every webhook delivery
   for the call, is the dialled number; no delivery body and no event carries
   the prefix in any field, in either case. The stream is held until the CDR
   and the webhook are final, and the check is not vacuous: it also asserts
   that at least one `PARTY_*` and one `CALL_*` event of the call were seen.
   The summary's `prefix` block records the users, the delivery count and the
   event counts.

Every equality is paired with a count, so an empty result fails. Latency
(`firstAudioAfterAnswer`, `inviteToAnswer`, `placeToInvite`) is written to the
summary and never asserted. The smoke provisions its own flow and DID with a
random number, so it can be repeated against a running environment; `make
e2e-up` is what gives a fresh database.

## Campaign tests

`make e2e-campaign` runs the tests of `internal/e2e/campaign*.go` (issues
#245, #246 and #664). They are Go tests under the build tag `e2e`: `e2e.sh up`
compiles them into a static test binary (`go test -c -tags e2e`) that goes into
the harness image and runs with `docker compose run`, inside the internal
network, like the smoke driver. They need an environment that is up; like the
smoke, they can be repeated against a running one, and `make e2e-up` is what
gives a fresh one. `e2e.sh campaign` restarts the simulator first: it answers a
number's n-th INVITE with the n-th behaviour of its scenario, counted from its
start, so C04 (busy, then answered) needs one that has not seen its number, and
the driver refuses one that has.

Two campaigns, one per country, are created and started together, each with
its own DID (the caller id in `From`):

- US: `+1 202 555 01xx`, the fictional range;
- CN: `+86 139 8888 66xx`, 11 national digits, a range reserved for this
  harness.

Numbers are never mixed within a campaign, and no number of either range may
be replaced by one a real trunk rings.

### Clocks

The driver, the callee simulator and the dialer stamp events on one clock, the
VM's wall clock. That clock steps: on Colima `lima-guestagent` sets it from the
host every 10 s, by as much as a few seconds, so a duration or an order taken
from two of its stamps can be wrong by that much (#506, #515). So the checks
read it as follows.

- **Between two events the simulator recorded: its monotonic clock.** Beside
  each wall-clock stamp, the simulator's record carries the same moment on its
  monotonic clock: `afterInviteMs` on each of the dialog's `provisionals`, its
  `final` and its `end` (time since the INVITE), and `inviteAfterStartMs` on
  the dialog and `afterStartMs` on each response and the `end` (time since the
  simulator started, one timeline for every dialog it saw). The record's
  `startedAt` and `afterStartMs` say when the simulator started and when the
  record was taken. C07's ring, C04's
  INVITE gap, C10's control INVITE and the time C10's record was taken
  (against C10's retry falling due), K1's and K3's preconditions, K2's peak of
  dialogs up at once and K3's times from the answer to the BYE
  (`answerToEndMs`, on campaign attempt rows too) read these. The simulator
  schedules its own responses from the same clock.
- **Between two of the driver's own moments: its monotonic clock.** K3's
  holder seen on the bot before the refused calls were placed reads
  `holderOnBotAfterRunStartMs` and `placedAfterRunStartMs` (time since the
  run's `startedAt`).
- **C10's listing against the callee's 486, and against the INVITE: no
  clock.** The driver and the simulator are two processes. The driver posts
  the listing only after it has read attempt 1 `FINISHED`, and the platform
  finishes a refused attempt from the switch's hangup, whose cause the switch
  has only once the callee's response arrived. The listing keeps what the
  driver had read (`firstAttemptBeforeListing`, `contactBeforeListing`), and
  the check holds it to that: attempt 1, `FINISHED`, `BUSY`/`USER_BUSY`, with
  the simulator's record showing the 486. The wall clock's reading of the
  same order is printed in the check, not compared.
- **The rest: the wall clock the simulator shares with the driver and the
  dialer**, each with a slack or margin of its own (#515 lists them): when an
  INVITE is the attempt's (between the attempt's start and the next attempt's
  start), how long a contact was watched (from the end of the attempt's
  dialog) and whether C10's listing was answered before its retry fell due.
  C10's skipped attempt is read causally: its `DNC_SKIPPED`/`NUMBER_ON_DNC`
  outcome is the proof the dialer saw the listing, and the wall clock's
  difference between the attempt's start and the listing's post is printed in
  the check, not compared.

The reports keep the wall-clock readings beside the monotonic ones
(`cancelAfterInviteWallMs`, `inviteGapWallMs`, `answerToEndWallMs`, and the
wall clock's reading in each check's text), so a step shows up as the gap
between the two. Where the wall clock does not step, the two agree.

An attempt's `finishedAt`, a contact's `nextAttemptAt` and the CDR times are
stamped from the switch's event timestamps instead, with one exception: the
store never keeps a `finishedAt` earlier than the attempt's `startedAt` (the
dialer's stamp), so an attempt that ends sooner than the switch's clock is
behind reads its `startedAt` there, while its `nextAttemptAt` is still the
switch's end plus the interval (#704). The switch follows the
kernel's monotonic clock and does not step, so against the VM's wall clock it
sits at an offset that moves as the wall clock does: on one environment it ran
0.25 s ahead right after `make e2e-up` and 6.5 s ahead five runs later. A check
that ordered one clock against the other would pass or fail with the
environment's age, so the suite anchors on the simulator, as above. The checks
that must read switch time (that `nextAttemptAt` is the call's end plus the
interval, that the retry did not start before `nextAttemptAt`, and the retry
interval compared across countries and tabulated in `probes.md`) carry a
`[switch time]` marker in their text. Because `finishedAt` is clamped to at
least `startedAt` (#704), the campaign suite's retry-interval checks, `probes.md`
retry interval column and switch-clock offset (`switchOffsetMs` in `report.json`,
and the "Switch clock" table in `probes.md`: per country the smallest and
largest offset over every attempt that has a dialog; it includes the signalling
latency) read the call's unclamped `endedAt` from its CDR, falling back to
`finishedAt` only when no CDR end is present (#707, #708). No tolerance is added
for the offset or for a step of the wall clock: neither is bounded, so a fixed
one would only move the failure later.

### Dial forms

The campaign dialer writes each contact's number in the deployment's
`AICC_OUTBOUND_DIAL_FORM` with the campaign's own country code
(`internal/dialer/admit.go`), and that string is the Request-URI user part the
simulator matches and the CDR's dialled number. The form is a run parameter:

```sh
make e2e-up                                        # E164 (the default)
E2E_OUTBOUND_DIAL_FORM=E164_NO_PLUS make e2e-up
E2E_OUTBOUND_DIAL_FORM=NATIONAL make e2e-up
make e2e-campaign                                  # runs in the form `up` started
```

| form | US campaign (country code 1), C03 | CN campaign (country code 86), C03 |
| --- | --- | --- |
| `E164` | `+12025550103` | `+8613988886603` |
| `E164_NO_PLUS` | `12025550103` | `8613988886603` |
| `NATIONAL` | `2025550103` | `13988886603` |

The e2e deployment's own country code is 86, so `NATIONAL` dials the US
numbers with a code that differs from the deployment's and the Chinese ones
with the same code, both sides of #477. In every form the attempt and the
contact keep the canonical `+` number; only the dial string follows the form.

- `E2E_OUTBOUND_DIAL_FORM` is checked first thing by `e2e.sh`: a value other
  than `E164`, `E164_NO_PLUS` and `NATIONAL` stops it with a message naming the
  three, before anything is built or started.
- `up` (or `multi-up`) fixes the form for the environment and records it in
  `bin/e2e/<project>/dial-form` (removed by `down`). Every other command runs
  in the recorded form, so `e2e-capacity`'s application restarts keep it. An
  explicit `E2E_OUTBOUND_DIAL_FORM` that differs from the recorded one is
  refused ("the environment is up with X; run: make e2e-down"); `down` ignores
  it, since it must always be able to clean up. To change the form, `make
  e2e-down`, then `up` again.
- The simulator's scenario follows the form. `scenario.json` is the one file
  edited by hand and is the `E164` file. `scenario.E164_NO_PLUS.json` and
  `scenario.NATIONAL.json` are generated from it by `ScenarioForForm`
  (`internal/e2e/scenario_forms.go`): the key of every campaign contact
  becomes the string the dialer produces in that form. Every other key stays
  as it is: the smoke's `13800000001` and the direct calls are placed through
  `POST /calls`, which dials its number exactly as sent, in every form. The
  generator refuses a key it cannot classify and two keys that would become one.
  After editing `scenario.json` or a case table, regenerate:

  ```sh
  go test ./internal/e2e -run TestScenarioForms -update
  ```

  `go test ./internal/e2e` fails, naming that command, when a generated file
  differs from what the generator makes of `scenario.json`. The compose
  overlay mounts the file of the form for both the simulator and the driver.
- The driver reads the form from the resolved configuration and refuses to
  start when the scenario it was given does not hold every case's number in
  that form with the case's responses; the refusal names the form
  (`AICC_OUTBOUND_DIAL_FORM=NATIONAL; ...`).
- The unit tests (`go test -race ./internal/e2e/`) run every test that depends
  on a number's form once per form, each against that form's file, and assert
  the three forms' Request-URI user parts literally. A run in any form also
  holds that no INVITE of one campaign carries the other country's number.

### The mock provider's scripts

The mock runs in scenario mode (`provider-scenario.json`). It picks a script
per session by a substring of the session's standing instructions, because
nothing else in the provider protocol tells one call from another. A contact's
own data reaches those instructions through the flow: `flow.json`'s entry
instruction ends in `E2E script: {slots.userData.e2eScript}.`, and the driver
imports C01's contact with the slot `e2eScript=C01_LEAD_HIGH` (a contact's
slots become the call's `userData`). So C01 runs in the same campaign and flow
as every other case, and only its calls render `E2E script: C01_LEAD_HIGH.`,
which selects the script that speaks, calls `record_lead` (`HIGH`), waits for
the result and ends the session. C13 and C14 get their scripts the same way
(`C13_MACHINE_VOICEMAIL`, `C14_LEAD_BEFORE_MACHINE`), each with one
`record_lead` per call, so every scripted answered call makes one tool call. Every other call of a campaign run, and the smoke's,
renders `E2E script: .` and gets the default script: one spoken turn, no tool,
no ending, so the callee hangs up. The driver refuses a run in which the
scenario, the flow and the cases disagree. The assistant case selects its two
scripts the same way (see "A call assistant that plays the customer").

### Run-wide invariants

Checks that hold for any run, rather than for one case, plug in as
`AfterRunChecks` (`internal/e2e/campaign_checks.go`, `campaign_invariants.go`).

## Capacity tests

`make e2e-capacity` runs the tests of `internal/e2e/capacity*.go` (issue
#247), from the same test binary as the campaign tests, against an
environment that is up. Each scenario needs an application start of its own,
so the limits it lowers never reach the other runs: `e2e.sh capacity`
recreates the application container (`docker compose up --force-recreate
--no-deps aicc`, the database and the switch untouched) with the scenario's
settings, renders and guards the configuration it used, and the driver
refuses to run when that configuration does not hold the scenario's values.
K1 runs first, K2 runs on the defaults and K3 last; the application is then
recreated on the defaults, so the environment is left as `e2e.sh up` started
it. The settings come from `E2E_BOT_MAX_CALLS`, `E2E_BOT_INBOUND_RESERVE`,
`E2E_OVERFLOW_HOLD`, `E2E_BOT_RTP_PORT_LOW` and `E2E_BOT_RTP_PORT_HIGH` in the
compose overlay, which only `e2e.sh capacity` sets (empty is the application's
default). The simulator is restarted first, as for the campaign tests.

## Test numbers and the frequency window

`make e2e-frequency` (issue #578, `internal/e2e/frequency*.go`) checks that the
list of test numbers (`POST /test-numbers`) exempts a number from the
cross-campaign frequency window, and (issue #593) that a campaign the
window holds reports the hold's release as `nextDialAt` from its first read,
also for a contact whose own retry time comes first. The environment runs with
`AICC_CAMPAIGN_FREQUENCY_WINDOW=0` so repeat runs are not held, so
`e2e.sh frequency` recreates the application with `E2E_CAMPAIGN_FREQUENCY_WINDOW=24h`
(the compose overlay's variable, empty by default), runs the case, and recreates
the application on the defaults again, whatever the result. One run of the
case needs no environment of its own, but the window holds the case's numbers
for 24 h, so running the case a second time needs a fresh environment
(`make e2e-down`, `make e2e-up`); the driver deletes its entries from the list
before and after, and a repeat run fails at campaign A with a timeout.

## The daily dial cap

`make e2e-dailycap` (issue #577, `internal/e2e/dailycap*.go`) checks that a
number is dialled at most `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` times in
the contact's local day. The environment runs with the cap at 0 (off:
`E2E_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` is empty, which the compose overlay
turns into 0), so smoke, campaign and capacity runs, which dial one number many
times, are never held. The line refuses the gateway's credentials on the first
attempt, which is no dial for the cap: the number still rings three times
(#1157). `e2e.sh dailycap` recreates the application with the cap
at 3, runs the case, and recreates the application on the default again,
whatever the result. One run of the case needs no environment of its own, but the day's
count lives in the application's database, so running the case a second time
is held at once: `make e2e-down`, `make e2e-up`, and a simulator restart
(`e2e.sh dailycap` restarts it) for each run.

## A carrier that refuses a run of numbers

`make e2e-refusedrun` (issue #804, `internal/e2e/refusedrun*.go`) checks that a
campaign whose carrier refuses its first numbers as not existing pauses as
`CARRIER_REFUSED_NUMBERS` instead of settling the whole list as invalid numbers
for good, and that a resume after the fix dials the refused numbers again.
`e2e.sh refusedrun` recreates the application with
`AICC_CARRIER_REFUSAL_BREAKER_COUNT=3` (`E2E_CARRIER_REFUSAL_BREAKER_COUNT`; the
environment's default is the application's own 20), restarts the callee
simulator, runs the case, and recreates the application on the default again,
whatever the result.

## A carrier that ends an unanswered call with 408

`make e2e-carrier-timeout` (issue #576, `internal/e2e/carrier_timeout*.go`)
places one campaign call to a callee that sends 180 at 2 s and then a final
`408` at 25 s, with no BYE and no answer, as a trunk whose own timer ends
every unanswered call does. The attempt is `NO_ANSWER`, not `TRANSIENT`
(a system outcome, which spends `maxSystemRetries`, is retried on the transient
backoff and counts towards the trunk breaker).

## The opening that listens first

`make e2e-callerfirst` (issues #594 and #603, `internal/e2e/callerfirst*.go`)
places six AI outbound calls, one after the other, through `POST /calls` on two
DIDs: four run `flow.callerfirst.json`, a flow with `global.isCallerFirst: true`
whose opening ends in a question and leaves `global.callerFirstWaitMs` out (2000
ms), and two run `flow.callerfirstwait.json`, the same flow with
`global.callerFirstWaitMs: 1000`.

## A greeting over the opening

`make e2e-greeting-cut` (issue #596, `internal/e2e/greetingcut*.go`) checks a
callee who says 「喂」 as the bot's opening starts, on an engine that cuts by
itself (design 11, "Greetings over the opening"). It restarts the application
as `gateway` and the mock provider in VAD mode (`-vad provider-vad.json`,
`docs/load-tests.md`), and puts both back to `openai` and scenario mode after
the run.

## A conversation in turns

`make e2e-conversation` (issue #853, `internal/e2e/conversation*.go`) checks
one AI outbound call whose callee's uplink is a list of `TURNS` that follow
what it heard. It restarts the application as `gateway` and the mock provider
in VAD mode on `provider-vad.conversation.json`, and puts both back to
`openai` and scenario mode after the run. The call runs on
`flow.greetingcut.json` through `POST /calls`, on a direct number
(`+1 202 555 0215`, in `scenario.json` and the two generated files).

## A call assistant that plays the customer

`make e2e-assistant` (issue #743, `internal/e2e/assistant*.go`) checks the
in-call rule that recognises a phone's call assistant answering a campaign call
as if it were the customer: on a Chinese call the platform placed, a callee
sentence of 10 or more Han characters said again word for word in a later turn,
with the bot speaking in between, marks the call as answered by a machine
(`userData.botMachineKind` `CUSTOMER_PLAYING_ASSISTANT` in its CDR), withdraws
a `HIGH` or `MEDIUM` lead it stored, and ends the call through the flow's
`global.closingTarget`. With no interest left on it, the campaign attempt is
`MACHINE_ANSWERED` under #664's rules.

## Reading a run

`bin/e2e/<project>/run/` (git-ignored) holds, after a run:

| Path | Content |
| --- | --- |
| `smoke-<time>/smoke.json` | every assertion made, failures, latencies, condensed dialog and CDR |
| `smoke-<time>/calleesim-report.json` | the simulator's full record: INVITE headers, responses, energy per 100 ms |
| `smoke-<time>/cdr.json` | the CDR list for the DID |
| `campaign-<time>/report.json` | the campaign run: every assertion, per region, case and attempt |
| `campaign-<time>/probes.md` | the measured table, one block per country, and the first-audio times |
| `campaign-<time>/bundles/` | per failed attempt: attempt, dialog, CDRs and the sliced logs |
| `capacity-<time>/K1/`, `K2/`, `K3/` | each capacity scenario's `report.json` and `capacity.md` (K3's with the switch log's lines) |
| `dailycap-<time>/report.json` | the daily dial cap case: the zone, the timeline, every assertion, the contact and campaign at the cap and after the quiet period |
| `refusedrun-<time>/report.json` | the carrier-refusal breaker case: the timeline, every assertion, the campaign, contacts and attempts at the pause and at the end, the simulator's dialogs |
| `frequency-<time>/report.json` | the test-number case: the timeline, every assertion and the attempts of the four campaigns |
| `callerfirst-<time>/report.json` | the caller-first case: the timeline, every assertion, and per call the simulator's dialog, its audio runs and the mock provider's session |
| `greeting-cut-<time>/report.json` | the greeting-cut case: the timeline, every assertion, and per call the simulator's dialog, its audio runs, the mock provider's session and the CDR |
| `conversation-<time>/report.json` | the conversation case: the timeline, every assertion, and the simulator's dialog with its turns and audio runs, the mock provider's session and the CDR |
| `carrier-timeout-<time>/report.json` | the carrier's 408 case: the timeline, every assertion, the campaign's resolved policy, the attempt, the contact, the CDR, the dialog and the measurements |
| `assistant-<time>/report.json` | the call-assistant case: the timeline, every assertion, the attempts, contacts, CDRs and dialogs, the counters' movement, and per call its length and the leads read during it |
| `logs/<service>.log` | each container's output, written on a failed run and by `e2e-down` |
| `logs/freeswitch-file.log` | the switch's log file, each call's lines prefixed with its leg id |
| `logs/sofia-status.txt` | the switch's gateways |
| `logs/aicc2.log`, `logs/freeswitch2.log`, `logs/seaweedfs.log` | the overlay's second application, second switch and object store |
| `logs/freeswitch2-file.log`, `logs/sofia-status-2.txt` | the second switch's log file and gateways |
| `compose.json` | the resolved configuration the guard checked |
| `../dial-form` (in `bin/e2e/<project>/`) | the dial form `up` started the environment with |
| `e2e_calleesim.xml` | the rendered gateway file |
| `calleesim-final.json` | the simulator's record at shutdown |

CI (`.github/workflows/e2e.yml`) runs the cases of the plain environment, but
for `refusedrun`, in three jobs, each with an environment of its own, and uploads
this directory as the artifact `e2e-run-<job>` when the job fails.

## Notes

- The switch image is the one `deploy/docker-compose.yml` pins (`AICC_FS_IMAGE`
  overrides it); for the plain environment it is pulled, never built. The
  working tree's `freeswitch/scripts` is mounted over the image's, so a Lua
  change is tested without rebuilding. Changes to `freeswitch/conf` need a new
  image, which `AICC_FS_IMAGE` passes (see "Two instances on one database").
- The application image `aicc-e2e:<project>` and the harness image
  `aicc-e2e-tools:<project>` stay after `e2e-down` so the next build is warm.
  Remove them with `docker rmi` when done.
