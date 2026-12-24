# 11 - Backchannels: a one-word acknowledgement must not take the floor

Issue #403. Status: implemented for openai; the other engines keep their own
interruption and get damage limits.

## The problem

A caller who says "嗯" or "mm-hmm" while the bot talks is listening, not
answering. The engines' own turn detection treats it as speech: it cuts the
response and answers it. Seen on a live outbound call (2026-11-03): the first
"嗯" took the floor 2.86 s into the opening offer, the model read it as
agreement and called `customer_agrees`, which moved the call to the terminal
phase and recorded a lead; each later "嗯" cut the closing line and the model
said it all again.

Two harms, so two kinds of fix:

1. The bot is cut. Fixable only where the client can stop the engine cutting.
2. The cut turn is answered as if it were an answer: the flow moves, the
   closing line is said again. Fixable on every engine, after the fact.

## What each engine does (measured)

Probes with synthetic clips (about 250 ms of "嗯", about 640 ms of "等一下"),
spoken over a long story, one or two samples per cell. The numbers are design
inputs, not results; they do not leave this document.

| Engine | `create_response:false, interrupt_response:false` | Without them | `ControlsInterruption` |
|---|---|---|---|
| openai (gpt-realtime-2.1) | honoured, also settable mid-call. Response keeps playing; `speech_started`, `speech_stopped`, `committed`, a user item and a transcript still arrive; no automatic response, also in the idle tail. `conversation.item.delete` is acked, `response.cancel` works (`client_cancelled`) and `response.create` then answers. Speech start to first transcript partial 898-1135 ms, to final 1245-1782 ms | cuts about 45 ms after `speech_started` | true |
| qwen (flash) | accepted and ignored; cut at `speech_started`, then answered. `semantic_vad` rejected (supported: `server_vad`, `smart_turn`, `smart_turn_v2`). `turn_detection:null` stops the cut but leaves no VAD at all | cuts | false |
| grok | accepted and ignored; `turn_detection:null` still runs VAD, cuts and answers | cuts | false |
| doubao | no control; the server cuts on recognised speech | cuts | false |
| gateway (mlx-realtime) | honours the switches, but its own `barge_in` hold hid short speech during playback, so no speech event reached the client while the bot talked | cuts or hides | false |

The trait is on for openai only (owner decision). The session payload of every
other engine is byte for byte what it was; the wire goldens of the other
engines did not change.

## Owner decisions

- openai gets the complete hold-then-decide. qwen, grok, doubao and gateway
  keep the engine's own interruption and get the damage limits below.
- Hold cap: 2000 ms.
- The acknowledgement list is built into the product, fixed per language (zh,
  en) and shared by all flows. It is not authored in a flow.

## The list and the classifier (`internal/aicall/backchannel.go`)

Only the call language's list counts (`flow.Lang` of the call language, so
`zh-CN` is zh); another language's word is words.

- zh: 嗯, 嗯嗯, 嗯哼, 对, 好, 好的, 是, 是的, 哦, 噢, 行, 可以.
- en: mm-hmm, uh-huh, yeah, yep, okay, ok, right, sure, got it, I see (and the
  spellings mhm, mm hmm, uh huh).

Case and punctuation fold. One phrase repeated up to three times is still one
(对对对, 嗯嗯嗯, 好的好的, "yeah, yeah"). Three verdicts:

- `content`: not an acknowledgement and cannot become one. A question mark
  anywhere (嗯？), any clause that is not the same phrase (好的好的，那多少钱;
  对，但是…; okay but; yeah, no), a fourth repeat, another language's word.
- `ackSoFar`: a partial that is a proper prefix of an acknowledgement (uhh, mmh,
  got, 好的好), or nothing yet.
- `ack`: a whole acknowledgement. On a partial the caller may still add words,
  so the session keeps holding; on a final it decides.

An empty final is `content` (a cough takes the floor, as today), except on a
cut of the opening (see "Words not known, and acknowledgements, over the
opening"). An empty partial is no information. The function is pure and off the
frame path.

## The trait

`Profile.ControlsInterruption`: the provider lets the client switch off both
server reactions to speech, so the client decides after the transcript. With it:

- `buildTurnDetection` adds `create_response:false, interrupt_response:false`.
- `CancelsResponseItself` is false for openai: nothing cancels on speech but
  this client, so `Interrupt(SPEECH)` sends `response.cancel` for an open
  response. (Readers of the trait: `Realtime.Interrupt` only; tests that used
  openai as the self-cancelling engine now use grok.)
- The transcriber is told the call's language
  (`audio.input.transcription.language`). On a live round without it, a Chinese
  "嗯" came back as "うん" or "Mmm.", "对" as "Right." or "Sí.", so the list could
  not match the most common acknowledgements. A caller speaking another language
  than the call's is transcribed less well as a result. Qwen names no model, so
  it sends the language alone (`Profile.AcceptsTranscriptionLanguage`, #602,
  qwen-findings W-Q19); it is a bias, so a transcript in another script can
  still reach a classifier that matches only the call's language.
- The client implements `provider.CallerTurnController`, an optional interface
  in the pattern of `QuietToolAnswerer` (`VoiceSession` is not widened):
  `AnswerCallerTurn(itemID)` asks for the caller's turn and
  `DeclineCallerTurn(itemID)` deletes the item. `Event.ItemID` carries the
  utterance's id on `speech_started`, `speech_stopped` and every transcript
  event, where the wire has one.
- The answer is one `response.create`, released only once
  `input_audio_buffer.committed` has been seen for that item, riding the
  owed-turn flag that a tool result or a cue already uses, so it is one request
  however much else is owed and it waits for a response that still holds the
  floor.
- The caller-turn watch (the 3 s re-ask after speech with no `response.created`,
  #310) is not armed: the provider never answers by itself now, and the watch
  would ask for a turn the call declined. Nothing else re-asks a caller turn
  (`onVADTurnRefused` is qwen's message). A turn owed while the caller was still
  speaking is released at `speech_stopped`, because the provider's reply that
  the old rule waited for never comes.

## Hold semantics (`internal/aicall/backchannel_hold.go`)

Applies when the session's model implements the controller and the profile has
the trait. When speech starts and the bot is audibly playing (a turn being
generated, or its tail still queued, also inside the 800 ms guard: with the
switches off nothing else would answer such a turn), the utterance is held:

- No flush, no `Interrupt`, no `BARGE_IN`, no `CALLER_SPEECH`, no bump of the
  dead-air generation, no `timer.onSpeechStarted`.
- Utterances overlap (a backchannel every second; a final lands about 1.3 s
  after its start), so the session keeps a list of utterances, each with its own
  cap, matched to transcripts by item id.
- Partials accumulate per item. `content` takes the floor at once; `ackSoFar`
  and `ack` keep holding.
- Final: `ack` is a backchannel: nothing is flushed, the item is declined, and
  the transcript is published as `CUSTOMER_SAID` with `IsBackchannel`. Anything
  else takes the floor.
- Cap: 2000 ms from that utterance's start takes the floor, through an injected
  timer so tests need no real sleep.
- A keypress takes the floor at once (the ordinary DTMF path).
- Taking the floor is today's path at that moment: flush, played time = frames
  queued minus frames flushed (the last frame heard), `Interrupt`, `BARGE_IN`,
  `CALLER_SPEECH`, the deferred turn-timer calls. The guard is not applied again:
  the words are known. The caller's turn is answered at speech stop, or at once
  if speech already stopped.
- Speech when nothing is audible is not held: it is a normal turn, answered at
  speech stop without waiting for the transcript, so ordinary latency is
  unchanged. A "嗯" answering a question that finished playing is a real answer.
  A response that is being made and has not been heard is cancelled at the
  speech start (what the engine's own detection did), with no flush or
  `BARGE_IN`.
- If playback ends during a hold the verdict still applies: `ack` is declined
  and unanswered, `content` is answered.
- A flagged transcript is recorded as the caller's words and does nothing else:
  not `runtime.OnCallerSpoke`, not the farewell watch, not `timer.onCallerWords`
  (#448's cue), not the dead-air accounting. With no `BARGE_IN`, the armed
  ending, the claim watch and the farewell watch see nothing.

## Damage limits where the engine cuts by itself (trait off)

After a cut over audible playback, whether the session's barge-in or the
provider's own `Interrupted`, the final transcript of that utterance is still
classified (matched by item id when the wire has one, else the next final):

a. Flow. If the verdict is `ack`, a tool call in the response that answers the
   cut and that could move the phase (`Engine.CanMoveOnTool`: a transition on
   that tool's result leads elsewhere, judged on the rules alone, so it is an
   upper bound) is refused as a conversation: `ok:0`, a short reason that tells
   the model the caller only acknowledged while the bot was speaking, cutting it
   off, asks it to put its question again (or wait for the replayed opening)
   and says the caller's reply once finished counts — a short "okay"/"yes" or
   "好的"/"好" included — without naming an answer word as an example of a mere
   acknowledgement (#635), and the phase's instruction; nothing runs and no
   state changes. Read-only tools and tools with no move are untouched. A call
   that arrives before the verdict waits for it, at most 1000 ms, and with no
   verdict runs as it always did, except after a cut of the opening (#610,
   below). The window is the first response after the cut. A "嗯" said when
   nothing was playing is never affected, because no cut is recorded for it.
   On a cut, a run of acknowledgements is `ack` too (`isAckRun`, #600): the
   whole final, punctuation and spaces dropped, is one to four phrases of the
   list and nothing else, different ones allowed, in any split (嗯，可以;
   对，是的; 嗯好的; "yeah, okay"; "oh right"; 嗯嗯 is one phrase or two). No
   punctuation is needed between the phrases, because the transcriber's is
   unreliable. A question mark makes it words, and so does a fifth phrase: a
   longer run is a caller insisting. A fourth repeat of one phrase (对对对对),
   `content` to the classifier, is within the cap and so an acknowledged cut.
   The run is judged on cuts only. The classifier is shared with the hold, which
   keeps the single phrase: a held "嗯，可以" on openai is released as words and
   answered, as words always were. The cost: a caller who meant yes with
   "嗯，可以" over the bot's audio is asked again.
   A greeting that cut the opening line (see "Greetings over the opening") is
   judged the same way: the tool is refused with its own reason (the caller only
   said hello as they picked up), and the opening is said again.
   A tool that would record the customer's interest and that these limits let
   through (words, or no verdict in time) is judged next by the lead guard
   (#612, design 02 section 6): words that began before the opening's final
   clause, dated as the acknowledgement's cut is below (`cutInFinalClause`,
   #598), refuse it whatever their verdict, on every engine, and the opening
   is said again under the same once-per-call budget. Not while the opening or
   a replay is still on its way to the caller (`Session.isOpeningOnItsWay`),
   as after a word the barge-in guard ignored: the replay would cut it, so
   none is asked for, nothing of the budget is spent and the refusal promises
   none (#1024). Nor once the opening has been heard to its final clause, so a
   later response on the same words does not have it said twice. The refusal
   does not mute the turn that made the call, so anything it said plays after
   the opening, as under the offer rule. Once a later response has started and
   the rest of the opening, or of a replay, is still queued behind it, the
   caller's speech and a cut are dated against that rest, and a flush that takes
   any of it is a cut of the opening: owed, judged on its words and said again
   as here, or heard if it fell in the final clause (#1024, design 02 section
   6). On openai a greeting over that rest is taken as words and flushes it,
   and nothing says it again for the cut (#1038). On a flow that declares
   `global.isOfferInOpening` it is refused while the opening has not been
   heard at all (#715, "The opening heard" below).
b. Closing line. A cut that landed on an armed closing line that had finished
   generating was counted as the first interruption before the verdict existed.
   When the verdict arrives as `ack` the cut becomes the second-interruption
   case of #465 and the line counts as said by rule. Once the line counts as
   said, by that or by an earlier interruption, an `ack` runs the armed action
   at once: nothing is left to answer, and the model's reply to the
   acknowledgement must not reach the caller (on a live qwen call it read out a
   made-up "[系统提示] 本轮通话已结束"). A first cut of a line still being
   generated leaves the line owed (#493): it is asked for again, once.

## Greetings over the opening (#594)

A callee picks up and says "喂" before anything else, and the bot's opening line
is already starting. The utterance answers nothing the bot said, so it should
neither cut the opening for good nor be answered as if it were the reply. It
applies to every AI call with an opening line (`SessionConfig.OpeningText`),
inbound and outbound, and needs no flow field.

The classifier (`classifyGreeting` in `backchannel.go`): an utterance made only
of greeting words, at most three of them in any order and with any repetition,
judged on the joined compact form the acknowledgement classifier uses. zh: 喂,
你好, 您好. en: hello, hi. "喂，您好", "喂喂喂", "你好你好" and "hi, hello" are
greetings; anything else in the utterance makes it words ("喂，请问你是哪位",
"hello, who is this?"). Unlike an acknowledgement, a trailing question mark does
not make it words: "喂？" and "hello?" are greetings. Only the call language's
list counts. A prefix of a greeting (or of a run of them) is greeting-so-far
for a partial transcript.

A greeting counts only over the opening: the opening turn (turn 1 when the call
has an opening line) or its replay. Over any other turn it is words, as before.

openai (the client holds speech): an utterance that starts while the opening is
being made or heard is held, also before any of its audio has been queued. The
partials keep the hold while they are greeting-so-far or an acknowledgement; a
final that is a greeting is declined exactly as an acknowledgement is
(`DeclineCallerTurn`, flagged `IsBackchannel`, nothing else hears it), so the
opening is never cut. At the cap a held utterance that is a greeting so far
does not cut the opening: a second cap of the same length is armed and the
final decides; words arriving in the meantime take the floor as ever. The
provider does not report a failed transcription (`...input_audio_transcription.failed`
is not handled), so a final may never come: at the second cap the utterance is
declined as a greeting (the item is deleted, the opening is not cut, the hold is
released), and a final that still arrives is recorded flagged and does nothing
else. With no text at the cap it takes the floor.

The engines that cut by themselves (qwen, grok, doubao, gateway): the cut has
happened, so the damage is limited afterwards.

- The cut is recorded when it is over the opening, also when the provider
  cancelled the opening before any audio was queued (that path used to open a
  cut only when something was queued). One cut is recorded once, whichever side
  reported it.
- A moving tool made in the response that answers the cut is refused as a
  conversation (`Runtime.RefuseAsGreeting`, en and zh), as for an
  acknowledgement.
- The opening is said again once per call, from its start, with the same
  rendered text, as a line that pre-empts (`Session.SayOpeningAgain`). If the
  model's reply to the greeting has started it is muted (`MuteTurn`) first. If
  it has not started yet the line waits for it to start (backstop 1000 ms),
  because a line requested on a free floor while qwen's own reply is about to be
  created is taken for that reply. The replay's own turn is recognised as
  opening, so a greeting that cuts the replay is refused a moving tool but gets
  no third telling.
- The once above is the budget for a cut. The replay of an opening that played
  nothing, or was dropped as tool talk, stands in for a turn nobody heard and
  spends none of it (design 02 section 6, #798, #1016): a greeting that cuts
  such a replay gets the opening said again.
- No replay when the flow has left the entry phase, when an ending is armed or
  under way, or when the words were words (an acknowledgement, and words no
  transcript makes known, are replayed too: #610, below). An opening cut before
  it played in full stays owed; only an acknowledgement in its final clause
  counts it as heard (#610, #598).

### Words not known, and acknowledgements, over the opening (#610)

Seen in production on qwen flash with `isCallerFirst`: the opening is generated
in full while it is held for the callee, so speech in its first seconds is the
session's own cut over the finished opening's tail. A 「好」 cut it 2.8 s into an
11 s line, the engine's transcriber wrote nothing for it (a blank `.completed`),
and the blank final was judged `content` without a log line. The orchestrator
records no transcript row for empty text, so the call kept no trace of the
words, and the model, which had heard them, called its agreement tool and moved
the call.

On the engines that cut by themselves, a cut of the opening (turn 1, its replay,
or any cut while it is owed) whose words no transcript makes known is judged as
a greeting is (`cutVerdictWordsUnknown`):

- The words are not known when the cut's final transcript is blank
  (`judgeCut`), or when no final has come by the end of the wait a moving tool
  makes (`cutVerdictOf`). The wait then settles the cut: a transcript that
  arrives later is the caller's words as ever and judges nothing.
- A moving tool made in the response that answers the cut is refused as a
  conversation (`Runtime.RefuseAsUnheardOpening`, en and zh: the caller's words
  were not caught, the opening is said to them again, wait for their answer),
  and the opening is said again through `Session.SayOpeningAgain` under its
  rules. A blank final asks for it as a greeting's final does; a wait that runs
  out asks for it once the refusal is answered.
- Only while the opening can still be said again: not yet said again for a cut
  this call, the flow in its entry phase, no ending armed or under way. Otherwise the tool
  runs as it always did. Once the opening has been said again, or while an
  ending is armed, the session judges the cut as before (a blank final is
  `content`, a wait that runs out settles nothing), as on any other turn; the
  flow's phase and an ending decided otherwise (the time limit, a handover)
  are the orchestrator's to judge, so there the verdict stays words unknown and
  the decision line says the tool was not refused. A refusal without the
  replay would leave the model only to ask again, on an engine whose
  transcriber has just dropped the callee's word, for as long as the callee
  talks over the bot. A greeting or an acknowledgement, which rest on words,
  still refuse over the replay.
- Cuts of any other turn are unchanged, and so is openai: its hold has the
  words before anything is cut.

An acknowledgement over the opening is the same harm with the words known. On a
live qwen call after the change above, 「好。」 cut the opening early, the
agreement tool was refused, and the opening was not said again: the model
improvised a greeting of its own and the offer was never heard. Owner decision:
on the engines that cut by themselves, an acknowledgement (a run of them
included, #600) that cuts the opening, or any turn while it is owed, owes the
opening once more, as a greeting does:

- A moving tool made in the response that answers the cut is refused as an
  acknowledgement (`Runtime.RefuseAsAcknowledgement`), and the reason tells the
  model the opening is said again and to wait for the answer to it.
- The final transcript's event carries the cut, so the opening is said again
  through `Session.SayOpeningAgain` under its rules whether or not the reply
  calls a tool, the reply muted as for a greeting. The acknowledgement leaves
  the opening owed until then (`noteCutVerdict`).
- Except in the final clause: a cut of the opening line's own turn, made
  after it finished generating, or of its rest queued behind a later turn
  (#1024), that falls in its final clause by the estimate
  #465 makes for an armed closing line (`cutInFinalClause`: the clause's share
  of the text, plus `finalSentenceSlack`, on the rendered opening) is heard as
  the end of it. Nothing is said again, the tool is refused as an
  acknowledgement as before, and the opening is no longer owed. The final
  clause is the text after the last separator before the trailing punctuation
  and quotes: a sentence terminator (`。！？.!?`, not the '.' of "3.5") or one
  of `，` `、` `；` `：` `,` `;` `:`, but not a ',' between two ASCII digits
  ("1,000").
  The clause and not the sentence (#598, owner decision): an opening may be a
  short greeting and then one long sentence that carries the whole offer and
  ends in the question, and an acknowledgement early in that sentence has
  heard none of the offer. The lead guard's timing rule (#612) dates caller
  words over the opening by the same clause, at their speech start and at the
  cut. The closing line keeps its final sentence (#465).
  An opening with no separator is one clause, so an acknowledgement anywhere
  in it owes the replay; a cut of an opening still being generated, or of
  another turn while it is owed, is never dated; once the opening has been
  heard to its final clause, such a cut of another turn owes no replay for an
  acknowledgement and marks no words as unheard (#1024). The exception is for
  acknowledgements only: a greeting or words not known over the final clause
  are replayed as above.
- Once the opening has been said again, or while an ending is armed, an
  acknowledgement over it is what it was before: refused, no second telling.

Logged: a blank final on any cut ("the final transcript of the words that cut
the bot is blank", with `turn`, `isOpening`, `verdict`), a wait that settles a
cut of the opening, and one line whenever a moving tool answers a cut ("a tool
that could move the call answers a cut the engine made": `tool`, `turn`,
`verdict`, `isOpening`, `playedMs`, `waitedMs`, `isRefused`).

Counted (#626, step 0), and nothing else changes: every cut opened here, once,
in `aicc_bot_turn_cuts_total{provider,words,line}`.

- `words` is what the final that judged the cut said: `WORDS` (any words, an
  acknowledgement or a greeting included) or `BLANK`. `MISSING` is a cut no
  final judged: another cut replaced it, or the call ended, first; or a tool
  call's wait settled a cut of the opening as words not known, after which a
  final judges nothing. A wait that runs out over any other cut settles
  nothing, so the final that arrives later still counts it.
- `line` is fixed when the cut is made: `OPENING` when the cut is judged as
  one over the opening (the opening, its replay, or any line while the opening
  is owed), `CLOSING` for a turn after the one the armed ending was armed in
  (the closing line as the ending itself judges a cut, so not the turn that
  carried the arming call), `LATER` for any other.
- The count follows the verdict's matching of finals to cuts, its mistakes
  included: with no item id on the wire the next final judges the open cut,
  and a cut the provider reports before the speech that made it, while the
  previous utterance's final is still due, is judged by that final and not by
  its own.
- Not counted: anything on openai (the hold has the words before anything is
  cut, and a declined acknowledgement cuts nothing), a keypress, the
  application's own pre-emption (a line said, a muted turn, an abandoned
  response), speech the session ignored inside its barge-in guard or that
  had nothing audible to cut, and a response the provider cancelled before any
  of its audio was queued, except the opening (`noteUnqueuedOpeningCut`).

A call that had a cut logs one line when its session ends, "ai turn cuts", with
`cutsWords`, `cutsBlank`, `cutsMissing`, `cutsOpening`, `cutsLater`,
`cutsClosing` and, on a campaign call, `campaignId`; its `callId` joins it to
the CDR. Grouped by `campaignId` the lines give the counts per campaign.

### Mid-call phase announces (#758, step 0)

Non-terminal phase `announce` lines asked for through `sayPhaseLine` (excluding
the opening line and terminal closing lines, which keep their own rules) are
counted per flow slug (`flow`), phase node (`node`) and `provider`, without
changing call behaviour:

- `aicc_bot_phase_line_started_total{flow,node,provider}` counts each successful
  `sayPhaseLine` ask on every engine. A re-ask of the same line (#797,
  `askPhaseLineAgain` or the provider's `IsLineAskedAgain`) does not count as a
  second start. A line overwritten by a later `sayPhaseLine` or left unfinished
  when the call ends still counts here, so `started` cannot be reconstructed by
  summing `aicc_bot_phase_line_total`.
- `aicc_bot_phase_line_heard_total{flow,node,provider}` counts each started
  announce that reached `PLAYBACK_DONE` with audio, unmuted, not dropped, with
  no tool call or provider re-ask (`IsLineAskedAgain`) on that turn, and whose
  words were judged as the line or absent (`judgeLineWords`), at most once per
  start, on every engine. A turn that also called a tool or was re-asked by the
  provider is excluded here (so if it played out without a speech cut and no
  re-ask finishes as `heard`, it sits in `started - heard - cuts`). On openai,
  a held acknowledgement declined over the line leaves audio un-flushed, so the
  line finishes and counts here; speech ignored inside the barge-in guard
  likewise counts here rather than as a cut.
- `aicc_bot_phase_line_cuts_total{flow,node,position,utterance,provider}` counts
  real speech cuts of a non-terminal phase line's turn (`openCut`, once per cut
  under the same `isCounted` guard as `aicc_bot_turn_cuts_total`), on engines
  that detect turns by themselves (qwen, grok, gateway, doubao, gemini):
  - `position` is fixed when the cut opens, using `cutInFinalClause` against
    the rendered `announce` text with the same rule as `openingHeardToItsEnd`:
    `IN_FINAL_CLAUSE` when generation had finished and the unplayed tail falls
    within the final clause plus slack, otherwise `BEFORE_FINAL_CLAUSE` (cuts
    while `IsGenerating` is true always count `BEFORE_FINAL_CLAUSE`).
  - `utterance` is what the cut's final transcript made of it, classified for
    counting only (without changing `cut.verdict` or tool-refusal behaviour):
    `ACKNOWLEDGEMENT` (`classifyBackchannel` or `isAckRun`), `GREETING`
    (`classifyGreeting`), `OTHER` (any other words, including short questions
    such as "听得到吗"), `BLANK` (empty/whitespace final), or `MISSING` (no
    final judged the cut before another cut superseded it or the call ended).
  - **OpenAI boundary:** nothing is counted in `aicc_bot_phase_line_cuts_total`
    on openai, whose client holds caller speech until the words are known
    (matching `aicc_bot_turn_cuts_total`). On openai, `started` and `heard`
    still count, so an announce whose held words take the floor shows in
    `started - heard` with zero cut-counter increments. Keypresses (DTMF),
    speech ignored inside the barge-in guard, application pre-emption
    (`SYSTEM`), and turns cancelled before any audio was queued are likewise
    not counted in `aicc_bot_phase_line_cuts_total`.

A call that started at least one mid-call phase announce logs one line when its
session ends, `"ai phase lines"`, with `started`, `heard`, `cuts`,
`cutsBeforeFinalClause`, `cutsInFinalClause`, `cutsAck`, `cutsGreeting`,
`cutsOther`, `cutsBlank`, `cutsMissing`, `nodes`, `flow` and, on a campaign
call, `campaignId`; its bound `callId` joins it to the CDR. Existing labels on
`aicc_bot_phase_line_total` and `aicc_bot_turn_cuts_total` are unchanged.

### The opening stays owed

A cut of the opening line is not always followed by the greeting's final
transcript on the cut that caused it. Live (qwen flash), "喂你好" was split by the
engine: it cut the opening at the first word, created a reply, and cancelled that
reply at the second. The final then arrived after a second cut, of the reply,
and was judged against that one. So the opening is owed at call level:

- A cut of the opening (turn 1 or its replay) marks it owed. While it is owed any
  later cut is judged as over the opening, with or without queued audio, so a
  cancelled reply in between is a cut of the opening's.
- A final transcript that is a greeting while the opening is owed still replays
  it when no cut judges those words (the cut was superseded, or another
  utterance's final): the mark stands in for the cut. Once per call stays.
- The mark clears when the opening has been asked for again, when a final
  transcript has words (anything that is not a greeting; an acknowledgement
  only when it does not owe the replay, #610), when a later turn with audio,
  neither muted nor cut, has played to the
  caller in full (`PLAYBACK_DONE`), or when the flow leaves the entry phase or an
  ending is under way.

### The opening heard (#715)

The owed mark says the opening is owed *now*, and it clears for reasons that
have nothing to do with the caller having heard it: words in the final
transcript of the cut (a fragment is words), or a later turn played in full.
The line a bot says after a cut, "can you hear me?", plays in full, and the
callee's "I can" was then judged as an answer to an offer they never heard.
So the call keeps a second, separate state, `isOpeningHeard`
(`internal/aicall/caller_turns.go`), that only the opening can set:

- False at the start. Set, once and for good, when the opening line or its
  replay has played to the caller in full, with audio and not muted, or was
  cut inside its final clause, or caller speech started there (both dated by
  `cutInFinalClause`, as above). Played in full is the turn's own
  `PLAYBACK_DONE`, or its tail draining behind a later turn whose start made
  that marker stale: the frames queued behind the opening are counted from
  the end of its generation, and once no more than those are left on the leg
  it has played (`settleOpeningTail`; a flush that takes only those frames
  finds it heard, one that takes any of the opening's own ends the tail
  unheard, unless it is a cut for speech that fell in the final clause).
- Only from a turn whose own words are the opening's. The session takes the
  call's first turn for the opening and the first spoken-line turn after a
  replay is asked for as the replay, and neither is sure to say it: on a
  live qwen call the opening's turn was a bare tool call, the replay request
  was refused (an empty conversation), the line the client still owed was
  asked for later, and the turn taken for the replay said "您好，能听到我说话吗？"
  and played in full. So the turn's transcript (`turnText`) is judged
  against the rendered opening (`judgeOpeningWords`,
  `internal/aicall/opening_words.go`): both compacted (width folded,
  letters and digits lower-cased, Han characters, nothing else) and aligned
  in order, they must match four in five of the opening's letters and four
  in five of its final clause's. In order and not exactly, because an
  engine's transcript of a line it was told to say is its own (a numeral
  written out, a word added); most of the line, so a bare "请问您需要吗？"
  is not the offer; most of the final clause, so a turn that stops before
  the question has not asked it. A turn that said other words never sets the
  state on any path (playback, tail, flush, cut or speech in the final
  clause), queues no tail, and logs "the turn taken for the opening did not
  say the opening's words" with the turn, `isReplay`, `words` (`OTHER`, or
  `NONE` for a turn with neither words nor audio) and `hasAudio`, never the
  words. The words are complete at the turn's end on every engine here: the
  Realtime clients (openai, grok, qwen, gateway) deliver the transcript and
  its done before the response's done, qwen ahead of its audio, and doubao's
  client reports a line's text itself as the line's turn starts. A turn with
  no transcript at all counts by its audio, as before, and logs that it
  does, so an engine (a gateway) that sends none is not left unable to hear
  its opening.
- No other bot line sets it, however it plays, and no caller transcript does.
  The owed mark keeps its own rules above; this state never clears it and is
  never cleared by it.
- It is logged on every guarded call of the lead guard, on every flow and
  every engine (`isOpeningHeard`), openai's opening played in full included.

The rule that reads it is opt-in: on a flow that declares
`global.isOfferInOpening` (the entry phase's `announce` carries the offer,
refused at load without one) the lead guard refuses a call that would record
interest while the state is false, verdict `OPENING_UNHEARD`, guard `OFFER`,
before rule A and before rule B's wait, never over an ending under way. Its
replays are bounded: while the opening or a replay is still on its way
nothing is asked for (a turn taken for it that made a bare tool call or said
other words is not on its way, so a refused request or one such a turn took
leaves the second replay and the closing text to come); otherwise the opening is said again on the
once-per-call budget of this section, or a second time when that is spent
(two per call in all, counting the replay of every cut; one for an opening nobody heard is extra, #1016); after that, or once the
call has left its entry phase, the model is told to stop calling the tool and
close the call politely, and the call ends by the flow's ordinary endings
with no lead. Every other path keeps the budget of one. A flow without the
field is judged exactly as before.

### Repeated acknowledgement cuts without progress (#635)

On a self-cutting engine, a caller who cuts every bot turn with only an
acknowledgement ("好的。", "嗯", "mm-hmm", "okay", or a run of them,
`isAckRun`) never trips `NO_INPUT` and never trips `maxTurnsWithoutTool`: a turn
cut while it is made is interrupted, and one cut in its playing tail never
reaches `PLAYBACK_DONE`.

`ackLoopWatch` (`internal/aicall/ack_loop.go`) bounds that loop on every call
whose flow declares `global.closingTarget`:

- It counts the finals `judgeCut` found to be an acknowledgement that cut
  audible playback (`Event.isAckCut`); one whose verdict says the opening again
  does not count. A caller who waits for the bot to finish and answers "是的",
  "对", "可以" or "好的" opens no cut and is never counted. An answer spoken
  over the end of the bot's question cuts it and is counted, wherever in the
  turn it falls: the loop this bounds was the bot's closing question cut in its
  final clause, after generation had ended, again and again, so the cut's place
  cannot tell a cooperating yes from that loop. Only five overlapping bare
  acknowledgements in a row, with no progress between them, end a call.
- A caller who cuts the next turn before the final of the last cut arrives
  replaces that cut unjudged. When the wire named its utterance and it was not
  a cut of the opening, the utterance is kept (`backchannelState.superseded`,
  `supersededLimit` at most) and its late final counts, or starts the run over
  as words, and judges nothing else: the open cut waits for its own final, and
  the replaced cut stays `MISSING` in the turn-cut tally (#626). doubao and
  gemini name no utterance: finals and cuts pair by position, and a final left
  once every cut is judged is a non-cut final.
- Progress starts the run over and gives up an ending that waits: any other
  final with words (a cut judged as words, a "好的" said after the bot finished,
  a cut that says the opening again), a keypress, an allowed tool call that
  succeeds or moves the call (one refused, as a tool that could move the call
  is when it answers an acknowledgement cut, or one that fails and moves
  nothing, does not), a `NO_INPUT` silence. A blank final neither counts nor resets. A
  phase change comes with one of these or is a move into a terminal phase, where
  nothing is decided or taken.
- The fifth acknowledgement cut (`ackLoopLimit`) decides to move the call to
  `global.closingTarget` but does not move it yet: the reply to the last cut can
  still run a tool, and the caller can still cut it with a question. The ending
  waits for the floor: the bot not holding it, and no recent caller utterance
  still under way, waiting for its final, or with a final the orchestrator has
  not read yet (a cut's included), whose words may be a question. An utterance
  whose final never comes (an engine does not report a failed transcription)
  keeps the floor busy until later utterances push it out of the record
  (`maxCallerTurns`), and an ending decided meanwhile is taken at the backstop.
  It is taken
  with the floor free at a `PLAYBACK_DONE` other than the application's own
  aside, or at a final that is no progress (an acknowledgement cut, a blank);
  at a `NO_INPUT`; or, over a busy floor, at the `ackLoopFloorWait`
  (`actionGraceCap`) backstop, armed once when the ending is decided, so a
  callee who cuts every reply cannot push it out
  (`Runtime.CloseAtAcknowledgementLoop`).
- Through a closing target with an `announce`, the session is sealed after the
  closing line (`Session.sealAfterClosingLine`) and the ending is locked, so an
  automatic reply the provider started for a late acknowledgement is muted, and
  whatever the callee says over the closing line once it has started ends the
  call at once, unanswered: another acknowledgement cannot hold it open, and a
  question there is not answered either. A line forced at the backstop may
  start while the callee is still speaking, and is then cut so. A target with
  no `announce` ends in silence through `afterMove` (#739).

## Known limits

- An ASR swap such as 喂 heard as 嗯 is swallowed on openai: the item is
  declined and the caller is not answered. The dead-air watch is untouched, so
  a caller who really said it and waits is prompted after the usual silence.
- On the trait-off engines the bot is still cut and still answers. The limits
  keep the flow and the closing line from being moved by a backchannel; they do
  not restore the bot's sentence.
- On those engines the model's own reply to an acknowledgement still plays,
  except once a closing line counts as said. A first cut of a line still being
  generated can therefore still be followed by one model reply and one more
  telling of the line.
- The hold does not apply the 800 ms guard, so an echo of the bot's own words
  inside it takes the floor once transcribed as words. That matches what the
  engine's own detection did before the switches were turned off.
- qwen could only be fully fixed with `turn_detection:null` and a client-side
  VAD. That is a different design and is not built here.
- The check for a moving tool is on rules, not conditions: a tool whose rule
  only fires on a failure result is refused after an acknowledgement as well.
- An acknowledgement followed by a cut-off fragment ("嗯，你。") is words on a
  cut: a moving tool made in answer to it runs. Tracked in #600.
- A run of acknowledgements is an acknowledgement on a cut only. The hold
  releases a held "yeah, okay" as words, and a moving tool made in answer to it
  runs (seen live on openai). Tracked in #607.
- The run is judged on the transcript: a "yeah, okay" the engine writes as
  "Yes. Okay." is words, because "yes" is an answer and not on the list (seen
  live on grok).
- A declined item stays in the conversation between its commit and the final
  transcript (about a second); a response created in that window can read it.
- The measurements have 1-2 samples per cell and the clips are synthetic.
- A greeting is whatever the transcriber writes. A "喂" heard as 嗯 or the
  reverse is judged as what was heard (an acknowledgement over the opening is
  declined on openai and limited elsewhere, a greeting is replayed).
- A greeting said over the opening is declined or replayed on a call that has
  no wish for it: a callee who really is answering with "hello?" is greeted
  again by the opening, by design.
- On the cutting engines the opening is said twice at best: the first part the
  callee heard before the cut, then the whole line. The model's own paraphrase
  of a line sent mid-call is a risk that only a live qwen call shows
  (`TestLiveQwenCutOpener/.../hello`).
- A greeting that lands before the opening's response has been created at all
  (turn 0) is an ordinary turn.
- Words over the opening that no transcript makes known are refused only while
  the opening can still be said again: over its replay they let a moving tool
  run, as on any other turn (#610).
- An acknowledgement in the opening's final clause is dated from the text's
  share, not from the audio; on a line spoken at an uneven pace the estimate can
  be off by the slack it allows (#610, #598).
- A callee whose real answer over the opening the transcriber dropped is asked
  again, after hearing the opening once more.
