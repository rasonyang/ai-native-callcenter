# Doubao provider — findings (2026-09-18)

The evidence record for `AICC_PROVIDER=doubao` and `internal/provider/doubao`: what the client rests on, where
each fact came from, and which of them the documentation does not contain.

**Sources.**

- **DOC-A** — 接入必读, <https://www.volcengine.com/docs/6561/2549732> (updated
  2026-09-04).
- **DOC-B** — 全双工版本 API, <https://www.volcengine.com/docs/6561/2549778>
  (updated 2026-09-11).
- **PROBE** — 28 live sessions against the real endpoint on 2026-09-18, raw
  frames captured in both directions, run from a scratch program with no
  repository change. Every session's `X-Tt-Logid` was recorded.

Each fact below is marked **DOC** (stated by one of the two documents) or
**MEASURED** (observed in the probe). Where they disagree, the probe wins and
the disagreement is the finding.

## 1. Why this is a protocol and not a dialect

Not one of these is expressible as a value in a `Profile`, which is the whole of
the argument for a second client.

- **DOC** The session is bootstrapped: `session.create` and then a wait for
  `session.created` before anything else may be sent. **MEASURED** the
  confirmation echoes only the session id.
- **DOC, and by absence** There is no `response.create` in either document, and
  **MEASURED** no `response.created` in any of the 28 sessions. The engine
  answers audio. Nothing asks it for a turn.
- **MEASURED** No event announces the caller starting or stopping speaking.
  What arrives instead is the transcript of them — `transcription.started`,
  `.delta` (cumulative, not a fragment to append), `.completed` — and the
  client maps the first and last of those to `SPEECH_STARTED` and
  `SPEECH_STOPPED` because they are the only evidence there is.
- **DOC + MEASURED** A tool result is a conversation item with `role: "tool"`,
  not a function-call output, and parallel calls are answered **once**: the
  model continues only after every call in the set has a result, so the client
  holds them until the set is complete and then sends one message.
- **DOC + MEASURED** The session ends with a handshake — `session.close`, then
  `session.closed` — and a socket dropped without it is reported as an error
  against the account.
- **DOC** The uplink is a clock and a keepalive at once: frames are to be sent
  at real time, "too fast **or too slow**" is an error, and a silence nobody
  declared stops the engine answering at all (§7).

## 2. The audio format the client depends on is undocumented

**DOC-A** says PCM output is "24000Hz, mono, 16bit little-endian".
**MEASURED**: `type: "pcm"` is 32-bit float in [-1,1] — every sample finite and
in range across five sessions, and plainly not int16 when read as such. The
value that yields signed 16-bit is **`pcm_s16le`**, which appears in no
document: it is the vendor's own Go demo's default, and nothing else.

Every telephone leg in this application carries linear 16-bit, so `pcm_s16le`
is the one worth having and the client asks for it. That is a dependency on an
undocumented value, taken deliberately, with a detector rather than a hope: a
turn that produced no audio at all is a fatal error. **MEASURED** the same
guard catches the other silent failure this API has — an **invalid voice name
never errors**; `output_audio.started` and `.done` fire around zero bytes and
the caller hears nothing.

**DOC**, both ways, and **MEASURED** equivalent: the format can be set under
`session.audio.output.format` (DOC-B) or `extension.tts.audio_config` (DOC-A).
The client uses the first. With no format named at all the stream is OGG-Opus.

## 3. A turn ends on the audio, not on `response.done`

**MEASURED**: the wire's `response.done` trails `output_audio.done` by
**seconds** on a model turn, and carries usage and nothing else — no ids, no
status. Treating it as the end of the turn would hold every transfer and every
hangup behind a delay the caller can hear, because those fire on the turn after
the one that armed them.

So `RESPONSE_DONE` is raised on **`output_audio.done`**, and the wire's
`response.done` is logged and counted for its usage figures and, with no turn
open, otherwise ignored. Its
field names are known (**MEASURED**: total, input and output tokens with a
breakdown of each) and they arrive after the turn they describe has already
ended above the boundary, which is why they are logged rather than carried on
the event.

## 4. Barge-in is the provider's, and the provider misses some

**MEASURED**: when the caller speaks over a reply, the old response's audio
deltas stop, and the response is ended by a **bare `response.done` with no
`output_audio.done`**, in the same millisecond as the new
`transcription.started`. No stale deltas follow it. That is the one shape in
this protocol where `response.done` means something, and the client reads it as
`INTERRUPTED{SPEECH}` when a turn is open and as usage when none is.

**MEASURED**: a client-initiated `response.cancel` is acknowledged with
`response.canceled` and is followed by a few stale audio deltas, which is why
the client fences deltas from the cancelled response until the next
`output_audio.started`.

**Detection is the provider's.** `Interrupt(SPEECH)` sends nothing upstream —
the server has already stopped — and only `Interrupt(DTMF)` and
`Interrupt(SYSTEM)` send `response.cancel`. There is no client-side voice
activity detection in this package.

**MEASURED, and the reason there was a gate at all**: in one probe of
three identical attempts, a caller talking over a reply was **never detected**
— no transcript, no `response.done`, the reply simply continued. One
observation on a laptop microphone is not a defect rate, and it is not the line
a real call runs on either.

**The gate has now run over a real telephone leg, and it failed.** The owner set
it at ≥10 human interruptions, a cut p50 ≤ 1.0 s, a p90 ≤ 1.5 s and **zero
misses**. Nine calls gave 17 conversational overlaps and 14 cuts: p50 **950 ms**,
p90 **1444 ms**, min 480 ms, max 2380 ms — the latency criteria passed, and
narrowly — and **3 misses**, which the gate does not allow. In the worst of them
a ~380 ms caller utterance 4.1 s into a 10.3 s bot turn was never noticed and the
bot talked on for 6.1 s; the other two ended within 380–480 ms only because the
turn was finishing anyway.

So detection stays the provider's — nothing about the protocol changed — but the
provider is not reliable enough to be the only detector, and **W-D3 below is
required rather than contingent**.

## 5. There is no text cue, and that reaches the flows

**MEASURED**: a lone `conversation.item.create` with `role: "user"` is silently
dropped — no acknowledgement, no reply, with or without an audio-buffer commit.
Only user-and-assistant pairs are accepted, as history. There is no way to put
words in front of this engine and have it take a turn.

Consequences, in order of how far they travel:

- `SendUserText` returns `ErrTextCueUnsupported`, a typed error. The keypress
  report and the dead-air re-engagement cue log it and continue: both are
  simply **unavailable on this provider**. A refused cue restarts the dead-air
  watch (#228), so the next silence is reported one timeout later and
  `noInput.count` reaches the 3 of the closing default (02-ai-voice §6), or an
  authored rule's count, with no prompt between the silences.
- A phase the call does not leave must carry its own words. The profile says so
  with `RequiresTerminalAnnounce`, and a flow whose terminal phases have no
  `announce` is **refused at publish**, with a reason, rather than discovered by
  a caller listening to silence.
- An **entry** phase with no `announce` means the bot answers and waits for the
  caller to speak first. That is legal and sometimes wanted; it is written down
  because it is otherwise indistinguishable from the bug.

What *is* available is speaking a line outright. **MEASURED**:
`speech_text_buffer.commit` speaks promptly, cold and mid-call, and marks the
turn `chat_tts_text`. It **pre-empts** anything in flight — and the pre-empted
response gets no terminal event of any kind, which is why the client closes the
open turn as `INTERRUPTED` itself when the next one starts. It does **not
queue**: a second commit kills the first. And **MEASURED**, `replacement.*` is
silently ignored when nothing is in flight, so both the opening line and every
mid-call one go through `speech_text_buffer.commit`.

## 6. Failure ends the call; there is no reconnect

**DOC-A**'s error table advises reconnecting on 5xx and not retrying on 4xx.
This repository has no mid-call reconnect for any provider and gains none here:
the session's conversation state is unrecoverable, so **5xx and 4xx end the
same way** — a fatal `ERROR`, a call released as `FAILED` with
`MEDIA_OR_PROVIDER_FAILURE`, and the caller rescued to a queue.

**DOC-A** `45000003` "Abnormal silence audio" is a **ten-minute** idle release:
the server drops a connection that has gone that long without interaction. It
is handled as any other fatal error, and logged distinctly because it means the
uplink discipline in §7 failed rather than the network.

**MEASURED**: the `error` frame is `{type, event_id, error:{type, code, message}}`
— `code` is a string — and after a protocol error the server drops the socket
immediately. **MEASURED, and a trap**: a perfectly clean `session.close` can be
accompanied by spurious `error` frames of its own ("the stream is done", "no
session active"). An error arriving after the client has begun stopping is
logged and never raised, or every normal hangup would report a provider
failure.

## 7. The uplink is a clock, and silence has to be declared

**DOC**: 16 kHz mono int16 little-endian, 20 ms frames recommended; sending
faster or slower than real time is an error. **DOC-A/B**: when the client stops
sending frames it **must** send `input_audio_mute.commit`, and
`input_audio_unmute.commit` on resuming, or the engine stops answering. No
timeout is documented. The vendor's own demo sends neither.

Nothing above this package has a concept of muting, and the RTP path upstream is
arrival-driven rather than clocked, so this client paces its own uplink. The
queue, the ticker, the drop-oldest policy and the idle hook are
`internal/provider/pacer`'s; the numbers below are this client's parameters, and
the mute and unmute frames are its own:

- `SendAudio` never blocks; it pushes into a queue of **at most three frames**,
  dropping the oldest on overflow and counting the drop.
- One goroutine on a **20 ms ticker** writes at most one frame per tick, never
  two.
- **25 consecutive empty ticks** send `input_audio_mute.commit`; the tick that
  next finds a frame sends `input_audio_unmute.commit` and then that frame.
- **Nothing is buffered across a mute.** The mute is declared only on an empty
  queue, and the queue holds at most 60 ms otherwise, so no frame from before a
  silence can be delivered after it — audio that old is a different moment in
  the conversation.

**MEASURED**: mute and unmute are unacknowledged, five rapid cycles are
harmless, and a session held muted for a minute with nothing sent produced no
error and answered normally on unmute. **MEASURED**: the server pings on its own
and answers the client's pings, which is what lets `wsconn`'s keepalive be
shared with the Realtime client unchanged.

## 8. Close

**DOC**: send `session.close`, wait for `session.closed`, then close the socket;
a socket dropped without it is recorded against the account. No wait is
documented, so the client's bound is its own (two seconds).

**MEASURED**: the handshake completes quickly and well inside that bound, and
the server does **not** close the socket afterwards in 27 of 28 sessions. The
client closes it. One `sync.Once` moves the session to stopping — which stops
the pacer and starts refusing audio — before `session.close` is written, so no
frame can follow it.

## 9. Quotas

**DOC-A**, vendor-documented limits and not our measurements: **60
`session.create` per minute** and **100k tokens per minute**, both per
application id. The server keeps 20 rounds of history, and instructions plus
context are capped at 12K tokens.

The first of those is why `aicc_provider_sessions_started_total` exists
(`internal/obs/callmetrics.go`). The limit is on *opening* sessions:
`aicc_calls_active`
counts how many are up, not how fast they were created, and a deployment can sit
well inside its concurrency and still be turned away at the door.

## Follow-ups

Filed here because this document is what created them.

**W-D2 — `internal/provider/realtime.go` can lose the final `CLOSED`.** Found
while building this client, in the existing one: `emit` selects on the events
channel and on the session being done, so a `Close` racing the read loop's last
send can win the select and the terminal `CLOSED` event is dropped instead of
delivered. The Doubao client is written so that its read loop is the sole closer
of the channel and `CLOSED` is its last act, which is the shape the Realtime
client should have too. It needs its own test — one that loses the race
deterministically — and then the fix.

**W-D3 — in-package voice activity detection. REQUIRED.** The gate it was
contingent on has run and failed on misses (§4): 3 of 17 overlaps were never
detected, and in the worst of them the bot talked over the caller for 6.1 s. So
an energy-based detector inside `internal/provider/doubao` must raise
`SPEECH_STARTED` and send `response.cancel` rather than wait for the server to
notice. It is still a real cost — a detector is a thing to tune and to get
wrong — but it is no longer optional. It stays inside the package: where the
caller was heard is a property of the protocol and not of the seam.

> A caller spoke for about
> six seconds and the engine produced nothing — no transcript, no turn. A
> detector of our own is also the only way this client can know that happened:
> it is what would let the call path re-arm the dead-air watch on speech the
> engine ignored, and say in the log that a caller went unanswered.

**W-D4 — a held call must not be killed by the dead-media watchdog.** SIP hold —
a re-INVITE with `sendonly` or `inactive`, or simply a held call that stops
sending RTP — has to suspend `internal/voice`'s dead-media watch for as long as
the hold lasts. Today any hold longer than `RTPDeadTimeout` (5 s,
`internal/voice/uas.go`) ends the AI leg, on **every** provider. The doubao pacer's side of a hold is already correct — it mutes and
the provider is content — so this is the leg's problem, not the client's. The watch now has states (`never-received`,
`flowing`), and hold should become its `suspended` state (see `mediaState` in
`internal/voice/uas.go`) rather than a special case beside it.

**W-D6 — a startup line that reads as a bug (cosmetic).** `voice provider
selected … transcribesCaller=""` prints the profile's own transcription model. On
doubao there is none, so the line says `transcribesCaller=""` even when
`AICC_TRANSCRIBE_PROVIDER` is configured and the caller is in fact being
transcribed, which reads as "caller transcription off" to anyone checking a
deployment from its logs.

**W-D8 — what an operator reads about a doubao failure.** Whether code `45000003`
(§6) should get a cause of its own is a judgement — it is an idle release and not a
lifetime cap — but today the CDR cannot tell it from a fault.
And `aicc_provider_ws_errors_total` counts a failed doubao session twice, once
for the error frame and once for the session end it causes; one session that
ended badly should be one.

**W-D9 — a mid-call instruction change is obeyed (issue #13). MEASURED,
2026-10-15, for an appended style directive; the edges below are open.**
`Session.UpdateInstructions` sends a full `session.update` (instructions plus
every tool, since tools are a full overwrite here). The live server accepted it
in every session (no error frame, no close) and applied it to the dialogue
already in progress.

The test is `TestLiveDoubaoMidCallInstructions`. The standing instructions are a
persona; the update is the same persona with one paragraph appended, the way a
flow changes phase, requiring every answer to begin with "好的，王先生" — a
phrase the model never says unprompted. The caller's questions are synthesized
speech (qwen3-tts-flash, voice Cherry; how the clips were made is in the test's
comment) streamed at real-time pace between stretches of room tone, because
this provider takes no text turns (§5). Three sessions per arm, 15 in all.

| What was tried | Obeyed |
|---|---|
| **Control**: no update, three questions | marker in **0 of 9** replies |
| Update while idle, after the first answer; then two more questions | **6 of 6** — the first reply after the update and the next one |
| Update sent while the first answer was still being spoken; then two more questions | **6 of 6**; the answer being spoken was not cut |
| Tools declared at start; the update adds the marker rule and "call `lookup_order` on an order question"; the order question after it | tool called **3 of 3**, reply after the tool result carries the marker **3 of 3** |
| **Tool control**: tools declared, no update, the same order question | tool called **3 of 3** |

- **Tools survive the full overwrite.** The tool was declared at start and
  re-sent with the update, and the model still called it afterwards. The tool
  control shows the order question calls it with no instruction at all, so the
  tools arm proves survival, not that the phase paragraph caused the call.
- **A tool call does not hide the marker.** In the tools arm the model said
  "好的，王先生，我这就为您查询订单状态" before calling the tool, so the
  line before a tool call also follows the new instructions. That speech arrived
  with a non-fatal `the provider stopped partway through speaking` error and its
  transcript only after the call, in all three sessions; it is the existing
  turn-abandoned path of §4, not a consequence of the update.
- **One quirk.** In two replies of one speaking-arm session (#3) the
  marker opened every line, not only the reply (`好的，王先生，…\n好的，王先生，…`).
  The instruction is applied literally; a real phase paragraph should say what
  it means to repeat.

**NOT MEASURED**: a long or conflicting instruction (a second update that
contradicts the first), many updates in one session, an update that carries a
slot value the model must recall verbatim (the marker is a style rule, not a
fact), whether an update interacts with the provider's own history truncation
late in a long call, and a phase paragraph that competes with a tool result's
hint. The test measures obedience of a style directive, which is the easiest
kind to check and not proof that every instruction is followed.

**W-D10 — a line spoken while a tool call is owed loses the call's result
(#286). MEASURED, 2026-10-22.** The wait line said over a slow HTTP tool is a
`SpeakText`, which this client sends as `speech_text_buffer.commit` (SayHello),
and it goes out while the engine is waiting for the call's result. The engine
speaks the line and then drops the result: no reply, no error, no ack.

`TestLiveDoubaoWaitLine` reproduces it with the order question of W-D9
(`testdata/q_order.pcm`), the `lookup_order` tool and the wire logged. One
session per arm, a minute apart:

| Arm | What follows the call | Result answered |
|---|---|---|
| control | the result after 2.5 s, no line | **1 of 1** ("您好，您的订单12345已经发货，预计明天就能送达了。") |
| line | after 1 s the line by `speech_text_buffer.commit`; the result once the line's turn ended | **0 of 1** |
| replacement | after 1 s the line by `speech_text_buffer.replacement.append` + `.commit` (ChatTTSText); then the result | **0 of 1** |
| line-commit | as line, then `input_audio_buffer.commit` after the result | **0 of 1** (only `input_audio_buffer.committed` came back) |

The wire shows why. In the control arm the answer's
`response.output_audio.started` carries the `question_id` of the caller's
question (the `item_id` of its transcription), the round the call belongs to.
In the line arm the SayHello line opens a **new** `question_id`
(`59367462439257090`, where the caller's was `59253475487011842`). The
`conversation.item.create` with the call's `call_id`, sent 1.5 s after the line
ended, gets nothing back: no `conversation.item.added`, no error, no turn. The
ChatTTSText line stays in the caller's round (same `question_id`), but it is
that round's reply, and the result after it is dropped all the same. Forcing a
turn with an audio commit does not bring the result back.

The client was not at fault. The result went out (`conversation.item.create`,
the right `call_id`) whether it arrived after the line
or during it, when the client holds it until the line's turn ends.

**Consequence.** `Profile.DropsToolResultAfterLine` is true on doubao, and the
orchestrator says no wait line where it is set. On doubao a caller waits through
a slow tool in silence, as before #286, and gets the answer. The client's hold
stays: a result set that completes while any committed line is in flight still
goes out after the line's turn.

**NOT MEASURED**: a line committed *before* the tool call (in the turn that
calls it), a result sent while the line is still being spoken without the
client's hold, the model's own filler before a call (the tool turn carries no
audio here), and whether a re-sent call or a context item
(`conversation.item.create` with a user/assistant pair) could carry the result
into the new round.
