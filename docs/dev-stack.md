# Running it locally

What has to be up before a call can be placed, in the order it has to come up,
and the two tools that make a bot walkthrough mean anything.

`AGENTS.md` lists the build and test commands; this is the runbook for the
development server: which commands you need, when, and what breaks if you skip
one.

## What has to be running

| | Where | Started by |
|---|---|---|
| PostgreSQL 18 | `127.0.0.1:5432` | `deploy/dev/docker-compose.yml` |
| SeaweedFS (recordings) | filer `127.0.0.1:8888`, S3 `127.0.0.1:8333` | the same compose file |
| FreeSWITCH | ESL `127.0.0.1:18021`, SIP `5060` | a native install on the development box; started outside this repo |
| The application | HTTP/SPA `:8080` | `/tmp/aicc` |

Order matters only at the first hop: the app runs its migrations at startup and
will not come up without the database. FreeSWITCH can start before or after —
the ESL link reconnects on its own — but the human path is dead until it does.

**FreeSWITCH is not this repository's to start — but its configuration is this
repository's.** The process is a native install on this box, started and stopped
by hand (`pgrep -fl freeswitch`; on macOS with `/usr/local/freeswitch/startup.sh`,
which [`deploy/dev/freeswitch/install.sh`](../deploy/dev/freeswitch/README.md#thread-priority-on-macos)
installs, below). What it reads is ours:
`freeswitch/conf/` is the complete configuration tree and `freeswitch/scripts/`
the Lua that serves the directory and the queues from PostgreSQL, and
[`freeswitch/README.md`](../freeswitch/README.md) §2 says how to install both
onto a native switch and which placeholders a copy leaves to fill in. The demo
runs the same tree inside this repository's own image; the dev box does not run
that container.

A native macOS switch must be started through `startup.sh`. FreeSWITCH lowers its
own threads' priority at creation, macOS applies that, and the lowered threads
run only on the efficiency cores, so a plain start stalls ESL and chops or
silences the bot's audio whenever those cores are busy, as they are during
`make test-stress`. Its ESL reader also calls `sched_yield` after every byte,
which on macOS drops the thread's priority for a moment, so each command waits
behind the same load. `startup.sh` loads a small library (built by `install.sh`)
that keeps the threads at the default priority and yields without dropping it.
Before a live call round, run `deploy/dev/freeswitch/check-priority.sh`: it
fails if any thread of the running switch is below priority 4 (#451).

The container image carries the product's own prompts; a native switch does
not, so copy them in once, and install the updated `scripts/aicc_inbound.lua`
with the rest of `freeswitch/scripts/`. The bot-unavailable prompt is read when
a call needs it, so neither step needs a reload:

```sh
sudo mkdir -p /usr/local/freeswitch/sounds/aicc/zh /usr/local/freeswitch/sounds/aicc/en
sudo cp freeswitch/sounds/aicc/zh/bot-unavailable.wav /usr/local/freeswitch/sounds/aicc/zh/
sudo cp freeswitch/sounds/aicc/en/bot-unavailable.wav /usr/local/freeswitch/sounds/aicc/en/
```

Without the files, a call whose bot fails on a number with no fallback queue
hangs up in silence: the script plays
`<sounds_dir>/aicc/<zh|en>/bot-unavailable.wav` and nothing else.

One thing on this box is *not* in `freeswitch/`: the simulated PSTN trunk. It
belongs to a deployment rather than to the product, so it lives in
[`deploy/dev/freeswitch/`](../deploy/dev/freeswitch/README.md) with its own
installer — a dialplan fragment for the `aicc` include seam, the gateway that
names the peer, and the `vars.xml` lines both need.

### Ports this stack expects to own

```
:8080              application HTTP + embedded SPA
:6060              SIP UAS for the AI leg (UDP)
26000–29999        RTP for the AI leg (even/odd pairs)
20000–25999        RTP of the switch (set it as below; the built-in 16384–32768 overlaps the AI leg's)
127.0.0.1:8090     transcription ingest WebSocket (mod_audio_stream connects here)
127.0.0.1:9090     Prometheus metrics
127.0.0.1:5432     PostgreSQL
127.0.0.1:8888     SeaweedFS filer      (FreeSWITCH records straight to it)
127.0.0.1:8333     SeaweedFS S3         (the application reads from it)
127.0.0.1:18021    FreeSWITCH ESL       (not the stock 8021)
```

The switch's RTP range is not part of the dev overlay: `rtp-start-port` and
`rtp-end-port` live in `autoload_configs/switch.conf.xml`, which the overlay
installer does not write, and the switch reads them only at startup. A native
switch left on FreeSWITCH's built-in 16384–32768 shares ports 26000–29999 with
the bot, and `aicc doctor` fails it (`BOT_RTP_RANGE_OVERLAPS_SWITCH`). Once, by
hand: set `rtp-start-port` to `20000` and `rtp-end-port` to `25999` in the
switch's `switch.conf.xml` (the repository's `freeswitch/conf` already does),
then restart the switch.

`127.0.0.1:9090` is worth remembering: it is the metrics listener's default and
also the port most other services reach for first. Two processes can bind it on
different address families and both appear to work, which is a confusing state
to debug — move the metrics listener with `AICC_METRICS_ADDR` rather than
leaving the ambiguity.

## Bringing it up

```sh
docker compose -f deploy/dev/docker-compose.yml up -d   # PostgreSQL + SeaweedFS
cp .env.example .env                                    # then uncomment what changes
go build -o /tmp/aicc ./cmd/aicc && /tmp/aicc
```

`.env.example` is the registry of every setting with its real default. An empty
value means *unset* there, so a non-empty default cannot be blanked by leaving
the variable empty — the setting's own comment says what to write instead.

The development `.env` also sets `AICC_DEFAULT_COUNTRY_CODE=86`, so a national
number (13800138000) is completed to `+86…` for the do-not-call check and for a
campaign import. The binary's default is `1`, which is what a phone number
without a country code means when nobody says otherwise; without that line a
national number would be completed to `+1…` and checked against the list as
such. `AICC_DEFAULT_COUNTRY_CODE=` reads as unset and the default applies;
`aicc doctor` warns (`dnc_country_code`) when the code is unset and the
do-not-call list holds numbers outside `+1`.

Logs go to stderr **and** to `logs/aicc-<starttime>.log`. Read the file when
analysing a run; it is the only copy that survives the terminal.

An empty database needs a first account, and a DID needs a flow:

```sh
/tmp/aicc useradd -username admin -password … -role ADMIN
/tmp/aicc flowadd -file internal/seed/flows/novanet_support.json -did 95001
```

`-did` creates the number if it does not exist yet and points it at the flow
just published; a number that is already there keeps every other column and
only changes its flow. `-language` (default `en`) picks the greeting language
of a number this creates — an existing one keeps its own.

Or take the whole demo dataset instead — accounts, queues, seven published
bilingual flows, and a week of history — with `AICC_SEED=demo` on one boot.
Six of the flows each answer an English, a Chinese and a toll-free number
(95001/95002/8005550199, 95011/95012/8005550191 … 95051/95052/8005550195 — the
toll-free numbers are the fictional 800-555-0190 … 0199 block, and 8005550199 is
the main line and the default outbound number). The seventh,
`campaign_lead_followup`, is outbound-only: 95061/95062 and no toll-free number,
because a campaign flow has no way to a person and answers no inbound call.
`AICC_SEED=fresh` removes exactly that again. Existing data always wins, so a
second boot with `demo` changes nothing.

### Day-to-day commands

```sh
make dev-up                                       # PostgreSQL 18 + SeaweedFS containers
deploy/dev/restart.sh                             # build web/dist and /tmp/aicc, restart, wait until it serves
/tmp/aicc flowsim -flow internal/seed/flows/x.json -scenario internal/seed/scenarios/x.json   # deterministic scenario replay on the real engine (docs/flow-authoring.md section 8); go test ./internal/flowsim runs every seed flow
cd web && npm run dev                             # Vite on 5173
cd web && npm run test:browser                    # layout tests in headless Chromium (make test-browser; once: npx playwright install chromium)
```

## The business backend a bot walkthrough needs

The reference flows in `internal/seed/flows` reach a backend for their facts: a
repair order, an overdue bill, an appointment slot. With no backend configured
every one of those tools fails — which is the **correct** behaviour, because a
bot must not invent facts, and equally useless for judging whether the bot can
hold a conversation.

`cmd/aicc-mockbackend` supplies the facts:

```sh
go run ./cmd/aicc-mockbackend -addr 127.0.0.1:8770
AICC_BOT_BACKEND_BASE=http://127.0.0.1:8770 /tmp/aicc   # or set it in .env
```

Its fixtures are the reference ones, so a walkthrough has a determinate right
answer — RMA1001 is in repair, 92223333 is eight days overdue, 18688886666
(the external caller on the dev trunk) is sixteen days overdue, so
early_collections can be walked from a real handset. For plan_change, 10086001
is eligible (phone ends 3333; plan 3 is refused at submit), 10086002 is inside
its contract and goes to an agent (7777), 10086003 needs the phone check first
(5555), 10086004 is in arrears and goes to an agent (9999), and any other number
is not found; `docs/flow-authoring.md` section 7.5 has the table. That is what lets a reader tell
"the bot said the wrong thing" from "the bot said what the data says". State
lives in memory and only where a flow observes its own writes (an appointment
booked, rescheduled, then confirmed); restarting resets it, which is what a
walkthrough wants.

The address comes only from `AICC_BOT_BACKEND_BASE`. A flow's `apiBaseEnv`
field does not take effect.

One endpoint stands in for a second backend with a credential and a slow
answer, for per-tool `baseUrl`, secret headers, `timeoutMs` and the wait line
(`docs/flow-authoring.md` 2.4.1 and 2.4.2). `POST /api/kb/secure-search` takes
the knowledge-base body (`{"query": ..., "lang": ...}`) and answers like
`/api/kb/search`, but only to `Authorization: Bearer <token>`, and only after
the `delayMs` query parameter's milliseconds (0 to 15000, absent is 0). The
token is `-kb-token`, or the `AICC_MOCKBACKEND_KB_TOKEN` environment variable.
With neither, every request is refused. A wrong or missing token is a 401 that
repeats no token. The app sends the same token through a tool secret:

```sh
AICC_MOCKBACKEND_KB_TOKEN=dev-kb-token go run ./cmd/aicc-mockbackend -addr 127.0.0.1:8770
# in the app's .env: AICC_TOOL_SECRET_KB=dev-kb-token
```

```json
"http": {
  "baseUrl": "http://127.0.0.1:8770",
  "path": "/api/kb/secure-search",
  "query": { "delayMs": "3000" },
  "headers": { "Authorization": "Bearer {secrets.KB}" },
  "timeoutMs": 8000,
  "body": { "query": "{args.query}", "lang": "{slots.lang}" },
  "successWhen": { "path": "retCode", "equals": "000000" },
  "result": { "found": "data.found", "answer": "data.answer" }
}
```

A `delayMs` over the tool's `timeoutMs` walks the timeout path.

**A failing tool is not a broken bot.** `connection refused` on
`127.0.0.1:8770` means this process is not running; the bot handling it
gracefully and offering something else is the flow design working, not a defect
to chase.

## Load-testing tools

`cmd/aicc-mockprovider` is a Realtime *server*, reached through the same
endpoint override a real deployment would use, and `cmd/aicc-loadgen` places
the calls. Both, and the plan they serve, are in `docs/load-tests.md`. Their
numbers are not results — see the performance-claim directive in `AGENTS.md`.

## Pointing the AI leg at a Realtime gateway

A gateway is a provider like any other (`docs/provider-extension.md`):

```sh
AICC_PROVIDER=gateway
AICC_PROVIDER_ENDPOINT=ws://127.0.0.1:9090/v1/realtime   # empty keeps :8080
REALTIME_API_KEY=…                # the credential that gateway accepts
AICC_TRANSCRIBE_PROVIDER=qwen     # say it: the gateway is not a recogniser
```

Two things bite here. The gateway is a conversation endpoint and not a
recognition client, so `AICC_TRANSCRIBE_PROVIDER` has to be named explicitly or
the server refuses to start looking for one that does not exist. And a gateway
on `9090` collides with the metrics listener above — move one of them.

Switching back is not only `AICC_PROVIDER`: leave `AICC_PROVIDER_ENDPOINT` set
and the next provider will faithfully dial the gateway that is no longer there.
