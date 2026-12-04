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
- **Tools are BLOCKING.** The model waits for a result.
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
- **Transcription.** The conversation session asks for the caller's words with the
  call's language as a hint. The separate transcriber (`transcribe.ProfileFor`)
  knows only openai and qwen, so a deployment with live transcription on says
  `AICC_TRANSCRIBE_PROVIDER` explicitly, as doubao deployments are told; left
  empty it follows `AICC_PROVIDER` and the server refuses to start.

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
