# Gemini provider findings

`AICC_PROVIDER=gemini` runs `internal/provider/gemini`, a client for Google's Live
bidirectional API, model `gemini-4-live`. The provider was added on 2026-09-19,
removed on 2026-10-15 by issue #224 (see "History"), and brought back by issue
#793 after a live round on 2026-12-03 through the client itself. This document
records what was measured then and what was not. Measured milliseconds live here
and nowhere else in the documentation.

## Why it returned

`gemini-4-live` accepts a `contextUpdate` client frame carrying a
`systemInstruction` and/or `tools`. A mid-call change of instructions is therefore
one frame, as on every other engine, which is the assumption the provider layer
makes of all of them (`docs/provider-extension.md`). The earlier model could not
do it, and that was the whole reason for the removal.

Measured on 2026-12-03:

- A code-word rule sent in an update was obeyed in the next reply 5 of 6 times and
  by the reply after that 6 of 6. The control arm, with no update, showed the word
  0 of 6 times.
- An update sent while a turn was being spoken left that turn uncut 2 of 2, and
  was obeyed in the next reply 2 of 2.
- A declared tool survived an update 3 of 3.
- The tool declarations of all 7 seed flows were accepted at setup and in an
  update.

## Wire

- **A protocol of its own**, not OpenAI Realtime, so a third client
  (`phase1-decisions` A6: a new protocol earns a client). It shares only transport
  and audio plumbing with the other two.
- **Audio.** Input PCM16 at 8 kHz (the G.711 mime types are rejected by the
  service), output PCM16 at 24 kHz, both through `media.Converter`
  (`Profile.AcceptsG711` false, `LinearInput`, `LinearOutput`).
- **Model.** The constant `gemini-4-live`; the profile sets `PinsModel`, so
  `AICC_PROVIDER_MODEL` is ignored. Voice default `Kore`.
- **Turns.** Server-side turn detection and interruption only: no
  `ControlsInterruption`, no `QuietToolAnswerer`, no `CallerTurnController`.
- **Tools are BLOCKING.** The model waits for a result. They are declared in the
  setup, except for a flow with an opening line, whose tools follow the opening
  (see "The opening of a flow with tools").
- **Lines.** `SpeakText` is a text turn, said with `SayExactly`: best effort.
  Measured verbatim in the round, in English and in Chinese.
  `RequiresTerminalAnnounce` is false: a text turn makes the model speak.
- **`DropsToolResultAfterLine` is true.** A text turn over a pending tool call
  withdraws the call, so a result sent afterwards is ignored.
- **No reconnect and no session resumption.** A dropped or ended connection
  releases the call (owner decision). A 20-minute active session saw no `goAway`.
- **No request id.** The upgrade answer carried no `X-Goog-Request-Id`. The header
  names seen were Alt-Svc, Connection, Date, Sec-Websocket-Accept, Server-Timing,
  Set-Cookie, Upgrade and X-Client-Wire-Protocol. A failed start is logged with an
  empty id; the client does not read Set-Cookie or Server-Timing.
- **Quota.** No vendor number is set on the profile (`SessionLimit` and
  `TokenLimit` stay 0). Thoughts tokens appear in the usage report and not in the
  total the client meters.
- **Transcription.** The conversation session asks for the caller's words, with a
  language hint on a Chinese call only (`cmn-CN`, #807). The separate transcriber (`transcribe.ProfileFor`)
  knows only openai and qwen, so a deployment with live transcription on says
  `AICC_TRANSCRIBE_PROVIDER` explicitly, as doubao deployments are told; left
  empty it follows `AICC_PROVIDER` and the server refuses to start.

## The opening of a flow with tools

Measured 2026-12-04 on a direct route. On `field_service_appointment`, whose entry
phase tells the model to call `appt_lookup` at once, the model's first act was that
call in 18 of 18 sessions (en and zh) and the line (`SessionConfig.OpeningText`,
asked for as words to repeat) was never said. The other six seed flows said it.

Two variants were measured on the same binary before the design was fixed (line
said as written = similarity of at least 0.8 to the line):

| Setup of the opening | novanet_support en | plan_change en | early_collections en | field_service en |
| --- | --- | --- | --- | --- |
| tools and the flow's instructions (as before) | 0 of 3 | 3 of 3 | not run | 0 of 18 (first act a call) |
| no tools, the flow's instructions | 0 of 3 | 2 of 3 | 0 of 1 | 0 of 1 |
| no tools, a one-line neutral instruction | 3 of 3 | 3 of 3 | 3 of 3 | 3 of 3 |

With the tools removed alone the model no longer opens with a call, but it greets
in its own words ("I can help you with your service questions ...", "I cannot
repeat that") in about half of the sessions: the flow's instructions, not the
tools, are what override the line. So the client withholds both. A session with an
opening line and tools is set up with a one-line persona and no tools
(`openingInstructions`), and the flow's instructions and tools follow in ONE
`contextUpdate` (`buildContextUpdate`) when the opening turn is over, ahead of the
event that reports the end (`releaseContext`): at `turnComplete`, at the end of
the hold after `generationComplete`, when the caller's speech cuts the line
(`interrupted`), on the caller's first `ACTIVITY_START` or transcript (even if the
opening produced nothing), when a keypress or a line fences it, and when the
watchdog abandons it. An `UpdateInstructions` meanwhile replaces the withheld
instructions and sends nothing; no verb changes the tools mid-call, so the
withheld list is always the newest. A failed write is a fatal error event. A flow
with no line, or with no tools, is set up with its instructions and tools and
sends no extra frame.

Measured with that design (7 seed flows, en and zh; N is sessions):

- The line said as written 24 of 24 on the six flows other than
  `field_service_appointment` (N=2 per flow and language) and 12 of 12 on it
  (N=6 per language), similarity 1.00 each; the first act a tool call 0 of 36. The
  first audio came 0.6 to 1.0 s after the setup was accepted.
- `field_service_appointment`, after the line: the model did NOT call `appt_lookup`
  on its own in the following 8 s (0 of 12); it called it after the caller's first
  words 12 of 12, and the result was answered with audio 12 of 12 with no turn
  abandoned (three result shapes, half of them with an instruction update just
  before the result). A flow that relies on "call at once" therefore waits for the
  caller or for the application's own prompt (the dead-air cue).
- Caller speech started 1 s into the line of `mobile_support` cut it 6 of 6; the
  context update had been sent by then, and the request for a repair status was
  answered with a `repair_status` call 5 of 6 (the sixth, in zh, was answered in
  words).
- Tools survive instruction updates sent during and after the opening: 3 of 3
  sessions called a tool, had the result answered, took an update, and called a
  tool again.
- With no line (the cue as the opening, tools in the setup) `field_service_appointment`
  opened with a call 4 of 4. That is what its instruction asks for, and there is
  nothing to say first, so nothing was changed for the cue path.

### "No audio after the tool result"

An earlier round saw 4 sessions in which a result sent for a first-act call was
followed by no audio. The raw frames of all four are explained: three were an EMPTY
answer from the service (`generationComplete` and `turnComplete` with a response
of 6 or 19 tokens plus 32 thoughts tokens, no `modelTurn`, no transcript; the
client reports it as the empty turn it was, within about 0.6 s, and logs "the model
answered with nothing"); in the fourth the model answered the result with a second
call (`appt_slots`) that the probe never answered. Not reproduced since: 0 of 8
sessions on the old setup (tools in the setup, call as the first act) and 0 of 12
on the new one, which has not the call as the first act. The cause is the service,
not the client: no frame of audio was dropped, none was missing from the client.

## Timing

- **First-audio deadline: 4 s.** A first round through a tunnelling proxy saw
  answers to text turns take 0.7 to 13.9 s and led to 20 s; that was the proxy.
  On a direct route (2026-12-04, about 140 sessions) the opening, a cue, a line
  and a tool result were answered in 0.4 to 1.3 s (median about 0.7 s); a model
  that opens with a tool call shows its call in 0.4 to 0.8 s. The largest gap
  inside a turn was 3.0 s.
- **`generationComplete` to `turnComplete`:** a median gap of 0 ms, 4 of 55 over
  300 ms, with no words in between.
- **Interruption by synthesized speech:** the time from the start of the speech to
  the `interrupted` event was 0.8 to 8.5 s over 7 runs.

## Unsettled and open

- In one run with a tool call pending, the call was re-issued after a caller turn;
  in an earlier probe it was not (2 of 2). Not settled.
- Uplink write stalls and dial timeouts were seen only on a host that reaches the
  service through a tunnelling proxy, so they are unattributed.
- **The barge-in acceptance gate has not been run** on this client. The gate of
  2026-09-20 on the earlier client was not met (see "History").
- **No call has been placed by the owner as the caller** on this client.

## History

The first version was added on 2026-09-19 and removed on 2026-10-15 (issue #224)
because the model of that time could not apply a mid-call instruction change: the
configuration was fixed at setup, a user-role turn carrying replacement
instructions was refused 0 of 3 and a model-role turn 0 of 3, and the workaround
(prefixing the new phase paragraph to the next tool result or cue) reached the
model only with the next turn that carried something. The other engines were
measured live on 2026-10-15 to apply an update at once, and the provider layer
assumes that of every engine.

Earlier findings that still bear on the client: the connection was capped at about
ten minutes (the `goAway` notice was never observed); uplink writes stalled on one
development host with the same signature as a tunnelling proxy; the 2026-09-20
barge-in gate failed its zero-miss criterion (2 misses in one round, 1 in the
other) with `interrupted` frames while the caller was silent; the model never
greeted unprompted. The full earlier record is `git show 9f30922:docs/design/gemini-findings.md`.
