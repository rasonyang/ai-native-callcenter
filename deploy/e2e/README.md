# End-to-end environment

An isolated stack for automated outbound-call tests: PostgreSQL, the switch
image, the application built from this checkout, `aicc-mockprovider` (the voice
provider) and `aicc-calleesim` (the called party). The test drivers
(`cmd/aicc-e2e` for the smoke, a Go test binary for the campaign tests) run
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
`make e2e-up` and `make e2e-smoke` never include the overlay and resolve to
the same configuration as before; `make e2e-down` removes the overlay's
containers, volumes and network too.

The published default image before #922 ignores
`FS_CALLCENTER_INSTANCE_ID`, so `make e2e-multi-up` refuses an image whose
entrypoint does not write `cc-instance-id`, and after startup it reads the
effective `cc-instance-id` from the rendered `callcenter.conf` on each switch
and requires `sw1` and `sw2`. Until a release includes #922, build the switch
from this tree and pass its image whenever the overlay starts:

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
queue's extension), and instance 2's application is stopped and started. The
cases: a new queue is entered on switch 2 without any call; a change shows
there only after the operation; a waiting caller stays through it and is then
bridged to `e2e-probe`, an agent added on the switch alone; a deleted queue
leaves both switches; one deleted, or disabled, under a waiting caller is kept
until the caller overflows at the maximum wait; and a change and a delete made while
instance 2 is stopped are caught up by one call once it is back.

It then runs the cases of #1000, where the queue is disabled through instance 2,
whose own switch holds it, and nothing calls `POST /queues/reload`: the caller
waiting in it stays and overflows at the maximum wait, a new call to its number
is refused with `UNALLOCATED_NUMBER`, a second queue's caller is still bridged to
`e2e-probe`, and a queue nobody waits in leaves switch 2 at once. One call to the
operation then unloads the two queues that were kept.

Where a case needs a queue loaded with nobody in it, `callcenter_config queue
load` stands for its first caller. The report is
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
with it alone. In each of the first three cases the probe answers a queue call,
the reset follows, the probe must read `In a queue call` again, and a second
caller must wait, unoffered, until the first call ends: then the probe is
`Waiting` with its tier `Ready`, the second caller is answered, and instance 1's
log names the repair. The resets are `reload mod_callcenter` on switch 2; a
restart of switch 2, with instance 2's application stopped first and started
afterwards; and the reload after instance 1's application was restarted during
the call. The fourth case has no reset, and instance 1 logs no repair. In the
fifth, switch 1, the probe's own, reloads mod_callcenter during the call; that
hangs the queue call up, the probe stays `Waiting`, and instance 1 logs no
repair. The report is `multi-hold-<time>/report.json`.

## What the smoke checks

1. The driver signs in as the administrator the environment creates, mints an
   API key with only the scopes it needs, and uses that key for everything
   after.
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
its own DID (the caller id in `From`) and every case of the table below:

- US: `+1 202 555 01xx`, the fictional range;
- CN: `+86 139 8888 66xx`, 11 national digits, a range reserved for this
  harness.

Numbers are never mixed within a campaign, and no number of either range may
be replaced by one a real trunk rings.

| case | callee (`scenario.json`) | asserted |
| --- | --- | --- |
| C03 | 180, then 486 | `BUSY`, cause `USER_BUSY` |
| C05 | 180, then 603 | `REJECTED`, cause `CALL_REJECTED`; after the first attempt `attempts` 1 and `systemFailures` 0; CDR `tech.sipStatus` 603 and `tech.endedBy` `PEER`; the attempt's `sipStatus` 603 |
| C12 | 402 at 50 ms, before any 180 (number `…17`) | `LINE_REJECTED`, cause `CALL_REJECTED`; after the first attempt `attempts` 0 and `systemFailures` 1, the contact `ACTIVE` with `nextAttemptAt` its end plus the 60 s backoff; CDR `tech.sipStatus` 402 and `tech.endedBy` `PEER`; the attempt's `sipStatus` 402; the callee sent no 180 or 183 |
| C06 | 180, then 404 | `INVALID_NUMBER`, cause `UNALLOCATED_NUMBER`; contact `INVALID_NUMBER`; no further INVITE |
| C07 | 180, never answered | `NO_ANSWER`; CANCEL 3.75 to 6 s after the INVITE (the 5 s ring timeout, read on the simulator's monotonic clock); CDR `tech.endedBy` `PLATFORM` and no `tech.sipStatus`; no provider session |
| C11 | 180, then 487 at 2 s by itself, before the ring timeout (number `…16`) | `NO_ANSWER`, cause `ORIGINATOR_CANCEL`; after the first attempt `attempts` 1 and `systemFailures` 0; CDR `tech.sipStatus` 487 and `tech.endedBy` `PEER`; the caller sent no CANCEL |
| C08 | 183 with early media, never answered | `NO_ANSWER`; CANCEL; no provider session |
| C09 | number on the do-not-call list | `DNC_SKIPPED`, cause `NUMBER_ON_DNC`; contact `DNC`; zero INVITEs |
| C10 | 180, then 486; the driver lists the number while the retry waits | attempt 1 `BUSY` (`USER_BUSY`), attempt 2 `DNC_SKIPPED` (`NUMBER_ON_DNC`); contact `DNC`; exactly one INVITE, one CDR (attempt 1's), none for the skipped attempt |
| P1–P5 | 180, then 480, 408, 503, 484, 410 | recorded, and held to design 10 §7.2's cause table; P2's `RECOVERY_ON_TIMER_EXPIRE` is held to the 408 rule instead (below) |
| C01 | 180, then 200 after 2 s, a tone on the uplink; the bot records `record_lead` `HIGH` and ends the call | `ANSWERED`; lead `HIGH` on the attempt and the contact; exactly one callback, for that call and number, the notes as its message; contact `DONE`; the caller's BYE |
| C02 | 200, then the customer's BYE at 1 s | `ANSWERED`; contact `DONE`, no lead, no callback; no further INVITE to the number for the rest of the run |
| C04 | 486 on attempt 1, 200 on attempt 2 (BYE at 3 s) | `BUSY` (`USER_BUSY`), then `ANSWERED`; exactly two INVITEs, at least the 60 s interval apart (less the 1 s INVITE slack, on the simulator's monotonic clock); contact `DONE` with 2 attempts |
| C13 | 180, then 200 after 2 s on both attempts (number `…18`); the callee says a voicemail prompt after the opening, the bot records `record_lead` `NONE` and ends the call | `MACHINE_ANSWERED` on both attempts, each CDR with `userData.botMachineKind` `VOICEMAIL` and lead `NONE`; after the first attempt the contact is `ACTIVE`, `nextAttemptAt` its end plus 60 s; exactly two INVITEs, at least the interval apart; contact `DONE` with 2 attempts (a lead on the last allowed attempt ends it `DONE`, not `EXHAUSTED`); no callback |
| C14 | 180, then 200 after 2 s (number `…19`); the customer agrees and the bot records `record_lead` `HIGH`, then the callee says a call assistant's screening line and the bot ends the call | `ANSWERED`, the CDR with `userData.botMachineKind` `CALL_ASSISTANT`: the lead recorded before the mark keeps the call answered; lead `HIGH`, exactly one callback; contact `DONE`, never dialled again although the policy redials machines |

P2 (180 at 100 ms, then 408 at 300 ms) is `NO_ANSWER`, not `TRANSIENT` (#576):
a 408 from the far end after a 180 or 183 means the phone rang, so the attempt
spends `maxAttempts` (contact `attempts`, not `systemFailures`) and is retried
after the NO_ANSWER interval; a 408 with no 180/183 stays `TRANSIENT`. The cause
`RECOVERY_ON_TIMER_EXPIRE` alone does not say which, so the check
(`expectedOutcome`, `campaign_cases.go`) reads the simulator's dialog for the
provisional, and `designCauseOutcomes` no longer maps that cause. The rest of
P2's assertions follow the measured outcome, as for every probe: with the 60 s
policy it is dialled twice and ends `EXHAUSTED` with `attempts` 2 and
`systemFailures` 0, both countries agreeing. P2's 200 ms ring is too short to
measure a `ringSec`; `make e2e-carrier-timeout` is the case that does.

C11 (#613) is C07's mirror: the same ringing callee, but the far end ends the
INVITE with a 487 of its own before the 5 s ring timeout, as a network whose
ring timer is shorter than the campaign's does. The switch sends no CANCEL and
reports the leg as `ORIGINATOR_CANCEL` with `sip_term_status` 487, which the
outcome table reads as `NO_ANSWER` because the leg rang first. C07 is its
control: there our own CANCEL ends the leg, the cause is `NO_ANSWER`, and the
CDR's `tech.endedBy` says `PLATFORM` where C11's says `PEER`. A probe whose
cause is `ORIGINATOR_CANCEL` is held to the same rule (`expectedOutcome`).

C12 (#702) is C05's mirror: the same hangup cause, `CALL_REJECTED`, but from
the line refusing the call (a carrier's 402 for an account out of credit)
before any ring, where C05's is a callee's 603 after a 180. The switch folds
401, 402, 403, 407, 603 and 608 into that one cause, so the outcome table reads
the final status: 603, or none, is `REJECTED` on `maxAttempts`; any other is
`LINE_REJECTED`, a system outcome on `maxSystemRetries` and the transient
backoff, whether or not the leg rang. With the e2e policy it is dialled twice
and ends `EXHAUSTED` with `attempts` 0 and `systemFailures` 2. A probe whose
cause is `CALL_REJECTED` is held to the same rule (`expectedOutcome`).

C07's bound is read from the INVITE to the CANCEL on the simulator's
monotonic clock (`afterInviteMs` on the dialog's `end`, `cancelAfterInviteMs`
on the attempt), not from two wall-clock stamps: see "Clocks". The switch
checks the ring timeout in whole seconds from the start of the originate, so a
5 s ring timeout rings for more than 4 s and at most 5 s; the INVITE leaves
slightly after the originate begins, so the lower bound is the 5 s timeout
less the 1 s tolerance less a 0.25 s allowance for that lag, which is 3.75 s,
and the upper bound is the timeout plus the tolerance, 6 s. The report also
holds the wall-clock readings of the same ring (`cancelAfterInviteWallMs`,
`cancelAfterStartMs`); the gap between the monotonic and the wall value is how
a step of the VM's wall clock shows up.

The policy is the validated minimum: ring timeout 5 s, every interval and the
transient backoff 60 s, `maxAttempts` and `maxSystemRetries` 2, calling window
00:00–24:00 every day. It retries every outcome a campaign may retry,
`MACHINE_ANSWERED` included, which the default policy leaves out. So a retried
outcome is dialled exactly twice and ends `EXHAUSTED`, whichever budget it
spends (C13 ends `DONE`, because its calls recorded a lead), and a terminal one
is dialled once. A
run lasts a little over a minute, most of it the wait for the retries.

For every case and both countries the run asserts the attempt's outcome and
hangup cause; the contact's status, `attempts`, `systemFailures` and
`nextAttemptAt` right after the first attempt (end + 60 s, or none) and at the
end; that the retry did not start early; one CDR per dialled attempt with the
same cause, the dialled string and no answer; and the simulator's INVITEs for
the number. Over the run: every dialog belongs to one contact and came from its
own campaign's caller id, no INVITE of one campaign carries the other country's
number, the simulator saw nothing its scenario does not know, and the mock
provider's scripts did what they should (one tool call per scripted answered
call, each answered; none failed or went unclaimed). The two countries must
come out identical on every column of the measured table; a difference fails
the run. Every equality is paired with a count. Latency is reported, never
asserted.

For an answered case the run also asserts, per attempt: one CDR, answered,
typed `OUTBOUND`, with a `BOT` leg, carrying `userData.botMachineKind` with the
case's kind on C13 and C14 and no such key on any other; the simulator's 200
acknowledged; who sent the BYE; and downlink audio above silence. The time from the 200 OK to the
first downlink frame above silence is reported per answered call (`probes.md`,
"First audio"), with no threshold.

C13 and C14 are the bot's mark that a machine answered (#664). The mock
provider scripts the callee's transcripts, so a recorded voicemail clip on the
uplink could not mark a call: their scripts `HEAR` a line from the synthetic
fixtures of the bot's built-in wording list ("Please leave a message after the
tone.", "Hi, the person you're calling is using a screening service."), after
the opening, as on a real call, where a callee's first words over the opening
may not be transcribed. The driver refuses a scenario whose scripts say a
machine line a case does not expect, or miss the one it does. The redial is
asserted only with the policy listing it; a campaign that does not list it ends
a marked contact `DONE`, which `internal/campaign`'s tests cover, since every
case of a country runs in one campaign with one policy.

C10 lists a number while its campaign runs, which C09 (listed before the
campaign starts, so never selected) does not. The callee refuses attempt 1 with
486, which schedules the retry 60 s later. As soon as the driver has seen the
contact right after that attempt, with its `nextAttemptAt` set, it posts the
canonical number to `POST /dnc-numbers`, reads `GET /dnc-numbers` back and
checks the number is on it. It does this for each country on its own, while
the other cases carry on. The retry falls due 60 s after the callee's final
response (the 486) on the simulator's clock. The case fails when the listing
may have been posted before that response: the driver keeps what it had read
before it posted (`firstAttemptBeforeListing` and `contactBeforeListing` in the
report's `listedMidRun`), and the case requires that to be attempt 1,
`FINISHED` as `BUSY`/`USER_BUSY`, the switch's reading of the 486 the
simulator recorded (see "Clocks"). It also fails when the API answered the
listing only after the retry fell due (it would test nothing), and otherwise
asserts that the attempts are exactly `BUSY`/`USER_BUSY` then `DNC_SKIPPED`/`NUMBER_ON_DNC`
(that outcome is the proof the dialer saw the listing), that the contact is `DNC` having spent
one attempt, that the simulator saw one INVITE for the number, that attempt 1
has one CDR with the dialled string and the skipped attempt none. The platform
skips a listed contact on the dialer's next loop, not when its retry falls due
(design 10 section 12), and removing the number later does not revive it, so
the number is removed from the list when the run ends, like C09's.
`aicc_campaign_attempts_total{outcome="DNC_SKIPPED"}` moves by the skipped
attempts of C09 and C10 in both countries (the run-wide "every attempt
finished once" invariant).

A control number listed mid-run and removed again before its retry would not
be dialled again: the skip is immediate, so its contact is skipped as soon as
it is listed, and the removal does not revive it. C10's control is C03 instead: the same callee behaviour (180, then 486), the same
retry interval, never listed. C10's assessment requires C03 of the same country
to have been dialled twice, the second INVITE at or after the moment C10's
retry fell due (the callee's 486 plus 60 s; give or take the INVITE slack), and the simulator's record that
counts C10's INVITEs to have been taken after that moment, both read on the
simulator's monotonic clock. So C10 cannot pass because the platform dialled
nothing from then on.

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
- `up` fixes the form for the environment and records it in
  `bin/e2e/<project>/dial-form` (removed by `down`). Every other command
  (`smoke`, `campaign`, `capacity`, `frequency`, `dailycap`, `refusedrun`, `carrier-timeout`, `callerfirst`, `assistant`, `greeting-cut`, `conversation`, `config`) runs in the recorded form, so
  `e2e-capacity`'s application restarts keep it. An explicit
  `E2E_OUTBOUND_DIAL_FORM` that differs from the recorded one is refused ("the
  environment is up with X; run: make e2e-down"); `down` ignores it, since it
  must always be able to clean up. To change the form, `make e2e-down`, then
  `up` again.
- The simulator's scenario follows the form. `scenario.json` is the one file
  edited by hand and is the `E164` file. `scenario.E164_NO_PLUS.json` and
  `scenario.NATIONAL.json` are generated from it by `ScenarioForForm`
  (`internal/e2e/scenario_forms.go`): the key of every campaign contact (the
  campaign table, K1 and K2's campaigns, K3's campaign, the frequency,
  carrier-timeout and assistant cases) becomes the string
  the dialer produces in that form. Every other key stays as it is: the
  smoke's `13800000001` and the direct calls (K1's slot holders, K3's calls)
  are placed through `POST /calls`, which dials its number exactly as sent, in
  every form. The generator refuses a key it cannot classify and two keys that
  would become one. After editing `scenario.json` or a case table, regenerate:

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
`record_lead` per call, so every scripted answered call makes one tool call. Every other call, the smoke's included,
renders `E2E script: .` and gets the default script: one spoken turn, no tool,
no ending, so the callee hangs up. The driver refuses a run in which the
scenario, the flow and the cases disagree. The assistant case selects its two
scripts the same way (see "A call assistant that plays the customer").

### Run-wide invariants

Checks that hold for any run, rather than for one case, plug in as
`AfterRunChecks` (`internal/e2e/campaign_checks.go`, `campaign_invariants.go`).
They read the application's metrics (`GET /metrics` on the ops listener,
`:9090`, unauthenticated, the listener the driver already polls for
`/readyz`), the mock's `GET /_stats`, the simulator's record and the API:

| invariant | how it is observed |
| --- | --- |
| provider sessions started = answered dialogs; none on a 180 or 183 | the mock's session count and the application's `aicc_provider_sessions_started_total` both moved by the number of dialogs the simulator answered with 200 (itself held to the cases); no session is live; every answered call's CDR has a `BOT` leg and no CDR of a call that only rang has one |
| every answered number gets exactly one answered INVITE, and none after it; a machine the policy redials (C13) gets the answered INVITEs its case says, and none after the last | the simulator's dialogs per number (C04's earlier, refused INVITE comes before its answer) |
| bot slots and DID outbound lines back to zero | `aicc_bot_slots{state="IN_USE"\|"RESERVED"}` and `aicc_did_outbound_in_use{did=<each campaign's DID>}` exist and are 0 |
| every attempt finished exactly once | each attempt appears once in the API, `FINISHED` with an outcome and an end; `aicc_campaign_attempts_total`, which counts a finish when it first commits and never a revision, moved by exactly the attempts, per outcome |
| no attempt finished before it started | every `FINISHED` attempt of every case, in the API: `finishedAt` (the switch's stamp) at or after `startedAt` (the dialer's), with at least one finished attempt; a failure names the region, case, attempt and call id (#704: C12's refusal ends sooner than the switch's clock may be behind) |
| every attempt that created a channel has exactly one CDR carrying `campaignId` | the CDRs listed by the campaign's DID (not by campaign, so a row without its campaign id is still found): one per attempt that was placed, each with the campaign's id, also when read by call id; no CDR for a skipped attempt, none the campaign does not own |

The counters move on hand-offs the API does not wait for (the dialer counts a
finish after its transaction commits; a slot or a line is given back when the
switch reports the hangup), so the driver waits up to 30 s for them to catch up
with what the run shows, then 3 s more, and judges that reading
(`countersSettledMs` in the report).

A run writes `campaign-<time>/report.json` (every assertion, per region, case
and attempt, with the simulator's dialog and the CDRs) and `probes.md` (the
measured table: SIP response → `hangup_cause` → outcome → retry interval and
budget, then the first-audio times). On a failure, `bundles/<region>-<case>-<n>/` holds that attempt, its
dialog, and the lines of the application log and the switch log that name its
call id, leg id or SIP Call-ID, sliced by `e2e.sh` from `logs/aicc.log` and
`logs/freeswitch-file.log` (the switch's own log file, which prefixes a call's
lines with its channel uuid, the leg id).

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

| scenario | setup | callee (`scenario.json`) | asserted |
| --- | --- | --- | --- |
| K1 | `AICC_BOT_MAX_CALLS=3`, `AICC_BOT_INBOUND_RESERVE=0`, `AICC_OVERFLOW_HOLD=1500ms`; one US campaign of three contacts, ring timeout 8 s; once all three are ringing, two single AI calls (`POST /calls`, `AI_OUTBOUND`) from a DID of their own | contacts `+1 202 555 0121`–`23`: 180, 200 at 5 s, BYE 6 s after the answer; slot holders `…0131`, `…0132`: 200 at 300 ms, BYE 12 s later | 1 `ANSWERED` and 2 `OVERFLOW`; each `OVERFLOW` leg: CDR cause `OVERFLOW`, answered, no `BOT` leg, hung up by the platform with a BYE, no downlink window above silence; the `ANSWERED` leg was heard (so the measurement works on this path); every contact `DONE`, one attempt, one INVITE (no redial); `aicc_bot_overflow_total` and `aicc_campaign_overflow_total` moved by 2 |
| K2 | the defaults; two campaigns (US, CN) at once, each on its own DID created with `maxOutboundChannels: 2`, ring timeout 8 s, `maxAttempts` 1 | six contacts per country (`…0141`–`46`, `+86 139 8888 6641`–`46`): 180, never answered | per DID, the simulator's peak of dialogs up at once is 2: never above the limit, and reaching it; all six contacts attempted once, `NO_ANSWER`, cancelled, `EXHAUSTED`; the line gauge never read above 2 in its samples; the dialer counted `DID_LINES` as a reason to hold back |
| K3 | `AICC_BOT_RTP_PORT_LOW=26000`, `AICC_BOT_RTP_PORT_HIGH=26001` (exactly one RTP pair, just above the switch's range); a single AI call from its own DID holds the pair; with it up, R1, R2 and the R3 campaign are placed, then, after the holder ended, N1 | all 200 after 300 ms: holder `+1 202 555 0151`, BYE 28 s later; R1 `…0161`, BYE 8 s later; R2 `…0162` and R3 `…0163`, BYE 20 s later unless the platform hangs up first; N1 `…0171`, BYE 6 s later | the bot refuses the INVITE (503, `NORMAL_TEMPORARY_FAILURE`) of every case placed while the pair is held. R1, a single AI call on a DID with an enabled fallback queue (no agents): the customer is not dropped, the callee's BYE comes at 8 s ±1 s, the switch log shows the transfer to the queue's extension. R2, a single AI call, no fallback queue, language `zh`: the platform's BYE within 14 s (6 s, plus up to 8 s of the prompt once the switch image ships it), cause `NORMAL_TEMPORARY_FAILURE`, and the switch log names `…/aicc/zh/bot-unavailable.wav` with `${sounds_dir}` expanded. R3, a campaign of one contact on a DID that has a fallback queue: the platform's BYE within 6 s, no transfer to the queue in the switch log, no prompt, attempt `BOT_FAILED`, contact `DONE` after one attempt and one INVITE. All three CDRs: answered, no `BOT` leg, `userData.botReason` `BOT_LEG_FAILED`. N1: answered, a `BOT` leg, downlink above silence, no `botReason` |

Why K1 is not "bot slot limit 1": the dialer admits a call only while slots
held, plus the expected answers of the legs ringing, plus one fit in the
capacity, and a campaign with fewer than fifty rung samples expects every
ringing leg to answer (design 10 section 6.3, `internal/dialer/admit.go`). With
one slot no second leg ever rings, whatever the callee does, so three
contacts can never answer together. K1 therefore lets the campaign put three
contacts on the line with three free slots, and then takes two slots away the
way a production deployment loses them, to calls the campaign does not see
(design 10 names an inbound surge): two single AI calls that answer at once
and stay up. When the contacts answer, one slot is free. The run first holds
itself to that order (every contact ringing before the first answer, both slot
holders answered before it and still up after the last overflow, read on the
simulator's monotonic clock) and fails when it did not hold, rather than
report a split it did not set up. Which contact gets the slot is a race between three answers; the scenario asserts
the split, not the winner. The one free slot is global, so K1 uses one
country: a second one would share it and neither could be held to one
`ANSWERED` and two `OVERFLOW`.

Why K3 holds the pair with a call. The UAS refuses an INVITE with 503 when it
cannot bind an RTP pair (#450), and that is the only way a bot leg is refused
that the harness can set up without breaking something else: narrow the range
to one pair, and the second call has nowhere to go. An external process
holding the port would work too, but would be another thing to start and to
tell apart from the application's own pair; a call is the way production loses
a pair, and the run can see it (the callee answered, a bot slot is in use, the
mock has a session open). The run holds itself to the order, as K1 does: the
holder answered and on the bot before the first refused call is placed, and
still up when the last refused call ended (28 s against about 8), and fails
rather than report a split it did not set up. The order of the calls' events
is read on the simulator's monotonic clock, and the holder seen on the bot
against the refused calls' placing on the driver's; R1's 8 s ±1 s, R2's 14 s
and R3's 6 s run from the 200 OK to the BYE on the simulator's monotonic clock
(`answerToEndMs`), with the wall clock's reading beside them
(`answerToEndWallMs`). See "Clocks". The three refused cases are
placed together; N1 waits for the holder's end and for the slots to be free.
The bot's range is checked against the switch's (`FS_RTP_START_PORT` and
`FS_RTP_END_PORT` in the resolved configuration, else the image's
20000-25999) and the run is refused when they share a port, so the refusal
cannot come from the switch.

The switch's log is in the switch's container, so K3 is judged in two parts.
The test run writes into its report what each refused call's leg must show
(the leg's channel id, read from the live call while it is up, or the
campaign attempt's `legId`); `e2e.sh` copies the log out and a second test
(`TestRefusalSwitchLog`) reads the leg's lines in it and writes the result into
`report.json` and `capacity.md`. A leg with no lines in the log fails.

Reported, never asserted: each call's answer and end times from the run's
first INVITE (on the simulator's wall clock), each `OVERFLOW` leg's hold (200
OK to the platform's BYE, on its monotonic clock, the wall clock's reading
beside it) next to the configured hold, the spread of the three answers, the
application's own mean hold (`aicc_bot_overflow_hold_ms`), the line gauge's
sampled peak, and whether a campaign read `AT_CAPACITY`. K2's peak of dialogs
up at once is read on the simulator's monotonic clock: a step of the wall
clock between one dialog's end and the next one's INVITE would otherwise count
a line handed on as two lines up at once.

The run-wide invariants (`AfterRunChecks`) run on all three, with these
adaptations, each written into the check it changes:

- provider sessions: an `OVERFLOW` attempt was answered and met no bot, so it
  opens no session and its CDR must have no `BOT` leg; a direct call that was
  answered opens one. The counts are held to answered dialogs − `OVERFLOW` +
  answered direct calls. K1 has no call that only rings, so that check is
  recorded as not applicable (and fails if one did); in K2, nothing opens a
  session, and the application, started for the run, may have no series of
  its session counter, which then reads as zero;
- no INVITE after an answer: K2 answers nothing, so it must answer no number,
  and its cardinality is that it dialled;
- capacity released: K2's application start may have no bot slot series
  (nothing took a slot), which reads as zero; K1's direct calls' DID must have
  its line series back at 0 too;
- the direct calls' dialogs are not the campaigns' (`RunView.Direct`), so
  "every attempt that created a channel has one CDR" and "every dialog belongs
  to a contact" count only the campaigns' dialogs.

K3 uses the same checks with these adaptations: an attempt that finished
`BOT_FAILED` and a direct call marked as refused are answered and open no
provider session (their CDRs must have no `BOT` leg); the sessions are the
holder's and N1's.

A run writes `capacity-<time>/K1/`, `K2/` and `K3/`: `report.json` (every
assertion and every call) and `capacity.md` (the tables, also printed by
`e2e.sh`).

## Test numbers and the frequency window

`make e2e-frequency` (issue #578, `internal/e2e/frequency*.go`) checks that the
list of test numbers (`POST /test-numbers`) exempts a number from the
cross-campaign frequency window, and (issue #593, step 4) that a campaign the
window holds reports the hold's release as `nextDialAt` from its first read,
also for a contact whose own retry time comes first. The environment runs with
`AICC_CAMPAIGN_FREQUENCY_WINDOW=0` so repeat runs are not held, so
`e2e.sh frequency` recreates the application with `E2E_CAMPAIGN_FREQUENCY_WINDOW=24h`
(the compose overlay's variable, empty by default), runs the case, and recreates
the application on the defaults again, whatever the result. One run of the
case needs no environment of its own — it sits after the other cases on the
same one, as the workflow runs it — but the window holds the case's numbers
for 24 h, so running the case a second time needs a fresh environment
(`make e2e-down`, `make e2e-up`); the driver deletes its entries from the list
before and after, and a repeat run fails at campaign A with a timeout.

Two numbers of the US range, dedicated to steps 1 to 3 (`+1 202 555 0181` as N1,
`0182` as N2), each answered with 200 and hung up by the callee after 3 s. They
are in `scenario.json` and, generated from it, in the other two forms, with two
behaviours each (A's call and B's), so the case runs in every dial form.

1. N2 goes on the list. Campaign A (N1, N2) runs to `COMPLETED`: both attempts
   are touched, N1's has `isTestNumber=false`, N2's `true`.
2. Campaign B (the same numbers) starts. N2 is dialled within 60 s
   (`isTestNumber=true`). B's activity becomes `WAITING_FREQUENCY` and its
   `nextDialAt`, like N1's contact `frequencyHoldEndsAt`, equals the start of
   A's N1 attempt plus the window (2 s of slack); N2's contact has no hold. The
   simulator has seen one INVITE for N1 and two for N2.
3. N1 goes on the list. B dials it within 60 s (`isTestNumber=true`) and
   completes.
4. The hold on a contact whose own retry time comes first (#593), on a third
   number, `+1 202 555 0183` (N3), that A and B never dial, in two more
   campaigns. C (N3, `BUSY` retried after an hour, `maxAttempts` 2) dials N3
   and the callee answers 486: C's contact is due again an hour after the
   call. N3 goes on the list, D (N3) dials it (200, hung up after 3 s,
   `isTestNumber=true`, touched) and completes, and N3 comes off the list.
   From then on D's touch holds C's contact until D's start plus the window,
   long after C's own retry time. On C's first read with activity
   `WAITING_FREQUENCY`, its `nextDialAt`, and then its N3 contact's
   `nextAttemptAt` and `frequencyHoldEndsAt`, equal the start of D's attempt
   plus the window (2 s of slack): never C's own retry time, at which the
   dialer would only move the contact on. C has made one attempt and the
   simulator has seen two INVITEs for N3. Every time compared is the
   dialer's (D's attempt start, and the times computed from it), so no clock
   of another process is read; the hour of C's interval keeps its own retry
   time far ahead of the read. The dialer looks again at C within its 60 s
   safety scan of taking N3 off the list (a removal does not wake it), inside
   the 90 s wait.

The report is `frequency-<time>/report.json` (the assertions, a timeline and
the attempts of the four campaigns). Without the entry of step 3 the second
dial would come a window later; step 2 is that control. Step 4's N3 has two
behaviours in the scenario (the 486 to C, the 200 to D), in every dial form.

## The daily dial cap

`make e2e-dailycap` (issue #577, `internal/e2e/dailycap*.go`) checks that a
number is dialled at most `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` times in
the contact's local day. The environment runs with the cap at 0 (off:
`E2E_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` is empty, which the compose overlay
turns into 0), so smoke, campaign and capacity runs, which dial one number many
times, are never held. `e2e.sh dailycap` recreates the application with the cap
at 3, runs the case, and recreates the application on the default again,
whatever the result. One run of the case needs no environment of its own — it sits
after the other cases on the same one, as the workflow runs it — but the day's
count lives in the application's database, so running the case a second time
is held at once: `make e2e-down`, `make e2e-up`, and a simulator restart
(`e2e.sh dailycap` restarts it) for each run.

One number of the US range, dedicated to this case (`+1 202 555 0192`), whose
callee sends 180 and rings until our ring timeout cancels the call, with four
behaviours (one more than the cap lets through) in `scenario.json` and, generated
from it, in the other two forms. One campaign with that contact: ring timeout
5 s, `NO_ANSWER` retried after 60 s (the shortest interval the contract allows),
`maxAttempts` 6, a calling window open all day. The campaign's time zone is
chosen at run time as the candidate whose local time is farthest from a
midnight, so the contact's local day cannot turn over during the run; the
report records it.

1. The contact is dialled three times, each attempt `NO_ANSWER`. The activity
   becomes `WAITING_DAILY_CAP`.
   The first read already has `nextDialAt` and the contact's `nextAttemptAt`
   at the next local midnight in the zone (2 s of slack): the dialer defers a
   capped contact as soon as it sees it, not when its retry time comes.
2. A quiet period of 90 s (one retry interval and a dialer pass). The simulator
   has seen exactly three INVITEs for the number, none after the activity
   turned; the contact is `ACTIVE` with `attempts` 3 and `systemFailures` 0,
   unchanged across the period; its `nextAttemptAt` and the campaign's
   `nextDialAt` are the next local midnight in the zone (2 s of slack). The
   three CDRs carry the campaign id.

The report is `dailycap-<time>/report.json` (the assertions, a timeline, the
zone, the expected release time, the attempts, the contact and campaign as read
at the cap and after the quiet period, the CDRs and the simulator's dialogs).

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

Ten synthetic numbers (`+86 139 0000 0020` to `0029`), one campaign,
one call at a time, so the list is dialled in the order it was imported. The
callee answers the first three with a 404 at 300 ms (no `Reason` header: the
switch reports `UNALLOCATED_NUMBER`) and then, on each number's second INVITE,
with a 200 and a hang-up 1 s later; the other seven only ever answer. The
simulator answers a number's n-th INVITE with its n-th behaviour, which is how
the carrier "gets fixed" between the pause and the resume.

1. The campaign pauses with the reason `CARRIER_REFUSED_NUMBERS`. Exactly three
   attempts were made, each `INVALID_NUMBER` with the cause
   `UNALLOCATED_NUMBER`, and the callee saw three INVITEs.
2. The three refused contacts are `ACTIVE` again with `attempts` 0 and
   `systemFailures` 0, a `nextAttemptAt`, and `lastOutcome` `INVALID_NUMBER`
   kept as history; the other seven are `ACTIVE`, never dialled. After a quiet
   period of 15 s the callee still has three INVITEs and the campaign is
   still `PAUSED`.
3. The campaign is resumed. It `COMPLETED`: all ten contacts `DONE` with one
   answered attempt, 13 attempts in all (the three refused numbers twice, with
   an `INVALID_NUMBER` attempt followed by an `ANSWERED` one), two INVITEs at
   the callee for each refused number and one for the others, and a CDR with the
   campaign id for every attempt.

The report is `refusedrun-<time>/report.json`.

## A carrier that ends an unanswered call with 408

`make e2e-carrier-timeout` (issue #576, `internal/e2e/carrier_timeout*.go`)
places one campaign call to a callee that sends 180 at 2 s and then a final
`408` at 25 s, with no BYE and no answer, as a trunk whose own timer ends
every unanswered call does. Before the fix the attempt ended `TRANSIENT`
(a system outcome: it spent `maxSystemRetries`, was retried on the transient
backoff and counted towards the trunk breaker) with `ringSec` 0; it is now
`NO_ANSWER`.

It has a campaign of its own because the shared campaign tables cannot hold
it: their ring timeout is 5 s, so the harness's own CANCEL would end the call
long before the callee's 408, and their retry interval is 60 s, which would
make the check of the interval a statement about the harness's policy.
This campaign rings 45 s (above the 25 s 408, below the 59 s the API allows),
sets `maxAttempts` 3 so the contact is retried and not exhausted, and leaves
`intervalSec` out so the NO_ANSWER interval is the product default (7200 s);
the run reads the resolved policy back and fails if the default is anything
else. One contact, `+1 202 555 0191` (US range, suffix 91; `scenario.json` and,
generated from it, the other two dial forms), so it runs in every dial form.
`e2e.sh carrier-timeout` restarts the simulator first (it plays a number's
n-th behaviour per INVITE) and the driver refuses a simulator that has seen
the number or whose scenario does not play the 180 at 2000 ms and the 408 at
25000 ms. The run takes about 40 s: the 25 s call plus a 5 s pause for any late
revision or stray second INVITE. The campaign is cancelled at the end (and in
a deferred cleanup if the run stops early), so the retry two hours away never
fires; the case needs no other cleanup.

What it asserts, and the clock each check reads (see "Clocks"):

| check | clock |
| --- | --- |
| the attempt is `FINISHED`, outcome `NO_ANSWER`, hangup cause `RECOVERY_ON_TIMER_EXPIRE` | none (API fields) |
| the contact, right after the attempt and at the end, has `attempts` 1, `systemFailures` 0, status `ACTIVE`, a `nextAttemptAt`, last outcome `NO_ANSWER`; the campaign is `RUNNING` and `WAITING_RETRY`; no second attempt | none |
| `nextAttemptAt` minus the call's end (its CDR's unclamped `endedAt`, else `finishedAt`) is 7200 s, within 2 s (`retryTolerance`: both stamps come from the switch's event time and the dialer adds the interval exactly, so the slack covers the two being written apart; the same bound as every other interval check, #708) | switch time (`[switch time]` in the check) |
| the CDR: one for the attempt, hangup cause `RECOVERY_ON_TIMER_EXPIRE`, no answer, no bill or bot time, the dialled string and the DID | none |
| `tech.sipStatus` is 408; `tech.ringStartedAt` is present, an RFC 3339 UTC string with fractional seconds | none; `ringStartedAt`'s distance to the call's end (CDR `endedAt`, else `finishedAt`, both switch time) is printed, not asserted |
| `ringSec` is within 1 s of the simulator's own reading of the ring, the final response's `afterInviteMs` minus the first provisional's (about 23 s; ringSec is truncated, so it may read up to a second under). Both numbers are printed, with the same interval as two wall-clock stamps | the simulator's monotonic clock for the reference; `ringSec` is the switch's own difference. Two processes' wall clocks are never compared (#565) |
| the simulator saw exactly one INVITE for the number during the run, with the 180 and the 408 recorded, the 408 before the ring timeout, no CANCEL and no BYE, nothing unexpected | the simulator's record (`afterInviteMs`) |

The simulator's own ring is also held to 23 s (within 1 s), so a simulator that
played another script cannot make the `ringSec` comparison vacuous. The report
is `carrier-timeout-<time>/report.json`: the timeline, every assertion, the
campaign as created (the resolved policy), the attempt, the contact, the CDR,
the dialog and the measurements.

## The opening that listens first

`make e2e-callerfirst` (issues #594 and #603, `internal/e2e/callerfirst*.go`)
places six AI outbound calls, one after the other, through `POST /calls` on two
DIDs: four run `flow.callerfirst.json`, a flow with `global.isCallerFirst: true`
whose opening ends in a question and leaves `global.callerFirstWaitMs` out (2000
ms), and two run `flow.callerfirstwait.json`, the same flow with
`global.callerFirstWaitMs: 1000`. The application requests the opening at once
and generates it during the wait, but holds its audio until the callee's
greeting has ended (300 ms of silence after the voice), at the flow's wait after
the answer when nothing was said, or at the 4000 ms cap; nothing the callee says
reaches the provider during the wait or the grace after it (800 ms, extended
while voice is heard, at most 1500 ms after the release).

The callee is the simulator's `BURSTS` uplink: silence with bursts of a tone at
set times (`atMs`, `durationMs`), timed from the moment its media starts
(recorded as `uplinkStartedAfterInviteMs`; the first burst's first frame
leaves later, at `uplinkFirstFrameSentAfterInviteMs`). Its record also holds the
downlink's `audioRuns`: the stretches of frames above silence, a run going on
while the next such frame arrives within 100 ms. Each downlink frame is
stamped when the simulator handles it, which on a starved simulator is later
than the frame arrived. The mock provider counts, per
session, the uplink frames it received and those above silence
(`GET /_stats?sessions=1`), so the case can prove that the greeting never
reached the provider. Direct numbers, so every dial form uses them as they are
(`+1 202 555 0201` to `0204` and `0205` to `0206` in `scenario.json` and the
two generated files).

| call | the callee | the case asserts |
| --- | --- | --- |
| F1-A | a greeting at 800-1200 ms, then silence | the first audio comes 1400-1800 ms after the callee's media start (after the greeting, not at the 2000 ms timeout), as one run of at least 3 s with no gap; the mock saw no frame above silence |
| F1-B | silence, then 400 ms of voice at 2600 ms | the opening started at the timeout (1900-2600 ms), before the burst, as one run; the burst fell in the grace, so the mock saw no frame above silence |
| F1-C | silence | the first audio comes 1900-3000 ms after the callee's media start, as one run; the mock saw no frame above silence |
| F1-D | silence, then 400 ms of voice at 7000 ms (control) | the first audio as in F1-C; the mock saw at least 5 frames above silence, so a mock that was blind to voice would fail here |
| F1-E | silence on the 1000 ms flow | the first audio comes 900-1350 ms after the callee's media start (the short wait, not the 2000 ms default), as one run; the mock saw no frame above silence |
| F1-F | a greeting at 800-1200 ms on the 1000 ms flow | the first audio comes 1400-1800 ms after the callee's media start (after the greeting's end, not at the 1000 ms wait), as one run; the mock saw no frame above silence |

Every interval is read on the simulator's monotonic clock, from the callee's
media start to the first downlink run (see "Clocks"); the mock's counters are
counts, and its times, which are on its own clock, are only reported. The
bounds leave a few hundred milliseconds of path latency over the application's
constants, and the greeting's release (1500 ms) is told from the timeout
(2000 ms) by a bound of 1800 ms; on the 1000 ms flow the silent timeout is told
from that same greeting release by its own bounds (900-1350 ms) against the
greeting's (1400-1800 ms). The callee hangs up 10 s after answering. The
report is `callerfirst-<time>/report.json`: the timeline, every assertion, and
per call the simulator's dialog, the audio runs and the mock's session.

## A greeting over the opening

`make e2e-greeting-cut` (issue #596, `internal/e2e/greetingcut*.go`) checks a
callee who says 「喂」 as the bot's opening starts, on an engine that cuts by
itself (design 11, "Greetings over the opening"). It restarts the application
as `gateway` and the mock provider in VAD mode (`-vad provider-vad.json`,
`docs/load-tests.md`), and puts both back to `openai` and scenario mode after
the run. The mock hears the callee's bursts by level: speech cancels the turn
being made (`response.done` cancelled) and 300 ms of silence ends the
utterance, which gets a reply of the mock's own: a `set_intent` call, then the
file's next transcript, then speech, as the case needs. The transcript comes
after the call, so the application holds the call until it knows the words. On
`flow.greetingcut.json` the call moves the conversation into `farewell`, a
terminal phase with no line, which ends the call.

Five AI outbound calls, one after the other, through `POST /calls` on a DID of
language `zh`, to direct numbers (`+1 202 555 0210` to `0214`). The callee
answers at 300 ms and hangs up 10 s later, before the no-input prompt. In every
call the record also names its kept downlink audio file, which the case checks
is an 8 kHz mono 16-bit WAV that reaches the last run's end and has each run's
span above silence.

| call | the callee, and the mock's reply | the case asserts |
| --- | --- | --- |
| G1-A | 「喂？」 at 1500 ms for 400 ms; the reply speaks 1 s and calls `set_intent` | the opening cut by the burst, then one run of at least 3.8 s (the opening said again, whole) and nothing more; the opening asked for twice; one tool result, refused (`ok` `"0"`); the CDR not contained |
| G1-B | 「喂，您好」 at 1200 ms for 900 ms; the reply speaks 1 s | as G1-A, with no tool result |
| G1-C | 「不需要，谢谢」 at 1500 ms for 600 ms; the reply calls `set_intent` | the opening cut and nothing more heard; the opening asked for once; one tool result, carried out (`ok` `"1"`); the CDR contained: the move ended the call |
| G1-D | 「喂」 at 1500 ms, and 「喂？」 at 6000 ms, over the replay; the first reply speaks 1 s, the second calls `set_intent` | the opening and its replay each cut by a burst; the opening asked for twice, not a third time; one tool result, refused; the CDR not contained. The model's answer to the refusal may follow |
| G1-E | silence (control) | one run, the opening whole; asked for once; no tool result; the CDR not contained |

In every call the mock heard the case's transcripts in order, and each burst
cancelled a turn being made. A run is cut by a burst when it ends within
600 ms of the burst's start, both read on the simulator's clock from the
callee's media start. "Asked for" counts the `response.create` requests whose
instructions carry the opening's words (the mock's `responseInstructions`),
so a turn of the model's own is never taken for a telling. A CDR is contained
when the bot ended the call, here only by the move. The report is
`greeting-cut-<time>/report.json`: the timeline, every assertion, and per call
the dialog, its audio runs, the mock's session and the CDR.

## A conversation in turns

`make e2e-conversation` (issue #853, `internal/e2e/conversation*.go`) checks
one AI outbound call whose callee's uplink is a list of `TURNS` that follow
what it heard. It restarts the application as `gateway` and the mock provider
in VAD mode on `provider-vad.conversation.json`, and puts both back to
`openai` and scenario mode after the run. The call runs on
`flow.greetingcut.json` through `POST /calls`, on a direct number
(`+1 202 555 0215`, in `scenario.json` and the two generated files).

The callee answers at 300 ms and then:

| turn | trigger | what happens |
| --- | --- | --- |
| 1 | `BOT_QUIET` 500 | a 600 ms tone after the opening; the mock hears it and answers with a reply that speaks 4 s and calls no tool |
| 2 | `BOT_SPEAKING` 800 | a 600 ms tone, 800 ms into the reply; the mock cancels it and answers with a reply that speaks 1 s |
| 3 | `BOT_QUIET` 500 | the callee hangs up |

From one snapshot of the simulator's record the case asserts: the opening's
run ended at least 500 ms before the first turn fired; the first turn's frames
left and the reply run began after them; the second turn fired at least 800 ms
after that run began; the reply run ended within the 600 ms cut bound counted
from the second turn's first sent frame; a last run followed, the hang-up turn
fired at least 500 ms after its end, and the dialog ended with the callee's
BYE. The mock heard the two utterances in order and cancelled exactly one turn
with no tool call; the CDR is not contained, the callee's BYE ended the call.
The report is `conversation-<time>/report.json`: the timeline, every
assertion, and the dialog, its audio runs and turns, the mock's session and
the CDR.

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

One campaign of two contacts in the Chinese range (`+86 139 8888 6653` and
`6654`, `scenario.json` and, generated from it, the other two dial forms), on
a DID created with language `zh` that runs `flow.json` (its `closingTarget` is
`farewell`), both called at once. The callee answers at 300 ms and hangs up by
itself 80 s after the answer, with a silent uplink: that BYE is where each call
ends if nothing ends it first. What the callee says comes from the mock
provider, as its transcriber would report it (`HEAR` steps of
`provider-scenario.json`: speech started, stopped, committed, then the final
transcript), because the application judges the final caller transcripts, not
the audio. Each contact's slot `e2eScript` selects its script, as for C01. The
two scripts are the same step for step but for the words of the fourth callee
turn; every line is synthetic.

| turn | both scripts | then |
| --- | --- | --- |
| 1 | 「喂，你好。」 | the bot speaks 3 s |
| 2 | 「这个套餐的合约期一共是多长时间呢？」 | `record_lead` `MEDIUM`, its result, the bot speaks |
| 3 | 「好的。」 | the bot speaks |
| 4 | A1-N1 (`A1_ASSISTANT_REPEATS`): turn 2's sentence again, word for word; A1-N2 (`A1_CONTROL_REWORDS`): 「合约期具体是几个月，能再说一遍吗？」 | the bot speaks |
| 5 to 14 | short replies and new questions, until after the callee's BYE | |

| call | asserted |
| --- | --- |
| A1-N1, the assistant | the platform sends the BYE, within 50 s of the answer (30 s before the callee's own); the attempt read `MEDIUM` while the call was up (the lead was stored, then withdrawn, not refused) and the attempt, the contact and the CDR end with neither `HIGH` nor `MEDIUM`; the attempt is `MACHINE_ANSWERED` and the CDR carries `userData.botMachineKind` `CUSTOMER_PLAYING_ASSISTANT` |
| A1-N2, the control | the callee's own BYE at 80 s (within 2 s); the attempt and the contact keep `MEDIUM`; the attempt is `ANSWERED` and the CDR carries no `userData.botMachineKind` |
| both | the attempt `FINISHED`, one INVITE, one CDR with status `ANSWERED` and language `zh`; `aicc_bot_assistant_shape_calls_total` moved by exactly 1, `{rule="REPETITION",outcome="ENDED"}`; `aicc_bot_machine_answered_calls_total` by exactly 1, `{category="CUSTOMER_PLAYING_ASSISTANT"}` (no call was marked by wording); the mock opened 2 sessions, made 2 tool calls and got 2 results |

The control is what keeps the case from passing on a platform that ends every
call early or writes no lead: it is the same callee, rewording its question as
a person does when an answer was unclear. Before it places a call the driver
refuses a scenario that would make the case vacuous
(`checkAssistantScripts`): the two scripts must differ in the fourth turn's
words only; the assistant's must first hold a verbatim repeat there and the
control's never; both must record `MEDIUM` after hearing the callee and before
the fourth turn; the control must give two short replies in turns 3 to 5, so
the shape rule (at most one) cannot fire on it either; neither may end the
session or fall silent before the callee hangs up.

Durations run from the 200 OK to the BYE on the simulator's monotonic clock,
with the wall clock's reading beside them (see "Clocks"). The leads are read
through the API every 500 ms while the calls are up, and the counters off the
metrics listener. The application's log lines of the recognition, the lead's
withdrawal and the ending are printed by `e2e.sh assistant` after the run,
not asserted: the driver reads only the API. The run takes about 85 s; the
campaign completes by itself (one attempt per contact). The report is
`assistant-<time>/report.json`: the timeline, every assertion, the campaign,
the attempts, the contacts, the CDRs, the dialogs, how the counters and the
mock's counts moved, and, per call, its length and the leads read.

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
| `logs/<service>.log` | each container's output, written on a failed up, smoke, campaign or capacity run and by `e2e-down` |
| `logs/freeswitch-file.log` | the switch's log file, each call's lines prefixed with its leg id |
| `logs/sofia-status.txt` | the switch's gateways |
| `logs/aicc2.log`, `logs/freeswitch2.log`, `logs/seaweedfs.log` | the overlay's second application, second switch and object store |
| `logs/freeswitch2-file.log`, `logs/sofia-status-2.txt` | the second switch's log file and gateways |
| `compose.json` | the resolved configuration the guard checked |
| `../dial-form` (in `bin/e2e/<project>/`) | the dial form `up` started the environment with |
| `e2e_calleesim.xml` | the rendered gateway file |
| `calleesim-final.json` | the simulator's record at shutdown |

CI (`.github/workflows/e2e.yml`) runs the cases in three jobs, each with an
environment of its own, and uploads this directory as the artifact
`e2e-run-<job>` when the job fails.

## Notes

- The switch image is the one `deploy/docker-compose.yml` pins (`AICC_FS_IMAGE`
  overrides it); for the plain environment it is pulled, never built. The
  working tree's `freeswitch/scripts` is mounted over the image's, so a Lua
  change is tested without rebuilding. Changes to `freeswitch/conf` need a new
  image. The two-instance overlay needs a switch image that supports
  `FS_CALLCENTER_INSTANCE_ID` (see "Two instances on one database" for the
  build-from-tree requirement before #922 is released).
- The application image `aicc-e2e:<project>` and the harness image
  `aicc-e2e-tools:<project>` stay after `e2e-down` so the next build is warm.
  Remove them with `docker rmi` when done.
