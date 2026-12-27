# AI Native Call Center

[简体中文](README.zh-CN.md)

An open-source call center where a voice model answers inbound calls,
transfers them to human agents when needed, and runs outbound campaigns.
[Your coding agent can install and run it.](#with-a-coding-agent)

<!-- Recorded from the agent desktop prototype (ui-test / CallDesk): an inbound
     call answered, the live transcript filling in, then after-call work. -->
![Agent desktop: an inbound call is answered, the live transcript fills in, then after-call work](docs/assets/agent-desktop.gif)

It runs as **one Go binary** (REST API, event stream and web interface)
alongside PostgreSQL and FreeSWITCH. The voice model is a provider's cloud
speech-to-speech service (OpenAI, Grok, Gemini, Qwen or Doubao), or a
cascaded ASR + LLM + TTS pipeline behind a gateway that speaks the OpenAI
Realtime protocol.

```mermaid
flowchart LR
    Caller([caller]) --> FS[FreeSWITCH]

    subgraph Binary ["one Go binary"]
        direction TB
        SIP["SIP UAS<br/><i>flow engine: phases, tools, transfers</i>"]
        Reg["call registry"]
        API["REST + SSE"]
        Web["web interface"]
        Reg --> API --> Web
    end

    FS -->|SIP / RTP| SIP
    SIP -->|Realtime S2S| Provider([provider<br/><i>speech-to-speech</i>])
    FS -->|mod_callcenter queues| Agents([agents<br/><i>browser + web-sip-phone</i>])
    FS -->|ESL| Reg
    API <--> DB[(PostgreSQL)]
```

## Install

### With a coding agent

Paste into Claude Code, Pi or OpenCode:

```text
Install the latest release of ai-native-callcenter on this machine with its one-line installer, following https://github.com/rasonyang/ai-native-callcenter/blob/main/docs/agent-install.md. Ask me which voice provider to use and whether I want the demo data. Before asking which of this host's addresses the phone switch should advertise, check whether this host is exposed to the public network; if it is, follow the guide's public-network section and do not install or configure anything beyond AICC. Never ask me to paste an API key into this conversation. When `aicc doctor` passes, register the skill printed by `aicc skill`, then tell me how to sign in and place a first test call.
```

Your agent can also write call flows or integration code before you install anything. Add the aicc skill so it knows how the system works:

```sh
npx skills add rasonyang/ai-native-callcenter
```

Once AICC is installed, switch to the skill that ships with it, which matches your version. The prompt above includes this step; to do it by hand, see [Register the skill](docs/agent-install.md#6-register-the-skill).

### One-line installer

Linux:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh
```

macOS:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh
```

Details: [deploy/one-line-installer.md](deploy/one-line-installer.md).
Full deployment guide: [deploy/README.md](deploy/README.md).

## API

All functionality is available over the HTTP API, and the web interface is a client of the same API. Reference: <https://rasonyang.dev/ai-native-callcenter/api/>.

## What it does

### AI answering

Inbound calls are answered by the voice model, with no IVR menu in front of it.
The AI leg is a SIP endpoint inside the application: FreeSWITCH bridges the
caller to it, and audio goes directly to the provider. Where the provider
accepts G.711, the audio is passed through byte for byte, so nothing decodes or
resamples it on the way.

### Flows

A flow divides a call into phases. Each phase carries instructions and a list
of tools the model may use, and transitions fire on tool results. What is said
within a phase is left to the model.

A phase can also carry a line of its own (a greeting, a hand-over script, a
goodbye) that the bot is meant to say as written. `doubao` is handed the words
to speak; the other providers are instructed to repeat them word for word.

The built-in tools can refuse a request, for example when the queue is closed.
The refusal goes back to the model, which explains it to the caller, and the
call continues.

The persona, the rules and the bot's voice are published and versioned
together.

### Transfer to agents

Transfers go into `mod_callcenter` queues. The agent's screen pops when the
phone rings: a `PARTY_RINGING` event over SSE says who is calling and carries
the call's `userData`. The transcript of the bot phase is readable at that
point too, because the call ID is assigned before any leg exists and stays the
same across the transfer.

Agents work in the browser, which handles presence, call control and
callbacks. Audio is handled by the
[web-sip-phone](https://github.com/rasonyang/web-sip-phone) Chrome extension,
which lives in a separate repository. The extension holds the agent's SIP
registration, using credentials this application issues at sign-in. It has no
dialpad. Answering, holding and hanging up are REST calls to this application,
which carries them to the phone over ESL `uuid_phone_event`.

Supervisors get a live wallboard, the queue view and the roster.

### Outbound calls

Agents dial out by click-to-dial: the agent's phone rings first, and the
destination is dialled when the agent picks up.

The bot dials out in campaigns. A campaign calls a list of contacts from one
DID, and each answered call talks to that DID's flow. The customer is dialled
first, and the bot leg is created only when they answer. Each campaign has a
calling window in the contact's time zone, a retry policy and a concurrency
limit. A campaign call is never transferred to a person: its result is a
structured lead per contact, which agents follow up through callbacks.

Every outbound call is checked against a do-not-call list. A single call of
either kind can be placed through the API.

### One record per call

A call that a bot answered, handed to a queue and an agent finished is one CDR
with one transcript and one recording. Recordings go to a filesystem or to any
S3-compatible store.

### Languages and providers

The interface and the bot both support English and Chinese.

A deployment uses one voice provider for every call, chosen at startup:
`openai`, `grok` or `gemini`, or `qwen` or `doubao` inside mainland China.
A call's language never selects the provider.

To use a cascaded ASR + LLM + TTS pipeline instead, run
[cascade-realtime-gateway](https://github.com/rasonyang/cascade-realtime-gateway),
which runs the pipeline and speaks the OpenAI Realtime protocol. Then choose
the `gateway` provider and give it that service's URL. The pipeline itself
is out of scope for this process, permanently.

## Design notes

FreeSWITCH reads its directory and its `mod_callcenter` queues from the
database, through Lua. The dialplan is static XML and its rules hold no routing
logic: each one hands the call to a Lua script that looks the answer up in the
database. Adding an extension, a queue or a number is a database change. The
switch's own files change only when the routing itself does.

Before reading the code:

* The domain model follows the Genesys lineage. A **call** aggregates
  **parties**. Leg events are `PARTY_*` and call-scoped events are `CALL_*`.
* In `internal/telephony`, every live call is an actor: one goroutine is its
  only mutator, and readers get snapshots through its mailbox. Call state is
  never shared, so nothing there locks it.

The full design is in [`docs/design/`](docs/design/), starting with
[the overview](docs/design/00-overview.md).

## Building

```sh
make dev-up                       # PostgreSQL in Docker
cd web && npm install && cd ..    # once
make build                        # bin/aicc, with the web interface embedded
./bin/aicc useradd -username admin -password '…' -role ADMIN
./bin/aicc
```

For frontend work, `make web-dev` runs Vite on 5173 against the API on 8080.
Before sending a change, run `make test` (Go with `-race`, then the web
tests), `make lint` and `make api-check`.

The Go server and the TypeScript client are generated from
[`docs/openapi.json`](docs/openapi.json), so an API change starts there: edit
the contract, run `make api-generate`, then implement.

## Extending it

* `openai`, `grok`, `qwen` and `gateway` are profiles of one Realtime client,
  so a new provider on that protocol is a new profile. `doubao` and `gemini`
  speak other protocols and each have a client of their own:
  [`docs/provider-extension.md`](docs/provider-extension.md).
* A new flow is a JSON document validated at load.
  [`docs/flow-authoring.md`](docs/flow-authoring.md) explains how to write one,
  and [`internal/seed/flows/`](internal/seed/flows/) has working bilingual
  ones.
* A new screen must follow the design system in
  [`web/AGENTS.md`](web/AGENTS.md).
* An integration with another product is a separate service behind the flow's
  backend URL. Its code stays outside this repository:
  [`CONTRIBUTING.md`](CONTRIBUTING.md#integrations-live-outside-the-tree).

## Status

The human path, the AI path, the web interface and the packaging are built and
verified against live FreeSWITCH and live providers.

## License

Apache-2.0. See [LICENSE](LICENSE).
