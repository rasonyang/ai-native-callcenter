# qwen-audio-4-live: findings of the proof of concept (2026-12-31)

`qwen-audio-4-live` is **not** a provider here. Issue #1208 set a gate of five
points that one session model, `beta` or `alpha`, has to pass by itself before a
client is written. Both failed the first two, so the proof of concept ended at
its first step and no client was written.

## How it was measured

- Beijing region, `/api-ws/v1/live`, `delegation` `none`, Chinese. Three sessions
  per session model, one after another, 3.93 minutes in all by the usage the
  service reported.
- Synthesized caller speech. Both directions through 8 kHz G.711 A-law; faint
  noise on the uplink all the time; every event with its own `event_id`.
- One session held: a question (control); a change of `instructions` while idle
  and a question; a long answer, and over it a change of `instructions` and then
  a given line; an interrupting question; then, in five of the six sessions, the same
  change and the same line sent again while idle (in one `beta` session the line
  went as `session.commentary.append` instead of a text item).
- The change was a rule to begin every reply with a set phrase, so obedience can
  be read from the reply. The line was asked for with the wording of
  `provider.SayExactly`, after "stop at once".
- An earlier probe of the same day (about 9 minutes, no telephone band) is quoted
  as "first probe". Its samples are smaller.

## The gate

| Point | `beta` | `alpha` |
|---|---|---|
| 1. A mid-call change of `instructions` is accepted and obeyed, idle and while speaking | **No** | **No**: idle only |
| 2. A given line is said while the bot is speaking, and the old line is not heard again | **No** | **No** |
| 3. An interruption stops the bot, and the client can tell | not measured | not measured |
| 4. The end of a turn can be told from a pause | not measured | not measured |
| 5. Tools work, and an opening line is said | not measured (first probe: tool 3 of 3, opening 3 of 3) | not measured |

How the models sound, amounts and order numbers, the cost of a conversation and
the comparison with `qwen-audio-3.1-realtime-flash` were not measured either.

### `beta`

- **Every change of `instructions` was refused**, 21 of 21 events in 3 sessions:
  12 while idle, 9 while speaking, all `invalid_value`. While idle the same event
  was sent again alone, and then the whole first configuration with only the
  instructions changed; both were refused in all 3. First probe: 5 of 5 refused.
- **A given line over speech silenced the bot and was not said**, 3 of 3. The
  event was accepted, the voice ended about a second later, and nothing followed
  until the caller spoke again 4 s after the event. First probe: 0 of 6 said.
- With the bot idle the line was not said either: 0 of 2 as a text item, 0 of 1 as
  `session.commentary.append`. The wording may matter here: the first probe's
  opening line, asked for at the start of a session, was said.

### `alpha`

- **While idle it can be steered.** A change was accepted 5 of 5 times and obeyed
  in the next reply 5 of 5. A given line was said 2 of 2, after the phrase the
  new rule asked for.
- **While it is replying it refuses everything that was tried**, all
  `invalid_value`: 7 of 7 changes and 7 of 7 lines in 3 sessions, and
  `session.commentary.append` and `response.cancel` once each. The bot talked on.
  The same change and the same line were accepted later in the same session, once
  it was idle (2 of 2 sessions), so it is the state that is refused, not the
  content.
- **Lead, not tested:** the refusal may last until the reply is generated, not
  until it has been played. The transcript of a reply comes in one piece, and in
  the first probe an event sent after that piece, with audio still arriving, was
  accepted, while one sent before it was refused (one session each).

## What this costs a flow

The application speaks up by itself for the time-limit goodbye, a keypress and a
mid-call `announce`, and it moves phases while the bot talks. On `beta` it can
change no phase at all. On `alpha` it would have to wait for the end of a reply
whose length it does not control, with no event of the protocol to cut it short.

## Also seen

- The caller's transcript (`session.input_transcript.delta`) carries `delta`,
  `start_ms`, `end_ms` and an `event_id`. It has no id of the utterance and no
  mark of its end. It sometimes arrived after the bot had begun to answer.
- No event marked the start or the end of a turn on either session model.

## When to try again

When the vendor announces, or a repeat of the first step shows, that one session
model accepts a change of `instructions` **and** says a given line while it is
replying. The first step takes about four minutes of sessions. Points 3 to 5 and
the listening test follow only if it passes.

Three sessions show a fault that is common, not one that is rare. Here every
attempt of a kind failed the same way.
