# Load tests

How this project intends to find out what it costs to run. The stages are in
the order they are worth running: each adds a component and keeps the previous
one's criteria.

**Status: nothing here has been run as a benchmark, and this project publishes
no performance figure.** What exists today is the harness and this plan. A
shakedown run was done while building the harness — it is what found the bug in
[m5-findings §1](design/m5-findings.md) — but it was aimed at exercising the
code, not at measuring it, and its numbers are not results and are not quoted
as any.

Thresholds are deliberately absent below. Deciding what "good" is belongs to
the campaign, against the machine it actually runs on, and a number written
down beforehand has a way of becoming a claim before anything has measured it.

## The harness

Two commands, both built from this repository and neither shipped in a release.

**`aicc-mockprovider`** answers as a voice provider. It speaks the Realtime
protocol over a WebSocket, so the application reaches it the way it reaches any
provider — by endpoint — and runs its real client against it, base64 audio path
and all. Nothing in the application knows it is under test, and 200
conversations cost nothing.

```sh
go run ./cmd/aicc-mockprovider -addr 127.0.0.1:9099 \
    -turn-every 10s -turn-audio 5s -first-audio 400ms -speech-before 300ms
```

**Scenario mode** (`-scenario file.json`) turns the mock into a scripted model for
end-to-end runs that need a tool call or a bot-initiated end without a real
provider. The default mode is unchanged. Each session plays one script:

```json
{"scripts": [
  {"name": "high-intent lead", "instructionsContain": "Novanet", "steps": [
    {"op": "SPEAK", "durationSec": 2},
    {"op": "CALL_TOOL", "toolName": "record_lead",
     "args": {"intent": "HIGH", "notes": "wants a callback"}},
    {"op": "AWAIT_TOOL_RESULT", "timeoutSec": 10},
    {"op": "END_SESSION"}]},
  {"name": "default", "steps": [{"op": "SPEAK", "durationSec": 1}, {"op": "END_SESSION"}]}
]}
```

* Steps: `SPEAK` (`durationSec`), `CALL_TOOL` (`toolName`, `args` object),
  `AWAIT_TOOL_RESULT` (waits for the answer to the latest `CALL_TOOL`: its
  `function_call_output` plus the `response.create` after it, or 1 s without one;
  `timeoutSec`, default 10; on timeout the mock closes the socket with 1011 and
  counts a failed script), `END_SESSION` (last step only).
* The script starts when the application asks for the opening turn. Later
  `response.create` and `response.cancel` events are ignored: the script, not the
  application, decides what the model does next. `SPEAK` honours `-first-audio`,
  `-delta-audio` and `-delta-pace` (use `-delta-pace 100ms` for real-time audio).
* Selection: the application sends the provider no call identifier (the URL has
  the model, the headers the key). The one per-session value on the wire is the
  standing instructions in `session.update`, so a script is chosen by a substring of
  them (`instructionsContain`, first match in file order); a script without it is
  the default. A session no script claims stays silent and is counted
  (`unmatched` in the 10 s stats line).
* End: on the Realtime profiles a provider has no "session over" event. The
  mock closes the WebSocket with a normal closure; the client reports the model
  closed and the application ends the call. An abnormal close is a fatal provider
  error and the application rescues the caller instead.
* Unknown fields and malformed scripts are rejected at startup.

**Refused sessions** (`-refuse-close CODE:TEXT`, not in relay mode) make the mock
refuse sessions during setup the way a provider refuses one for its quota: it reads
the client's `session.update` and closes the socket with that code and text. The
flag repeats and the sessions take the refusals in turn; `-refuse-sessions N`
refuses only the first N sessions and serves the rest (0, the default, refuses
every one). Each refusal is a WARN line with `session=N`, and `refused` is counted
in the stats. The two texts qwen closed sessions with in production (#604), which
the application counts as `limit="REQUESTS"` and `limit="TOKENS"` (#652):

```sh
go run ./cmd/aicc-mockprovider -addr 127.0.0.1:9099 \
    -refuse-close "1007:Requests rate limit exceeded, please try again later." \
    -refuse-close "1007:Allocated quota exceeded, please increase your quota limit." \
    -refuse-sessions 2
AICC_PROVIDER=qwen AICC_PROVIDER_ENDPOINT=ws://127.0.0.1:9099/api-ws/v1/realtime ...
```

**VAD mode** (`-vad file.json`, combinable with `-scenario`) detects caller
speech on the uplink by level: at speech start it cancels the response in
progress (`response.done` with status `cancelled`, as qwen's server VAD does),
at speech end it sends the file's scripted caller transcript and starts its own
reply, which may carry a scripted tool call. With the mode on, `-delta-pace`
defaults to `-delta-audio` so bursts land inside a turn as the wire's real-time
audio does. Built for end-to-end runs of an application on a self-cancelling
profile (`gateway`); `make e2e-greeting-cut` exercises it.

```json
{"utterances": [
  {"text": "喂？", "speakSec": 0.5,
   "toolName": "set_intent", "toolArgs": {"value": "yes"}},
  {"text": "不需要，谢谢", "speakSec": 0}]}
```

One utterance answers one burst of uplink speech, in file order: `text` is the
caller transcript sent at speech end, `speakSec` how long the reply's audio
plays, and an optional `toolName`/`toolArgs` makes the reply a moving tool call
as qwen would send one. What the mode saw is on `/_stats` (`vadStarts`,
`vadCancels`, `vadTexts`, `vadReplies`, `toolOutputs`).

**Relay mode** (`-upstream wss://...`) is for fault injection on the dev stack,
not for load. The command then serves no script: it accepts the application's
WebSocket on any path, dials the real provider (the client's query string and its
`Authorization` and `OpenAI-Beta` headers carried over; the key is never logged) and
relays frames both ways verbatim. The application keeps its real provider profile
and only its endpoint changes:

```sh
go run ./cmd/aicc-mockprovider -addr 127.0.0.1:9099 \
    -upstream wss://dashscope.aliyuncs.com/api-ws/v1/realtime \
    -fault stall -fault-ratio 0.5 -fault-turns 2-4 -seed 1
AICC_PROVIDER=qwen AICC_PROVIDER_ENDPOINT=ws://127.0.0.1:9099/api-ws/v1/realtime ...
```

* Sessions are numbered 1, 2, 3... in arrival order and every log line about one
  carries `session=N`. At start the relay logs whether the session is faulted, with
  which fault and on which turn; each injection is a WARN line with the session,
  turn, fault and response id, to match against the application's log.
* `-fault-ratio` is the share of sessions faulted (default 1); `-fault-turns`
  the inclusive range the faulted turn is drawn from (default 2-4); `-seed`
  (default 1). Whether a session is faulted, and its turn, is a pure function of the
  seed and the session number.
* `stall`: the chosen response's audio deltas are dropped, its transcript passes and
  its `response.done` is held. A client `response.cancel` goes upstream, the
  provider's "no active response" refusal is hidden, and the held done is delivered
  with status `cancelled`; the provider's `input_audio_buffer.speech_started` does the
  same, as qwen's own barge-in cancel would. With neither within 30 s it is delivered
  as it came.
* `stall-hold`: as `stall`, but the cancel is not honoured. While the response is
  held the relay answers every client `response.create` itself with qwen's "Cannot
  create response while another response is in progress." (a `conversation.item.create`
  still goes upstream). The done is delivered as `cancelled` on the provider's
  `input_audio_buffer.speech_started` or after `-hold` (default 20s).
* Every fault counts VAD turns only (see below), so the greeting and any response
  the application asked for never count, and the faulted turn is the provider's own
  answer to a caller turn. A chosen turn whose `response.created` carries no response
  id is skipped with a WARN and the next VAD turn takes the fault.
* `unanswered`: on the chosen VAD turn the relay cancels the response upstream,
  hides every event of it from the client, then deletes its output items upstream
  once it is done and hides the replies (a delete refusal such as "item not found"
  within 3 s; any other provider error still reaches the client). The caller's speech events and input
  transcription still pass. A VAD turn is a `response.created` that follows
  `input_audio_buffer.speech_stopped` or `committed` with no client
  `response.create` since the previous one; only these are counted.
* `vad-refused`: as `unanswered`, plus qwen's "Server VAD turn committed but no
  response was created because a manual response is already in progress." error
  sent to the client in place of the hidden `response.created`.

The relay only reshapes what the real provider sends, so it cannot reproduce a
provider that fails by itself: the upstream still generated (and bills for) the
response it hides, and timing around a real stall is the relay's, not the provider's.

**`aicc-loadgen`** is the switch's side of the bot leg: an INVITE with the
`X-AICC-*` headers the dialplan puts on one, a PCMU offer, 20 ms frames uplink,
and a stopwatch on every frame downlink.

```sh
go run ./cmd/aicc-loadgen -target 127.0.0.1:6060 -did 95001 \
    -calls 200 -ramp 60s -duration 240s -total 30m
```

Point the application at the mock and let it run:

```sh
AICC_PROVIDER=openai \
AICC_PROVIDER_ENDPOINT=ws://127.0.0.1:9099/v1/realtime \
OPENAI_API_KEY=not-a-key \
./aicc
```

> Design 06 §7 described the mock as an in-process `VoiceSession` fake. A fake
> at that seam would skip the WebSocket, the JSON and the base64 — the layers a
> load test exists to stress — and the endpoint override is already a supported
> way to reach anything speaking the protocol. The mock is a server instead.

## What to watch while it runs

`AICC_METRICS_ADDR` exposes what the process knows about itself (design 06 §6):

| Metric | Reads on |
|---|---|
| `aicc_calls_active{kind}` | `SWITCH` is every call the switch carries, `BOT` the subset the model answers; they overlap |
| `aicc_rtp_late_ticks_total` / `aicc_rtp_frames_sent_total` | The ratio is the late-tick rate — send ticks the caller would hear as a stutter |
| `aicc_jitter_lost_total` / `_dropped_total` / `_filled_total` | Inbound media health |
| `aicc_uplink_frames_{received,sent,filled,dropped_backlog,dropped_rx}_total` | The AI leg's 20 ms uplink clock: `sent` follows elapsed slots, `filled` is slots the caller sent nothing for, the two `dropped` counts are frames the 100 ms bound or the RTP queue discarded |
| `aicc_turn_latency_ms{provider}` | Caller stopped speaking to first reply frame |
| `aicc_provider_first_audio_ms{provider}` | The provider's share of that |
| `aicc_turn_unanswered_total{provider}` | Caller turns the engine never answered before the application stepped in (a dead-air check, a cue or a line of its own). These are excluded from the two histograms above |
| `aicc_provider_ws_errors_total` | Sessions that ended on an error |
| `go_goroutines`, `go_memstats_heap_inuse_bytes` | Leaks, and the RSS budget |

Goroutines are the leak detector: they must come back to their pre-load
baseline within a minute of the last call ending.

## Stages

| Stage | Setup | What it establishes | State |
|---|---|---|---|
| **L1 micro** | `go test -run XXX -bench . -benchmem ./internal/media/ ./internal/aicall/` | Frame paths allocate nothing per frame | The one stage that runs continuously: CI holds it on every change |
| **L2 synthetic** | loadgen → aicc + mock provider, 30 min | What the process alone costs per call, and whether it lets go of anything | Harness ready, not run |
| **L3 FreeSWITCH interop** | FS `originate` loop → gateway → aicc + mock | The same with the switch in the path: dialplan, gateway, correlation headers, CDRs, recording | Not run |
| **L4 real providers** | Real OpenAI or Qwen calls, 1 h soak | Turn latency against a real vendor, and whether it holds a socket for an hour | Not run |
| **L5 acceptance** | AI calls + `sipp` agent calls + event-stream clients + report queries | Everything at once, which is the only configuration a deployment is ever in | Not run |

Each needs a machine this project does not have to hand: a host that is not a
developer laptop, a FreeSWITCH that is not also the development switch, `sipp`,
and for L4 real provider credit. Running them anywhere else and publishing the
numbers would produce a figure that flatters or maligns the software for
reasons that have nothing to do with it.

## L2 — the process on its own

Concurrent calls against the application and the mock provider, no switch in
the path. It bounds the cost of the process itself, and because each slot
recycles its call it is a leak test as much as a load test: half an hour at
four-minute calls is over a thousand complete setups and teardowns, each with
its ledger write.

What to record: CPU as *cores busy* rather than as a percentage of whatever
machine it ran on, peak RSS, the late-frame rate the generator reports, and
goroutines before and after. Report the machine alongside them, always.

### Running it

```sh
# PostgreSQL up, and a number with a published flow behind it (AICC_SEED=demo
# provides 95001). FreeSWITCH is not involved: the load generator is the switch.
go run ./cmd/aicc-mockprovider -addr 127.0.0.1:9099 \
    -turn-every 10s -turn-audio 5s -first-audio 400ms -speech-before 300ms &

AICC_PROVIDER_ENDPOINT=ws://127.0.0.1:9099/v1/realtime OPENAI_API_KEY=not-a-key \
AICC_BOT_MAX_CALLS=250 AICC_ESL_ADDR=127.0.0.1:1 ./aicc &

go run ./cmd/aicc-loadgen -target 127.0.0.1:6060 -did 95001 \
    -calls 200 -ramp 60s -duration 240s -total 30m
```

Two things to get right or the run measures the wrong thing:

* **Keep each call shorter than the flow's turn budget.** The demo flow allows
  30 turns; at a turn every 10 seconds a 240-second call uses 24 of them. A
  longer call ends on the flow rather than on the load generator, and the run
  quietly becomes a test of something else.
* **`-total` longer than `-duration` recycles calls.** That is what makes this
  a leak test rather than a snapshot: every slot turns over repeatedly, each
  turnover a complete setup and teardown with its ledger write.

## L3 — through FreeSWITCH

Same mock provider, but the calls arrive the way real ones do.

```sh
# On the switch, in a loop, 200 times with a stagger:
fs_cli -x "originate {aicc_harness=true}loopback/95001/public &playback(silence_stream://240000)"
```

Adds to what L2 records:

* ESL event lag — the application logs it, and a growing lag means the event
  loop is falling behind the switch.
* The switch's own cost: whether bot legs stay PCMU-pinned and untranscoded,
  and how close `max-sessions` / `sessions-per-second` come to their limits.

What this stage catches that L2 cannot: the dialplan, the gateway, the
correlation headers, the CDR assembler's ownership rule, and recording — none
of which the load generator exercises.

## L4 — real providers

A modest number of calls for an hour against the real endpoint. The point is
fidelity, not volume — and the account's concurrency quota is an external limit
that no amount of local capacity substitutes for.

* `aicc_turn_latency_ms`, with the caveat about what it measures: the window
  starts at `speech_stopped`, *after* the VAD's silence hold, so the hold has
  to be added back before comparing it to what a caller experiences. The
  histogram excludes unanswered turns: when the engine drops a caller's turn
  and the application steps in first (the dead-air check, a cue, a phase's
  line), the turn is counted in `aicc_turn_unanswered_total` and logged as
  `caller turn went unanswered`, not recorded as a long latency. A rising
  unanswered count with a flat histogram is an engine dropping turns.
* `aicc_provider_ws_errors_total`. A vendor dropping sockets under sustained
  load is exactly what an hour finds and ten minutes does not.

## L5 — acceptance

Everything at once, for hours: AI calls on the mock, agent calls driven by
`sipp` against real extensions, browser sessions on the event stream, and the
reports being queried throughout.

* Everything L2 and L3 record.
* Slow-consumer disconnects on the event stream. The hub drops a subscriber
  that cannot keep up, which is correct behaviour and a signal that this
  configuration has found a limit.
* CDR and report latency while the ledger is being written to at full rate.
