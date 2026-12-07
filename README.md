# AI Native Call Center

An open-source call center where the AI is the default answer, not an add-on.

Calls arrive at FreeSWITCH and are answered by a voice model over a
speech-to-speech connection the application terminates itself. The model talks;
a flow steers the conversation and decides when a person is needed. When one
is, the caller is transferred into a real queue where real agents are waiting,
their SIP leg held by a companion Chrome extension. Everything the two halves
do lands in one call record.

It is **one Go binary** — REST API, event stream and the whole web interface
inside it — plus PostgreSQL and FreeSWITCH.

[简体中文](README.zh-CN.md) · [Deploying](deploy/README.md) ·
[Design](docs/design/00-overview.md)

<!-- Recorded from the agent desktop prototype (ui-test / CallDesk): an inbound
     call answered, the live transcript filling in, then after-call work. -->
![Agent desktop: an inbound call is answered, the live transcript fills in, then after-call work](docs/assets/agent-desktop.gif)

## Try it

Linux:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh
```

macOS:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh
```

Details: [deploy/one-line-installer.md](deploy/one-line-installer.md).

## API

The API is the product. [`docs/openapi.json`](docs/openapi.json) is the
contract; the web interface is one consumer of it, with no route or privilege
of its own, and a scoped API key reaches everything a session cookie reaches.

- Reference: <https://rasonyang.dev/ai-native-callcenter/api/>, for the latest
  release. A running deployment serves its own at `GET /api/v1/openapi.json`.
- Pushed to you: the [event stream](docs/events.md) and the CDR webhook
  (`webhooks.cdrDelivery` in the contract; [design](docs/design/09-webhooks.md)).

Five steps against the demo stack
([`make stack-up`](deploy/README.md#manual-install-with-compose)), with a
softphone registered as extension 1001 ([demo data](deploy/README.md#demo-data)).
The outputs are from a stack without a provider key, where 95001 queues the call.

```sh
API=http://localhost:8080/api/v1
# 1. Sign in as admin, then issue a key with the scopes steps 2-5 need
curl -c cookies -H 'Content-Type: application/json' -d '{"username":"admin","password":"aicc@123"}' $API/auth/login
curl -b cookies -H 'X-AICC-Csrf: 1' -H 'Content-Type: application/json' $API/api-keys \
  -d '{"name":"quickstart","scopes":["calls:create","calls:read:own","calls:read:all","history:read:all","config:write"]}'
# {"createdAt":"2026-12-07T04:39:46.846011Z",…,"name":"quickstart","scopes":[…],"secret":"<key>","status":"ENABLED"}
KEY=<key>
# 2. Ring extension 1001; once it answers, the call dials the bot number 95001
curl -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' $API/calls -d '{"extensionNumber":"1001","to":"95001"}'
# {"callId":"01a24ecc-fdc2-780d-943a-7592aa2e8d76"}
# 3. Follow the events; hang up the softphone and CALL_CDR arrives (Ctrl-C ends the stream)
curl -N -H "Authorization: Bearer $KEY" $API/events
# …
# id: 12
# event: CALL_CDR
# data: {"version":1,"seq":12,"type":"CALL_CDR",…,"callId":"01a24ecc-fdc2-780d-943a-7592aa2e8d76","callType":"OUTBOUND","payload":{…}}
# 4. Read the call's record
curl -H "Authorization: Bearer $KEY" $API/cdrs/01a24ecc-fdc2-780d-943a-7592aa2e8d76
# {"cdr":{"callId":"01a24ecc-fdc2-780d-943a-7592aa2e8d76",…,"callType":"OUTBOUND","fromNumber":"1001","toNumber":"95001",…,"legs":[…]},"recordings":[…],"transcript":[]}
# 5. Have every finished call's CDR POSTed to your endpoint
curl -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' $API/webhook-subscriptions -d '{"name":"crm","url":"https://example.com/aicc/cdr"}'
# {"createdAt":"2026-12-07T04:41:54.858594Z","filter":{},…,"isEnabled":true,"name":"crm","subscriptionId":"01a24ece-f1aa-7438-9f85-373c1f943635",…}
```

## Setup prompt

Paste into Claude Code, OpenCode or pi:

```text
Install the latest release of ai-native-callcenter on this machine with its one-line installer, following https://github.com/rasonyang/ai-native-callcenter/blob/main/docs/agent-install.md. Ask me which voice provider to use and whether I want the demo data. Before asking which of this host's addresses the phone switch should advertise, check whether this host is exposed to the public network; if it is, follow the guide's public-network section and do not install or configure anything beyond AICC. Never ask me to paste an API key into this conversation. When `aicc doctor` passes, register the skill printed by `aicc skill`, then tell me how to sign in and place a first test call.
```

## What it does

**Answers with a model, not a menu.** The AI leg is a SIP endpoint inside the
application: FreeSWITCH bridges the caller to it and audio goes straight to the
provider — G.711 passed through byte for byte where the provider accepts it, so
nothing decodes or resamples on the way.

**Steers without scripting the conversation.** The model owns the dialogue; the
flow owns the phase. A phase carries instructions and a list of tools the model
may use; transitions fire on tool results. A phase may also carry a line of its
own — a greeting, a hand-over script, a goodbye — which the bot is meant to say
as written rather than paraphrase: `doubao` is handed the words to speak, the
other providers are instructed to repeat them word for word. The built-in
tools may *refuse* —
"the queue is closed" is something to talk about, not an error — and the
persona, the rules and the bot's voice are published and versioned together.

**Hands over to people properly.** Transfers go into `mod_callcenter` queues,
and the agent's screen has popped by the time the phone rings: a
`PARTY_RINGING` event over SSE says who is calling and carries the call's
`userData`, and the bot-phase transcript is already there to read, because the
call id is minted before any leg exists and survives the transfer. Agents work
in the browser: presence, call control, callbacks — but not the audio, which
belongs to the [web-sip-phone](https://github.com/rasonyang/web-sip-phone)
Chrome extension, a separate repository. It holds the agent's SIP registration
with credentials this application issues at sign-in, and it has no dialpad of
its own: answering, holding and hanging up are REST calls here, carried to the
phone over ESL `uuid_phone_event`. Supervisors get a live wallboard, the queue
view and the roster.

**Keeps one record per conversation.** A call that a bot answered, handed to a
queue and an agent finished is one CDR with one transcript and one recording —
not three fragments. Recordings go to a filesystem or to any S3-compatible
store.

**Speaks two languages, and admits which provider it runs.** English and
Chinese throughout, interface and bot. One provider answers every call in a
deployment, chosen at startup: `qwen` or `doubao` inside mainland China,
`openai`, `grok` or `gemini` elsewhere, or `gateway` for a Realtime gateway of your
own (such as
[cascade-realtime-gateway](https://github.com/rasonyang/cascade-realtime-gateway)).
A call's language never selects it. Four of those are profiles of one
protocol; `doubao` and `gemini` each speak a different one and have a client of
their own ([how a provider is added](docs/provider-extension.md)).

## How it fits together

```
                    ┌──────────── one Go binary ────────────┐
  caller ──▶ FreeSWITCH ──▶ SIP UAS ──▶ provider (Realtime, speech-to-speech)
                 │            │
                 │            └─ flow engine: phases, tools, transfers
                 │
                 ├─ mod_callcenter queues ──▶ agents (browser + web-sip-phone)
                 │
                 └─ ESL ──▶ call registry ──▶ REST + SSE ──▶ web interface
                                                    │
                                              PostgreSQL
```

FreeSWITCH reads its directory and its `mod_callcenter` queues *from the
database*, through Lua. The dialplan is static XML, but its rules decide
nothing by themselves: each one hands the call to a Lua script that looks the
answer up. Adding an extension, a queue or a number is a database change; the
switch's own files change only when the routing itself does.

Two design notes worth knowing before reading the code:

* The domain model is Genesys-lineage. A **call** aggregates **parties**; leg
  events are `PARTY_*`, call-scoped ones are `CALL_*`.
* Every live call is an actor — one goroutine as its sole mutator, snapshots by
  mailbox. Nothing in `internal/telephony` locks call state, because there is
  no shared call state; the AI leg is the exception, holding mutexes over the
  playback and recording state its own goroutines share.

The full design is in [`docs/design/`](docs/design/), starting with
[the overview](docs/design/00-overview.md).

## Building

```sh
make dev-up            # PostgreSQL in Docker
cd web && npm install && npm run build && cd ..
make build             # bin/aicc, with the interface embedded
./bin/aicc useradd -username admin -password '…' -role ADMIN
./bin/aicc
```

For frontend work, `make web-dev` runs Vite on 5173 against the API on 8080.

```sh
go test -race ./...    # always -race; it has caught real bugs here
make lint              # go vet, gofmt, oxlint
make api-check         # the API contract gate
```

The HTTP API is spec-first: [`docs/openapi.json`](docs/openapi.json) is the
single source of truth, and the Go server and the TypeScript client are
generated from it. Edit the contract, run `make api-generate`, then implement.
Never the other way round.

## Extending it

* **A new voice provider** is a profile, not a client:
  [`docs/provider-extension.md`](docs/provider-extension.md).
* **A new flow** is a JSON document validated at load — see
  [`docs/flow-authoring.md`](docs/flow-authoring.md) for how to write one and
  [`internal/seed/flows/`](internal/seed/flows/) for working bilingual ones.
* **A new screen** follows the design system in
  [`web/CLAUDE.md`](web/CLAUDE.md), which is binding rather than advisory.
* **An integration with another product** is a service behind the flow's
  backend URL, never code in this tree:
  [`CONTRIBUTING.md`](CONTRIBUTING.md#integrations-live-outside-the-tree).

## Status

The human path, the AI path, the product surface and the packaging are built
and verified against live FreeSWITCH and live providers.

What is deliberately *not* here, and will not be: any cascaded
ASR + LLM + TTS pipeline inside this process. That composition belongs in a
separate service speaking the same protocol, such as
[cascade-realtime-gateway](https://github.com/rasonyang/cascade-realtime-gateway).

## License

Apache-2.0. See [LICENSE](LICENSE).
