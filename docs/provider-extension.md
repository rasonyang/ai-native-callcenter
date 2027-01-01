# Adding a voice provider

The extension point is the wire protocol, not Go.

`internal/provider` is a client for the OpenAI Realtime protocol plus a
`Profile` describing how a particular vendor speaks it. Adding an engine that
speaks that protocol means adding a profile and a name for `AICC_PROVIDER` —
never a second client, never an interface with two implementations behind it.

This is not an accident of the current code. Four engines already ship that way
(OpenAI, Grok, Qwen and the Realtime gateway) and they differ only in values: an
endpoint, a model, a dialect of the session payload, and a handful of
behavioural traits discovered by calling them. A fifth that speaks the same
protocol differs in exactly the same way.

Only a different **protocol** earns another client, and two have. `doubao` is
ByteDance's full-duplex dialogue API, and `internal/provider/doubao` is the
client that speaks it. That is the same rule applied rather than an exception
to it — `internal/transcribe` has held two clients under the same sentence since
it was written, for the same reason. A new *engine* on a protocol already spoken
here is a profile; a new *grammar* is a client, and the test is lifecycle
rather than field names. Doubao bootstraps its session and waits to be told it
exists, has no way to ask for a turn, announces neither the start nor the end of
the caller speaking, returns tool results as items with a role, and ends with a
handshake. None of that is expressible as values in a `Profile`.

`gemini` is the other. `internal/provider/gemini` speaks Google's Live
bidirectional API (model `gemini-4-live`, pinned in the client): the session is
configured in a setup frame (carrying the flow's tools, except when the flow has an
opening line: the tools then follow the opening in one `contextUpdate`, see
[gemini-findings](design/gemini-findings.md)) and a mid-call change of instructions or
tools is one `contextUpdate` frame; the model stops generating before
its turn is complete, so the client closes a turn on its own boundary; tools are
blocking; a line is a text turn.

Another client changes nothing above it. It lives in its own sub-package, it
implements the same provider-neutral `VoiceSession`, and every event it produces
is one the Realtime client already produces. It shares transport and audio
plumbing — `wsconn`, `provider.Watchdog`, `provider.MergeHint`,
`provider.SayExactly`, `internal/provider/pacer` — only where ownership,
lifetime and failure behaviour are identical, and it shares no protocol event,
ever. Decoding is where clients are supposed to differ, and factoring that
together is the abstraction layer this rule exists to prevent.

A new client passes `Profile.DialBudget()` to `wsconn.Dial` and waits the same
budget for the provider to confirm the session, as every client does: that is
what `AICC_PROVIDER_DIAL_TIMEOUT` sets (#240). A budget of `0` is not refused;
`wsconn.Dial` silently falls back to its default, so a client that leaves it
out ignores the setting without a sign.

`Watchdog` comes with one duty. Its `OnStall` runs on the watchdog's own
goroutine and emits, so the read loop that owns the client's event channel calls
`Stop` before its last events. `Stop` waits for a stall in progress, so nothing
follows `CLOSED` and nothing sends on a closed channel, which would take the
whole process down.

## What a profile is

Every field of `provider.Profile` exists because a vendor forced it to
(`internal/provider/profile.go`):

| Field | What it settles |
|---|---|
| `Name`, `Endpoint`, `Model` | Who this is and where it answers. Both are overridable per deployment. |
| `APIKeyEnv` | The environment variable the credential comes from — the vendor's own name for it, not an `AICC_*` setting |
| `Style` | `GA` nests audio settings under `session.audio.input/output`; `BETA` is the older flat shape. Both are in the wild. |
| `Voice` | The profile's default voice, used only when the flow does not name one |
| `AcceptsTemperature` | Whether the provider client sends `SessionConfig.Temperature` (the flow's `global.temperature`). Nil leaves the provider's default on every profile. True on qwen (`session.temperature`, documented range [0, 2), default per model and undocumented for ours) and gemini (`setup.generationConfig.temperature`). False on openai (the GA `session` object has no such field), grok (accepted and echoed for any number, but no effect on output was seen at 3 samples per value, grok-findings 5.3), gateway (none documented) and doubao (no sampling parameter in its session body). A profile without support ignores the field and logs that once per process, not once per call. Only the opening session configuration carries it: never a mid-call instruction update, and not the Realtime client's retry after a rejected `session.update`, which drops the optional fields. |
| `AcceptsTranscriptionLanguage` | Whether, with no `TranscribeModel`, the opening session configuration still tells the provider's own input transcriber the call's language, alone (Beta: `input_audio_transcription.language`; GA: `audio.input.transcription.language`), so a one-syllable reply is not written in another language. True on qwen only, measured (qwen-findings W-Q19, #602). False on openai (it names a model and sends the language with it), grok (the engine transcribes unasked and was exact on 9 of 9 clips, no language probed), gateway (not probed), doubao and gemini (clients of their own). Only the opening session configuration carries it: the reduced retry drops it and a mid-call update never has it. |
| `AcceptsResponseToolChoice` | Whether a line's `response.create` carries `tool_choice: "none"` in its `response` object, so the turn that says a line (`SpeakText`: an announce, the wait line) does not call a tool. No other request carries it. True on openai (documented, not measured). False on qwen (accepted and ignored, as is `response.tools: []`: a line asked for over an unanswered call repeated the call; qwen-findings W-Q8), grok (undocumented, not measured) and gateway (refused as "Unsupported parameter", which would cost the line). Whatever the profile, the client never hands out a call made in a line's turn and deletes its item when the turn ends; a turn that called a tool and said nothing is asked for once more (see "A line's turn that calls a tool" below). |
| `NeedsToolFreeLineDirection` | Whether a mid-call line's direction (`SpeakText`) also bans any tool call in its turn and says the tool the line mentions is already running, in place of the plain `SayExactly`. True on qwen only (qwen-findings W-Q8). The opening line and a tool result's hint keep `SayExactly`. |
| `DropsToolResultAfterLine` | Whether a line spoken while a tool call is still owed (`SpeakText` between the call and its result) ends the turn the call belongs to, so the result sent afterwards is dropped with no error and never answered. When it is true the orchestrator says no wait line over a slow HTTP tool (#286). True on doubao (doubao-findings W-D10). Also true on gemini, by a different mechanism: a line is a text turn, and a text turn over a pending blocking call makes the service withdraw the call (`toolCallCancellation`), after which its result gets no reaction (2 of 2, one by text and one by speech, 2026-12-03). The Realtime profiles owe the result's turn past the line and answer it. The orchestrator reads it, not a client. |
| `PinsModel` | Whether the client fixes the model itself (doubao: a protocol version constant in its client; gemini: the model constant), so `AICC_PROVIDER_MODEL` does not reach the engine. `ApplyOverride` ignores the setting for such a profile: `Model` keeps the value in use, which the startup log and `aicc doctor` show, and the documented quota stays. True on doubao and gemini only; elsewhere an overriding model replaces `Model` and clears the profile's limits, whose figures belong to the default model. |
| `TranscriptLeadsAudio` | Whether the transcript of the model's own speech reaches the client ahead of the audio it transcribes, so a turn's words are known before the caller would hear them. Where it is true the session holds a turn's audio while its words could still be only tool talk (a tool's name, "工具调用", "tool call", "调用") or could still begin with the phase preamble ("当前环节：", "Current phase:", #739), and drops a turn that is nothing but tool talk or that begins with the preamble, unplayed; an ordinary turn is not held, because its words have already diverged when its first audio arrives (#623, design 02 §5 "Tool talk"). Where it is false the session only counts such a turn (`aicc_bot_tool_talk_total`, `aicc_bot_phase_preamble_total`, `MISSED`): holding audio for words that come after it would delay every turn. The same flag decides the direction leak guard (#797): a turn whose words contain the wording of a say-exactly direction (`provider.DirectionMarkers`) is cut at it, its later audio dropped, only where it is true; elsewhere it is counted (`aicc_bot_direction_leak_total{outcome,provider}`, `MISSED`). True on qwen only, measured: the transcript came first in all 43 responses of the 2026-11-19 probes. Unmeasured on openai, grok, gateway and doubao. `aicall` reads it, not a client. |
| `SessionLimit` / `SessionPeriod`, `TokenLimit` / `TokenPeriod` | The account's quota, each a count over a period: session starts (connection establishments) and tokens, input and output together. Set only where a vendor document states it for the profile's own default model; a limit of 0 is unknown, a zero period is 60 s. Campaign admission and a campaign call's session start pace themselves by them; `AICC_PROVIDER_SESSION_LIMIT` / `_PERIOD` and `AICC_PROVIDER_TOKEN_LIMIT` / `_PERIOD` (or the per-minute `AICC_PROVIDER_SESSION_RPM` / `AICC_PROVIDER_TOKEN_RPM`) override them. See [Quota](#quota). |
| `AcceptsG711` | Whether telephone audio passes through untouched. True removes conversion from the hot path entirely. |
| `LinearInput` / `LinearOutput` | The PCM formats used when it does not. Fixed by the vendor, not negotiated. |
| `CancelsResponseItself` | Whether it stops generating when it hears the caller, or has to be told |
| `ControlsInterruption` | Whether the client can switch off the server's two reactions to speech (`create_response:false`, `interrupt_response:false` in `turn_detection`), so that a one-word acknowledgement neither cuts the response nor is answered, and the call decides from the transcript (`docs/design/11-backchannels.md`). True on openai only, measured. With it the client asks for the caller's turn itself (`provider.CallerTurnController`) and sends the cancel of an interruption (so openai's `CancelsResponseItself` is false). **No control** on qwen and grok (the fields are accepted and ignored), doubao and gemini (none) and gateway (honoured, but its own barge-in hold hides short speech during playback): they keep their own interruption, and the session limits the damage after the fact. |
| `NeedsCueForFirstTurn` | Whether it refuses to speak into an empty conversation. Our bot greets first, so those providers need a synthetic cue. Where the flow names an opening line, the cue is its say-exactly direction, and the client deletes that caller message when the opening turn ends (`removeOpeningDirection`, qwen-findings W-Q11); the bare greeting cue of a flow with no opening line stays in the conversation. The refusal is not only the first turn's: a mid-call line asked for while the conversation holds no caller message (the callee has said nothing and the opening's direction is gone) carries its direction as a caller message for that one turn, deleted when the turn ends, and a line refused for the want of one is asked once more that way (qwen-findings W-Q21). |
| `NeedsDirectedLineInConversation` | Whether a mid-call line (`SpeakText`) must also be put in the conversation as a caller message carrying the same `SayExactly` direction, ahead of the request that carries it as a per-response override. True on qwen, where the override alone lost to the conversation already there (qwen-findings W-Q1, W-Q22). A closing line (`isClosing`) keeps its message for good: the call is ending and has no later turn to spoil. Any other line's message is there for that one turn and is taken out when the turn ends (`removeAgainDirection`, W-Q10); a line asked while a tool call handed to the consumer still waits for its output (the wait line, #286) keeps the override alone (W-Q8). On a client that can also answer without a turn (`QuietToolAnswerer`), the answers of a tool batch whose last move owes a non-terminal phase's line are held to the response's end, sent without a turn, and the line is the turn after them (#797, W-Q24). |
| `IgnoresOverrideOnceTalking` | Whether a `response.create` carrying only a per-response `instructions` override is silently dropped once the conversation holds a turn: no `response.created`, no error. True on grok (0 of 5; grok-findings 5.2). Every mid-call line asked for with `SpeakText`, closing or not, then goes into the conversation as a caller message first and the override follows (3 of 3 verbatim) — the same message `NeedsDirectedLineInConversation` puts in, but kept in the history. The opening line is exempt: the override alone works on an empty conversation. |
| `RequiresTerminalAnnounce` | Whether the engine speaks only words it is handed: *no* text will make it take a turn. Stronger than `NeedsCueForFirstTurn`: a cue is something a client can invent, and this says there is no cue at all, so a phase the call stops at must carry its own words or the caller hears silence, and a publish is refused otherwise (`flow.RequireTerminalAnnounce`, `TERMINAL_ANNOUNCE_REQUIRED`). The same capability decides how the closing line travels. Where it is true (doubao) a tool result that moves the call into a terminal phase carries the phase's instruction and the line is said with `SpeakText`, which is exact by construction; the session limit also has no cue to ask for a goodbye or handover with. Where it is false (openai, grok, qwen, gateway, gemini; grok measured in grok-findings 5.2, where a tool-result hint was verbatim 3 of 3) the tool result carries the line as its hint (`SayExactly`), so the turn the result produces is the line, because a line asked for on top of the result lost to it on qwen (qwen-findings W-Q1). |
| `PlaysClosingLineFromClip` | Whether a fixed closing line that a tool led to is played by the platform from a recording this engine made of it, instead of being asked for in a second turn (`docs/design/02-ai-voice.md` §6, #382). Before setting it, measure that the engine says a line word for word in a session of its own and sounds the same there, that it stays quiet after a result that asks for no turn (`QuietToolAnswerer`) and still answers the caller's next question, and that it takes the echo of the clip for the caller no more often than that of its own line. True on qwen only, measured (qwen-findings W-Q26); unmeasured elsewhere. |

**Which qwen model the qwen rows describe.** Every qwen trait above was first
measured on `qwen-audio-3.1-realtime-plus`. The profile's model has been
`qwen-audio-3.1-realtime-flash` since 2026-11-03 (#463), after the traits were
re-measured on it (qwen-findings, "Model: qwen-audio-3.1-realtime-flash"). Plus stays selectable with
`AICC_PROVIDER_MODEL=qwen-audio-3.1-realtime-plus`.

The last six are the interesting ones. They are not configuration in any
meaningful sense — they are findings. Each was written down after a live call
behaved differently from the documentation, and each is a bug somewhere else in
the call if it is wrong.

A profile answered by a client other than the Realtime one fills in only what
that client reads. `DoubaoProfile` leaves `Style`, `TranscribeModel`,
`AcceptsTranscriptionLanguage`, `CancelsResponseItself`, `ControlsInterruption`,
`NeedsCueForFirstTurn`, `NeedsDirectedLineInConversation`,
`AcceptsResponseToolChoice`, `NeedsToolFreeLineDirection` at zero, and
says so in its doc comment: a trait nothing reads is worse than an absent one,
because the next person takes it for a statement about the vendor.

**Mid-call instructions (`UpdateInstructions`, an instructions-only
`session.update`).** Qwen: MEASURED 2026-10-15 to be obeyed from the next reply,
mid-reply included, with tools surviving (qwen-findings W-Q7; the doubao
counterpart is doubao-findings W-D9). OpenAI (`gpt-realtime-2.1`, G.711 mu-law
passthrough): MEASURED 2026-10-15 with the same test and arms,
`TestLiveOpenAIMidCallInstructions`
(`internal/provider/live_instructions_test.go`), three sessions per arm, 15 in
all, no error frame and no close. Appended paragraph making every answer begin
"好的，王先生":

| Arm | Obeyed |
|---|---|
| Control, no update | marker in 0 of 9 replies |
| Update while idle, then two questions | 6 of 6 (answer before the update plain 3 of 3) |
| Update while the first answer was speaking, then two questions | 6 of 6; the spoken answer was not marked |
| Tool control (no update) | `lookup_order` called 3 of 3 |
| Tools declared at start, update adds the marker rule | tool called 3 of 3; reply after the result carries the marker 3 of 3 |

So an instructions-only update is a sufficient phase change on openai, mid-reply
included, and tools survive it. NOT MEASURED, as on qwen: conflicting or repeated
updates, a slot value recalled verbatim, an update late in a long call. Run
with `-count=1`. Every engine this repository ships (openai, grok, qwen, gateway, doubao, gemini) applies a
mid-call instruction change at once; the provider layer assumes it.

**A line's turn that calls a tool (#351).** A line asked for mid-call
(`SpeakText`: a phase's `announce`, the wait line) can come back as a turn that
calls a tool instead of saying it. The client never hands that call out and
deletes its item when the turn ends (W-Q8). If the turn ran to its end and
none of its audio reached the consumer, the client asks for the line once
more, on every Realtime profile, with no branch on the name. Once only: if the second turn calls a tool too, the line is given up with a
WARN, and the caller hears silence until they speak or the dead-air watch
prompts them. A turn the caller heard, a turn cut short (by the caller, a
keypress or a newer line) and a caller who has started speaking are never asked
again. Doubao has no such turn: its
`SpeakText` commits text the engine synthesises. Measured on qwen in
qwen-findings W-Q10.

### What a non-terminal `announce` gets, by engine (#797)

| Engine | How the line is asked for | Said as written | Checked |
|---|---|---|---|
| openai, gateway | override alone | best effort | yes: once more if not said |
| grok | direction as a caller message, kept, then the override (`IgnoresOverrideOnceTalking`) | best effort (3 of 3 verbatim, grok-findings 5.2) | yes |
| qwen | direction as a caller message for that turn only, then the override (`NeedsDirectedLineInConversation`); the wait line keeps the override alone; after a tool move, the response's results go first, without a turn (W-Q24) | best effort; production rate unmeasured since the change (qwen-findings W-Q22, W-Q24) | yes, and a direction read aloud is cut (`TranscriptLeadsAudio`) |
| gemini | a text turn carrying the direction; refused while a tool call waits for its result (`ErrLineOverToolCall`) | best effort | yes |
| doubao | committed text | exact | passes |

The check is `aicall`'s `phase_line.go`: the turn's end is judged against the
rendered line by the opening's rule (`judgeLineWords`, #715); a turn with no
transcript counts as said if it played. A line not said is asked for once more,
after the caller has heard the turn, or at once when nothing played; not when
the caller cut or spoke over it, the flow left the phase, an ending is armed or
under way, the session is sealed, or the provider is already asking for the line
again (W-Q10). A second miss logs WARN `the phase line was not said`. Counter
`aicc_bot_phase_line_total{outcome,provider}`: `SAID`, `SAID_AGAIN`,
`ASKED_AGAIN`, `NOT_SAID`, `CUT`, `SKIPPED`.

These lines are not rendered as audio ahead of time. A fixed closing line is, on
qwen (`PlaysClosingLineFromClip`, #382).

## Quota

A provider's quota is a rate, not a population (#604): what the vendors here
document is session starts and tokens, each a count over a period (per minute
in the documents below), and Qwen's page says outright that connections held
at once are not limited ([design 06 §4](design/06-capacity.md)). The profile
carries the two limits only where a vendor document gives them for its own
default model, and `ApplyOverride` clears them when `AICC_PROVIDER_MODEL` names
another (not on doubao, whose client pins its protocol version):

| Profile | `SessionLimit` per `SessionPeriod` | `TokenLimit` per `TokenPeriod` | Source |
|---|---|---|---|
| qwen (`qwen-audio-3.1-realtime-flash`, Beijing) | 60 per 60 s | 100000 per 60 s | [Model Studio rate limits](https://help.aliyun.com/zh/model-studio/rate-limit), "Qwen-Audio-Realtime", read 2026-11-18: RPM counts connection establishments, TPM is input plus output, no concurrency limit |
| doubao (per application id) | 60 per 60 s | 100000 per 60 s | DOC-A in [doubao-findings §9](design/doubao-findings.md) |
| gemini | 0 | 0 | no vendor number sourced; model pinned, so a model override changes nothing |
| openai | 0 | 0 | depends on the account's usage tier |
| grok | 0 | 0 | no vendor number sourced |
| gateway | 0 | 0 | the gateway's own deployment |

A deployment on another model, another region or another plan states its own
(#644), each limit as a count over the vendor's period:
`AICC_PROVIDER_SESSION_LIMIT` with `AICC_PROVIDER_SESSION_PERIOD` (a Go
duration; empty is 60 s), and `AICC_PROVIDER_TOKEN_LIMIT` with
`AICC_PROVIDER_TOKEN_PERIOD`; or per minute with `AICC_PROVIDER_SESSION_RPM` and
`AICC_PROVIDER_TOKEN_RPM`, never both forms of one limit. Empty keeps the
profile's, `0` turns a limit off. A raised quota read on one deployment, 3
starts per 1 s and 60,000 tokens per 12 s, is `3` / `1s` and `60000` / `12s`.
`aicc doctor` prints the limits in force and where each came from.

What every client does for it, through `provider.Quota` (`internal/provider/quota.go`),
which shares no protocol event:

- **A failed start is a number.** Every failure before the session is
  confirmed becomes a `provider.StartFailure`, counted on
  `aicc_provider_dial_failures_total{provider,status,reason,limit}` and logged with
  the upgrade's request id (`X-Request-Id` on the Realtime vendors,
  `X-Tt-Logid` on doubao, none on gemini). `status` is the HTTP status of a refused upgrade,
  `CLOSE_<code>` for a close during setup, `ERROR_EVENT`, `TIMEOUT` or
  `NETWORK`; `reason` is `QUOTA_EXCEEDED` (a 429, or vendor text: quota, rate
  limit, throttling, too many requests, `ExceededConcurrentLimit`),
  `AUTH_REJECTED` or `OTHER`. `limit` is, for a quota refusal, the limit it
  spoke for: `REQUESTS` (session starts) or `TOKENS` where a vendor document
  or a production log says the words name it, `UNKNOWN` otherwise (a bare
  429 included), and empty for any other failure (#652); campaign admission
  holds for that limit's period. A new vendor's texts join the lists in
  `internal/provider/quota.go` with their source. Callers ask
  `errors.Is(err, provider.ErrQuotaExceeded)`, never the vendor's words. Its
  text is the original error's. A start the call gave up on is not counted.
- **Tokens are counted** from each response's reported usage:
  `aicc_provider_tokens_total{provider,direction}`. The Realtime client reads
  `response.done.usage` (`input_tokens`, `output_tokens`, `total_tokens`;
  OpenAI and qwen both send them); doubao reports usage on its own trailing
  `response.done`, and it is counted the same way.
- **Rate-limit headers are read when present** (`X-RateLimit-*` and
  `x-ratelimit-{limit,remaining,reset}-{requests,tokens}`), logged once per
  session and published as `aicc_provider_ratelimit_limit` / `_remaining`. None
  of the vendors here was seen sending one.
- **The process's rate meter is fed** (`internal/provider/ratemeter`): the
  orchestrator counts each start just before the session is made (a campaign
  call's after waiting, at most 2 s, for room in the session period, #644),
  and the client reports tokens and quota refusals (a refused start, or a
  quota error mid-call), through the `provider.WithMeter` option. Campaign
  admission reads it (design 10 §6.3); nothing else decides on it. The
  campaign call's wait is FIFO and bounded by `ratemeter.StartWaitBound`
  (`aicall.Orchestrator.startSession`); an inbound call's start is counted and
  never held.

A new client wires the same: build a `provider.Quota` with its own request-id
header, hand `Refused` every failure before its session is confirmed, `Spent`
every usage it decodes, and `RefusedMidCall` a quota error after the start.

## Grok (xAI Grok Voice)

`AICC_PROVIDER=grok`, key `XAI_API_KEY`, `wss://api.x.ai/v1/realtime`, model
`grok-voice-3.0`: a profile on the Realtime client (issue #226). Evidence:
[grok-findings](design/grok-findings.md).

Its dialect is absorbed by the shared client, with no branch on the profile's
name: the `ping` event is ignored; `...input_audio_transcription.updated` is
cumulative and is not a transcript line; `...transcription.completed` is final
only when its `status` is absent or `completed` (a repeat with `in_progress` is
dropped), so a caller utterance is exactly one line; a refused `response.cancel`
("no active response found", code `invalid_request_error`) within the cancel
window of one this client sent is not an error; a `conversation.item.truncate` on
an unknown id gets no answer at all.

The silent drop is why the trait exists, and the client does not wait on it
for ever: every `response.create` it sends waits at most
`responseCreatedTimeout` for `response.created` (the watchdog only watches an
open response, so nothing else would end that wait). On expiry the floor is
given back with one WARN and a count in `aicc_provider_response_unanswered_total`;
a line waiting for the floor is then asked for instead, otherwise the request is
retried once (a line with its direction put in the conversation), and a retry
that is dropped too is given up. A request that was only late makes the provider
refuse the retry, which the client recognises as its own and does not report.
The same holds on every Realtime profile, with no branch on the name.

One ordering rule: audio sent before the session configuration is
acknowledged leaves the session deaf, with no error. `Start` returns only after
`session.updated`, and `aicall.Session.Start` starts the caller-audio pump after
`model.Start` returns (`TestNoCallerAudioReachesTheModelBeforeItsStartReturns`).
As on gateway, doubao and gemini, set `AICC_TRANSCRIBE_PROVIDER` when live transcription
of the human phase is on: xAI has no recogniser client here.

## The steps

1. **Verify against the real endpoint first.** Everything above is
   unknowable from a specification. Every client keeps that verification beside
   itself, in a `live_test.go` gated on the same variable:

   ```sh
   AICC_LIVE_PROVIDER_TEST=1 go test ./internal/provider/... -run Live -v
   ```

   It spends real API credit, which is the point: the alternative is finding
   out during a call.

2. **Write the profile.** A constructor beside `OpenAIProfile` and
   `QwenProfile`, with a comment on every trait saying what was observed. A
   trait with no observation behind it is a guess, and guesses here fail at the
   worst moment.

3. **Register it.** Add the name constant, and one entry to `voiceProviders`
   in `cmd/aicc/providers.go`: the name, the profile constructor and the client.
   The client is `realtimeClient` for a profile on the Realtime protocol, and
   the new package's `New` for a new protocol (it returns a
   `provider.VoiceSession`). This is the only registration in Go: the accepted
   names in the refusal of an unknown `AICC_PROVIDER` come from it, in its
   order, and a name without an entry gets no profile and no client — never
   another vendor's. It is in the composition root because a client in a
   sub-package of `internal/provider` cannot be built from inside it. The tests
   of `cmd/aicc` then fail until the name has its row in the client table and
   each trait table, its quota case and its place in the refusal's text.

4. **Register the setting.** `.env.example` gets the new name in the
   `AICC_PROVIDER` comments (the accepted values, the endpoint and model
   defaults, the key variable) and an empty line for the key. `deploy/install.sh`
   gets the name and `provider_key_var`'s case. A test compares both with the
   registry.

5. **Note the voices.** Voice names are provider-specific and a deployment runs
   one provider, so a flow names a voice its own deployment offers
   (`global.voice`, published with the persona). List them where the deployment
   documentation lists the others.

## The opening gate

`SessionConfig.OpeningGate` (#98) holds back the request for the call's first
turn. Every client honours it the same way: dial and finish the handshake as
usual, then `provider.AwaitOpeningGate(ctx, cfg.OpeningGate, <closed>)` before
asking for the first turn (the greeting request, the cue a provider needs, the
committed opening line). Nil asks at once, which is what a call without the
setting does. Rules a new client keeps:

- `Start` blocks on the gate and returns after the first turn is requested, so
  the call's audio pumps start afterwards and no caller audio reaches the
  provider ahead of the greeting. The wait is not part of any handshake
  deadline: it runs after the handshake is confirmed.
- It ends early with an error on ctx cancellation or the session closing, and
  closes its socket; nothing may leak.
- Send nothing while waiting. The uplink pacer of a client that has one starts
  after the wait, as it does without a gate: no caller audio exists yet, and
  doubao's measured behaviour (a minute muted with nothing sent was harmless;
  the documented idle release is ten minutes, `doubao-findings.md` §6/§7) makes
  an idle session safe for the length a wait can have.
- A client that has no first turn to ask for (doubao without an opening line)
  has nothing to hold and does not wait.

The gate is built by `aicall.Session` from `AICC_BOT_GREETING_MEDIA_WAIT` only;
a client never builds one. A call that listens first (`global.isCallerFirst`)
does not hold the request for the callee's greeting: the session holds what the
client sends toward the leg instead (`docs/design/02-ai-voice.md` section 4). No audio is sent to a client until its `Start` has returned.

## What never happens

**A widened `VoiceSession`.** It is the seam between the call actor and whatever
client answers, plus its test fake, and it is stated in AICC's own vocabulary —
sessions, turns, speech, tool calls. A protocol concept has never appeared in it
and never will. A second client is added *underneath* it, saying the same
things; the day one of them needs the seam to grow a method named after
something on its wire is the day that client is doing the seam's job.

**A cascade.** ASR + LLM + TTS composed in-process is out of scope permanently
(phase1-decisions A6) — no types, no interfaces, no adapters, no stubs, no
TODOs. The composition is a real and useful thing to build; it is simply
another service.

**Another protocol on a whim.** A new client is a wire protocol's worth of
lifecycle, failure modes and tests, verified against the live endpoint before a
line of it is written. That two have been admitted is not a precedent for
another: each was argued from lifecycle, against the real service, with the
findings written down first. An engine that speaks none of the protocols here
reaches a call through the Realtime gateway, which is what the gateway is for; a
client of its own has to be worth that, and has to be decided rather than
drifted into.

## Attaching another protocol

`AICC_PROVIDER=doubao` and `AICC_PROVIDER=gemini` are the names here that select a
client as well as a profile. Gemini's setup is the same shape as the doubao block
below, with `AICC_PROVIDER=gemini`, `GEMINI_API_KEY=…` and the same separate
`AICC_TRANSCRIBE_PROVIDER`; `AICC_PROVIDER_MODEL` is ignored, the voice default is
`Kore`, and no flow rule is added (a terminal phase needs no `announce`). What
follows describes doubao. What it costs, and what was measured to justify it, is written down in
[doubao-findings](design/doubao-findings.md); what a deployment has to know is
short.

```sh
AICC_PROVIDER=doubao
DOUBAO_API_KEY=…                  # the vendor's own name for it
AICC_TRANSCRIBE_PROVIDER=qwen     # the human phase's recogniser is separate
# AICC_PROVIDER_MODEL is ignored — the protocol version is pinned in the client
```

Two of doubao's properties reach the flows rather than the environment. Voice
names are this vendor's own and go in `global.voice`, as on every provider. And
because nothing this client sends makes that engine take a turn, **every
terminal phase must carry an `announce`** — `RequiresTerminalAnnounce` turns
that into a publish rule, so a flow that would have left a caller in silence is
refused with a reason rather than discovered on a call. The flow's time limit
(`global.maxDurationSec`) is the one ending that rule cannot see: with no
`global.closingTarget` a doubao call is hung up at the limit with no line at
all, because there is no goodbye cue to send. Doubao flows should set
`closingTarget`, whose terminal phase already carries an `announce`. This is
documented, not enforced at publish. An entry phase with no
`announce` is legal and means the bot answers and waits for the caller to speak.

A hangup in a response that was answering the caller is refused before it
runs, and nothing is muted (issue [#484](https://github.com/rasonyang/ai-native-callcenter/issues/484),
`internal/aicall/answer_guard.go`). The evidence is the model's own transcript
deltas of that response up to the moment the call arrived, which every client
already emits as non-final `OUTPUT_TRANSCRIPT` events (the Realtime client maps
both `response.audio_transcript.delta` and `response.output_audio_transcript.delta`;
doubao maps `response.output_text.delta`). A new client needs nothing more than
to emit its deltas before the tool call they precede, in wire order. A client
that synthesises a tool call as a turn of its own (doubao) never has words in
that turn, so the guard never fires there; that is not a trait to set. For the
same reason every hangup on such a client counts in
`aicc_bot_wordless_hangups_total` (issue [#553](https://github.com/rasonyang/ai-native-callcenter/issues/553)),
which counts a hangup that ran from a response with no words, by what the caller
last said; the count changes nothing about the call. The
refusal is held and decided at the response's end only on a client that
implements `QuietToolAnswerer` (below), and there it asks for no turn whenever
its response spoke and nothing else in that response needs one (issue
[#555](https://github.com/rasonyang/ai-native-callcenter/issues/555)); elsewhere
it goes out at once, asking for a turn.

A tool call that would record a customer's interest is judged on the caller's words before it runs (issue
[#612](https://github.com/rasonyang/ai-native-callcenter/issues/612), `internal/aicall/lead_guard.go`). No
protocol names on a tool call the caller item it answers, so the session links them itself
(`internal/aicall/caller_turns.go`): the call answers the latest caller utterance that had ended
(`EventTypeSpeechStopped`) when its response began (`EventTypeResponseStarted`), or on a client that
controls interruption the latest whose turn was asked for (`AnswerCallerTurn`); its final transcript
(`EventTypeInputTranscript`, `IsFinal`) is matched by `ItemID` when the speech events and the transcript
carry the same one, else to the oldest utterance still waiting for one. A new client emits, in wire
order, `SPEECH_STARTED` before anything the speech causes, `SPEECH_STOPPED` before the response that
answers it starts, and the final transcript whenever it comes (the guard waits up to a second for it),
with the same item id on all three where the wire has one; doubao sends none and its final comes before
the speech stops, which works as well. A client that reports transcripts and no speech events has each
final taken as an utterance of its own. One that reports neither has the call's first such call
refused and every later one let through: it is not a trait to set. The opening's timing is judged from the
speech start against the audio the session queued, and from a cut the engine reports itself just before
the speech start; nothing about it is provider-specific.

### A tool result that asks for no turn (`QuietToolAnswerer`)

`VoiceSession.SendToolResult` always asks the model for the turn that answers the
result. A flow whose phase declares `isCallerNext` (`docs/flow-authoring.md` 4.5)
needs the opposite for a slot tool the model called while answering the caller:
the result goes into the conversation and nothing is asked for, because the
caller speaks next. That is a second, optional interface in
`internal/provider/session.go` and not a change to `VoiceSession`, which stays
narrow:

```go
type QuietToolAnswerer interface {
	SendToolResultQuietly(toolCallID, output string) error
}
```

`aicall.Session` asks by type assertion, once, and a client that does not
implement it is never asked: the field then has no effect on that engine and
every result asks for its turn as always.

- **`provider.Realtime` implements it,** so openai, grok, qwen and gateway all
  do, with no trait to set. It sends the same `function_call_output` item
  `SendToolResult` does and nothing else. It does not discharge, add or claim a
  turn: a turn already owed or requested (a cue, a line, a caller turn held under
  an open response) still happens exactly once and reads the result. It does not
  mark the result as unheard (`isResultUnheard`): the answer the caller heard was
  said before the result existed, and a later cut of the reply to the caller's
  next words must not be reported to the model as a result the caller missed.
- **doubao and gemini do not implement it,** and tests assert that. On gemini a
  quiet result has not been probed. Doubao's protocol carries
  all of a response's results in one message, and the model goes on when that
  message arrives (`doubao.Session.SendToolResult`). Whether a result can be
  sent without that has not been measured, so the rule is off there until it has
  been; turning it on is a method on `*doubao.Session` and a live round, not a
  profile trait.
- **A new client** that can send a result without a turn implements the same
  interface. The orchestrator decides when to use it (`closeToolBatch`, and every
  answer once a move has entered a terminal phase without an `announce`,
  `answerInSilence`, #739; with `NeedsDirectedLineInConversation`, also the
  answers of a batch that owes a phase's line, ahead of that line, #797); the
  client only has to keep it from touching its turn bookkeeping.

## Attaching something that is not a vendor

The interesting case is a **Realtime gateway** — a separate service that composes ASR, an LLM and TTS behind the Realtime
protocol, so anything can answer a call without this repository learning how it
works.

From here it is indistinguishable from a vendor. It gets a profile whose
endpoint points at itself, its own `AICC_PROVIDER` value, and its own dialect
if it needs one. It impersonates nobody: it is its own name, speaking a
published protocol.

It is `AICC_PROVIDER=gateway`, `GatewayProfile()`:

```sh
AICC_PROVIDER=gateway
AICC_PROVIDER_ENDPOINT=ws://127.0.0.1:9090/v1/realtime   # empty keeps :8080
REALTIME_API_KEY=…                # the credential the gateway accepts
AICC_TRANSCRIBE_PROVIDER=qwen     # the human phase's recogniser is separate
```

The traits that make it a profile rather than an endpoint override:

- **`AcceptsG711: false`, 24 kHz linear both ways.** It refuses telephone
  audio outright, so both directions resample. Reaching it as
  `AICC_PROVIDER=openai` with an endpoint override would put G.711 on a socket
  that rejects it, and the call would fail on its first frame rather than at
  startup — which is exactly the lie a profile exists to prevent.
- **`TranscribeModel: ""`.** It accepts `audio.input.transcription`, but the
  model and language in it only echo; what recognises the caller is configured
  on the gateway's own profile. A value here would be one nothing reads.
- **`Voice: ""`.** The voice belongs to whichever engine the gateway drives,
  and the flow names it (`global.voice`) — so a name in this profile could
  only be wrong for some deployment. Voice names are the engine's, not the
  gateway's: a flow published for one composition is not portable to another.
- **`CancelsResponseItself: true`.** Its turn detection cancels the response
  when it hears the caller.

The gateway serves plain `ws://` — the official SDKs demand `wss://`, this
client does not — and it is not a recogniser, which is why
`AICC_TRANSCRIBE_PROVIDER` has to be said rather than following
`AICC_PROVIDER`.

Reaching a gateway through an endpoint override alone is still the right way
to *try* one, because the endpoint is configuration and not a constant. It is
the wrong way to ship one, for the reason above: the profile then lies about
which traits hold.

## Where a call's language comes in

Nowhere. A DID's language sets the greeting and the prompt language. The voice comes
from the flow's `global.voice`, or the profile's default where the flow names
none (A7).
It has never selected a provider and reintroducing that mapping is a regression
(phase1-decisions A1). One provider answers every call in a deployment, chosen
at startup, because the vendors that ship here are not all reachable with
acceptable latency from the same network — `qwen` or `doubao` inside mainland
China, `openai`, `grok` or `gemini` elsewhere.
