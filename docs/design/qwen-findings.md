# Qwen — live regression findings (2026-09-20)

**Qwen is not a client.** It is a `Profile` of the shared OpenAI-Realtime client
(`internal/provider/realtime.go`) — a name, an endpoint, a model and a dialect,
exactly as `docs/provider-extension.md` describes a profile. There is no
`internal/provider/qwen`, and `internal/provider/pacer` is **not** on this path:
the doubao and gemini clients use it.

## 6. Defects

**W-Q1 — a phase's `announce` was not reliably said as written on qwen: 4 of 7.**
The direction went **only** as `response.instructions`; the opening turn sends the same
direction **twice** — once as the override and once as a fake caller message,
because qwen is `NeedsCueForFirstTurn`. Single steering measured 4 of 7; double
steering measured 8 of 8.

What ships: a closing line that a tool result brings
rides in that result (A5c, below), on every Realtime profile
(`RequiresTerminalAnnounce` false); any other line, on a profile with
`NeedsDirectedLineInConversation` (qwen) and except the wait line (W-Q8), also goes as a user
`conversation.item.create` strictly before the `response.create` that still
carries it as the override. A closing line's item stays; another line's is there
for its own turn (W-Q22). openai and gateway stay on the override alone; doubao is
another client.

**W-Q2 — a no-input move into a phase that carries an announce asked for two
turns at once.** Provider-agnostic; qwen only made it audible as an error:
the phase's line and then the re-engagement cue, two `response.create` frames
**38 ms** apart. qwen rejected the second: `invalid_value: Cannot create response
while another response is in progress` (12:51:12.870); other engines take the
second request and talk over themselves. The cue is sent only when no move
carried words of its own: `afterMove` reports whether it settled the turn, and
`handleDeadAir` returns without the cue when it did. A move into a phase without a
line, and silence that moves nothing, still send the cue.

**W-Q4 — a tool result answered while the response that called the tool is
still open asks for a turn the provider refuses.** Found after the run, on
2026-09-21, on the Realtime client. qwen sometimes goes on generating in the
same response after emitting a function call: `response.output_item.done` for
the call, then a new `conversation.item.created` and audio ("好的，正在为您转接人工客服。")
inside that response. `SendToolResult` sent the `function_call_output` and, at
once, a `response.create`, and qwen refused the second: `invalid_value: Cannot
create response while another response is in progress` (call `d31ad143-…`, DID
95002, 13:33:38.588 in `logs/aicc-20260921-130714.log`, 86 ms after
`transfer_to_agent` ran). OpenAI refuses the same request while a response is
active.

**W-Q6 — N tool results asked N times for a turn, and qwen speaks a closing line
without calling the tool (issue #147, 2026-10-13).** Two findings from the dev
logs of 2026-10-12, both about a call that should have ended on a `hangup` and
idled until dead air instead.

*The race.* A response that called N tools produced N-1 `invalid_value: Cannot
create response while another response is in progress` WARNs, about 100 ms after
the batch (for example `lead_submit` moving the call to its next phase). By the
time the orchestrator sends the results, `response.done` has been handled, so
`isResponseOpen` is false and W-Q4's owed-turn rule does not apply. The first
`SendToolResult` asks for the turn (`isResponseRequested` is set); until the
provider reports `response.created` nothing is open, and the second result asked
again. The provider refused the duplicate, harmlessly for the turn itself, but
the WARN count of a healthy call stopped meaning anything. Fixed in
`Realtime.SendToolResult`: a turn that is already asked for and not yet started
covers the results that follow it, so one batch asks for exactly one response
(`TestSeveralToolResultsAfterTheResponseEndedAskForOneTurn`). The flag is
cleared when the response is created and also when the provider
refuses a request for any reason but a response already running, so a refused
request never swallows a later legitimate turn. What this does not prove: a
later result in the batch reaches the provider after the `response.create` that
the first result asked for, so that response may be made without it. It was not
measured whether qwen reads the later outputs; the live calls to check it are
the ones that answer a multi-tool batch.

*The closing line without the tool.* In a phase whose instruction said "say the
closing line, then call `hangup`" (lead_qualification `done`, early_collections
`promised`), qwen spoke the line, ended the turn with no tool call, and the call
idled until the 8 s dead-air cue or the caller speaking; only then did it call
`hangup`. The unbacked-claim check saw it (`claim=FAREWELL phrase=再见`). The
model treats the spoken goodbye as having done the job. The proven shapes are
tool-first (`hangup` first, the goodbye after it, as `novanet_support`'s
`welcome` and the global `hangup` -> `closingTarget` rule) and a terminal phase
with an `announce`, where the platform arms the ending before the line is spoken
and does not depend on the model. The seeded closing phases were moved to those
shapes and the authoring rule written down (`docs/flow-authoring.md` 5.3).

## Follow-ups

**W-Q1 — why the line is missed, and what carries it.**

*Probe of the live shapes (2026-09-21), outside the call path.* A script against
the same endpoint and model, text only, replayed two live shapes with the
real `novanet_support` text: the session configuration `buildSessionUpdate`
builds from the rendered welcome instructions and the three built-in tools, the
opening turn as `Start` sends it, and the farewell instructions, hint and
announce as the flow renders them. Tool path (A): greeting; a caller text item
"拜拜。"/"Bye."; the model called `hangup` itself in every session; the
`function_call_output` and its `response.create`, then the farewell
`session.update`, then `response.cancel` on the tool-result turn's
`response.created`; the line asked for on that turn's `response.done`. No-input
path (B): greeting; two check-ins, each the real cue as a caller item and a
bare `response.create`; the farewell `session.update`; the line. The line was
always `speakRequest`'s frame unless the row says otherwise. Forty-four
sessions.

| Path | Treatment | zh | en | What was said instead |
|---|---|---|---|---|
| A | none (the override alone) | 0 / 5 | 0 / 2 | "再见！" 5 of 5; "Goodbye." |
| A | the cancelled turn deleted first | 0 / 5 | 0 / 2 | "再见。"; "Goodbye." |
| A | out-of-band (`conversation: "none"`, explicit `input`) | 0 / 3 | 0 / 1 | "再见！"; "Goodbye." |
| A | no tool-result turn: the result answered without `response.create` | 0 / 3 | 0 / 1 | "再见。"; "Goodbye." |
| B | none (the override alone) | 0 / 5 | 0 / 2 | the check-in again, e.g. "您好，您还在吗？感谢致电 NovaNet，请问有什么可以帮您？"; "Are you still there? How can I help you today?" |
| B | the two cue items deleted first | 0 / 3 | — | the greeting and both check-ins recited back to back, or the greeting alone |
| B | out-of-band | 0 / 3 | 0 / 1 | the check-in again |
| A | the direction also as a caller item | 3 / 3 | 1 / 1 | — |
| B | the direction also as a caller item | 3 / 3 | 1 / 1 | — |

**qwen does not support out-of-band responses, and says nothing.** A
`response.create` carrying `conversation: "none"` and an `input` array is
accepted without an error; its `response.created` is the ordinary object, its
item is announced by `conversation.item.created` with a `previous_item_id` in
the default conversation, and its `input_tokens` equal the in-band request's to
the token (763 against 763 on A). Both fields are ignored.

**The override is applied, and it replaces the standing instructions.** Neither
`response.created` nor `response.done` echoes the instructions a response ran
under; the only witness is `usage`. The opening turn, with the override, used
663 input tokens; the next turn, without one and with more history, used 901; the
line turns on both paths used 759–771. The difference is the size of the
session instructions, so the override was received and stood in for them. The
misses are the model following the conversation's last caller-side item over a
system prompt that tells it otherwise — not the override being dropped.

**What worked is the opening path's shape.** Adding the same direction as a
caller item before the same request said the line 8 of 8, on both paths and in
both languages, at the cost that the direction enters the history as caller
speech. It is the only shape in the
table that changed the answer. Deleting the unheard turn and
answering the tool without asking for a turn are both measured and neither
works — with the tool result still the last caller-side item the model says its
own goodbye — and the out-of-band response does not exist on qwen.

*Probe of the direction in the last caller-side item (2026-09-21), outside the
call path.* The same script, the same session setup and the same rendered
`novanet_support` text, with one constraint: no caller item that the caller did
not say. The direction goes into the item that is already last on the caller's
side. On the tool path that is the `hangup` result: its `hint` became
`SayExactly(line)` in place of the farewell phase's instruction, `ok` kept, and
the model called `hangup` itself in every session.
Twenty-four sessions, no error in any of them.

| Path | Treatment | zh | en | What was said instead |
|---|---|---|---|---|
| A | direction in the tool result; today's sequence (turn asked, cancelled on `response.created`, farewell `session.update`, the line on `response.done`) | 4 / 5 | 2 / 2 | "再见。" |
| A | direction in the tool result; answered without `response.create`, farewell `session.update`, the line | 5 / 5 | 2 / 2 | — |
| A | direction in the tool result; farewell `session.update`, then a plain `response.create` left to finish — no cancel, no override, no line request | 5 / 5 | 2 / 2 | — |

**The tool result carries the direction on its own.** The third row is the
decisive one: the tool-result turn, asked for with no override and run to
completion, said the line in 7 of 7 — it produced one message and called no
tool.

*What ships (2026-09-21), verified on live calls on qwen.* A5c, on the tool
path only. When a tool result moves the call into a terminal phase that carries
an `announce`, `answerToolCall` (`internal/aicall/orchestrator.go`) replaces the
result's hint — the new phase's preamble and instruction — with
`provider.SayExactly(line, language)`, re-pins the instructions and arms the
ending, and only then answers the tool; no `SpeakText` follows, so the turn the
result produces is the line (`isLineTheToolAnswer`: every profile without
`RequiresTerminalAnnounce`). Doubao has that trait and says the line with
`SpeakText`, which is exact by construction, as a
direction to a model is not. The armed ending still waits for the playback of a turn later than the
one the tool call arrived in, and arming before the answer guarantees the line's
turn is such a turn. A turn reported
done because it was cut short does not count as the closing line, so a caller
speaking cannot fire the ending while the line is still to come, on every client.

**W-Q4 — a tool result's turn waits for the response that holds the floor.**
It applies to every Realtime profile (§6). `SendToolResult` sends the `function_call_output` item at once and then, if a
response is open (`isResponseOpen`) or a tool turn is already owed, records the
turn as owed (`isTurnOwed`) instead of sending `response.create`; the
decision is taken after the item is sent, so a released request can never
precede the output it answers. `handleResponseDone` (and the end of an abandoned
response's hold, `freeStallHold`) calls `releaseOwedTurn` after `dispatchPendingSpeak`, which
asks for the owed turn. Several results in one response owe one turn. Any
request the client makes discharges the owed turn (`requestResponse`), and so
does any `response.created`, whoever asked for it, because every later response
is made with the output in the conversation (except a turn owed past a line's
request already in flight, whose turn answers no result). Three consequences follow. A line
that was waiting for the floor takes the owed turn: one request, for the line.
While the turn is owed, `SpeakText` treats the floor as taken, as it does for a
request in flight. And a caller who barges in on the open response is answered
by the provider alone: when that response ends while the provider has reported
`speech_started` and neither `speech_stopped` nor a new response since
(`isCallerSpeaking`), the turn is held rather than requested, because the
provider's own turn detection answers the caller with a response that reads
the output, and a request on top of it would be refused. After `speech_stopped`
the turn is no longer held: a provider that heard speech while a response was
open may never answer it, and a refused request costs a WARN where a stranded
turn costs the call its line. Deferral, hold and release are logged at debug.

## Model: qwen-audio-3.1-realtime-plus (2026-09-24)

The profile's model from 2026-09-24 until 2026-11-03, when flash replaced it
(below).

**What was measured.** A standalone probe (raw WebSocket, not the product
client) against `wss://dashscope.aliyuncs.com/api-ws/v1/realtime`, this
repository's `ALIYUN_API_KEY`, sending exactly the `session.update` the qwen
profile sends (`modalities [text, audio]`, `input_audio_format` and
`output_audio_format` `pcm`, `turn_detection {server_vad,
silence_duration_ms 500}`, `voice longanqian`, one function tool). **MEASURED:**

| Item | Result |
|---|---|
| Connect on the non-workspace host | HTTP 101, `session.created` naming `qwen-audio-3.1-realtime-plus` |
| `session.update` as the profile sends it | `session.updated` echoing `voice longanqian`, `server_vad` at `silence_duration_ms 500` |
| `response.create` on an empty conversation | `error invalid_value "Cannot create response: conversation has no messages or no user message."` — `NeedsCueForFirstTurn` applies |
| Cue item + `response.create` | greeting spoken, `response.done status=completed` |
| Output format | audio bytes consistent with 24 kHz PCM16 for the transcript's length |
| Mid-call `session.update` with `instructions` only | `session.updated`, turn detection unchanged |
| Tool call | `response.output_item.added` (`function_call`) → `response.function_call_arguments.done` → `response.done`; `function_call_output` + `response.create` → spoken turn |
| `response.cancel` on an open response | `response.done status=cancelled`, `status_details.reason client_cancelled` |
| `conversation.item.truncate` after the cancel | no acknowledgement and no error within 3 s |
| `conversation.item.truncate` with `audio_end_ms` 0 or 300 after a completed response (2026-10-01, `TestLiveQwenTruncate`, 3 runs each) | no acknowledgement and no error; asked to repeat its last sentence, the model recites it in full every time, as it does with no truncate. The truncate does not trim the text the model reads back, so on qwen it cannot tell the model a line went unheard (#53) |
| `response.cancel` with nothing open | `error invalid_value "Conversation has no active response."` — the text `isAnsweredCancel` matches |
| `smart_turn` with `silence_duration_ms 500` | echoed back as 2000 |
| `voice longanqian_v3.1` / `beth_v3.1` | accepted |
| `voice nosuchvoice` | `error "Unsupported voice"`, listing the accepted names |

## W-Q5: a cancelled response leaves its half-made function call in the conversation (2026-10-03)

**W-Q5 — a response cancelled while it writes a function call's arguments leaves
the call in the conversation, and the model then copies it instead of calling
the tool.** Found 2026-10-03 with a standalone probe (a logging WebSocket proxy
in front of `wss://dashscope.aliyuncs.com/api-ws/v1/realtime`, model
`qwen-audio-3.1-realtime-plus`, the production session of the mobile-support
flow for DID 95012, a keypad cue standing for the caller pressing 0).

**The shape.** The first cue starts a response that adds a
`transfer_to_agent` item (`response.output_item.added`, `function_call`,
`arguments:""`). A second keypress cancels it (`response.cancel`, which a
keypress always sends) before the arguments finish. qwen answers
`response.done` with `status=cancelled` whose `output` still carries that
function call, with the arguments as far as they got (`""` or `{"queue": `), and
**never sends `response.function_call_arguments.done`**. The item stays in the
conversation with no output. The next response, asked for by the second cue,
often only *says* "正在为您转接人工客服" and never calls the tool, and keeps
copying that on every later turn.

**Counts.** With the cancel landing on a call in flight and the second cue sent
straight after (the product's behaviour since a second keypress started
cancelling the first keypress's response), the second response called the tool
in 4 of 9 cases and only said it in 5 of 9. The same cue sequence with no
dangling call (the first response completed, or never started a call): 0 of 10
misses.

**The gate.** The same sequence with a `conversation.item.delete` for the
function call's item id sent when `response.done(cancelled)` arrived and before
the second cue's `response.create`: 20 sessions, 10 of which had a dangling
call. All 10 deletes were answered with `conversation.item.deleted` and no
`error`; in all 10 the second response called `transfer_to_agent`. The other 10
sessions' first response had completed before the cancel could land; a delete
sent for those items (not something the product does) was acknowledged too. So
qwen **does** honour `conversation.item.delete`, and the history without the
call is one the model acts on.

**The fix (`provider.Realtime`).** `output_item.added` of a `function_call` opens
the call and `response.function_call_arguments.done` closes it (matched by item
id or by call id, since a dialect may carry only one). When a response ends with
any status other than `completed`, every call that is open, or is listed in the
response's `output` and was never closed, is deleted with
`conversation.item.delete`, before the `response.create` that the same
`response.done` releases (`dispatchPendingSpeak`, `releaseOwedTurn`), so the next
turn is made on the cleaned history. A call whose arguments completed was handed
out as a tool call and gets its output; it is never deleted. The stall path
(`onResponseStalled`) does not delete: the provider has not said that response is
over and may still finish the call, and a deleted item that then receives its
arguments and its output breaks a call the consumer is answering. A refused
delete (an item already gone, a provider without the event) is logged at debug
and not reported, recognised like a refused cancel by a time window after our own
delete. All Realtime profiles send it, as they all send `conversation.item.truncate`;
OpenAI documents the event.

## W-Q7: a mid-call instructions-only update is obeyed (2026-10-15)

**W-Q7 — `Realtime.UpdateInstructions` on qwen is obeyed from the next reply,
including when sent while a reply is being spoken, and the tools survive.
MEASURED, 2026-10-15, for an appended style directive.**

**Method.** `TestLiveQwenMidCallInstructions`
(`internal/provider/live_instructions_test.go`), through the product client
(`provider.New(QwenProfile())`, `Start`, `SendAudio`, `UpdateInstructions`,
`SendToolResult`), model `qwen-audio-3.1-realtime-plus`, default endpoint,
`ALIYUN_API_KEY`. The standing instructions are a persona; the update is the
same persona plus one appended paragraph, the way a flow changes phase,
requiring every answer to begin with "好的，王先生" (a phrase the model never
says unprompted). Three sessions per arm, 15 sessions in all, the
same arms and clips as doubao W-D9 so the two compare directly. Replies are the
final `EventTypeOutputTranscript`s of each turn.

| Arm | Obeyed |
|---|---|
| **Control**: no update, three questions | marker in **0 of 9** replies |
| Update while idle, after the first answer; then two more questions | **6 of 6**: the first reply after the update and the next one; the answer before the update was plain in 3 of 3 |
| Update sent while the first answer was still being spoken; then two more questions | **6 of 6**; the answer being spoken was not cut and carried no marker (3 of 3); every later one did |
| **Tool control**: `lookup_order` declared at start, no update, the order question | tool called **3 of 3** with no instruction at all |
| **Tools**: tool declared at start; the update adds the marker rule and "call `lookup_order` on an order question" | tool called **3 of 3**; the reply after the tool result carries the marker **3 of 3** |

Every `session.update` was answered with `session.updated`; no error frame, no
close, no turn-detection complaint in any of the 15 sessions.

**Consequences.**

- An instructions-only update is a sufficient phase change on qwen: it takes
  effect at the next reply and keeps over the following turn, mid-reply
  included. No full `session.update` is needed, which matters because a full one
  would re-assert turn detection.
- **Tools survive an instructions-only update**: the tool declared at start was
  still called afterwards. The tool control shows the order question calls it
  without any instruction, so the tools arm proves survival, not that the phase
  paragraph caused the call.
- The line before a tool call also follows the new instructions, as on doubao.

## W-Q8: a line asked for over an unanswered call repeats the call (2026-10-22)

**W-Q8 — a `response.create` asking for a line (`SpeakText`, a per-response
`instructions` override) while a tool's call is still unanswered is answered
with a second function call to the same tool with the same arguments, and
nothing on the request stops it.** Found in the live round of #286 (the wait
line), 4 calls on DID 95012, 2026-10-22 13:07–13:10, model
`qwen-audio-3.1-realtime-plus`.

**Measured.** `TestLiveQwenLineCallsNoTool`
(`internal/provider/live_line_tools_test.go`), through the product client:
`lookup_order` declared at Start, the caller's order question (`q_order.pcm`),
the model calls the tool, and with that call unanswered the test asks for
"请稍等，我查一下。" with `SpeakText`. One session per arm:

| Line request | Line's turn |
|---|---|
| `response.instructions` only | said the line, then called `lookup_order {"orderId": "12345"}` again |
| plus `response.tool_choice: "none"` | the same: no error, the field ignored |
| plus `response.tools: []` | the same: no error, the field ignored |

The vendor's guide documents no field of `response.create`'s `response` at all
(the `instructions` override included, which is obeyed), so neither result
contradicts it. OpenAI documents a response-level `tool_choice` with `"none"`;
xAI documents the `instructions` override alone; the Realtime gateway refuses
`response.tool_choice` and `response.tools` as "Unsupported parameter"
(cascade-realtime-gateway, `internal/protocol/decode.go`).

**The fix (`provider.Realtime`).** A function call made in a line's turn
(`onLineCall`: the response created for a `responseKindLine` request) is never
handed out as a tool call, on any profile, and its item is deleted with
`conversation.item.delete` when that turn ends, however it ends, through the
same path that removes a cancelled turn's half-made call (W-Q5), so no later
turn reads it as a call still waiting for its output. The call the line was said
over belongs to the earlier turn and is answered as usual. On a profile that
obeys a response-level bar (`AcceptsResponseToolChoice`, openai only, on its
documentation), every line request also carries `tool_choice: "none"`, so the
model says the line instead of spending the turn on a call; qwen, grok and the
gateway do not get the field.

The same rule covers the turn a line cancels (#357): the answer turn B that a slot
tool's result owed, cancelled by the phase's line, could call `hangup` before the
cancel landed, and `onLineCall` did not see it because B is not the line's turn.
`onCancelledCall` keeps back any call finished after this client decided to cancel
the open response (`isCancelSentForResponse`), and `removeUnfinishedCalls` deletes
its item when the response ends, completed or not.

**The line said nothing (live call on 320b827, the guard alone).**
2 of 5 live calls had no
line audio at all, the others said it late or together with the call.

**Why.** The two-sentence persona of the first test hides it: there qwen said the
line and called the tool as well. The flow's session carries the platform's
action-claim rule (`flow.Runtime.actionClaimRule`, #44): never say you are
looking something up unless you call the tool in the same reply, with
"我帮您查询一下" as its example. The default wait line, "请稍等，我查一下。", is that
sentence. Asked to say it word for word, the model obeys the standing rule
instead: it calls the tool, and often says nothing.

**Measured, on that session.** `TestLiveQwenWaitLine`
(`internal/provider/live_line_tools_test.go`) replays the call:
`testdata/line_session_zh.json` is the mobile_support session the orchestrator
built (instructions, the six tools, the opening line), `testdata/q_contract.pcm`
is the call's question ("我的合约机想提前解约，要交多少违约金？", qwen3-tts-flash,
voice Cherry), the wait line is asked for 1 s after the model's call and the
result is sent 3 s after it, as on the call. One session per run:

| Arm | Line said | Call made in the line's turn | Exactly one answer |
|---|---|---|---|
| `plain`: SayExactly, as on the call | **0 of 3** | 3 of 3 (kept back) | 3 of 3 |
| `direction`, then `shipped`: the direction below | **6 of 6** (3 + 3), first audio 1.6–2.0 s after the call | **0 of 6** | 6 of 6 |

The direction as measured (`sayExactlyWithoutTools`; reworded since, #623, so that
it never says "工具调用" and the demand comes last): "这一轮只做一件事：一字不差地说出下面这句
话，不要添加任何其它内容，也不要调用任何工具。这句话提到的工具已经在运行或已经运行
过，结果会另外交给你，所以说这句话不违反关于工具调用的规则：" and the line; the
English twin says the same. It is the bar in words, and the second sentence is
what answers the action-claim rule.

**What ships.** `Profile.NeedsToolFreeLineDirection`, true on qwen only: every
mid-call line (`SpeakText`) carries that direction in place of SayExactly, in
the override and in the conversation item where the line goes there too. The
opening line and a tool result's hint keep SayExactly. The guard stays on every
profile.

## W-Q9: an answer cut before its audio stays in the history as said (2026-10-22)

**W-Q9 — when the caller starts to speak just after a tool's answer was asked
for, qwen cancels the answer's response itself, with its transcript written and
none of its audio sent, and the model's next reply takes the answer as given.**

**Measured.** `TestLiveQwenSpeechOverTheAnswer`
(`internal/provider/live_unheard_test.go`) replays the call on the session of
`TestLiveQwenWaitLine`, with the caller's words (`testdata/q_are_you_there.pcm`,
"哎，喂，你在吗？", qwen3-tts-flash) starting 50 ms after the result. On the wire,
every run: `response.created` for the answer, 180–630 ms later (runs with the fix)
`input_audio_buffer.speech_started`, and in the same instant
`response.audio_transcript.done` (the answer's text, whole or nearly) and
`response.done` with `status: cancelled`, no audio delta in between. This
client sent no `response.cancel`: on a response that has sent no audio qwen
cancels on its own speech detection, although `CancelsResponseItself` stays
false (that trait was measured on a response already speaking).

| Client | Answer cut before audio | Reply gives the result |
|---|---|---|
| before the fix | 3 / 3 | 0 / 3 ("在的，请问有什么可以帮您？" every time) |
| with the fix | 3 / 3 | 3 / 3 ("在的。合约期内变更套餐需支付200元违约金，由人工客服办理。") |

**The fix (`provider.Realtime.removeUnheardTurn`).** A response that ends with
any status but `completed` before a single audio delta of it reached the
consumer was heard by nobody, so every spoken item it began
(`response.output_item.added` of a message, or a message in the response's
`output`) is deleted with `conversation.item.delete` when its `response.done`
arrives, before the requests that `response.done` releases, as W-Q5 does for a
half-made call. A response some audio of which reached the consumer stays the
consumer's to account for: it alone knows how much was played. The same holds on
every Realtime profile; the delete is the one W-Q5 sends everywhere, and a
refusal of it is not an error. The deletion is logged at INFO ("took a turn the
caller heard none of out of the conversation"), the trace this call lacked.

The other shape of an unheard answer is covered with it, from the unit tests
only: a turn whose audio was queued behind an earlier turn's tail and flushed
before a frame of it played (the consumer reports `Interrupt(…, 0)`, #53).
Its truncate to 0 is still sent, for an engine that honours it, and the item is
now deleted as well, at once if its response has ended and when it ends if not,
because qwen ignores the truncate.

**Deletion alone was not enough on a live call.**

**Measured, outside timing.** `TestLiveQwenUnheardResultNote` builds the history
directly (the model's call, the wait line, the result with no request for its
turn), then the caller's words, answered by qwen's own turn detection. Counts
are runs where the reply gave the result; "real" is the caller's audio cut from
the call's recording (not in the repository), "tts" is `q_are_you_there.pcm`:

| History after the result | real | tts |
|---|---|---|
| the cut answer's words kept (assistant item "合约期内变更套餐需支付200元违约金，由") | 0 / 4 | 1 / 4 |
| kept, plus the note | 5 / 5 | 4 / 4 |
| clean (no answer item) | 6 / 6 | 6 / 6 |
| clean, plus the note | 4 / 4 | — |

**The note (`provider.Realtime.noteUnheardResult`).** When the turn that answers
a tool result is deleted unheard (cut short before its audio, or reported
flushed with 0 ms played), the client puts one caller-side note in the
conversation, after the delete and before any request: "（系统提示：刚才的查询结果
还没有说给来电者听，来电者一个字也没有听到。下一次回复来电者时，先简短回应他，然后
把查询结果告诉他。）" (English for an English session). An answer turn is any
turn other than a line's made while a result waits that no turn has yet
delivered (run to its end with its audio handed out). Once per result: a
second unheard turn does not repeat it, a new result arms it again. Not for a
turn stopped to make room for a line, whose turn must say the line alone.

## W-Q10: a mid-call line's turn calls the tool its phase invites (2026-10-27)

**W-Q10 — a phase's `announce` asked for mid-call in a phase the conversation
goes on from (`SpeakText`, not closing, override alone) is answered by a turn
that calls a tool and says nothing, when the phase's instruction tells the model
to call that tool on the caller's next words.** Found on live call
01a17c7d-b4d4-7870-883e-b82a9553f3c6 (#351, `AI_OUTBOUND`, build c6586c8,
`qwen-audio-3.1-realtime-plus`).

**Measured.** `TestLiveQwenLineAfterMove`
(`internal/provider/live_line_after_move_test.go`), through the product client,
driven as the orchestrator drives the call: the caller agrees
(`q_agree_zh.pcm` "好的。", `q_agree_en.pcm` "Okay, sure.", macOS `say`); on
the slot tool's call the instructions are re-pinned and the result (its hint
the new phase's instruction) is sent; when that response ends the line is asked
for; 4 s after the last line turn ends the caller agrees again, which the
phase's instruction says is a `hangup`. Counts are runs in which the line was
said, out of the runs measured: a run in which the turn the slot tool's result
asked for called `hangup` itself before the line pre-empted it is not counted.
(see below).

The call's own flow (rendered by `flow.TestRenderLineAfterMoveSession` from the
revision on the dev database and kept off the repository), zh:

| Client | First ask said | Second ask said | The caller's answer drew `hangup` |
|---|---|---|---|
| main | 0 / 10, then 0 / 9 | never asked | 19 / 19, after the silence |
| main, without the flow's `global.temperature` (0.5) | 0 / 5 | never asked | 5 / 5 |
| main, persona and rules replaced by short plain ones | 0 / 5 | never asked | 5 / 5 |
| main, the phase's instruction replaced by a one-branch one | 2 / 5 | never asked | 5 / 5 |
| second ask, override alone | 0 / 9 | 0 / 9 (`hangup` again, given up) | 9 / 9, after the silence |
| second ask, direction also in the conversation, left there | 0 / 9 | 9 / 9 | 0 / 9: the entry phase's slot tool instead, 9 / 9 |
| second ask, direction also in the conversation, taken out after (shipped) | 0 / 10 | 10 / 10 | 10 / 10 |

**Why.** The standing instruction and the tool result's hint both tell the
model that the line is already said and that the caller's next words call for
a tool; the caller's last item is an agreement; a per-response override that
says "say this line" loses to both. Naming the tool as not to be called now,
and saying the caller has not heard the line yet, still loses as an override
alone. As a caller message it wins, and then keeps steering: left in the
history, it made the caller's next agreement read as an answer to the entry
phase's question again.

**The fix (`provider.Realtime.askForLineAgain`).** A line's turn that calls a
tool, runs to its end and hands the consumer no audio is asked for once more,
on every Realtime profile: the direction (`sayExactlyAfterCall`) names the
tools the turn called as not to be called now and says the caller has not
heard the line and that nothing they said before answers it (plus
`sayExactlyWithoutTools`' running-tool sentence on qwen). It goes in the
conversation as a caller message ahead of the request carrying it as the
override, and the message is deleted when that turn ends
(`removeAgainDirection`, its id from `conversation.item.created`). Not asked
again: a turn the caller heard (W-Q8's "said the line, then called the running
tool"), a turn cut short (the caller, a keypress, a newer line), a caller who
has started speaking. Once only: a second turn that calls a tool is given up
with a WARN, and the caller hears silence until they speak or the dead-air
watch prompts them. A turn owed to a result or a cue stays owed past the second
ask. The wait line asked again stays an aside (`Event.IsLineAskedAgain`).

## W-Q11: the opening line's direction stays the caller's first message and a later turn says the opener again (2026-10-29)

**W-Q11 — on qwen the opening line's say-exactly direction is put in the
conversation as a caller message (`NeedsCueForFirstTurn`) and used to stay
there for the whole call; the turn that answers tool results with nothing of
its own to say sometimes fulfils it a second time and speaks the opener word
for word.** Found on live call 28100b13-e746-444a-b8f1-e213e09591f6 (#360,
provider session `sess_O9ucxDrBNjCVSvVfX4x2E`, 2026-10-28, build 4e71a20, the
#262 live round, `AI_OUTBOUND`, `qwen-audio-3.1-realtime-plus`,
`campaign_lead_followup` en). The caller said "Stop calling." 2.7 s into the
opener; the model called `record_lead` and `hangup` in one response; the turn
that answered both results said the whole opener again (about 10 s) before the
closing line. It is not tied to the cut: the control below, where the caller
waits for the opener to be heard whole and then declines, repeated it too.

**Measured.** `TestLiveQwenCutOpener` (`internal/provider/live_cut_opener_test.go`),
through the product client, driven as the orchestrator and `aicall.Session`
drive a call: the opening turn is consumed, at the cell's offset the caller
speaks (macOS `say` clips in `testdata/q_*.pcm`), the first
`input_audio_buffer.speech_started` gets `Interrupt(SPEECH, playedMs)`, and
`record_lead` and `hangup` are answered as the orchestrator answers them (the
phase moves to the closing phase, the closing line rides in `hangup`'s answer).
The session's setup is `campaign_lead_followup`'s, rendered by
`flow.TestRenderCutOpenerSession` into `testdata/cut_opener.json`. The client's
frames pass through a local proxy that logs the provider's events and carries
the treatments. A run is a repeat when a turn after the cut carries at least
half of the opener's word trigrams (character 4-grams in zh).

First round, the client as it was (T0), with treatments applied by the proxy.
Counts are repeats out of runs:

| Cell | T0 (main) | T1: the direction deleted when the opening response ends | T2: the cut opener's item rewritten to what was heard, direction kept |
|---|---|---|---|
| en stop@2700 | 2 / 45 | 0 | 4 / 25 |
| en stop@1000, @5000, @11500 | 1 / 15 each | 0 | |
| en control (no interruption) | 1 / 10 | 0 | |
| en bye, drive, stop2 | 0 | 0 | |
| zh stop@2700 | 3 / 40 | 0 | 1 / 10 |
| zh control | 1 / 10 | 0 | |
| zh other cells | 0 | 0 | |
| all cells pooled | 10 / 245 | 0 / ~210 (0 / ~235 with the 25 runs that also had T2) | no benefit |

Pooled, T0 against the direction deleted: 10 / 245 against 0 / 235 (T1 runs
and the T1-with-T2 runs), Fisher exact, one-sided p = 0.001. The history edit that matters is the direction,
not the cut opener's item: T2 alone rewrote the cut opener to the heard prefix
and kept the direction, and repeated as often as main.

**The fix (`provider.Realtime.removeOpeningDirection`).** Where the opening
request put its direction in the conversation (qwen, with `OpeningText`), the
item is deleted when the response that answers that request ends, whatever its
status, from `handleResponseDone` before anything it releases is asked for,
like W-Q10's `removeAgainDirection`; its id comes from
`conversation.item.created` (`noteCreatedItem`) and an item the provider never
named stays. An opening request that is retried (`onRequestExpired`), or
replaced by a line waiting for the floor, keeps the direction until the
response that finally answers it has ended; the caller taking the floor over
the opener cancels the response and the delete still follows. Nothing is sent
on openai, grok or the gateway (no cue item), and the bare greeting cue of a
flow with no opening line stays (not measured).

**Headline.** None of the 180 non-"who" shipped runs of the first fixture, nor
of the 60 on the new one, repeated the opener; main (the first round's T0, the
second round's swallowed delete and the new fixture's) repeated 15 / 385
across all of them, one-sided Fisher p = 0.0006 against 0 / 240 shipped.

**Live calls (2026-10-29).** 17 calls on the dev stack. Totals: the opener repeated
0 / 17; the direction deleted and the deletion confirmed by qwen 17 / 17

## Model: qwen-audio-3.1-realtime-flash (2026-11-03)

Issue #463. Everything above was measured on `qwen-audio-3.1-realtime-plus`.
This section re-measures on flash, the profile's model since the same day (owner
decision, #463).

**Method.** `AICC_PROVIDER_MODEL` now reaches the live tests (`liveProfile` in
`internal/provider/live_test.go`): it replaces the model of the profile whose
name equals `AICC_PROVIDER`, and nothing else. Command:

```sh
AICC_PROVIDER=qwen AICC_PROVIDER_MODEL=qwen-audio-3.1-realtime-flash \
  AICC_LIVE_PROVIDER_TEST=1 go test -count=1 -run '<TestLiveQwen...>' -v ./internal/provider/
```

Each test ran 3 times (6 for `TestLiveQwenMidCallInstructions` and
`TestLiveQwenWaitLine`, traits recorded 6 of 6 on plus). The "plus, today"
column is the same tests run the same day on plus, with the same number of
runs. The test log prints `qwen (<model>)`, which shows the model that ran.

### A tool whose `parameters` has no `required` fails on flash

With tools declared and a first response requested, flash answers
`response.done status=failed` and `error InternalError: Internal service error:
An internal error occurred while generating the response`, then closes the
socket (`1011`, once `1007`). `session.updated` had been acknowledged; the
response is what fails. Plus accepts the same tools. Whether `parameters`
carries a `required` key decides it (probe on flash: the product's
`session.update`, a cue item and a bare `response.create`; each shape twice,
the same result both times):

| `parameters` | Result |
|---|---|
| `{"type":"object","properties":{"orderId":{...}}}` (no `required`) | InternalError |
| `{"type":"object","properties":{}}` | InternalError |
| `{"type":"object"}` | InternalError |
| the same with `additionalProperties: false`, no `required` | InternalError |
| `required: ["orderId"]`, with or without a property description | completed |
| `required: []`, with or without properties | completed |

`withRequired` in `buildTools` now adds `"required": []` to a `parameters` object
that lacks one, on every Realtime profile, and the rows below were measured with
it.

### Results

| Test | Trait it measures | Flash | Plus, today | Plus, recorded |
|---|---|---|---|---|
| `Linear` | 16 kHz in / 24 kHz out is what the model speaks | 3 of 3 runs | 3 of 3 | 2026-08 spike |
| `AcceptsATemperature` | `AcceptsTemperature`: `session.temperature` taken on the opening `session.update`, no reduced retry | 3 of 3 runs | 3 of 3 | accepted |
| `MidCallInstructions` idle, speaking | instructions-only update obeyed from the next reply (W-Q7) | 6 of 6 and 6 of 6 in each of 6 runs | same | 6 of 6, 6 of 6 |
| `MidCallInstructions` control | no marker without the update | no marker in any of 6 runs | same | 0 of 9 |
| `MidCallInstructions` tools | tools survive the update; the tool is called; the reply after the result carries the marker | tool called in 17 of 18 sessions (5 runs 3 of 3, 1 run 2 of 3: the model asked for the order number instead); marker 18 of 18 | tool called 15 of 15, marker 15 of 15 (5 runs; the 6th run was a network failure) | tool called 3 of 3 |
| `LineCallsNoTool` | `AcceptsResponseToolChoice` false / `NeedsToolFreeLineDirection` (W-Q8): a line over an unanswered call | 3 of 3 runs: line said, answer given, no call in the line's turn | 3 of 3 | the response-level field is ignored; the call is repeated unless the direction is used |
| `WaitLine` plain | the line asked for with SayExactly | line said 18 of 18; a call made in the line's turn in 17 of 18 sessions | line said 18 of 18; call made 18 of 18 | line said 0 of 3; call made 3 of 3 |
| `WaitLine` shipped | `NeedsToolFreeLineDirection`: the tool-free direction | line said 18 of 18; a call made in the line's turn in 2 of 18 (1 of 3 in two runs; the client kept it back); exactly one answer 18 of 18 | line said 18 of 18; call made 0 of 18; one answer 18 of 18 | line said 6 of 6; call made 0 of 6 |
| `ClosingLine` | a closing line after the answer is said as written, with no call | 9 of 9 | 9 of 9 | 3 of 3 |
| `LineAfterMove` | `NeedsDirectedLineInConversation` (W-Q1): a phase line after a move is said | zh said 9 of 9, en 9 of 9; the result's turn acted before the line in 0 of 18 | zh said 8 of 8, en 7 of 7; the result's turn acted before the line in 3 of 18 | shipped: zh 9 of 9, en 9 of 9 and 8 of 8 |
| `UnheardResultNote` kept, no note | the cut answer's words stay in the history: the reply gives the result | 7 of 9 | 2 of 9 | 0 of 4 (real), 1 of 4 (tts) |
| `UnheardResultNote` kept, note | the note makes the reply give the result | 9 of 9 | 9 of 9 | 5 of 5, 4 of 4 |
| `UnheardResultNote` clean, with and without note | clean history | 9 of 9 and 9 of 9 | 9 of 9 and 9 of 9 | 6 of 6, 4 of 4 |
| `SpeechOverTheAnswer` | `removeUnheardTurn`: the answer is cut before its audio; the reply gives the result | cut 9 of 9; given 8 of 9 | cut 7 of 9; given 7 of 7 | cut 3 of 3; given 3 of 3 |
| `SpeechOverTheLineTail` | the same on the line-tail shape | cut 9 of 9; given 9 of 9 | cut 8 of 9; given 8 of 8 | cut 3 of 4; given 3 of 3 |
| `Truncate` | `conversation.item.truncate` at 0 and 300 ms is accepted with no error; what the model then recites | 3 of 3 runs, no error | 3 of 3 runs, no error | no acknowledgement, no error |
| `CutOpener` shipped (en and zh: `stop@2700`, `stop@5000`, `drive@2700`, `who@2700`; 3 sessions per cell) | W-Q11: the opening direction is deleted; the opener is not said again after a cut | opener repeated 0 of 24; deletion echoed 24 of 24; the opener said in turn 1 24 of 24; "who" replies that identified the bot 6 of 6 | not re-run | repeat 0 of 30 / 0 of 10 per cell; deletion echoed in every shipped run |

Notes on rows:

- `Truncate`: after a truncate at 0 ms the model recited a different code from
  the one it had said in 3 of 3 runs on both models today (another code, or a
  greeting); after 300 ms and with no truncate it recited the code it had said,
  3 of 3 each. The 2026-10-01 record ("the model recites it in full every
  time") does not hold for the 0 ms variant on either model today.

### Owner-placed A/B calls (2026-11-03)

Owner decision, 2026-11-03: flash stays the default, for cost. #466 is the lookup weakness (W-Q12), and a lookup-heavy deployment can stay on plus with `AICC_PROVIDER_MODEL`.

## W-Q12: a later lookup's result turn repeats the tool-call turn's filler (2026-11-04)

**W-Q12 — on `qwen-audio-3.1-realtime-flash`, the filler said in the turn that calls an HTTP tool ("好的，我查一下。") was said again as the result turn of the call's 2nd and later lookups, and the result was not read.** Found on the owner-placed A/B call 9 of 2026-11-03 (`mobile_support` on 95012, three lookups: not found, then two valid numbers; plus read all three results). Issue #466.

Two facts the issue did not state: the seed flow `mobile_support` itself asked for the filler in its repair-status instruction ("最多说一句'好的,我查一下'"), and the platform already has a wait line (`global.toolWaitLine`, said by `SpeakText` when an HTTP tool runs past `ToolWaitLineAfter`, 1 s), which also stays in the conversation as an assistant turn. The result turn itself is a bare `response.create` (`Realtime.SendToolResult`).

**Owner's call (2026-11-04):** probe first, then pick by the numbers. Decision rule: B1 (a built-in rule: say nothing in a turn that calls an HTTP tool) if it reaches 0 of 10 repeats; otherwise A (a per-response direction on the result turn); C (detect a repeat and ask once more) only if neither does. Spent: 68 qwen sessions.

**Method.** One session on `mobile_support` (zh) as the orchestrator drives a call, rendered by `flow.Runtime` against the mock backend. Three lookups: RMA9999 (found=0), RMA1002 (moves to `repair_report`), RMA1001 (moves to `repair_report_multi`). A result turn passes when it carries the result's key field and does not repeat the previous bot text. `-count=1`, one session after another.

### Arms (owner clips, barge-in, 3 ms; 10 sessions each)

| Arm | Sessions with a repeat | Result turns read | found=0 asks to check | Filler said, no tool call | Tool-call turns that said the filler |
|---|---|---|---|---|---|
| Baseline, flash | **1 / 10** | 27 / 28 | 10 / 10 | 2 | 25 / 28 |
| Baseline, plus | **0 / 10** | 30 / 30 | 10 / 10 | 0 | 20 / 30 |
| B1, flash (built-in "say nothing in a repair_status turn" rule, seed filler invitation removed; lookup 2 always and lookup 1 in even sessions take 2 s) | **0 / 10** | 30 / 30 | 10 / 10 | 0 | **12 / 30** |
| A, flash (the result turn's `response.create` carries the standing instructions plus "answer from the result now, do not repeat what you said") | **0 / 10** | 29 / 29 | 10 / 10 | 1 | 27 / 29 |

### Decision

B1 shipped, by the decision rule and because it is the smallest change and helps every flow. `flow.Runtime` adds a platform rule (`lookupSilenceRule`) naming the HTTP tools the phase allows: the reply that calls one only calls it and says nothing, and the result is told directly. The action-claim rule's example no longer endorses the filler with the call ("if you are not calling the lookup tool, do not say ..."). The rule wins over a flow's own instruction that asks for a filler (owner, 2026-11-04); the `mobile_support` seed flow no longer asks. The shipped text is byte for byte what the B1 arm sent. B1 does not remove the filler (still said in 12 of 30 tool-call turns). No result turn under it repeated anything, 0 of 10 sessions against 1 of 10 for baseline, which is weak evidence at that rate.

The A arm (a per-response direction on the result turn) also measured 0 of 10 and was not shipped: it needs a profile trait and a per-response frame, and it did not stop the filler either (27 of 29 tool-call turns said it).

## W-Q13: a caller turn committed while a manual response runs is refused, not answered (2026-11-08)

**W-Q13 — qwen commits the caller's speech with `server_vad` and creates no response for it when a response this client asked for ("manual", typically the tool-result turn) is still in progress:** `invalid_value: Server VAD turn committed but no response was created because a manual response is already in progress.` Seen on 2026-10-13 (plus, call `01a13363-73fd-7af9-8223-8fe721f6027d`, lead_qualification on 95099): the caller's "Next week." waited 10 s for the dead-air cue. Issue #197.

**What the client does now.** `handleError` recognises the words (`isVADTurnRefused`, any code) and owes the caller's turn through W-Q4's flag (`onVADTurnRefused`): with a response open it is asked for when that response ends; with a request in flight and nothing open it is owed past that request's creation, because the provider made that response before it committed the speech; with the floor free it is asked for at once, unless the caller is speaking again. One flag, so a turn already owed to a tool result or a cue is still one `response.create`. The error is no longer reported as an error: one INFO line (`the provider committed the caller's turn without answering it; the turn is owed`).

## W-Q14: an abandoned response stays open on qwen and blocks the next turn (2026-11-08)

**W-Q14 — when the watchdog abandons a response (no audio for 3 s), qwen can keep that response open: it refuses every `response.create` meanwhile ("Cannot create response while another response is in progress") and ends it only when the caller speaks again.** Seen on 2026-11-07 (flash, call `01a1b3fd-f508-7da6-86e2-73be1f3a1f55`, mobile_support on 95012): the response server VAD made for "我想查一下我的套餐。" was abandoned at 11:12:25, the dead-air cue, its retry and the drop all failed, and the response ended 19.5 s later (`status=cancelled`) when the caller said "还在吗？". On 2026-10-22 (plus) the provider produced transcript text with no audio for two responses, and the caller's five "Hello." were never answered: speech_started cancels the dead-air watch and nothing else asked for a turn. Issue #310.

**What the client does now** (`onResponseStalled`, `armTurnWatchLocked`):

- An abandoned response is cancelled (`response.cancel`, reason SYSTEM), and the floor stays held for it (`isResponseOpen` stays true) until its `response.done`, a refused cancel ("no active response"), a new `response.created`, or a 3 s cap. The consumer is told the turn is over at once (`RESPONSE_DONE` with `IsAbandoned`); the response's late audio is dropped and its done only frees the floor.
- A response nothing of which was heard owes the caller's turn, asked for once the hold ends: not for a line's or the opening's turn, and once per caller turn (reset by the caller's next speech), so a model that abandons every turn is not asked in a loop.
- After the cap, a request refused because the abandoned response still runs is settled and stays owed, instead of being retried into the same refusal and dropped.
- A caller turn with words that no `response.created` follows within 3 s of `speech_stopped` is asked for once (`the provider never answered the caller's turn; asking for it`). New speech ends the watch; a blank transcript is a silence.
- In the session, a turn abandoned before any of it was queued does not count as answering the caller, so a dead air after it takes #448's path (the model asked to answer the caller) instead of a plain NO_INPUT reprompt.

**Answers to the issue's questions.**

- **Does qwen honour `response.cancel` on a stalled response?** Not observed: every stall this round was the relay's. If it does not, the hold's 3 s cap and the settled refusal bound the cost to one refused request, and the caller hears the bot when the provider lets go (on 11-07, when the caller spoke).
- **Other profiles.** The client paths are provider-neutral and passed behind the relay on gateway. Whether openai and grok keep an abandoned response open is not known; a cancel that finds nothing is already absorbed (`isAnsweredCancel`). Doubao is a separate client with no server VAD replies to suppress; it was not changed.

## W-Q15: a slot tool's result sent with no turn asked for: nothing follows it, and the caller's next turn is answered (2026-11-09)

The measurement in #387 (`qwen-audio-3.1-realtime-plus`, zh) stopped once the tool result was answered. This one is on flash, the current default, in both languages, and goes on to the caller's next turn. It is the premise of `isCallerNext` (`docs/flow-authoring.md` 4.5).

**Method.** One run: the real `provider.Realtime` client, `qwen-audio-3.1-realtime-flash`, the instructions and tools `flow.Runtime` renders for the `renewal_offer` fixture, 12 sequential sessions (6 en, 6 zh) with one synthetic voice (qwen3-tts-flash, Cherry). At `response.done` the instructions are re-pinned to the new phase and the result is sent with `SendToolResultQuietly` when the response spoke, and with `SendToolResult` when it did not, as `closeToolBatch` decides. Nothing is sent for 4 s, then the caller's next turn rotates through a second question, an agreement, a refusal and silence. It runs on the client, not the orchestrator: no dead-air cue, no phase engine, no line. **The sample is small: read these as whether a thing happens, not as rates.**

| Measured | Result |
|---|---|
| Sessions where the slot tool was called | 10 of 12 |
| The response spoke, with its first audio before the tool call | 9 of 10; no call overtook the first audio |
| The response only called the tool | 1 of 10: ordinary result, and the follow-up turn gave the right answer |
| A response starting within 4 s of a quiet result | **0 of 9** |
| Caller's next turn after a quiet result: a second question | 2 answered from the fact list, each with `record_second_question` in the same response; 1 not measured |
| ... an agreement | 2 of 2 `classify`, no audio |
| ... a refusal | 2 of 2 `hangup`, no audio (not `classify` with `decline`; both end in the same closing phase) |
| ... silence (8 s) | 0 of 2 responded, so a silent caller is the dead-air path's to handle |
| Provider errors | none |

### Owner-placed calls (2026-11-10)

**What the calls show:**

- **The rule held.** All 9 quiet results were followed by nothing until the caller spoke or the dead-air prompt came. The dead-air prompt was sent, not refused (calls 1 and 5). A barge-in over the answer's tail left one reply, the provider's own (call 4). A response that only called the tool kept today's path (call 7).
- **Still open: call 5.** After the dead-air prompt, "No, thanks" was twice read as not having heard the answer, and the price was repeated. The dead-air cue ends "briefly repeat the current question". In a caller-next phase the bot's last turn answered a question rather than asked one, and that answer may be what it repeated. The same cue in zh (call 1) worked. This is one call, so it is not resolved here.

## W-Q16: flash answered the caller's first question and hung up in the same response (#484, 2026-11-04)

**The incident.** One owner-placed call on the dev stack, `qwen-audio-3.1-realtime-flash`, DID 95001, `novanet_support` (en), call `01a1a445-2cf5-7696-974f-8879e6d74fc8`. To "What service do you offer?" the model started the answer ("NovaNet is a telecommunications company. We provide internet, mobile, and home phone services. How can I help you today?") and called `hangup` with `{}` in the same response. The hangup moved the call into `farewell`, the answer was muted under #441 (the log has `playedMs=200`, `flushedMs=600`), and the caller heard the farewell line and the call ended. The flow then told the model twice to "call hangup immediately" when the caller wanted to finish, with `hangup` always offered. No DEBUG trace of the provider events exists for the call, so whether the words or the call came first on the wire is not known. The final transcript of the turn was logged after the call had run.

**The change** (`docs/design/02-ai-voice.md` §6, "Why the model hangs up"):

- the built-in's description, the action-claim rule and the shipped flows say *when* to hang up (the caller said goodbye, asked to end the call, or declined more help after being asked), never in the same reply as an answer and never in reply to a question;
- `hangup` takes a required `reason` (`CALLER_GOODBYE`, `CALLER_DECLINED_MORE_HELP`, `CALLER_ASKED_TO_END`, `FLOW_INSTRUCTED`); a hangup without one is refused and runs nothing;
- the answer guard refuses, once per caller turn, a `hangup` in a response whose transcript deltas before the call already hold an answer (four words or more, a Chinese character counting as half, and no goodbye; words that announce the ending do not count, #561). The answer keeps playing.

The guard can only judge words that arrived before the call. A `hangup` that passes with no words yet is logged (`a hangup arrived before any words of its response`), which counts how often flash puts the call first.

**Live set, 2026-11-12** (owner-placed, flash only, `novanet_support`, provider events at DEBUG). The same 20 calls before and after the change: 10 on 95001 (en) and 10 on 95002 (zh).

- **Item order.** In the three mixed responses (all zh, all a goodbye: "好的，再见。" twice, "好的，那我先挂了。") the message item and its whole transcript arrived before `function_call_arguments.done`.

- The caller's transcript arrives after the `hangup` it led to (by 0.2 to 0.5 s here), so a stored transcript can show the tool call before the goodbye that caused it.

**The guard, provoked** (same day, 8 owner-placed calls). The incident's shape was forced with a probe copy of `novanet_support` whose rules order the answer and `hangup` (`FLOW_INSTRUCTED`) in one reply, bound to one en and one zh number and removed afterwards.

- **Four responses answered and called `hangup`** (3 en, 1 zh). In each the words arrived before the call (31 to 166 characters of transcript at the call), the guard refused, the answer played on and the call went on. None arrived call-first.
- **How the refusal was answered.** Two answers ended in a question and the refusal went quietly: the caller spoke next, or stayed silent and got the dead-air prompts and the closing line. Two did not and the refusal asked for a turn: one model turn asked "请问您还有其他需要吗？", the other said its whole answer again in spite of the refusal's "do not repeat your answer". In both the caller's goodbye then ended the call by `hangup` with `CALLER_GOODBYE`.
- **Three zh responses were a bare `hangup` in reply to the question**, no words and no audio, as the probe ordered. The guard judges the bot's words and had none: those calls ended on the question, with the closing line. At the time nothing in the engine stopped a wordless `hangup` after a question; the description and the flows' rules were what stood against it, and the 40 calls on the shipped flow had none. Since #553 the runtime refuses `FLOW_INSTRUCTED` in a phase that does not declare `isFlowHangupAllowed` (this probe's `welcome` declares none, so all three would now be refused and the call would go on), and a wordless `hangup` that runs with a caller's reason is counted by the caller's last words (`aicc_bot_wordless_hangups_total`), not stopped.

## W-Q17: after a refused hangup, flash can say its whole answer again (#555, 2026-11-13)

**The problem.** In W-Q16's provoked round, two of the four refused responses ended in a statement, and the refusal went the ordinary way: it asked for a turn, in which the model was to ask whether anything else was needed. One turn did ("请问您还有其他需要吗？"). The other said its whole answer again, although the refusal said "do not repeat your answer". The turn the refusal asks for comes after the caller has been answered and has nothing new to say, the shape `isCallerNext` was made for (#387, `docs/flow-authoring.md` 4.5, W-Q15). One repeat in two is not a rate; the repeat is the defect.

**The decision** (owner, 2026-11-13; option 1 of the issue, strengthened):

- **A held refusal is always answered quietly.** On a client with `QuietToolAnswerer`, `closeToolBatch` sends the refusal without asking for a turn whatever the answer ended in. The other conditions stay: the response spoke, no answer of the batch asked for a turn, no line owed, nothing armed, and a batch that also holds slot answers only in a caller-next phase. When they fail, the refusal still asks for a turn. The `the response whose hangup was refused has ended` line still logs `endsInQuestion`.
- **Two refusal texts** (`flow.Runtime.RefuseWhileAnswering`, `ok:"0"`, no hint). A quiet refusal is read with the caller's next words, so "ask whether they need anything else" would be an instruction for a moment that has passed. It says the call was not ended because the model was answering in the same reply, that the caller has heard the answer and it is not to be said again, to answer what the caller says next, and to call `hangup` only after a goodbye or "nothing more". The refusal that asks for a turn keeps the old meaning: ask whether anything else is needed. The text is chosen, and written to the transcript, when the refusal is sent.
- **A dead-air cue of its own.** After an answer that ended in a question, the caller has been asked something, and the generic silent-caller cue ("briefly repeat the current question") is right. After one that ended in a statement there is no question to repeat, and on W-Q15's call 5 that cue had the bot repeat its answer instead (the price, twice). So the first `NO_INPUT` after a quietly refused statement gets the anything-else cue instead: "(The caller has heard your answer and has been silent since. Do not repeat any of it. Ask only, in one short sentence, whether they need anything else.)", and in zh "（来电者已经听到了你的回答，之后一直没有说话。不要重复回答里的任何内容。只用一句简短的话问对方还有没有其他需要。）". Only the cue's words change: the silence is counted, the flow's `NO_INPUT` rules and the closing-target default run, and #448's words path, the unhung-farewell backstop and a standing claim's cue come first. It is owed to one dead air and dropped by caller words, a keypress, a barge-in, any other bot turn finishing, a move, or an ending armed or decided. No provider mechanism: it is sent through `SendCue` like the generic cue.

## W-Q18: a wrong number at the greeting (#554, 2026-11-13)

**The problem.** On `qwen-audio-3.1-realtime-flash`, a caller whose first words at `novanet_support`'s greeting say the call is a mistake is not reliably let go: the model answers with a reassurance and the greeting's question again, and the caller has to say it twice or hang up. Over W-Q16's calls and the four placed after it, 3 of 8 first sayings ended the call.

**What the transcripts show.**

- Every miss was a response with words and no tool call. The answer guard (#484) had nothing to judge and refused nothing.
- Every hit was a bare `hangup`: no words before or after it in its response.
- A response that opened with a reassurance never called the tool. The choice is made from the caller's audio as the response starts, not corrected later in it.

**The decision** (owner, 2026-11-13). Text only, stating the intent rather than phrasings. No engine rule on the caller's words (a per-language phrase list for a caller's intent is what a flow's text is for), no new `reason` value, no API contract change.

**Probe result, 2026-11-13** (flash, zh, 3 runs per clip, 30 sessions). The probe did not reproduce the defect, so it says nothing about which wording is better.

### Live set, 2026-11-13 (owner-placed, zh)

Eleven calls on flash, 95002, with this change deployed and provider events at DEBUG.

- **The model called `hangup` at the first saying in nine of nine mistaken calls**, each with `CALLER_ASKED_TO_END`, and in neither of the two questions. No response asked again how it could help.

## W-Q19: a one-syllable reply transcribed in another language, and the transcription language qwen accepts (#602, 2026-11-18)

**The problem.** On `qwen-audio-3.1-realtime-flash`, on zh flows, the caller transcript the realtime session returns came back in Korean for short replies on 2 of 7 answered outbound calls on a production line (2026-11-17): a lone 「嗯」 as `음. `, a short reply as `왜니? `. The acknowledgement and greeting classifiers (`internal/aicall/backchannel.go`, design 11) match per-language lists, so they missed both, and the CDR transcript is in the wrong language. The GA dialect already sends `audio.input.transcription.language` (`buildSessionUpdate`, `transcriptionLanguage`), but only when `TranscribeModel` is set. Qwen is the only `styleBeta` profile, has no `TranscribeModel`, and its Beta branch sent no transcription field, so the vendor guessed the language per utterance.

**The documentation gap.** The public DashScope Omni-Realtime documentation lists only `input_audio_transcription.model` (named there as the fixed `qwen3-asr-flash-realtime`). `language` is documented only for the vendor's LiveTranslate and standalone ASR products, not for this session.

**The probe** (flash, 8 sessions, owner-approved). One raw WebSocket session per arm, 20 ms frames at real time, four clips made with macOS `say` (嗯 and 喂 with Tingting zh_CN, 음 with Yuna ko_KR, うん with Kyoko ja_JP), each followed by silence. The sessions ran three arms: A, today's session.update with no transcription field; B, `{"model": <the model session.created reported>, "language": "zh"}`; C, `{"language": "zh"}` alone, sent right after the dial before `session.created` as the product does, followed by an instructions-only mid-call `session.update` (the shape `Realtime.UpdateInstructions` sends for Beta).

**Findings.**

- **The default transcriber varies.** `session.created` reported `input_audio_transcription: {"model":"fun-asr"}` in 7 of 8 sessions and `{"model":"gummy-realtime-v1"}` in 1 (the 2026-09-24 record had gummy-realtime-v1 on plus). The product sends its `session.update` right after the dial, before `session.created`, so it cannot name the model.
- **The language alone is accepted and merges.** Arm A echoed `{"model":"fun-asr"}`. Arm B was accepted and echoed with the language. Arm C, `{"language":"zh"}` with no model, was accepted with no error and echoed `{"language":"zh","model":"fun-asr"}`: merged into the session's default model, transcription kept. An instructions-only mid-call `session.update` was echoed with `language` still there. No `error` or `.failed` event in any session.
- **Effect.** The Korean 음 came back as 嗯 in 5 of 5 sessions with the language and as `#うん。` in 3 of 3 without. The zh 喂 was never mis-transcribed with it (without it: `Wait. ` in 2 of 3). In some A sessions the streamed `.delta` events showed Hangul `음` in `stash` before `completed` rewrote it.
- **A bias, not a script filter.** The ja clip stayed うん in 7 of 8 sessions, 4 of 5 of them with the language; arm C#1 rewrote it as 嗯. The hint moves the guess towards the call's language and does not forbid the other scripts.

**The decision** (option 1 of the issue). `Profile.AcceptsTranscriptionLanguage` (true on qwen only): the opening `session.update` carries `input_audio_transcription: {"language": <call language>}` and no model, for `zh-CN` as `zh`. Nothing is sent when the call has no language. Optional like the temperature: the reduced retry after a rejection drops it, and mid-call updates stay instructions-only. The same trait in the GA dialect sends `audio.input.transcription = {"language": …}` when no model is named; no GA profile sets it. Option 2 of the issue, treating a transcript whose script does not match the call's language as unclassified, is not taken: it waits for real calls on this change.

## W-Q21: a mid-call line is refused when the callee has said nothing and the opening's direction is gone (#798, 2026-12-04)

**W-Q21 — a line asked for with the per-response override alone (`SpeakText`, not closing) is refused with
`Cannot create response: conversation has no messages or no user message.` when the conversation holds no
caller message.** It is the refusal of an empty conversation (the plus model's table), reached mid-call: the opening's say-exactly
direction is the only caller message of a call whose callee never speaks, and W-Q11 takes it out when the
opening turn ends. A flow's `NO_INPUT` move into a phase with an `announce` then asks for that line with the
override alone, and the provider refuses it. From the application log of one deployment (issue #798, call A):
the opening was said in full, the `NO_INPUT` move's line was refused, and nothing asked again, so the call sat
in silence until `maxDurationSec`, where the closing line was accepted because a closing line carries its
direction as a caller message (`NeedsDirectedLineInConversation`, W-Q1). The same refusal answered a tool
result's follow-up turn in #733.

**The fix (`provider.Realtime.lineRequestLocked`, `retryLineWithDirection`).** The client tracks the caller
messages the conversation holds (`conversation.item.created` with role `user`, less the ones deleted: the
client's own deletes at the moment it sends them, the provider's `conversation.item.deleted`). On a profile with
`NeedsCueForFirstTurn`, a line asked for while it holds none carries its direction as a caller message first,
as a closing line does, and the message is taken out when the line's turn ends, as a line asked again's is
(`removeAgainDirection`, W-Q10), so the history is left as it was and W-Q11's repeated opener cannot return.
A refusal with that text for a line sent without one (the client believed a caller message was there and the
provider never named it) is asked once more the same way, and the belief is dropped; the vendor's wording is
matched in the provider package only. The caller's own speech, a keypress cue or a kept bare greeting cue is a
caller message.

## W-Q22: a mid-call phase line said 1 time in 7 on a production line (#797, 2026-12-06)

**W-Q22 — a non-terminal phase's `announce` asked for with the per-response override alone was said in 1 of 7 occurrences of one production flow, and the direction itself was once read aloud.** Reported in #797 from one deployment's logs: seven occurrences of the line, reached through a tool move or a `NO_INPUT` move; one said. The misses are inferred from the logs (the log lines would confirm them): nothing said, a fragment of two words, or one word. On one call the callee heard the wrapper that directs the model to say the line, after a few words of the model's own. The flow's text is not quoted here.

**Cause.** W-Q1 again, on the two paths it measured: the override replaces the session instructions for that response, and the model then follows the last caller-side item in the conversation, which is a tool result on the tool path and the earlier check-ins on the no-input path. A terminal phase's line escaped it long ago (in the tool result, A5c; or in the conversation, `NeedsDirectedLineInConversation`) and is checked afterwards (#262); a non-terminal line had neither. W-Q10 had measured the remedy and used it only to recover one failure shape (the second ask): the direction as a caller message taken out when the turn ends, 10 of 10 said with the caller's next reply still judged correctly, against 0 of 10 for the first ask. Because the override replaces the instructions, the line's turn also runs with no persona and no rules, and nothing looked at its words for the direction's own wording (#623's hold knew only tool talk and the phase preamble).

**The change.**

- *Delivery* (`provider.Realtime.lineRequestLocked`). On a profile with `NeedsDirectedLineInConversation`, every mid-call line goes in the conversation as a caller message carrying the direction, ahead of the override. A closing line's message stays; any other line's is there for its own turn and taken out when it ends (W-Q10's form, now on the first ask). A line asked while a tool call handed to the consumer still waits for its output (the wait line, #286) keeps the override alone (W-Q8). #798's rule is unchanged. A superseded, expired or refused line no longer leaves its message behind (one slot, with a stray list for a message not yet named).

**Measured live** (qwen flash, Chinese, small samples; counts, not rates), through the product client as the orchestrator drives it:

| Test | Result |
|---|---|
| `TestLiveQwenTwoSentenceLineAfterMove` (tool path, a two-sentence line) | said 3 of 3; the caller's next reply still drew `hangup` 3 of 3 |
| `TestLiveQwenLineAfterNoInput` (no-input path, after the caller had spoken) | the line 3 of 3; the two check-ins 6 of 6; the deletion echo after every line turn 9 of 9 |
| `TestLiveQwenLineAfterMove/zh` (regression) | 1 of 1 |

## W-Q23: the response asked for the opening was a tool call and nothing else (#733, 2026-11-26)

**W-Q23 — asked for the opening line (its say-exactly direction in the conversation), flash answered with one `record_lead` call (`intent=NONE`, a note saying the customer had not responded) and no words or audio.** Seen once in six answered calls of the #623 live round (dev stack, zh, a campaign call on a flow that listens first, `record_lead` among the entry phase's tools); the tool-talk gate judged nothing on that call. The call ran and wrote a lead before the callee had heard anything. Its result asked for a turn 27 ms later, on a conversation W-Q11 had already emptied of the opening's direction, and was refused with W-Q21's text; nothing asked for the opening again, and the callee heard silence until their own second "喂" drew a line of the model's own, not the flow's opening.

## W-Q24: the results of a batch that owes a phase line go without a turn, then the line (#797, 2026-12-11)

**W-Q24 — the results of a tool batch whose last move entered a phase the call goes on from, with an `announce`, were answered the ordinary way: the first asked for a turn, and the line, asked for when the response ended, cancelled that turn.** Whatever the result's turn made before the cancel landed could reach the caller ahead of the line. Among W-Q22's production misses, "a fragment of two words, or one word" fits that shape, and W-Q22 left answering such a batch without a turn open (#797, item 3). Two things were unknown: whether qwen accepts a line asked for right after `function_call_output` items sent with no `response.create`, and whether it then says the line. W-Q1 had measured only a quiet result followed by the override alone, said 0 of 3; W-Q22's delivery adds the direction as a caller message for the line's turn.

**Measured live, 2026-12-11** (`qwen-audio-3.1-realtime-flash`, zh, small samples; counts, not rates). `TestLiveQwenLineAfterMove/zh` (a one-sentence line) and `TestLiveQwenTwoSentenceLineAfterMove` take `AICC_LIVE_LINE_ARM`: `ordinary` sends the result at the call and lets the line cancel its turn (the path before the change), `quiet` holds it to the response's end and sends it without a turn ahead of the line (the path after it), `both` runs one and then the other. Run with `AICC_LIVE_LINE_ARM=both AICC_LIVE_RUNS=3`: 12 sessions.

| Arm | One-sentence line said word for word | Two-sentence line said word for word | Turns between the move and the line | The caller's reply to the line drew `hangup` |
|---|---|---|---|---|
| quiet | 3 of 3 | 3 of 3, both sentences | none in 6 runs | 6 of 6 |
| ordinary (control) | 3 of 3 | 3 of 3 | one per run, the result's, cancelled by the line in 6 of 6 | 6 of 6 |

## W-Q25: a provider error string arrived as the bot's words (#788, 2026-12-18)

**W-Q25 — on qwen a response's output transcript was the literal text `[ERROR: Failed to create agent for this step]`, and the client passed it on as the model's words: a final `BOT_SAID`, a BOT transcript row in the CDR, and a subject of the claim, farewell and tool-talk judgements.** Observed once in 70 campaign calls to a scripted callee on the development stack (`qwen-audio-3.1-realtime-flash`, zh, synthetic flow and callee audio, 2026-12-02, the #754 live round). Call `01a23572-423b-7ad5-8ec5-d82357124e59`: the turn was cancelled by the provider before any audio played, after the previous response had played and the provider took the floor back; #754's rule left the turn's words out of the judgements, but its row remained. The next response was ordinary and the call went on. A count of one in 70 calls is a sample, not a rate.

## W-Q26: a closing line said by a session of its own, and played over a quiet tool answer (#382, 2027-01-01)

**W-Q26 — a session that only says lines says them word for word; after a tool answer that asks for no turn and says the line is being said, qwen stays quiet and answers the caller's next question; and the line's echo is taken for the caller whether qwen made the line in that conversation or not.** The trial before a fixed closing line is played from a clip. `qwen-audio-3.1-realtime-flash`, zh, the product client, a classification flow, a synthetic caller through G.711. Small samples: counts, not rates.

| Measured | Result |
|---|---|
| A line asked for in a session that only says lines (5 zh and 2 en lines, 3 rounds, one session each) | exact at the first attempt 21 of 21 |
| A turn of qwen's own after the quiet answer, no echo | 0 of 10 |
| A question asked 1 s into the clip | answered from the flow's facts 5 of 5; the line said again 0 of 5 |
| False `speech_started` on the line's echo, 390 ms late, −15 dB | qwen's own line 8 of 8, the clip 8 of 8 |
| ... −30 dB | 8 of 8, 8 of 8 |
| ... −40 dB | 4 of 4, 4 of 4 |
| ... −48 dB | 1 of 4, 0 of 4 |

- At the first three levels every run is cut, so they cannot show a small difference between the two. The echo is simulated: no echo cancellation, a quiet room.
- **The echo is answered like a caller.** In the 32 runs at −15 and −30 dB the next response called `hangup` in 28. In 2 of the 20 clip runs with a false start, at any level, qwen began to say the closing line again itself; in none of the 21 where it had said the line.
- **An exact transcript does not prove whole audio.** In 9 of the 24 runs where qwen said the line, it cancelled the line's response on the echo; the transcript was complete and the audio was not. Audio kept for later use has to come from a response that completed.
