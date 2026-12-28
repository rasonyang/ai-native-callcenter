# Changelog

Changes to each release of the AI-native call center. A release is two images
under one tag, `rasonyang/ai-native-callcenter` and `rasonyang/freeswitch-aicc`;
run them together. From v0.2.0 on, the GitHub release of the same tag also
carries the one-line installer's files.

## v0.10.0 - 2026-12-28

### Upgrade notes

- An integration that acts on call records or on their webhook deliveries: a call
  the bot hands to a queue now reads `NO_ANSWER` with no `missedReason` until it
  is over, where it read `ANSWERED`. Count missed calls by `missedReason`, never
  by `NO_ANSWER`. A subscription is now also sent the later revisions of a call
  when they do not match its filter; keep the highest `revision` of each
  `callId` (#1042).
- A call an agent places counts from the called party's answer, no longer from
  the carrier's early media. Calls that only reached a ringing tone or an
  announcement leave the answered calls and their talk time, so these figures can
  drop after the upgrade; records already written stay as they are (#1055). The
  recording starts at the answer too, and an unanswered call has none (#1041).
- An integration that waits for `AFTER_CALL_WORK` after every call an agent
  places: a call nobody answered no longer opens it (#1055, #1059).
- An integration that reads error codes when it changes queues, their agents,
  numbers, extensions, users or agents: a reference to something that does not
  exist answers `422 VALIDATION_FAILED`, and changing something that does not
  exist `404 NOT_FOUND`, where both could be `503 STORAGE_DOWN`. A `503` now means
  that the database did not answer (#1084, #1087, #1088, #1114).
- The `hours` of a queue are deprecated and are removed in v0.10.1 (#1104).
- The switch image starts only when it can log in with every `pgsql://` DSN it is
  given. A wrong DSN that went unnoticed until now stops the switch after the
  upgrade; its log names the variable. A switch container of your own needs a
  restart policy, as the compose stack has (#1081).
- Settings: none added, none removed, and no default changed.
- Two migrations, 00061 and 00062, run at startup. The first replaces a column of
  the agents' states and carries its value over; the second adds a column to the
  transcripts. No call record is rewritten. Hosts that share one database are
  upgraded together (`deploy/README.md`, "Upgrading").
- Upgrade both images together, as always. The switch image changed; FreeSWITCH
  stays at v1.11.5. A native switch needs `scripts/aicc_outbound.lua` and
  `scripts/aicc_queue.lua` copied in (#1041).

### Added

- Several hosts, each with its own application and switch, can share one
  PostgreSQL database. `deploy/README.md` has the setup, how to move a single
  host to it, what the front proxy must do, and how to take a host out of
  service (#464).
- A coding agent that finds a defect in AICC while installing or using it drafts
  a report, shows it to the person and submits it only when they agree; a
  security problem goes to private vulnerability reporting. The skill `aicc
  skill` prints now also says how to look up one operation of the API contract
  and which sections of the flow guide a task needs, and
  `npx skills add rasonyang/ai-native-callcenter` installs it without a
  deployment (#1132).

### Changed

- A call the bot has handed to a queue no longer reads `ANSWERED` before anyone
  takes it. Until the call is over its CDR says `status` `NO_ANSWER` with no
  `missedReason`, and the final row says how it ended, `ANSWERED` when a person
  took it. The first webhook delivery of a transferred call changes with
  it: an integration that acts on that delivery must not read `NO_ANSWER` alone
  as a missed call; a missed call has a `missedReason`. The final row now stands
  also when the caller hangs up just as the bot hands the call on; before, the
  bot's row could be kept in its place, without the queue wait, the agent or the
  talk time (#1042).
- A webhook subscription that has been sent one revision of a call is sent that
  call's later revisions whatever its filter says of them. A subscription on
  `status: ["NO_ANSWER"]` is now told when such a call was answered after all,
  and so can receive CDRs that do not match its filter (#1042).
- The queue figures of the reports (`GET /reports/queues`, and `queueCalls`,
  `answeredWithinSla` and `avgWaitSec` of `GET /reports/overview`) leave out a
  call the bot handed to a queue until that call is over. A call still waiting
  or talking no longer counts as one the queue did not answer in time (#1042).
- A call an agent placed that nobody answered no longer opens after-call work: no
  answer, busy, a rejection, a failed trunk, or an agent who gives up while it
  rings. The agent is back in the state they were in before the call and can dial
  again at once, and `GET /reports/me` no longer counts a record for it. The
  after-call card closes with such a call, and with a call between colleagues,
  instead of staying open with nothing to file. A call that was answered opens
  after-call work as before. **Behaviour change:** an integration that waits for
  `AFTER_CALL_WORK` after every dial no longer sees it for these calls; the CDR
  says how they ended (#1059).
- `deploy/single-host-sbc.md` sets up FreeSBC with the variables of its
  installer and its own commands (`config set`, `switch update`,
  `carrier add`) instead of a hand edit of `/etc/freesbc/freesbc.yaml`, in
  step 2 and in the variant where only 443 is open. The guide now needs
  FreeSBC v0.9.9 or later, says that the variant needs a restart of FreeSBC,
  which ends every call, and runs `check --deploy` as the service's user, so a
  certificate or key the service cannot read is found before the start (#1094).
- The `hours` of a queue are deprecated, in what `/queues` answers and accepts.
  They never had an effect: nothing opens or closes a queue by the clock. They
  are still stored and returned as before, and **will be removed in v0.10.1**:
  an integration that sends or reads `hours` should stop. To close a queue, set
  `isEnabled` to false (#1104).
- The skill `aicc skill` prints and `docs/agent-install.md` name the commands
  that print the provider key and the passwords besides `.env`: `docker compose
  config`, `docker inspect` and a whole environment. They say what to use
  instead, and that masking by name does not make the output safe (#1134;
  thanks @AbhijitK20).
- The skill `aicc skill` prints tells a coding agent to publish a flow only when
  the person asked for it, or agrees after hearing which flow, which numbers and
  which unpublished draft it changes. Otherwise the agent stops at the tested
  flow, says that it is not live and asks whether to publish it. The skill also
  says that `aicc flowadd` always publishes, and replaces the flow whose `id`
  the file carries, its draft included (#1135).
- `deploy/single-host-sbc.md`, "When one host is no longer enough": moving
  FreeSBC to a host of its own now closes the old host first. 5060/udp, 7443/tcp
  and FreeSBC's media range leave its rules before the installer gives the
  switch its LAN address; left open, they led from the public network to the
  switch. The section also names what the stack's host accepts from the new
  FreeSBC, and moves `SIP_WSS_URL`, the SIP phones and the carrier to the new
  host (#1142).

### Fixed

- **A caller's transcript line could land after the bot's reaction to it**
  (#587). A caller line is stamped when its transcription arrives, and the
  completed transcription trails the speech — and can trail the bot's reaction
  — so a transcript could read as if the bot had answered before anyone spoke.
  A caller line now carries `speechStartMs` beside `offsetMs` when the provider
  reports the speech start (the realtime clients, doubao and gemini), and a line
  transcribed after a reaction that already reached the ledger is marked
  `content.isTranscribedLate` — on the stored row and the `CALL_TRANSCRIPT`
  stream payload — so a reviewer
  reads the later line as the reaction it was. `seq` stays in receipt order;
  `offsetMs` remains the arrival offset. `make e2e-transcriptlag` plays the
  production shape on the mock provider (a transcription completed 500 ms
  after the tool call it caused) and runs in CI. (PR #682; thanks @sanketpatel32)
- Bot flow previews place condition labels clear of cards, nearby labels and
  unrelated connectors, with stable positions while zooming. (#746; thanks @C20C01)
- After a crash, a caller no longer stays on a bot that died with the old process
  because one command to the switch failed. A bot call whose hangup was lost is
  tried again, on a timer and on reconnect, also when its bridge was older than
  the bot session grace. A call whose legs the first pass after the start listed
  and could not read, for example because the link dropped after the listing, is
  settled by the first later pass that can read them, without waiting for a
  reconnect while the link is up, and until then no campaign attempt is written
  off as `UNKNOWN`. Each call that recovery ends gets one CDR.
  A call that ends while the switch is being read, or whose hangup was lost, no
  longer keeps an outbound line of its DID in use (#1036).
- On a call that is not a campaign call, a bot whose flow asks for `record_lead`
  (such as the seeded `campaign_lead_followup`) is told that the call records no
  lead and nothing was stored, not to promise a call back or say the wish was
  noted, and to correct it if it already did. It used to be told only that the
  tool was not available in the current phase, and went on to say that a
  colleague would be in touch. A flow that offers `take_message`,
  `transfer_to_agent` or an HTTP tool of its own on the call keeps the earlier
  refusal, and campaign calls are unchanged (#1040).
- The recording of a call an agent dials on the phone's own keypad reaches the
  call. The switch script that places the call now gives it one id, which the
  recording's file, both legs and the CDR share, so the CDR lists the recording,
  and a call nobody answers is one CDR instead of two. The same holds for a
  phone that dials a queue's extension, and a bot that call overflows to no
  longer writes it up as a customer's. The agent list (`GET /agents`) names
  that id as the agent's `currentCallId` during such a call, not one that no
  longer exists. Transferring the customer of a call an agent placed, on the
  keypad or by click-to-dial, to a queue that records no longer overwrites the
  conversation before the transfer: the call has one recording with both parts,
  and the agent stays on the same side of it. **Behaviour change:** the
  recording of a call an agent places starts when the customer answers. Ringing
  and early media, a carrier's spoken announcement included, are no longer in
  it, and a call the customer does not answer has no recording. The live
  transcript of such a call starts at the same instant, so early media is no
  longer transcribed live either. Update `aicc_outbound.lua`
  and `aicc_queue.lua` on a switch that does not run the project's image.
  Recordings already booked under an id that has no CDR stay as they are
  (#1041).
- A call that hangs up just as the application reads the switch's channels, on a
  reconnect or a later reading, keeps the hangup cause the switch gave, in its
  CDR and in a campaign attempt's outcome. It could read `CHANNEL_VANISHED`. A
  leg the switch no longer has is now given two seconds for its hangup to
  arrive; one whose hangup is lost is still closed as `CHANNEL_VANISHED` after
  that (#1048).
- With several instances on one database, an agent with a leg on each of two
  instances can no longer sign out while one of the calls goes on, for example
  after a colleague's call through another switch found their phone busy. The
  sign-out is refused until the last leg on the last instance has ended. An
  instance that died during a call keeps refusing the agent's sign-out until it
  is back or a supervisor signs the agent out; a later call on another instance
  no longer releases them. Migration 00061 replaces
  `agent_states.on_call_instance_id` with `on_call_instance_ids` (#1049).
- A call an agent places is answered when the called party answers, not when the
  carrier starts to send early media (its ringing tone, or an announcement such
  as "the number is not in service"). Until then the agent's screen says it is
  dialling, and no `PARTY_ESTABLISHED` is sent. In the CDR and the `CALL_CDR`
  webhook, `answeredAt`, `billSec` and `talkSec` count from the answer, and a
  call nobody answered is `NO_ANSWER` or `BUSY` and has none of them; it read
  `ANSWERED`, with the early media as talk time. `ringSec` no longer stops at the
  early media. The agent still hears the carrier. An answer missed while the
  connection to the switch was down is found when it is back; one dropped while
  it stayed up, when the agent's page is loaded; either, when the call ends.
  **Behaviour change:** a call dialled on the phone itself that nobody
  answers no longer opens after-call work when the carrier sent early media, as
  it already did not without. CDRs already written stay as they are (#1055).
- A call the bot handed to a person reads "Transferred, no result yet" on the
  CDR list and on the call's page until its final row is written, and its hangup
  cause reads "—". It read "No answer" with the bot leg's cause, also while an
  agent was talking to the caller. The status filter and the CSV export keep the
  contract's `NO_ANSWER` (#1058).
- `CALL_CDR` is sent once the finished call's CDR has been written, so a client
  that reads `GET /cdrs/{callId}` on the event gets the final row. An open CDR
  list or call page no longer keeps the row of a hand-over, or misses the call,
  until it is reloaded. The event comes that much later, and the live transcript
  says "Call ended" with it. It is still sent once per call, also when the write
  fails (#1063).
- Gemini: a line, a tool result or a cue sent just as the bot's turn ends is
  answered in a turn of its own. Its audio could be passed on as the end of the
  turn before, so the call never saw the line as spoken (#1064).
- A campaign customer who asks for a colleague to call them back about the offer
  now gets the callback the bot promised. The text model that reads the finished
  call took the request for a deferral and judged it `REFUSED`, which removed the
  `HIGH` lead and its callback; it is now `CONFIRMED`, also when the customer is
  busy. "I'm driving, call me later", which asks for nobody, stays `REFUSED`. On a
  flow where `HIGH` means "agreed to sign up", a customer who only asks for a call
  back keeps `HIGH` (#1065).
- On a call placed from the agent's page, the call clock starts at `00:00` when
  the called party answers, on the softphone bar and on the call card. It
  counted from the moment the agent's own phone had answered by itself, so it
  was ahead by the time the called phone rang. The same holds for a call to a
  colleague's extension placed from the page. The two clocks now change at the
  same instant; they could be up to a second apart. The CDR was right already
  (#1068).
- A call answered while the link to the switch was down is shown and recorded as
  the conversation it is once the link is back: the agent's page leaves
  "Dialling", and the CDR is `ANSWERED` with the switch's times instead of
  `NO_ANSWER`. The same holds when the link stays up and only the event that
  connects the two legs is lost, or every event of the other leg up to it; the
  call is then found when the agent's page next reads its calls. A queue call's
  `queueWaitSec` no longer takes in the conversation (#1070).
- The answer button works on every call offered to an agent. After a call
  answered on the softphone bar, the bar's button stayed disabled for every
  later call until the page was reloaded, and so did Accept on the call card
  when the next call took the place of the first at once. Both are now disabled
  only from the press until that call is answered or gone, or the request has
  failed, and the same call offered again after it rang out can be answered
  again (#1080).
- A switch that is started while its PostgreSQL is away is complete once the
  database is there. It used to stay without its queues, and with
  `FS_SOFIA_INTERNAL_DSN` set without the `internal` profile, until somebody
  restarted it, while its health check and `/readyz` said it was fine. The switch
  image now logs in with every `pgsql://` DSN it is given (`AICC_LUA_DSN`,
  `AICC_CC_DSN`, `FS_CORE_DB_DSN`, `FS_CALLCENTER_DSN`, `FS_SOFIA_INTERNAL_DSN`)
  before it starts FreeSWITCH. If one fails, the container exits with an error
  that names the variable, and its restart policy tries again. **Behaviour
  change:** a switch with a wrong DSN, which used to start with a part missing,
  no longer starts, and a switch without its database does not serve its
  `external` profile either. A container run without a restart policy stays
  stopped. A database lost while the switch runs does not stop it (#1081).
- Staffing a queue with an agent that does not exist, or with none, answers
  `422 VALIDATION_FAILED` with `field` `agentId` and `rule` `AGENT_NOT_FOUND`
  instead of `503 STORAGE_DOWN`, and is no longer logged as an error. Creating
  or changing a number with an unknown `flowId` (`FLOW_NOT_FOUND`) or
  `fallbackQueueId` (`QUEUE_NOT_FOUND`) is answered the same way. Staffing a
  queue while the database does not answer is `503 STORAGE_DOWN`; it was
  `404 NOT_FOUND` (#1084).
- Taking an agent off a queue while the database does not answer is
  `503 STORAGE_DOWN` and is logged; it was `404 NOT_FOUND`, which reads as
  "already gone" while the agent is still staffed. Staffing a queue answers the
  same when the agent's name on the switch cannot be read. (#1087; thanks
  @Rfxan)
- Changing a number, a queue or an extension that does not exist, for example
  one another administrator has just deleted, answers `404 NOT_FOUND` instead of
  `503 STORAGE_DOWN`, and so does staffing a queue that is deleted meanwhile.
  Creating or changing an agent with an unknown `defaultExtensionId`
  (`EXTENSION_NOT_FOUND`), or creating one with an unknown `userId`
  (`USER_NOT_FOUND`), answers `422 VALIDATION_FAILED` with the `field` and the
  `rule`. None of these is logged as an error any more (#1088).
- `GET /calls/mine` lists an agent's calls in the order they reached the agent,
  the earliest first. The order was random, so while an agent had two calls, the
  call behind Answer, Hold and Hang up on the softphone bar and the call card
  could change from one refresh to the next. (#1091; thanks @Rfxan)
- A change of a call's `userData` while an event stream was rendering one of the
  call's events could stop the whole process
  (`fatal error: concurrent map iteration and map write`), and an event read
  again on a resume could show data from after it. An event now keeps the
  `userData` the call had when it was published. (#1092; thanks @Rfxan)
- Right after a call, the after-call card no longer offers the previous
  customer's note and disposition to file on it. The sheet stays blank until
  the record of its own call has arrived, and until then Done sends only what
  the agent entered. Filing a call clears what was typed about that call only:
  a slow answer to Done no longer empties the note being typed on the next call
  (#1093).
- With Gemini, a line, a key press or a tool result that reaches the model just
  as a turn ends is watched like any other. If the model never answers it, it is
  given up on after the usual wait and the flow goes on. The end of the turn used
  to switch that watch off, most easily at the end of the opening line of a flow
  with tools, and the call stayed silent (#1097).
- With Gemini, the answer to a tool result, a line or a key press sent just before
  the end of a turn is read has a turn of its own. It could be passed on as the
  last audio of the turn before, with no start of its own, a line then not marked
  as the line, and an empty turn reported after it (#1098).
- The end of one bot call can no longer end the whole process. When a caller
  spoke over the bot and the call ended at the very moment the bot was about to
  give way to them, the process could stop with `send on closed channel`, and
  every other bot call with it. Only a deployment on a provider whose client
  controls interruption (`openai`) was exposed (#1100).
- Two administrators who suspend or demote each other at the same moment no
  longer both succeed: one of the requests is refused with `409 LAST_ADMIN`, so
  at least one active administrator always stays. The same holds when an
  account is saved while another request makes it the last administrator
  (#1101).
- `POST /auth/login` says whether the agent's phone is registered, as
  `GET /auth/me` does. It always answered `isDeviceRegistered` `false` and
  `deviceAccount` `null`. A phone that cannot be looked up does not refuse the
  login: the answer is then `false` and `null`, and the log has a warning
  (#1103).
- `PUT /users/{userId}` no longer answers `503 STORAGE_DOWN` for an edit that
  was saved because the account could not be read back. The edit is now not
  saved either, so an agent can no longer be left suspended but still signed in.
  (#1113; thanks @Rfxan)
- An agent whose name on the switch cannot be read for a moment, because the
  database does not answer, is no longer taken off their queues there when the
  switch connection comes back. Taking an agent off a queue answers
  `503 STORAGE_DOWN` in that case and changes nothing; it was 204, with the agent
  still on the queue at the switch. (#1114; thanks @Rfxan)
- An extension update that sets a new password is now saved in one statement, so
  a failed password write no longer leaves the new name and enabled state saved
  under the old password. (#1125; thanks @jay23606)

### Docs and CI

- The release notes no longer call a new required property of a webhook's body a
  breaking change: they compare the webhooks apart from the rest, by the levels
  the breaking-change gate uses (#1044).
- The WebSocket fakes of the provider tests wait for their own goroutine before
  a test ends, so a late write can no longer fail `go (rest)` with a data race
  that belongs to the test (#1057).
- The closing-line cut tests wait for the log line they check, so a line written
  a moment after the cut is counted can no longer fail `go (rest)` (#1071).
- The AI call tests that have the model call a tool wait longer for the answer,
  so a busy machine is less likely to fail them when the code is right (#1075).
- Documents and comments that no longer matched the code are deleted, and the
  API contract describes access by scope and agent identity instead of by role
  (#1099).

## v0.9.11 - 2026-12-24

### Upgrade notes

- An integration that signs agents out: `POST /agent/logout` and
  `POST /auth/logout` now answer `409 AGENT_ON_CALL` while the agent is on a
  call, and nothing changes. Try again when the call has ended, or sign the agent
  out with `POST /agents/{agentId}/force-logout`, which is not refused (#1006).
- A script or service unit that starts the server with a word or a flag after
  `aicc` started it anyway until now, and is refused from this release: start it
  with `aicc` alone (#1033). A script that passes `aicc` commands an argument
  belonging to no flag is refused too (#1033, #1037).
- Settings: none added, none removed, and no default changed.
- Two migrations, 00059 and 00060, run at startup. They add columns to the
  agents' states and the call records and rewrite no row. A call from before the
  upgrade reads `recordingState` `STORED` or `NONE`.
- Upgrade both images together, as always. Nothing that goes into the switch
  image changed since v0.9.10 (FreeSWITCH v1.11.5), so a native switch needs
  nothing copied in.

### Added

- A CDR says whether its recording is still on its way: `recordingState` is
  `NONE`, `PENDING`, `STORED` or `FAILED` (not stored within 10 minutes of the
  call's end; a call that is still up never reads it, and it can still become
  `STORED`). A deployment with no recording storage reads `NONE`. CDR webhook
  deliveries carry the field too, normally `PENDING` for a recorded call.
  `hasRecording` now counts every stored recording, including one whose CDR was
  never flagged. `deploy/carrier.md` shows how to place a first test call with
  the API alone (#538).
- With `AICC_INSTANCE_ID` set, every switch connect compares it with the
  `cc-instance-id` the switch is configured with
  (`FS_CALLCENTER_INSTANCE_ID` on the switch image; unset is `single_box`)
  and logs an error with both values when they differ, or a warning when the
  switch's value cannot be read. It only reports: the server keeps running
  (#1003).
- `aicc useradd` and `aicc passwd` accept `-password-stdin`, which reads the
  password from standard input, so it need not be on the command line. The
  installation guides and the installer's closing text show this form (#1033).

### Fixed

- On a call-centre database shared by several switches, an agent talking on one
  of them is no longer left open to a second queue call after another loads
  mod_callcenter (its start, or `reload mod_callcenter`): each instance puts the
  agents in a queue call on its own switch back to `In a queue call` shortly
  afterwards, and logs each repair. The FreeSWITCH documents now describe the
  reset and how to release an agent whose switch died (#980).
- AI calls: a tool call that the provider finished after its response had been
  given up, or whose response was replaced before it ended, was never answered
  when it was one of the opening's own calls. It is now answered once: refused
  when the caller had heard nothing of the opening, or when its response was
  replaced, in which case the model is not told that the caller heard nothing.
  A held answer to any other such late call is sent at once instead of waiting
  for a later turn to end, and the reply to its result is no longer counted as
  a claim nothing backs. A refused hangup of an answer the caller cut no longer
  says they heard it (#998).
- An agent can no longer sign out during a call. `POST /agent/logout` and
  `POST /auth/logout` answer `409 AGENT_ON_CALL` and change nothing, on
  whichever instance the request arrives, and both "Sign out" items are disabled
  with the reason. A supervisor's force sign-out, a suspension and a password
  reset still work. Migration 00059 adds `agent_states.on_call_instance_id`.
  A call whose hangup event was lost no longer keeps the agent on it: reloading
  `/agent` ends the legs the switch no longer has (#1006).
- On an AI call, an opening that played nothing and was said again no longer
  uses up the replay kept for a cut: when the callee speaks over that second
  telling (a greeting, for one), the opening is said once more, under the same
  conditions as any replay (#1016).
- A leg that had already hung up is no longer ended a second time when the
  switch link reconnects, or when its hangup arrives after the platform had
  ended it itself. The agent stays ready or on their next call instead of being
  put back into after-call work, and the leg keeps the cause and billing of its
  first ending (#1017).
- AI calls: a word said in the first moments of the opening, which the
  barge-in guard ignores, no longer makes the bot cut its own opening and
  start it over when the engine answers that word with a tool call that records
  interest. The call is still refused, the opening plays on, and the replay
  kept for a cut is not spent (#1024).
- AI calls: while the rest of the opening is still playing behind a later
  answer, what the callee says over it is judged as said over the opening: no
  interest is recorded on words that came before its last clause, and on the
  engines that cut speech by themselves the opening is said again when those
  words cut it (on openai not yet: #1038) (#1024).
- AI calls: once the callee has heard the opening to its last clause, a yes
  said right after a one-word answer that cut its end is no longer refused as
  said before the opening was heard (#1024).
- `Store.MigrationStatus` now looks for `goose_db_version` across the full
  PostgreSQL `search_path` instead of only the first schema, and passes the same
  store to its goose provider. On databases where another schema precedes the
  one holding `goose_db_version` (such as a role-named schema or a custom
  `search_path`), startup schema checks, `aicc doctor` and `/readyz` now report
  the real schema version and create no extra version table (#1025).
- Recovery after a cold start now schedules a second look once the bot session
  grace has passed for bot calls whose bridge was too young to judge on the
  first pass or whose bridge age could not be read. A call that still has no
  in-process session and whose caller is still bridged to that bot leg is
  abandoned and ended with `RECOVERY_ON_TIMER_EXPIRE` (customer leg first, then
  bot leg), retrying on a timer and on reconnect if the switch check or hangup
  could not be completed, while a caller who has moved on or whose session
  opened during the grace is left alone. A dead session already marked
  `aicc_bot_started` at the cold pass has its CDR handed over immediately so a
  hangup before the second look still writes its row (#1029).
- `aicc` refuses a subcommand it does not know, a flag or an empty string
  included: it names it, lists the subcommands and exits non-zero, before it
  loads the configuration or opens the database. It started the server before.
  `aicc help`, `-h` and `--help` print the list (#1033).
- `aicc useradd` and `aicc passwd` refuse an argument that belongs to no flag.
  They ignored it and every flag after it, so `useradd` could create an
  administrator although `-role AGENT` was given (#1033).
- `aicc transcribe-recordings`, `doctor`, `flowadd` and `flowsim` refuse an
  argument that belongs to no flag and name it, before they load the
  configuration or read a file. They ignored it and every flag after it, so
  `transcribe-recordings -run false -limit 1` sent up to 10 recordings to the
  paid transcription service. A comment pasted after one of these commands is
  refused too, where the shell passes it on as arguments; the documented
  commands no longer carry one (#1037).

### Docs and CI

- A test on a real switch's `uuid_dump` holds that an answered leg read back
  after a restart keeps its ring start, and so its `ringSec`, when its hangup
  is lost later (#591).
- `deploy/dev/restart.sh` no longer starts two instances in the same second: it
  waits for the old process to exit before the first start, starts another only
  when the one before has exited, and stops only processes that run
  `/tmp/aicc` (#790).
- A flaky test of the merged claim cue waits for the log line that names the
  cue's trigger (#1018).
- Tests that migrate two databases at once in one process are no longer a data
  race: the server's migration keeps no setting in goose's package variables
  (#1019).

## v0.9.10 - 2026-12-23

### Security

- Webhook deliveries now refuse link-local, cloud-metadata, unspecified, multicast and broadcast addresses, and hosts written as non-canonical IP addresses (`2130706433`, `0x7f.1`); the check is made at connect time on the resolved address. Loopback, private and public receivers are still delivered to, with no new setting, and a refused delivery is retried like any other failure. Delivery failure text stored in `lastError` is the server's own sentence and never contains bytes the receiver sent or the subscription URL (#947, thanks @tadatrolai).
- Webhook deliveries no longer use `HTTP_PROXY` / `HTTPS_PROXY` from the environment, so the outbound host policy judges the receiver's address rather than the proxy's (#947).

### Upgrade notes

- Settings, release-wide: one added, optional, `AICC_INSTANCE_ID`. Leave it
  unset: support for several instances on one database is not complete yet, and
  with it set the server refuses the filesystem recording backend (#981). The
  switch image takes two new optional variables, `FS_SOFIA_INTERNAL_DSN` (#917)
  and `FS_CALLCENTER_INSTANCE_ID` (#922); unset, the switch keeps its databases
  and its call-centre id as they were. None removed, and no default changed.
- `AICC_TIME_ZONE` now also decides the date and weekday the bot is told (#153).
  Unset it is UTC, so in China the bot is a day behind from midnight to 08:00.
  Set the deployment's own zone, for example `Asia/Shanghai`; the call-record
  export and the call records screen follow the same setting.
- Webhook deliveries no longer go through `HTTP_PROXY` / `HTTPS_PROXY`, and a
  receiver at a link-local address is refused (#947). A deployment that reaches
  its receivers only through a proxy needs a direct route to them first.
- Upgrade the switch image before agents get the web-sip-phone release that
  drops the default Google STUN server (rasonyang/web-sip-phone#43). On an older
  switch image every call of that phone ends right after the answer. Chrome
  updates the extension by itself. A switch with a configuration of its own
  needs `<param name="apply-candidate-acl" value="any_v4.auto"/>` in
  `conf/sip_profiles/internal.xml` and a restart (#974).
- Staff every supervisor on the queues they oversee before upgrading, or as soon
  as you have: a supervisor who staffs no queue sees only their own calls, and
  the AI calls and campaigns every supervisor sees, until they are staffed on
  one (**Manage** / **Queues**, or `PUT /queues/{queueId}/agents`). A queue
  offers a supervisor no call until they sign in to take calls and go ready.
  Give somebody who must see every queue the administrator role, or staff them
  on every queue (#979).
- An integration that calls `GET /auth/me` with an API key gets `user: null`;
  read `subject` instead (#920). Keys that hold `calls:read:all` or
  `history:read:all` keep their access and need no change (#979).
- Three migrations, 00056 to 00058, run at startup: a caller name on callbacks,
  an owner on campaigns, and the last wrap-up call and phone registrations in
  the database. They add columns and one table; the only rows rewritten are the
  agents' states.
- Upgrade both images together, as always. The switch image changed; FreeSWITCH
  stays at v1.11.5. A native switch needs the `apply-candidate-acl` line above
  and `scripts/aicc_xml.lua` copied in.

### Breaking (API)

- `GET /auth/me` answers `user: null` for an API key instead of an empty user
  object (#920). A browser session's `user` is unchanged; the new `subject`,
  `scopes`, `agentId` and `queueIds` fields are described under Added.
- **A supervisor sees the queues they staff, not the whole floor** (#979). A
  SUPERVISOR session holds `calls:read:queue` and `history:read:queue` in place
  of `calls:read:all` and `history:read:all`. It covers the queues its own agent
  staffs and every agent staffing one of them, on `GET /events`, `/calls`,
  `/calls/waiting`, `/agents`, `/cdrs` with its totals, both exports, queue
  events, recordings, transcripts, transcription and quality reviews. Listening
  in on an agent, signing one out, and naming the phone a call is placed from
  narrow in the same way, and answer 403 `FORBIDDEN` outside the set. A call that
  crossed from one team to another is visible whole to both; an AI call that
  reached no queue and no agent, campaigns, `/reports/*` and callbacks stay
  visible to every supervisor. Administrators, and keys with the `:all` scopes,
  see what they saw before.

### Added

- `take_message` accepts an optional `callerName` argument: the name the caller gives is trimmed and cut to 80 characters and stored on `callbacks.caller_name`, empty when none was given and never parsed out of the message. `Callback` in the API and the `CALLBACK_*` events carries `callerName` (absent when there is none), and both callback screens show it above the number (#135).
- `global.callerFirstWaitMs` lets a flow that listens before opening (`global.isCallerFirst`) choose how long the opening waits for a callee who says nothing: 500 to 4000 ms, 2000 ms when left out. Load refuses a value outside the range and refuses the field without `isCallerFirst`. The bot screen shows the wait read-only (#603).
- Webhook subscriptions now report their delivery state on the subscription itself: `lastDeliveredAt`, `failedDeliveryCount` and `lastError`, derived from the deliveries still kept. The console's list shows the failure count and last delivered time for a failing subscription without opening its deliveries (#705).
- Mid-call `announce` lines of non-terminal phases now emit per-flow, per-phase
  delivery and cut metrics without changing call behaviour:
  `aicc_bot_phase_line_started_total{flow,node,provider}`,
  `aicc_bot_phase_line_heard_total{flow,node,provider}`, and
  `aicc_bot_phase_line_cuts_total{flow,node,position,utterance,provider}`
  (`position`: `BEFORE_FINAL_CLAUSE` or `IN_FINAL_CLAUSE`; `utterance`:
  `ACKNOWLEDGEMENT`, `GREETING`, `OTHER`, `BLANK`, or `MISSING`, counted on
  engines that cut by themselves and excluded on `openai`, matching
  `aicc_bot_turn_cuts_total`), plus one `"ai phase lines"` summary log line
  carrying `callId` when a call with a mid-call announce ends (#758).
- `GET /agent/sip-session` reports the live phone session of the caller's own
  agent identity, or answers `404 NOT_FOUND` when there is none (never issued,
  revoked, expired or this deployment issues no phone credentials). It needs
  `agent:read`, works with a session cookie or a scoped API key, and answers
  only the extension and expiry — never `a1Hash` or any other credential
  (#772).
- The switch image accepts optional `FS_SOFIA_INTERNAL_DSN`, injected into
  the `internal` SIP profile's `odbc-dsn`, so `sip_registrations` and the
  profile's other tables can live in PostgreSQL (for example `aicc_fs`). Unset,
  the profile keeps its container-local SQLite database as before. The
  `external` profile is left alone (#917).
- `GET /auth/me` now tells any credential what it is and may do: `subject`
  (`kind` `USER` for a session or `API_KEY` for a bearer key, `id` and `name`),
  the effective `scopes`, the `agentId` the request acts as (null when none;
  for a key, the agent named in `X-AICC-Agent-ID`), and the `queueIds` that
  agent staffs, matching `GET /calls/waiting` (#920).
- The switch image accepts optional `FS_CALLCENTER_INSTANCE_ID`, written to
  `vars.xml` as `aicc_cc_instance_id` and rendered as mod_callcenter's
  `cc-instance-id` (also into the static `callcenter.conf.xml` fallback). With
  several switches sharing one call-centre database each switch needs its own
  value, so a switch starting or dispatching no longer abandons callers waiting
  on another; unset keeps `single_box`. Values must match `[a-z0-9_-]{1,64}`
  or the entrypoint refuses to start (#922).
- The request log now records the lifecycle of every accepted event stream: an
  `event stream opened` line at DEBUG and one `event stream closed` line at INFO
  with the subject, resume point, duration and why it ended (client gone, slow
  consumer, credential ended, server shutdown). Refused requests to `/events`
  get the ordinary request line. Request lines for `POST /calls` and operations
  with `{callId}` in the path carry `callId` (#969).
- Two API scopes, `calls:read:queue` and `history:read:queue`: the calls and the
  history of the queues an agent staffs and of everybody staffing them. A key
  holding them and acting for an agent (`X-AICC-Agent-ID`) sees exactly what that
  supervisor's own session sees, on the event stream too. The operations that
  asked for the `:all` scopes now ask for these, and a key with `:all` still
  reaches them (#979).
- `AICC_INSTANCE_ID` identifies an application process when several aicc
  instances share one PostgreSQL database. Unset keeps the exclusive
  single-instance lock; set, the lock is per id, a shared lock beside it, and
  the id is also given to the switch as `FS_CALLCENTER_INSTANCE_ID`. With an
  id the server refuses the file-system recording backend and requires S3
  (#981).
- Migrations and the demo seed are serialised by a startup advisory lock, so
  two instances starting at once both succeed and apply each migration once.
  A server whose binary is older than the database's schema refuses to start
  and names both versions (#981).
- Post-call transcription with an instance id resets only `RUNNING` runs older
  than one hour at startup, and repeats that reset every hour while the
  service runs, leaving another instance's fresh runs alone (#981).
- The end-to-end environment has a two-instance overlay with two applications,
  two switches sharing one image, one database and S3 recordings; it refuses
  a switch image without `FS_CALLCENTER_INSTANCE_ID` support and checks each
  switch's effective `cc-instance-id` (#981).
- On a database shared by several instances, a campaign is dialled, recovered
  and judged only by the instance that started or last resumed it, and its
  periodic sweep settles leftover in-flight attempts after the switch's own
  bound, including a cancelled campaign's attempts whatever their owner. A
  single instance without `AICC_INSTANCE_ID` dials as before (#982).
- The two-instance end-to-end overlay runs the campaign-ownership cases, and
  the mock provider answers the lead judge's text-model requests (#982).
- `POST /queues/reload` brings the queues an instance's switch has loaded in line
  with the database: it reloads the ones the database has enabled, unloads the
  rest, and keeps a deleted or disabled queue only while a caller is waiting in
  it. It has a scope of its own, `queues:reload`, which cannot create, change or
  delete a queue; administrators hold it. With several instances, call it on
  each of the others after a queue change. If somebody was waiting in a queue
  when it was deleted, call it later on the instance that served the delete too:
  nothing unloads the queue there by itself (#985).

### Changed

- The `ringTimeoutSec` descriptions in the API contract, the
  `AICC_OUTBOUND_RING_TIMEOUT` comment and the campaign design now state that a
  ring timeout is an upper bound: the switch checks it once a second, so a call
  may stop ringing up to one second earlier (#257).
- A paused or cancelled campaign now reports its calls still in progress:
  `inFlight` stays on the campaign resource and on `CAMPAIGN_UPDATED` while
  calls placed before the pause or the cancel are ringing or talking, and the
  event in which the last of them ends carries `0`, also when the campaign
  was resumed and stopped again in between. A campaign resumed while those
  calls are in progress carries them at once, before the dialer has looked at
  it again. Before, `inFlight` was left out as soon as the campaign stopped
  running, so nothing said when it had gone quiet. `activity` and
  `nextDialAt` are still only for `RUNNING` (#919; thanks @KainanP).
- Server shutdown now ends open event streams when it starts instead of waiting
  for them to release it (#969).

### Fixed

- A carrier call whose caller id matches a signed-in agent's extension is no
  longer treated as that agent's leg: the leg reaches no agent's stream, is in
  no agent's call list, and agent-scoped operations refuse it instead of acting
  on the customer's channel (#110).
- The bot is told today's date, weekday and the deployment's time zone (`AICC_TIME_ZONE`) in its standing instructions, rendered from the runtime clock, and is told to say a tool date in the caller's language without inventing a weekday of its own. When a caller asks what weekday a date is, it reads the date list (31 days before to 13 days after today) rather than calculating; for a date outside the list it is told to give only the date. The reference mock backend now includes each appointment slot's weekday, and the flow-authoring guide says a tool that returns a date should give an ISO date or its weekday (#153).
- Mutating API requests now run on a context detached from the client's
  disconnect, so a write the client walked away from finishes and its status
  and audit row match what changed. Reads keep the client's cancellation, and
  the request timeout still bounds every write (#281).
- A live call now names its queue as `queueId` from the join and the agent that
  queue bridged it to as `queue.agentId`, both following the caller across
  stays; call and leg events built by call control carry that `queueId` once
  known (transcript and wrap-up-draft events do not). Call-scoped (`CALL_*`)
  events reach the agents staffing the queue only while the caller is waiting
  there — joined, not yet bridged or left — and after that only the agents on
  the call; leg events stay with the agent whose leg they are. The CDR keeps
  the first queue joined (#308).
- The trunk dialplan example (`freeswitch/examples/00_pstn_gateway.xml`) now
  ends a destination that does not match its 7-to-16-digit pattern as
  `NO_ROUTE_DESTINATION` instead of `NORMAL_CLEARING`. Deployments that copied
  it to `carrier/dialplan/00_pstn_gateway.xml` should take the new example
  (#343).
- A tool that runs longer than the dead-air timeout no longer gets a
  silent-caller cue stacked on its answer: while a tool call is unanswered no
  `NO_INPUT` is reported and `noInput.count` does not move, and the wait is
  counted again from the answer (#449).
- The agent cockpit now shows the transcript of the last call after a reload
  or a new sign-in, matching the caller and wrap-up cards. An agent may read
  the transcript of their own finished calls: `history:read:own` reaches a
  call the agent's identity was on while it is live or after it ended, and a
  colleague's call or one the ledger does not hold stays 403
  `NOT_CALL_PARTY`. The panel keeps lines already on screen when a refetch
  fails, stops following when the agent's own leg ends (a transfer keeps the
  lines, shows "Call ended" and appends nothing from the colleague), resumes
  and refetches if the same call is delivered back, and a finished call keeps
  "Call ended" even when a closing recogniser publishes `STOPPED` afterwards
  (#482).
- An AI outbound call handed to a queue keeps its call type, its DID as
  `fromNumber` and the dialled number as `toNumber` in every CDR write and
  webhook revision after an application restart, whether an agent has answered
  or the customer is still waiting in the queue (#533).
- A `hangup` in a response whose only words announce the ending ("好的，我这就结束通话。", "Okay, I'll end the call now.") is no longer refused by the answer guard as an answer: words in which the bot itself ends the call do not count toward the substantive-answer floor, while an answer followed by them still does (#561, thanks @sanketpatel32).
- The CDR transcript now marks what a measured cut took from each bot line, including several lines of one turn, an earlier turn's tail and a second bot session on one call: `heard=NONE` when none of it reached the caller and `heard=PARTIAL` with `playedMs` when it was cut mid-play; the console renders them distinctly (#579, thanks @sanketpatel32).
- The browser phone now recovers by itself when the server dropped its phone
  session: on a rejected credential (`registrationFailure:
  "CREDENTIAL_REJECTED"`) it asks `GET /agent/sip-session`, and if the server
  holds no live session it mints and provisions a new one once, without a
  click. If the server still holds a live session (another browser took the
  phone), or the cause is `SERVER_REFUSED` / `NOT_SENT`, or an older phone
  does not report the cause for its own failed credential, it leaves the
  decision to the agent's Retry (#772).
- Output transcripts that are the provider's own error text (`[ERROR: …]`) are dropped instead of being passed on as the bot's words, and each occurrence is logged and counted (#788).
- A tool call made by a response that was abandoned by its provider, or
  cancelled by something other than the caller's speech, before any audible
  frame reached the caller was answered without asking for a turn when the
  call was in a caller-next phase, although the caller had heard none of the
  response; the held answer is now sent the ordinary way, asking for a turn,
  as for a response that said nothing. A response the caller's speech
  cancelled still closes quietly, leaving the turn to the provider's reply
  (#789).
- First bot audio queued before the first inbound packet is logged at INFO
  saying what was observed instead of warning that the caller cannot have
  heard it, and the `aicc_bot_first_audio_ms` description and troubleshooting
  guide say that this alone does not mean the caller missed the audio (#808).
- An open event stream now ends when its credential loses the access it was
  opened with: demoting a supervisor to agent ends that account's session
  streams that see every call, and narrowing an API key to drop
  `calls:read:all` or `calls:read:own` ends the streams that held it. The
  stream closes at the action and on the credential recheck, so the client
  reconnects and is scoped again, or is answered `403 INSUFFICIENT_SCOPE` if
  its key no longer holds `calls:read:own`; a change that takes nothing away
  leaves it open (#942).
- A roster read (`GET /agents`) no longer writes a stored agent state back
  over live presence while a sign-in or status change is being saved, so the
  roster and the presence endpoint keep reporting the transition instead of
  the old state. A server that cannot restore persisted agent presence at
  startup now fails to start instead of serving with empty live presence (#946).
- A caller cut off from the bot mid-conversation who then reached an agent through the fallback queue kept a bot-only CDR; the human path now writes the row with the queue, the agent, the talk time and the call's real end, carrying the bot's unbacked claims (#964).
- The switch image's `internal` SIP profile accepts a browser phone's private
  addresses as ICE candidates (`apply-candidate-acl` `any_v4.auto`). It set no
  candidate ACL, and FreeSWITCH then refuses private addresses, so a phone with
  no public candidate, for example where Google's STUN server cannot be reached,
  was hung up with `INCOMPATIBLE_DESTINATION` right after it answered, even on
  the switch's own LAN (#974, rasonyang/web-sip-phone#43).
- Starting two S3-backed instances together on a fresh store no longer fails
  when both create the bucket; the loser treats the bucket created by the other
  as success (#981).
- Several instances on one database give the same answer about an agent: their
  state, the call of their last wrap-up and whether their phone is registered
  are stored, and every instance decides and answers from there. An agent
  signed in through one instance can be changed, given calls, wrapped up and
  signed out through another. `isOnCall` and `currentCallId`, and so
  `availability` `ON_CALL`, are still known only to the instance that carries
  the call (#983).
- After a restart, a wrap-up the agent had already left can still be filed
  against its call, and a phone that went away while the application was not
  connected to the switch is marked as not registered at the next connect.
  With several instances this requires one registration table shared by every
  switch (#983).
- `GET /agent/presence`, `GET /agent/wrap-up`, `GET /auth/me`, signing in,
  issuing a phone credential, listening in and placing a call from an agent's
  phone answer `503 STORAGE_DOWN` when the database cannot be read, never
  "signed out" or "no phone" (#983).
- With several instances on one database, `GET /calls/waiting` and
  `QUEUE_COUNT` on an instance cover the callers on its own switch only; an
  instance with `AICC_INSTANCE_ID` no longer takes another switch's queue
  members into its waiting line when it connects (#984).
- A `Last-Event-ID` that this process did not issue, such as another
  instance's, is answered with `SYSTEM_RESET` instead of silently losing
  events. This holds for a single instance too: an id above the newest event
  used to tail with no reset, and now gets `SYSTEM_RESET` (#984).
- A deleted queue no longer stays loaded on the switch until it restarts:
  deleting it unloads it, unless a caller is still waiting in it (#985).
- A caller whose display name contains `|`, and every caller of a queue named
  `queue`, are no longer missed when the switch's queue members are read, as
  they were by the waiting line rebuilt after a restart (#985).
- Disabling a queue no longer strands the callers waiting in it. They used to be
  left on hold music with no agent, no maximum wait and no overflow; now they are
  still offered to agents and overflow at the maximum wait, while new callers are
  refused. A disabled queue nobody waits in is unloaded from the switch of the
  instance that served the change; one kept for its callers stays loaded until
  `POST /queues/reload` is called there once they have gone (#1000).

### Docs and CI

- Two aicall tests no longer judge by wall-clock margins: the session-limit
  tests conduct their budgets on the manual clock and wait for the limit's
  floor wait, and the arming-cap test reads `capDue` and `armedGeneration`
  instead of elapsed time (#510, #512, #674; thanks @sanketpatel32).
- The calleesim tests assert floors, counts against what was sent with a
  deadline and orders read from one snapshot of the record, so a loaded
  machine holding a goroutine for about a second no longer fails them (#852).
- The callee simulator can hold a conversation: a scenario's `TURNS` uplink starts each turn when the bot is quiet, speaking or a set time passes, and plays a tone, a WAV, synthesised words from an on-demand speech cache or hangs up. `aicc-calleesim render` fills that cache with qwen speech for `zh`; a conversation end-to-end case and a guide for five Chinese conversation scripts cover it (#853).
- The httpapi test fixture now seeds its accounts with a valid argon2id hash at
  reduced test-only parameters, so its sign-in no longer exhausts the request
  timeout under `make test-stress`; production password hashing is unchanged
  (#869).
- The callee simulator can keep a dialog's received audio when its behaviour sets `isDownlinkKept` and name the WAV on its record once complete; `aicc-e2e hear` recognises what was heard after the call, one request per stretch of audible runs, and judges given lines against the text (#990).
- The e2e workflow's pick of the switch image takes only the registry's
  `no such manifest` for an unpublished tag. Any other failure of
  `docker manifest inspect`, Docker Hub out of reach or refusing, ends the
  step at once with the registry's error; it used to read as every release
  tag unpublished, after one try of each, and end 16 minutes later with
  `no published rasonyang/freeswitch-aicc release tag found` (#997).

## v0.9.9 - 2026-12-16

### Upgrade notes

- Settings, release-wide: two added, both optional. `AICC_HTTP_SLOW_REQUEST`
  (default `1s`, 100ms to 1m) is how long an API request may take before it is
  logged at INFO (#304). `AICC_TRUSTED_PROXIES` (empty by default) names the
  reverse proxies whose `X-Forwarded-For` is believed; a deployment behind a
  proxy keeps recording the proxy's address in its sign-ins and audit rows
  until it is set (#918). A value that does not parse refuses to start. None
  removed, and no default changed.
- A deployment on the filesystem recording backend with
  `AICC_RECORDING_RETENTION_DAYS` above 0: where the application could not
  remove the files itself, as in the compose stack, retention deleted nothing
  until now. From this release it deletes the recordings that are already past
  the period, up to 500 at startup and up to 500 every hour after that (#536).
  Check the value before upgrading; 0, the default, keeps everything.
- An integration that reads `releaseCause`, `bridges` or `billedSec` on a party
  of `GET /calls` or `GET /calls/mine`, `wrapUp.callId` on a call record, or
  `agentId` on `GET /agent/wrap-up` no longer finds them. The contract never
  declared these fields (#848).
- An integration that manages agents: deleting or renaming an agent who is
  signed in now answers 409 `CONFLICT`; sign them out first with
  `POST /agents/{agentId}/force-logout` (#916). An API key acting for a
  suspended agent gets 403 `USER_SUSPENDED` on `POST /agent/login` and
  `POST /agent/sip-session` (#929).
- No migration. Upgrade both images together, as always. The switch image has
  the same content as v0.9.8's (FreeSWITCH v1.11.5), so a native switch needs
  nothing copied in.

### Added

- A supervisor with a phone bound to their account now gets a registered
  browser phone and can listen to, whisper into and join an agent's call from
  **Supervise** / **Agents** without signing in to the ACD. A registration is
  all monitoring needs: the supervisor stays signed out, so no queue call is
  ever offered to that phone. Signing out of the page hangs up a monitoring
  call still at that phone. A signed-out agent's presence
  (`GET /agent/presence`) now names the extension bound to them
  (`extensionNumber`), which is how a page knows whose phone it is before
  anyone signs in. The demo seed gives `supervisor` extension 1003,
  staffed in no queue, and adds it to a demo database seeded before.
  `AICC_SEED=fresh` keeps a demo extension number that another account's
  phone is bound to, where it used to keep every demo extension because of
  it. (#203)
- Flow draft writes (`POST /flows`, `PUT /flows/{flowId}`) now return `warnings`
  for HTTP tool headers that reference an unset tool secret (`TOOL_SECRET_UNSET`),
  naming the tool, header and unset variable. The draft is still stored and the
  status is unchanged; publish refusals carry the same structured problems in
  `params.warnings`. Secret values never appear in responses or logs. (#300)
- Every API request is logged once it is answered, as an `http request` line:
  method, route pattern (never the path), status, `durationMs`, `bytes`,
  `requestId`, and the credential's `subjectKind` and `subjectId`. Bodies,
  query strings and headers other than `X-Request-Id` are never read; a
  client's `X-Request-Id` longer than 128 characters or outside printable
  ASCII, and a method other than the nine standard ones, are logged as a
  marker, not as sent. A handler that cuts the connection is marked `aborted`,
  with status 0 if nothing was sent. A 5xx, a cut connection or a request that
  takes at least `AICC_HTTP_SLOW_REQUEST` (default 1s, 100ms to 1m) is logged
  at INFO, the rest at DEBUG. The event stream (`/events`) is not logged this
  way yet. (#879; thanks @KainanP)
- Call records can now be filtered by lead intent: `GET /cdrs`,
  `GET /cdrs/export` and `GET /cdrs/recordings/export` accept a repeatable
  `leadIntent` query parameter with the contract's `CampaignLeadIntent` values
  (for example `leadIntent=HIGH&leadIntent=MEDIUM`), and the Call records
  screen has a lead-intent select beside the status filter in English and
  Chinese. The filter reads the same effective lead the CSV `leadIntent`
  column carries; a call with no lead matches only when the filter is absent,
  and an unknown value is refused with 400 `VALIDATION_FAILED` naming
  `leadIntent` (`UNKNOWN_INTENT`). `GET /cdrs/mine` is unchanged (#785).
- `AICC_TRUSTED_PROXIES` names the reverse proxies in front of the HTTP
  listener. A request from one of them records the client address its
  `X-Forwarded-For` names, in the session it signs in and in its audit row,
  where both used to hold the proxy's address. From any other peer the header
  is ignored, and unset (the default) no forwarding header is read, as before
  (#918; thanks @KainanP).
- An agent can now open any finished call on **My Calls** at
  `/agent/calls/{callId}` and see what a supervisor sees for that call: its
  journey, facts, business data, recordings and transcript. Each My Calls row
  links to the call's page and keeps its inline recording replay. `GET
  /cdrs/{callId}` (`getCDR`) now requires `history:read:own`: without
  `history:read:all` it answers only for a call the subject's agent identity
  was on, and answers 403 for every other id, including one the ledger does
  not hold, so an agent cannot tell a colleague's call from a missing one; a
  storage failure stays 500 `STORAGE_DOWN`. A supervisor or administrator
  keeps 200 for any call and 404 for an unknown id; a key with
  `history:read:own` acts for the agent named in `X-AICC-Agent-ID`. A
  credential holding only `history:read:all` also satisfies
  `history:read:own` in the scope check — the widening its scope description
  names — so it reaches `getCDR` and the other operations that name
  `history:read:own`, and reads any of them (#933).

### Changed

- Every operation that takes a credential now declares the answers
  authentication already gave it, where it did not: `503 STORAGE_DOWN` when
  the database cannot verify a session cookie (`GET /campaigns`, `GET /cdrs`,
  `GET /auth/me` and `GET /events` among the 57 that did not declare it);
  `403` (`INSUFFICIENT_SCOPE`, `FORBIDDEN` for a missing CSRF header,
  `USER_SUSPENDED`, `AGENT_IMPERSONATION_NOT_ALLOWED`) on `GET /contacts`,
  `POST /contacts`, `PUT /contacts/{contactId}`,
  `DELETE /contacts/{contactId}` and `GET /dispositions`; and
  `400 VALIDATION_FAILED` for an `X-AICC-Agent-ID` that is not an identifier.
  No status code changed: the statuses, the codes and the bodies are
  unchanged, and an API key presented while the database cannot be read
  still gets `401 INVALID_CREDENTIALS`. Only the contract said nothing about
  them (#866).

### Fixed

- An open tab now notices within 30 seconds that its session expired or was
  revoked, even when nobody touches it, and leaves for the sign-in page with
  the browser phone deprovisioned; any request the server refuses because the
  session ended does the same at once. A background tab can take longer, as
  the browser slows its timers. A transient server or network error does not
  sign anyone out (#218).
- The agent's live transcript panel now opens on the newest lines of a long
  call and loads earlier pages back to seq 1 on demand instead of opening on
  the oldest 500 lines and cutting earlier pages back off at 400 lines (#472).
  `GET /calls/{callId}/transcript` (`getCallTranscript`) adds optional
  `isLatestPage` (boolean, default `false`) and `beforeSeq` (int64, minimum 1)
  query parameters, both returning lines in ascending `seq` order while
  `sinceSeq` keeps its existing meaning; combining more than one of
  `sinceSeq > 0`, `beforeSeq`, and `isLatestPage=true` returns 400
  `VALIDATION_FAILED`. The live window now bounds only the live tail while
  keeping history fetched via "Load earlier", and "Load earlier" is offered
  only while the oldest held `seq` is above 1.
- The agent cockpit now remembers the call that just ended even when it never
  named a number, such as an outbound call abandoned while it was still
  dialling or a call whose number the network withheld: the caller card stays
  on that call instead of falling back to the call before it, with the number
  it was showing where there is one — on a call between two extensions, the
  other extension rather than the agent's own — and the call id in every case
  (#482).
- A recording the spool sweep books late is now offered to post-call
  transcription under the same policy as one booked at hangup: duration bounds,
  daily cap, and live-transcript coverage. The offer reads who answered from
  the CDR row — a bot when `bot_sec` is positive, a person only when an agent
  leg was actually bridged to the caller rather than merely rung or answered
  without a bridge — through the same derivation the transcription backfill
  plan uses, so calls whose upload failed earlier or that were adopted after a
  restart are transcribed without running `aicc transcribe-recordings`. The
  backfill plan now uses that same rule and no longer queues a call whose agent
  never answered, and the hangup path likewise no longer counts an agent whose
  phone answered without a bridge (#523).
- **Recording retention deletes recordings on the filesystem backend in the
  compose stack** (#536). The `recordings` volume is mounted read-only and the
  switch's dated directories are 0750, so `fsStorage.Delete` failed with EROFS
  or EACCES, left the rows unstamped and retried the same batch for ever.
  `Delete` now removes locally first and on refusal asks the switch through
  `aicc_spool.lua release`, which removes the file and its empty dated
  directories, then checks that the file is gone from the application's own
  path before the row is stamped. The retention sweep also runs once at startup
  instead of waiting an hour, waits for the switch link and all connect hooks
  on FS (logging while it waits), and paces every switch-assisted deletion
  attempt, including refusals, so one pass does not keep the switch's one ESL
  connection busy back to back. The connect-time spool probe
  and `aicc doctor`'s `recording_spool` now apply to the filesystem backend
  when retention is on.
- The contract description of `logout` (`POST /auth/logout`) now states what
  the handler does for a caller with an agent identity: signing out first ends
  a monitoring leg still up at the agent's phone, then moves presence to
  `LOGGED_OUT` (telling the queues and publishing `AGENT_LOGGED_OUT`) and then
  revokes the agent's SIP session credential and flushes its switch
  registration, whichever of the agent's sessions asks. Only the calling
  session is revoked, so other live web sessions stay valid for the API while
  the agent remains off the queues until they sign in at the phone again;
  `POST /agent/logout` ends presence while keeping the web session. Handler
  behaviour is unchanged (#547).
- Fixed AI calls getting stuck after an acknowledgement cut refusal: `Runtime.RefuseAsAcknowledgement` no longer names an answer word ("好的" / "okay") as an example of a mere acknowledgement, tells the model that those words cut it while speaking, asks it to put its question again (or wait for the replayed opening), and clarifies that a short "好的"/"好" ("okay"/"yes") reply once it finishes counts as an answer (#635).
- Bounded acknowledgement-cut loops in AI calls: a caller who cuts the bot five times in a row with nothing but acknowledgements, with no other words, keypress, silence or tool call that succeeds or moves the call between them, is moved to `global.closingTarget` once the bot's reply to the last cut has been heard, and whatever the caller says over that closing line ends the call at once (#635).
- On the audit log page, number-keyed targets (`dncNumber` and `testNumber`)
  now read in full at 1280 px and above without hovering, in both English and
  Chinese, while the Request column absorbs the width and the 1024 px floor
  still fits without horizontal scrolling (#828).
- Call snapshots, call records, and the current wrap-up now map onto generated
  `api.*` response types at the HTTP boundary and match `docs/openapi.json`
  (#848). `PartySnapshot` declares `extensionNumber` (and the `listCalls`
  example carries it) and `RosterEntry` declares `wrapUpCallId` (matching
  `Presence` and `SseAgentPresencePayload`). Undeclared internal fields that
  previously leaked onto the wire are no longer sent: `releaseCause`, `bridges`
  and `billedSec` on `PartySnapshot` (`GET /calls`, `GET /calls/mine`),
  `wrapUp.callId` on `CDR` (`GET /cdrs`, `GET /cdrs/mine`, `GET /cdrs/{callId}`),
  and `agentId` on `CurrentWrapUp` (`GET /agent/wrap-up`). A contract gate test
  now validates the remaining domain/store response groups against their
  OpenAPI schemas so undeclared fields cannot drift back onto the wire.
- A hangup made by a turn that a phase's line, a barge-in or a keypress
  cancelled no longer ends the call when that turn began while the floor was
  still held for a turn given up as stalled (#878). A cancel sent in the
  instant before the new turn was recorded lost the mark that holds the turn's
  tool calls back, so a call the turn finished before the cancel landed was
  handed out, and the call ended before the phase's line was said.
- A dial that failed with an error longer than 200 bytes is finished again when
  the cut of its cause landed inside a multi-byte character: the cause is cut
  on a character, so the database no longer refuses it and the attempt no
  longer stays in flight. (#888; thanks @sarankumar1325)
- A post-call transcription that failed with an error longer than 500 bytes is
  requeued or failed again when the cut of its reason landed inside a
  multi-byte character: the reason is cut on a character, so the database no
  longer refuses it. (#889; thanks @sarankumar1325)
- The contract description of a `403` (the shared `Forbidden` response that
  every authenticated operation refers to, and `createCall`'s own) now names
  every code the server answers with it and what each means:
  `INSUFFICIENT_SCOPE` (with `params.requiredScope`), `FORBIDDEN`,
  `USER_SUSPENDED`, `AGENT_IMPERSONATION_NOT_ALLOWED`, `AGENT_REQUIRED` and
  `NOT_CALL_PARTY`. It no longer says a role is missing: authorization is
  scopes. Statuses, codes and bodies are unchanged (#902; thanks @KainanP).
- A greeting that cuts the opening's replay still refuses a moving tool, but
  the refusal no longer tells the model the opening will be said again: the
  replay is said once per call, so the refusal now asks the model to put its
  question again (#904; thanks @KainanP).
- Resetting a user's password (`POST /users/{userId}/password`) or saving a
  user as `SUSPENDED` (`PUT /users/{userId}`) now signs an account with an
  agent identity out of their phone in the same order as `POST /auth/logout`:
  ending any monitoring leg at that phone, signing presence out to `LOGGED_OUT`
  (so flushing the registration of a `READY` agent does not record a false
  `DEVICE_LOST`), and revoking the SIP session credential while flushing its
  switch registration (#913). Established calls the agent is a party to stay
  up, presence or credential-store failures are logged without failing the
  response, and saving a `SUSPENDED` account again retries any failed cleanup.
- An open event stream now ends when the credential that opened it stops being
  valid: sign-out, password reset, suspension, API-key revocation, or the
  session's expiry. It also rechecks its credential after subscribing and on
  each heartbeat, so a reset made by `aicc passwd` in another process ends the
  stream within one heartbeat. Signing out of one session leaves that
  account's other sessions streaming, and the SPA leaves for the sign-in page
  when a closed stream's reconnect is refused instead of looping (#914).
- Deleting an agent identity (`DELETE /agents/{agentId}`) now removes the
  agent's tiers and then the agent from mod_callcenter instead of leaving its
  switch entry behind forever; the next reconnect also removes switch agents
  the database no longer holds. Deleting or renaming an agent who is signed in
  is refused with `409 CONFLICT`, says to sign the agent out first, and changes
  nothing until they are signed out (by themselves or through
  `POST /agents/{agentId}/force-logout`) (#916).
- An agent stopped by the blocking "Set up your phone" card or the "Phone lost
  contact with this page" card can sign out from the card instead of clearing
  the browser's cookies by hand. A failed sign-out now leaves the phone and
  session as they were and says so both on the card and from the user menu,
  instead of closing silently or latching the phone bridge; it can be retried.
  The cards still cannot be dismissed with Escape or an outside click, and the
  lost-contact card opens with focus on Reload so Enter reconnects rather than
  signing out (#927).
- An API key acting for an agent whose account is `SUSPENDED` can no longer
  issue that agent a phone credential (`POST /agent/sip-session`) or sign them
  in (`POST /agent/login`); both answer 403 `USER_SUSPENDED` and write nothing.
  The refusal is in the issuing services, so it also closes the browser-session
  race where a suspension commits between authentication and issuance. Reading
  state, `POST /agent/logout` and `DELETE /agent/sip-session` remain available
  to the key for cleanup, setting the account back to `ACTIVE` lets the same
  key through again, and an unreadable account status is answered 503
  `STORAGE_DOWN` rather than treated as active (#929).

### Docs and CI

- The end-to-end suite has a case for a callee who says 「喂」 over the opening
  on an engine that cuts by itself (`make e2e-greeting-cut`, run in CI): five
  AI outbound calls with the application on `gateway` and `aicc-mockprovider`
  in its new VAD mode (`-vad`), which hears the uplink by level, cancels the
  turn being made and answers each utterance with a scripted transcript and
  reply. The mock now speaks PCM16 at the rate a session declares for
  `audio/pcm` output, and ends a cancelled turn with `response.done`
  `cancelled`. A `response.create` that finds a turn in flight, also in the
  default timer mode the load harness runs, is now answered with the error
  `conversation_already_has_active_response` instead of being dropped, so
  load runs from before this change are not fully comparable with later ones
  (#596; thanks @sanketpatel32).
- Agent instructions have one home: `AGENTS.md` and `web/AGENTS.md` hold the
  rules every coding agent follows, and `CLAUDE.md` and `web/CLAUDE.md` import
  them and keep only what applies to Claude Code alone. `AGENTS.md` is under
  24 KB, so an agent that reads only the start of the file gets all of it: the
  flow and live-debugging rules are a line each that names the design document
  holding the detail. `CONTRIBUTING.md` says where a rule goes (#891).
- Design documents 01 and 02 no longer carry statements the code had left
  behind: a command list called complete, the `default` dialplan context, PCM16
  frames from the RTP session, "two clients", the `VoiceSession` sketch and the
  first plan of the long-call policy (#891).

## v0.9.8 - 2026-12-12

### Security

- Go 1.27.5, for six reported vulnerabilities in the standard library
  (CVE-2026-97053, CVE-2026-97044, CVE-2026-97050, CVE-2026-97049,
  CVE-2026-97048, CVE-2026-97047). `encoding/json` decodes every request body
  of the API, every provider event and every HTTP tool answer; `net/http`
  serves the API, the event stream and the web app and carries the provider,
  webhook and HTTP-tool clients; `mime/multipart` and the media-type parser
  sit behind the server's form parsing. `golang.org/x/net` moves to v0.64.0,
  which carries the same fix for two of them. The fix reaches a deployment
  through the rebuilt image. Building from source needs Go 1.27.5 or later
  (#882).
- OpenTelemetry v1.47.0, for two reported vulnerabilities (GO-2026-6975,
  GO-2026-6974). The server reads the `baggage` header of every request,
  before the request is authorized, and parsing a crafted one could allocate
  far more memory than its size; a span attribute could exceed its configured
  length limit. The fix reaches a deployment through the rebuilt image
  (#884).

### Upgrade notes

- An integration that branches on 422 for an unknown filter value on a
  campaign listing (`status`, `leadIntent`, `lastOutcome`, `outcome`) now gets
  400 `VALIDATION_FAILED`, with the same `error.params.field` and
  `error.params.rule`: branch on 400 (see Breaking (API), #621).
- A bare date (`from=2026-12-01`) in a `format: date-time` query parameter now
  answers 400 `VALIDATION_FAILED` naming it: `from` and `to` on `GET /cdrs`,
  `GET /cdrs/mine`, `GET /cdrs/export`, `GET /cdrs/recordings/export`,
  `GET /reports/overview`, `GET /reports/queues`, `GET /reports/daily`,
  `GET /reports/me` and `GET /audit-logs` (#720). It was read as midnight UTC,
  so on a deployment in another time zone the window moved by the zone's
  offset: an export asked for `from=2026-12-01&to=2026-12-02` in Asia/Shanghai
  missed the calls before 08:00 on the 1st and held those before 08:00 on the
  2nd. Send an RFC 3339 instant with an offset: a calendar day starts at its
  midnight in the deployment's time zone (`CDRList.timeZone`), for example
  `2026-12-01T00:00:00+08:00`. The same parameter given twice now answers 400
  too; the first value was used. The contract always declared `date-time`, so
  this is not a contract change. The console always sends instants.
- An integration that filters the call records or callbacks with a `status`
  outside its enum, or an export with a `language` other than `en` or `zh`,
  now gets 400 `VALIDATION_FAILED` instead of 200 OK with no rows (or, for
  `language`, the English header row): send one of the values the contract
  lists, or leave the parameter out (see Breaking (API), #845).

### Breaking (API)

- **A campaign listing's enum filter naming a value outside its enum answers
  400, not 422** (#621, #693; thanks @sanketpatel32). `status`, `leadIntent`
  and `lastOutcome` on `GET /campaigns/{campaignId}/contacts`, `status` on
  `GET /campaigns`, and `outcome` on `GET /campaigns/{campaignId}/attempts`
  answer 400 `VALIDATION_FAILED` for an unknown value, the same answer these
  listings give to a `phoneNumber` or any other parameter that cannot be read;
  none of them declared 422. A client branching on 422 for a bad filter value
  sees 400 now; `error.params.field` and `error.params.rule` are unchanged.
- **An unknown filter value on the call records and callbacks answers 400, not
  an empty result** (#845). `status` on `GET /cdrs`, `GET /cdrs/mine`,
  `GET /callbacks`, `GET /cdrs/export` and `GET /cdrs/recordings/export`, and
  `language` on the two exports, answer 400 `VALIDATION_FAILED` for a value
  outside their enum, with `error.params.field` naming the parameter and
  `error.params.rule` `UNKNOWN_STATUS` or `UNKNOWN_LANGUAGE`, as the campaign
  listings do (#621). Before, a misspelt `status` (`ANSWERD`, `answered`)
  answered 200 OK: the three listings with no rows, the CSV export with a file
  holding only its header row, and the recordings export with an archive whose
  `calls.csv` held no call; an unknown `language` answered 200 OK with the
  header row in English, or in the `Accept-Language` one. `GET /cdrs`,
  `GET /cdrs/mine` and `GET /callbacks` now declare 400. An empty value
  (`status=`) is still no filter. The check is generated from the contract and
  applies to every enum query parameter of every operation; the campaign
  listings answer as they did.

### Added

- `aicc apikey create -name … -scopes … [-out <file>] [-json]` issues the first
  API key from the CLI without creating a person's account or opening a browser
  session. Migrations run first so it works on an empty database, `-scopes` is
  required against the contract's scope vocabulary, `-out` writes only the
  secret to a new mode-0600 file while keeping it out of stdout, duplicate live
  names are refused, and each creation is recorded in the audit log. (#851)

### Changed

- A parameter the API cannot read is refused with a message that says what is
  wrong with it (`from is required`, `status takes one value, got 2`,
  `limit cannot be read as its declared type`) instead of "invalid identifier"
  for every kind of failure (#720). The status (400), the code
  (`VALIDATION_FAILED`) and `error.params.field` are unchanged.
- On qwen, when a tool call moves the call into a phase it goes on from whose
  `announce` is its line, the results of that model response are now sent
  without asking for a turn once the response has ended, and the line is the
  next turn. Before, the first result asked for a turn of its own that the
  line then cut, so a few words of a reply to the result could be heard ahead
  of the line. A response in which a tool answered before the moving call
  already asked for a turn (an HTTP tool, a built-in, a refused call, or a slot
  tool in a flow with no `isCallerNext` phase) keeps the old order. Other
  engines are unchanged, and on qwen the line is still best effort. (#797)
- **The switch image builds FreeSWITCH v1.11.5, up from v1.11.4** (#861).
  Upstream describes the release as critical security fixes and stability
  improvements; among them, a bridged call's memory no longer grows with
  every comfort-noise frame until hangup, and the RTP read path bounds the
  redundant blocks of an RTT packet to its payload. sofia-sip moves to its
  v1.13.20 tag, which v1.11.5 requires and which hardens SIP multipart
  parsing and forked transaction handling. SRTP, which every browser-phone
  call runs on, now comes from Debian's libsrtp2 package: v1.11.5 no longer
  carries its own copy. The module set is unchanged. The configuration tree
  takes upstream's one change, a comment and an `escape` attribute on the
  example template of `autoload_configs/cdr_sqlite.conf.xml`, a module the
  image does not load, so a switch installed natively needs no file copied in
  for this.
- `GET /reports/overview`, `GET /reports/queues`, `GET /reports/daily` and
  `GET /reports/me` now declare the 400 they already answered when a filter
  value cannot be read: `params.field` names the parameter, and a bare date, a
  date-time without an offset or a repeated parameter is refused. The status,
  the code (`VALIDATION_FAILED`) and the bodies are unchanged; only the
  contract said nothing about them (#874, #875;
  thanks @AmmarBasha2011).
- `GET /contacts`, `GET /dnc-numbers`, `GET /test-numbers` and
  `GET /webhook-subscriptions/{subscriptionId}/deliveries` now declare the 400
  they already answered when a `limit` or `offset` is outside its bounds or a
  parameter value cannot be read as its type: `params.field` names the
  parameter. The status, the code (`VALIDATION_FAILED`) and the bodies are
  unchanged; only the contract said nothing about them (#874).

### Fixed

- A tool call made by a turn that is being cancelled no longer acts before
  the cancel lands (#699). When a phase's line, a barge-in or a keypress
  cancelled a turn in the instant between the provider creating it and the
  client recording it, the mark that holds back such a call was cleared
  again: a hangup the turn finished in that window was handed out, and the
  call ended before the phase's line was said. (#877; thanks @KainanP)
- The contract's `CDRStatus` now says what the server writes: a call the bot
  answered that nobody the caller waited for took is `NO_ANSWER` with its
  `missedReason`, and its `answeredAt` and `botSec` are still set, whichever
  way the call began. It said such a call was `ANSWERED`. `MissedReason` no
  longer says that an outbound call never has one: an agent's call to a bot
  number and an AI outbound call that the bot handed to a queue do. Count
  missed calls by `missedReason`. The demo history now writes a caller who
  gave up in a queue as `NO_ANSWER`, and one who hung up on the bot as
  `ANSWERED` with no `missedReason`, as live calls are recorded. How live calls
  are recorded did not change (#809).
- The contract now says what `did` is on `POST /calls` with
  `kind: AI_OUTBOUND`: the DID's number, the `number` field of `GET /dids`,
  not its id (campaigns name their DID by id, `didId`). The 400
  `VALIDATION_FAILED` for a value that is no DID's number now says so, and the
  number of a disabled DID gets a message of its own; both said "no such DID"
  before. The status and error codes did not change (#811).
- The contract's `Recording` now declares `backend` and `format` as the enums
  `RecordingBackend` (`FS`, `S3`) and `RecordingFormat` (`WAV`), on
  `GET /cdrs/{callId}` and `GET /calls/{callId}/recordings`. Their
  descriptions gave the examples "fs or s3" and "wav", which the server never
  sent, so a client that compared with them never matched. The values
  themselves did not change: the server sent `FS`, `S3` and `WAV` before and
  sends them now. `make api-breaking BASE=main` reports no breaking change,
  only 6 `response-property-enum-value-added` warnings for these values (#849).
- An agent whose sign-in could not be written to the database is left signed
  out. Before, the sign-in was kept in memory although the request had failed,
  so every later attempt was refused with "agent is already logged in" until
  the server restarted. (#860; thanks @jeranaias)
- `POST /calls` with `kind: AI_OUTBOUND` now refuses a DID whose bound flow has
  never been published with `409 CONFLICT` (`"the DID has no published flow"`)
  before anything is dialled or recorded, matching the contract and campaign
  checks (#865).

### Docs and CI

- `make api-check` also runs the scope map's self-check
  (`docs/auth/scopemap.py`, `make scopemap-check`), which now reads
  `docs/openapi.json` and fails when an operation is missing from the map, the
  map names one the contract does not have, or the scopes of an operation's
  session or API key alternative differ from the map's (#560, #693; thanks
  @sanketpatel32). The map gains the five operations it had missed:
  `listCampaignAttempts`, `getPostCallTranscription`,
  `requestPostCallTranscription`, `exportCDRs` and `exportCDRRecordings`.
- The e2e campaign and carrier-timeout suites now measure retry intervals
  (`nextAttemptAt` minus call end, in the assessment checks and `probes.md`) and
  the "Switch clock" offset (`switchOffsetMs`, `SwitchClockTable`) from the
  call's unclamped CDR `endedAt` rather than `attempt.finishedAt`, falling back
  to `finishedAt` only when no CDR end is present (#707, #708). Since #704
  clamps `finishedAt` to at least `startedAt` (application time), an attempt
  that ends faster than the switch clock is behind (such as C12) no longer
  understates the switch-clock offset or shortens the measured retry interval.
  `deploy/e2e/README.md` is updated to match.

## v0.9.7 - 2026-12-09

### Fixed

- A campaign whose next contact is held by the cross-campaign frequency
  window now reports the end of that hold as its `nextDialAt` from the first
  report. When the contact's own retry time came before the hold ended, the
  campaign reported `WAITING_FREQUENCY` with that retry time, at which the
  dialer placed nothing and only moved the contact to the end of the hold.
  The dialer now moves the contact there as soon as it sees the hold, marked
  as held, as it already did for the daily dial cap. When the frequency
  window and the daily dial cap hold the same contact, the one that ends
  later now gives the activity, `nextDialAt` and the contact's
  `nextAttemptAt`; before, a frequency hold ending after the cap's release
  was reported with the cap's release time. Adding the number to the list of
  test numbers makes such a contact due at once, as for any held contact
  (#593; thanks @sanketpatel32).
- An AI call whose opening response was only a tool call, with nothing said,
  now says its opening line. Before, the tool ran (on a campaign call it could
  record a lead before the callee had heard anything), and on qwen the turn
  its result asked for was refused, so the callee heard silence until they
  spoke, then a line the flow had not written. A tool call made by the
  opening's own response is no longer run when nothing of that response was
  heard, whatever the tool: the model is told so without being asked for a
  reply, and the opening is said on the existing once-per-call replay, after
  the call has stopped listening for the callee's greeting where it listens
  first. The call's log has one line for each call not run, and one with a
  `reason` whenever the opening is not said again. Tool calls of an opening
  that was heard, and of later responses, run as before (#733).
- The `answeredAt` of the `CALL_CDR` event is now the CDR's `answeredAt`
  (#832). On a call an agent placed it was the agent's own phone picking up:
  a call to a queue nobody answered carried an answer its CDR does not have, a
  call to a bot number or to another extension carried the phone's answer
  instead of the bot's or the callee's, and a call the placing phone refused
  carried `0001-01-01T00:00:00Z`. When the CDR has no `answeredAt` the event
  now leaves the key out. Inbound calls and AI outbound calls are unchanged.
- `aicc doctor`'s `provider_session` check now judges the dial-and-upgrade
  step and the provider confirmation step separately against
  `AICC_PROVIDER_DIAL_TIMEOUT` instead of comparing their combined duration
  to one step's budget: it warns `PROVIDER_SESSION_SLOW` when either step
  takes more than half of its budget, naming the slow step and reporting both
  durations, across the Realtime, doubao and gemini clients (#834).
- On a call that listens for the callee before it opens
  (`global.isCallerFirst`), an opening whose response produced nothing is now
  said again once the call has stopped listening after the callee's greeting,
  as on a call that does not listen first. It was never asked for again: the
  callee heard silence until the no-input timeout, then the flow's goodbye or
  an improvised line. Nothing is sent to the provider while the call listens.
  Whenever such an opening is not said again, the call's log now has one line
  saying why, with a `reason` field (#857).

### Docs and CI

- **The API contract shows request and response examples on the operations an
  integration meets first**: `createAPIKey`, `createCall`, `listCalls`,
  `transferCall`, `hangupCall`, `patchUserData`, `getCallTranscript`,
  `listCDRs`, `getCDR`, `createWebhookSubscription` and `publishFlow`. They
  follow one AI outbound call from the API key that places it to its finished
  record, transcript and recording, and show the refusals an integration has
  to handle, among them `NUMBER_ON_DNC`, `DID_CHANNELS_EXHAUSTED`,
  `USER_DATA_TOO_LARGE` and the `CAMPAIGN_FLOW_HAS_TRANSFER` that a running
  campaign answers to publishing a flow that can transfer. An error response
  that carries an example is written out on its operation instead of pointing
  at the shared response. `make api-lint` now also checks parameter schema
  examples against their schemas; both example rules report a mismatch as a
  warning. No operation, schema or status code changed (#430, #660; thanks
  @sanketpatel32).
- The callee simulator's record says when the first frame of its uplink was
  actually sent (`uplinkFirstFrameSentAfterInviteMs`, on its monotonic clock),
  beside when it began pacing the uplink (`uplinkStartedAfterInviteMs`). Two of
  its tests that failed now and then under `make test-stress` no longer judge
  from when the test's own caller received packets: the early-media test
  compares that stamp with the 200's, so a 200 sent before any early-media
  frame still fails it, and the first-audio test waits until the simulator has
  counted most of the frames the caller sent (#566, #672; thanks
  @sanketpatel32).
- `deploy/README.md` and `deploy/carrier.md` now show `aicc doctor --wait`
  with a duration (`--wait <duration>`, for example `--wait 60s`) and explain
  that the value is how long it keeps asking (`0` asks once), instead of a
  bare `--wait` that fails flag parsing (#835).
- The API contract (`createTestNumber` and the `testnumbers` tag) and the
  campaign design say once, plainly, what the list of test numbers is for and
  what adding a number does. The list is there to verify a campaign on real
  phones at once, typically at a go-live. A listed number is exempt from the
  cross-campaign frequency window and the daily dial cap and from nothing
  else: the do-not-call list, a number already being dialled, calling windows,
  `AICC_OUTBOUND_HOURS` and `maxAttempts` still apply. Adding a number makes
  every contact of a running campaign that one of those two holds had deferred
  due at once, even before its retry time, and still inside an open calling
  window; a contact waiting out an ordinary retry interval keeps its time. The
  previous text said both that the retry policy was unchanged and that held
  contacts were due again at once. No behaviour changed (#846).

## v0.9.6 - 2026-12-07

### Upgrade notes

- An integration that asks a list for more rows than its bound now gets 400
  `VALIDATION_FAILED` instead of 200 OK with 50 rows: page at the bound and walk
  `offset` (see Breaking (API), #622).

### Breaking (API)

- A list's `limit` maximum is now the page the server serves, and a larger
  value is refused with 400 `VALIDATION_FAILED` (`{"field": "limit"}`) like any
  parameter outside its schema (#622, #693; thanks @sanketpatel32). Before, the
  contract allowed 1,000,000 while the server silently answered 200 OK with the
  default page of 50 rows for anything above its own bound, so asking for more
  returned less. The maximum is 1,000 on `GET /campaigns/{campaignId}/contacts`
  and `GET /campaigns/{campaignId}/attempts`, and 200 on `GET /cdrs`,
  `GET /cdrs/mine`, `GET /callbacks`, `GET /contacts`, `GET /dnc-numbers`,
  `GET /test-numbers`, `GET /campaigns` and `GET /audit-logs`; the transcript
  (1,000) and webhook delivery (200) listings keep theirs. The bounds of every
  other integer query parameter are enforced the same way, so these requests
  answer 400 where they answered 200 OK or 503 before:
  - `limit` below 0 on a list (it was served as the default page of 50).
  - `limit` of 0 or below on `GET /calls/{callId}/transcript` (served as the
    default 500) and on `GET /webhook-subscriptions/{subscriptionId}/deliveries`
    (0 answered an empty list and a negative value 503 `STORAGE_DOWN`), and
    `limit` above 1,000 on the transcript (it was cut to 1,000).
  - `offset` below 0 or above 1,000,000 on a list (it was read as 0, the first
    page again). `GET /audit-logs` now declares that maximum too.
  - `sinceSeq` below 0 on the transcript (it was read as 0).
  - `billSecMin` or `billSecMax` below 0 on `GET /cdrs`, `GET /cdrs/export` and
    `GET /cdrs/recordings/export` (a negative minimum matched every call and a
    negative maximum none).

  `limit=0`, or no `limit`, still serves the default page of 50, now on
  `GET /audit-logs` as well (`limit=0` there answered an empty page). A client
  that wants more rows than the bound pages at the bound and walks `offset`
  until it has `total` rows or receives an empty page; it must not decide it is
  at the end because a page is shorter than the `limit` it asked for. The
  web console's campaign choice on the Call records screen pages the same way.

### Changed

- `install.sh --provider P` on an existing install now switches it to P: it
  rewrites `AICC_PROVIDER` in `.env` (or sets `AICC_BOT_ENABLED=false` for
  `none`, and removes that line when a provider follows it), and, when P's key
  variable is exported, replaces the key in `.env` with the exported one, so a
  wrong key is fixed with the installer alone, and when it is not exported one
  note says that the key `.env` holds was kept and names `--preserve-env`. The provider `.env` had keeps
  its own key line, and the settings that would otherwise follow the new
  provider — `AICC_PROVIDER_ENDPOINT`, `AICC_PROVIDER_MODEL`,
  `AICC_PROVIDER_TRANSCRIBE_MODEL` and the quota overrides — are commented out
  behind a marker naming the provider they were set for, their names printed
  and their values never; `AICC_PROVIDER_DIAL_TIMEOUT` and
  `AICC_PROVIDER_BREAKER_COUNT` are deployment-wide and stay. A switch to
  `gateway` takes its URL only from the exported `AICC_PROVIDER_ENDPOINT` or
  the prompt, never from a line another provider was using, and a URL it took
  is written even when `.env` still holds such a line. A rerun without `--provider`
  still never replaces a non-empty key, and `--provider P` where `.env` already
  names P no longer prints a "keeping it" warning. (#241)

### Fixed

- A rerun of the installer now proves the provider key with a real session
  whenever the provider, its key, its endpoint or its model changed since the
  last run that passed `provider_session`, a provider switched or a key, an
  endpoint or a model changed in `.env` included; before, only a first install,
  an upgrade and an address change opened one and every other rerun printed
  `SKIP provider_session --skip-provider`. The installer keeps the digest of what was proved in a
  `.provider-fingerprint` file in the install directory (mode 0600, a digest,
  never the key) and writes it only after a doctor run that passed; an install
  made before the file existed proves its provider once. (#241)
- Changing the provider and replacing a wrong key through `--provider` are
  described in the deployment guide, the one-line installer page and the agent
  guide, and the install verification checklist says that `<dir>/backups`
  exists only after an upgrade and shows `--uninstall --purge --yes` for a run
  with no terminal to confirm at. (#241)
- Returning a frame buffer to the media pool no longer allocates. `media.PutBytes` took the address of its own parameter, which moved a new slice header to the heap on every call, once per frame on the RTP, jitter and uplink paths. The pool now reuses the pointers it handed out, and a benchmark of the get/put round trip holds it at 0 allocs/op. (#542; thanks @sarankumar1325)
- The installer's run that completes a first install prints the admin password and opens the provider session, whatever failed on earlier attempts: a first run that wrote `.env` and then died (an image pull that timed out, a doctor failure) no longer makes the rerun count as an existing install. The installer keeps a `.first-install-pending` file in the install directory until that run is done. An install made by an earlier release still counts as installed. After a failed image pull the installer names the images not yet pulled and says how to resume, instead of pointing at `docker compose logs`, which shows nothing before a container exists; the docker commands it prints carry `sudo` on Linux. (#551)
- **An audit row names the number a number-keyed route acted on** (#580).
  Removing a number from the do-not-call list or the test numbers recorded an
  empty target — the trail could not say which number was removed — and a
  create kept the number only in `detail.request`, spelled however it was
  posted. The row now carries `targetKind` `dncNumber` or `testNumber` and
  `targetId` the canonical number (`+8613800138000`) whichever spelling was
  posted or escaped in the path, and the console's audit page shows a number
  whole rather than shortened to eight characters like a uuid.
- `GET /callbacks`, `GET /contacts` and
  `GET /webhook-subscriptions/{subscriptionId}/deliveries` return rows with the
  same timestamp in a fixed order (newest first, then by id). They sorted on
  the timestamp alone, so rows written together could come back in a different
  order on the next request, and paging with `offset` could skip or repeat rows
  (#622).
- **The campaign list's header labels and Created dates stay on one line** (#650).
  At 1024 px in zh the 「进行中」 header stacked a character per line and the
  date read 「10 / 月 / 20 / 日」 down four, because a squeezed Chinese column
  breaks between any two characters. The labels and dates now hold their line
  and the width comes from the name and contacts columns; the DID cell's floor
  carries an ordinary 13-digit number in full.
- G.711 encoding no longer turns a full-scale negative sample (-32768) into
  near silence on PCMU and PCMA. Such a sample now encodes as -32767 does, so
  loud audio from an engine whose output is converted no longer drops to zero
  there. (#796; thanks @jseiden12)
- On qwen, the line of a phase the call goes on from (a phase's `announce` that
  is not terminal) often went unsaid after a tool move or a no-input move: the
  model answered the conversation instead, said part of the line, or read out
  the instruction that tells it what to say. The line is now put to the model
  as a caller message for its own turn and taken out when the turn ends, and a
  turn that reads that instruction out is cut at it, so the callee does not
  hear it and the transcript does not keep it. On every engine the turn that
  was asked to say the line is now checked against it, and a line that was not
  said is asked for once more (a `the phase line was not said` WARN on a second
  miss). New counters: `aicc_bot_phase_line_total` and
  `aicc_bot_direction_leak_total`. On qwen the line is still best effort: text
  that must be heard as written belongs in the opening line or a terminal
  phase. A line that states an action the flow took (such as a registration)
  is no longer answered by the bot taking it back. (#797)
- The installer's closing `Web:` line no longer names the host's LAN address when `HTTP_BIND` keeps the web port on loopback, an address that answers nothing. It now prints `https://<SWITCH_DOMAIN>` when that is set, and otherwise the loopback URL with a note that the port is opened through the TLS proxy in front of it. An installer without `HTTP_BIND` on loopback prints the same line as before. (#814; thanks @sarankumar1325)
- `install.sh --check --install-docker` on a host without Docker no longer ends with `Preflight passed. Nothing was changed.` after it installed Docker Engine. The closing line now says `Preflight passed. Docker Engine was installed (/opt/aicc/get-docker.sh); nothing else was changed.` A check that installed nothing keeps the old line. A preflight failure after `--install-docker` installed Docker Engine now says so instead of `Nothing was installed or started.` (#815; thanks @sarankumar1325)

### Docs and CI

- **The API reference is published with each full release** (#429). A full
  release deploys a rendered reference of its contract to this repository's
  GitHub Pages site, at https://rasonyang.dev/ai-native-callcenter/api/, with
  `openapi.json` beside it, byte for byte `docs/openapi.json` at the tag, so the
  API can be read without cloning the repository or running the stack. The
  page is read-only: it has no test-request button. The site holds the latest
  full release only, replaced whole by the next one; a pre-release leaves it
  as it was. `make api-docs` renders the same page from the working tree, and
  a `workflow_dispatch` run of `release.yml` uploads it as the `api-docs`
  artifact without deploying it.
- **The README has an API section** (#432), in English and Chinese, right
  after Try it: the contract as the product, the published reference, a
  deployment's own `GET /api/v1/openapi.json`, the event stream guide and the
  CDR webhook, and a five-step `curl` quickstart against the demo stack (an API
  key, `POST /calls`, the `/events` stream, `GET /cdrs/{callId}` and a webhook
  subscription) whose commands and outputs come from a run on `make stack-up`.
- Release notes (`scripts/release-notes.sh`) now append a best-effort
  `## API changes` section generated by `go tool oasdiff changelog -f markdown`,
  grouped into breaking changes (ERR, listed first and labelled as breaking),
  warnings (WARN) and other changes (INFO) (#433). A full release (and a
  `*-dryrun+*` preview) compares `docs/openapi.json` against the previous full
  release (skipping pre-releases); a pre-release compares against the previous
  `v*` tag. A `workflow_dispatch` dry run of `release.yml` prints the rendered
  notes into the job summary, and `make release-notes-test` runs the unit test
  suite.

## v0.9.5 - 2026-12-05

### Upgrade notes

- Settings, release-wide: two added, `AICC_BOT_SILENCE_LIMIT` (default `30s`, or
  `AICC_BOT_NO_INPUT_TIMEOUT` plus 22s when that is longer; a set value must be
  longer than `AICC_BOT_NO_INPUT_TIMEOUT` plus 10s and shorter than
  `AICC_BOT_MAX_CALL_DURATION`, otherwise startup is refused; there is no off)
  hangs up a bot call in which neither side is audible for that long, and
  `AICC_CARRIER_REFUSAL_BREAKER_COUNT` (default 20, 1 to 1000) is how many
  carrier refusals of a number in a row (SIP 404, 484 or 410) pause a campaign.
  `AICC_PROVIDER` also accepts `gemini`, with its own key `GEMINI_API_KEY`
  (empty by default; a deployment that does not select it needs nothing). None
  removed, and no default changed.
- A deployment with a running campaign: a campaign now pauses as
  `CARRIER_REFUSED_NUMBERS` after 20 carrier-refused numbers in a row, where
  it used to settle them as invalid. Set `AICC_CARRIER_REFUSAL_BREAKER_COUNT`
  higher to loosen it. A call with no audible activity for 30 seconds now ends
  as `SILENCE_LIMIT`, under the flow's own limits.
- One migration, 00055 (#804): it widens the `pause_reason` CHECK of `campaigns`
  to allow `CARRIER_REFUSED_NUMBERS`; no row is rewritten going up. Rolling it
  back rewrites every campaign paused for that reason to `TRUNK_FAILURE`
  before it reinstalls the narrower constraint.
- Metrics, release-wide: new `aicc_bot_silence_limit_calls_total{provider}`
  (#798). No metric removed or renamed.
- API contract, the whole release: additive only. `make api-breaking
  BASE=v0.9.4` reports no breaking change, and `oasdiff changelog` against
  v0.9.4 lists 8 warning-level changes, all one: the new
  `CARRIER_REFUSED_NUMBERS` value of `pauseReason` in the responses of
  `GET /campaigns`, `POST /campaigns`, `GET` and `PATCH /campaigns/{campaignId}`
  and its `cancel`, `pause`, `resume` and `start` operations. A strict client
  that rejects an unknown enum value must accept it.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image does not change in this
  release: nothing under `freeswitch/` but `DOCKERHUB.md` differs from v0.9.4
  and the `Dockerfile` is unchanged, so it is v0.9.4's FreeSWITCH v1.11.4
  build under the new tag, and a native switch needs nothing copied in and no
  `reloadxml`.

### Added

- **A prompt to install it by.** The README has a Setup prompt (English and
  Chinese) to paste into Claude Code, OpenCode or pi, which then follows
  `docs/agent-install.md`: preflight with `--check`, the provider key kept out of
  the conversation, a host exposed to the public network installed only behind
  an edge (`deploy/single-host-sbc.md`) that the person sets up, `aicc doctor`,
  and a hand-over.
  `aicc skill` prints the `SKILL.md` embedded in the binary (how to use a running
  deployment: API keys, flows, test calls, CDRs and the event stream), which the
  guide registers in the tool's own skills directory (#487; thanks
  @sanketpatel32).
- `AICC_PROVIDER=gemini` is selectable again: Google's Live API on `gemini-4-live`,
  answered by a client of its own (the third, beside the Realtime client and
  doubao's). It returns because the model accepts a `contextUpdate` frame, so a
  mid-call change of instructions or tools takes effect from the next reply, which
  is what removed it in #224. The key is `GEMINI_API_KEY`; the model is fixed by
  the client, so `AICC_PROVIDER_MODEL` is ignored; the voice defaults to `Kore`.
  Set `AICC_TRANSCRIBE_PROVIDER` when live transcription is on, as on doubao. A
  connection that drops or ends releases the call: there is no reconnect. The
  installer takes `--provider gemini`.
- A bot call in which neither side is audible for `AICC_BOT_SILENCE_LIMIT` (30s
  by default) is hung up with `hangupCause=SILENCE_LIMIT`, well before the flow's
  `maxDurationSec`, whatever the flow's `NO_INPUT` rules do. The limit counts
  audible bot audio played to the caller and the caller's speech, keypresses and
  transcripts; it is held while a transfer settles, an ending is under way, or a
  caller-first call is still listening. The call is not counted as contained,
  and a campaign attempt that ends this way is classified as any answered call.
  Unset, the limit is 30s, or `AICC_BOT_NO_INPUT_TIMEOUT` plus 22s when that
  is longer; a value you set must be longer than `AICC_BOT_NO_INPUT_TIMEOUT`
  plus 10s and shorter than `AICC_BOT_MAX_CALL_DURATION`; there is no off.
  Counted in `aicc_bot_silence_limit_calls_total{provider}`.

### Changed

- A campaign attempt that ends as `INVALID_NUMBER` now says who refused the
  number and why. The outcome reads "Not in service or bad number",
  the attempts table's cause column reads "Carrier: number does not exist
  (SIP 404)", "Carrier: number format not accepted (SIP 484)", "Carrier: number
  has changed (SIP 410)" or "Not dialled: not a dialable number" (the platform's
  own refusal) instead of the switch's cause name, and filtering by that outcome
  shows a hint: scattered ones are numbers not in service, many in a row on
  numbers that look right point to the dial form, the gateway's
  `destination-prefix` or the carrier. The API values (`INVALID_NUMBER`,
  `hangupCause`, `sipStatus`) are unchanged; the contract's description of the
  outcome now names its four sources.

### Fixed

- With `AICC_PROVIDER=doubao`, a set `AICC_PROVIDER_MODEL` is now ignored
  everywhere, as `.env.example` says: the startup log and `aicc doctor` show
  the protocol version in use instead of the setting's value. Nothing sent to
  the provider changes.
- AI calls on the qwen realtime provider no longer go silent until the call's time limit when a no-input turn produces no audio. A line the flow asks for after the first silence, such as the next phase's `announce`, is now accepted when the callee has said nothing so far, and a bot turn that ends with nothing played (cancelled, refused or never created by the provider, or abandoned) counts as silence continuing, so the next no-input is reported on schedule. An opening of which nothing was played is said again once instead of the call running silent, and an abandoned turn that the callee heard none of is no longer judged as words the bot said.
- A campaign whose carrier refuses a run of numbers as not existing or badly formed (a SIP 404, 484 or 410) now pauses as `CARRIER_REFUSED_NUMBERS`, after `AICC_CARRIER_REFUSAL_BREAKER_COUNT` of them in a row (default 20), instead of settling the whole list as invalid numbers for good. A wrong dial form (`AICC_OUTBOUND_DIAL_FORM`) or a wrong or missing gateway `destination-prefix` looks exactly like that. The contacts the carrier refused go back to the waiting list when the campaign pauses, so a resume after the fix dials them again; a number the carrier refuses a second time is settled as before and does not pause the campaign again. The campaign pause reasons in the API gain the value `CARRIER_REFUSED_NUMBERS`.

### Docs and CI

- `deploy/single-host-sbc.md` sets `HTTP_BIND=127.0.0.1`, so the web port
  stays on loopback behind the TLS proxy instead of on every address of a public
  host (#487).
- The installation guide says what a host that cannot reach Docker Hub needs:
  a registry mirror in the Docker daemon's configuration before the installer
  runs, the manifest warnings to expect in the preflight, and Docker Engine
  installed from a package mirror in place of `--install-docker`.
- The installation guide proposes the DaoCloud registry mirror itself when
  Docker Hub does not answer, and the person only confirms it. It asks about a
  cloud provider's 1:1 NAT even when the metadata service shows a public
  address, stops and asks when `--install-docker` cannot reach Docker's
  servers, and never prints `.env` whole, masked or not. An upgrade asks nothing
  the install settled. Behind an edge SBC the handover names
  `https://<SWITCH_DOMAIN>`, and it never repeats the admin password. A full
  removal names the stack's three images (#813).
- The `aicc` skill names the repository the authoring documents are read from.
  It stops at a question it cannot ask instead of writing a flow with facts the
  person did not give, reads and changes state through the API rather than the
  database, keeps its session cookie in a file only it can read, and leaves a
  number's routing and the default caller id to the person (#813).
- `deploy/carrier.md` says which number an agent's call through the trunk
  shows, and that connecting the trunk does not change it (#813).

## v0.9.4 - 2026-12-03

### Upgrade notes

- Carrier overlay (#726): a stack without a carrier has nothing to do.
- **A stack with a hand-written carrier override: check where its files are
  before the next rerun or upgrade of the installer.** The override's entry in
  `COMPOSE_FILE` now survives a rerun, `--external-ip` and `--upgrade`. Its
  files do not if they were put under `freeswitch/` in the install directory
  (a gateway file in `freeswitch/external/`, a trunk rule in
  `freeswitch/dialplan/`): the installer removes from that directory whatever
  the bundle does not carry, as it did before this release. Move to the
  shipped overlay first (`deploy/carrier.md`: the files go in `carrier/`, the
  settings in `.env`) and drop the hand-written override.
- **The switch's `storage` directory is a named volume, `fs-storage`.** It was
  an anonymous volume. The stack's dialplan keeps no voicemail, so the old one
  is empty on a stock install and the installer removes it on upgrade; if it
  holds files it is kept and the installer prints the command that copies them
  into `fs-storage`. A deployment that runs the compose files by hand lists
  `fs-storage` in its backups with the other volumes. Anonymous volumes an
  earlier `--uninstall` already left behind are not removed, because Docker
  does not say which stack made them: `deploy/README.md` shows how to list and
  remove them.
- **Long campaign calls are now read by the lead judge, whatever lead they
  recorded.** A campaign call the bot handled alone that lasted at least
  `AICC_LEAD_JUDGE_MIN_DURATION` (default `20s`, answer to end) is judged after it
  ends, including a call that ended with no lead and a call whose `MEDIUM` lead
  `AICC_LEAD_JUDGE_INTENTS` (default `HIGH`) does not list. This costs one
  text-model request per such call, and the call's webhook waits for the
  verdict, up to 35 seconds, so those deliveries arrive later than before. A
  `MEDIUM` lead on a long call can now be taken away by a verdict. To keep the
  earlier behaviour, set `AICC_LEAD_JUDGE_MIN_DURATION=0`.

- Settings, release-wide: two added, `AICC_LEAD_JUDGE_MIN_DURATION` (default
  `20s`, `0` turns the rule off, a negative or malformed value refuses
  startup) and `AICC_LEAD_JUDGE_MAX_CONCURRENT` (default 8, at least 1), both
  from #791 and described above. None removed. One migration, 00054 (#791): it
  widens the `declared_lead_intent` CHECK of `campaign_attempts` to the values
  `NONE`, `LOW` and `DO_NOT_CALL` beside `HIGH` and `MEDIUM`, and adds the
  nullable `lead_verdict_cause` column with its CHECK; no row is rewritten
  going up. Rolling it back puts every attempt that declared anything but
  `HIGH` or `MEDIUM` back as the flow recorded it, with no verdict, and drops
  the column.
- Metrics, release-wide: new `aicc_campaign_lead_not_judged_total{cause}`
  (#791). No metric removed or renamed.
- API contract, the whole release: additive only. `make api-breaking
  BASE=v0.9.3` reports no breaking change, and `oasdiff changelog` against
  v0.9.3 lists 8 info-level changes: the new `GET /cdrs/recordings/export`
  (#786); `recordingCount` in the responses of `GET /cdrs` and
  `GET /cdrs/mine`; and `leadVerdictCause` in the responses of
  `GET /cdrs`, `GET /cdrs/mine`, `GET /cdrs/{callId}` and
  `GET /campaigns/{campaignId}/attempts` and in the CDR webhook delivery. A
  strict client that rejects an unknown response property must accept them.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image does not change in this
  release: nothing under `freeswitch/` but `DOCKERHUB.md` differs from v0.9.3
  and the `Dockerfile` is unchanged, so it is v0.9.3's FreeSWITCH v1.11.4
  build under the new tag, and a native switch needs nothing copied in and no
  `reloadxml`.

### Added

- The phase graph in the bot flow editor can be zoomed, reset and opened in a
  full-window view (#734). In the preview, pinch (touchpad, or two fingers on
  a touchscreen) or Ctrl/Cmd + wheel zooms around the pointer or fingers, and
  the plain wheel scrolls the page; in the full-window view the plain wheel
  zooms. Drag pans the graph, and a double click selects a phase id so it can
  be copied. Thanks @C20C01.
- The phase graph in the bot flow editor now traces connectors to the flow JSON (#745).
  Select a connector or its label and the editor highlights that rule and scrolls it
  into view; select a phase and its incoming and outgoing connectors are emphasised.
  Labels are keyboard-operable. Thanks @C20C01.
- `GET /cdrs/recordings/export` (`exportCDRRecordings`) streams one zip archive
  of the recordings of the calls a call-record filter selects: the filters,
  window rule and `history:read:all` scope of the CSV export, at most 150
  recordings (refused with `VALIDATION_FAILED`, rule `EXPORT_TOO_MANY_RECORDINGS`,
  before the first byte). It holds one `<start>_<callId>.wav` per stored
  recording, `calls.csv` (the CSV export's file) and `manifest.csv`, written last,
  which says per call whether its audio is included, the call has no recording
  or the audio is no longer stored. Each export is one audit row. The call list
  answers `recordingCount`, the stored recordings of the whole filter, beside
  `total` and `billSecTotal`.
- The Call records screen gains a campaign filter, which narrows the list and
  both exports, and an "Export recordings" action that shows how many
  recordings the filter selects against the limit and hands the archive to the
  browser's own download.
- **The lead judge finds a call that should have been a lead.** For a call that
  recorded no lead, the judge asks whether the callee agreed to the offer or
  showed clear interest in it, in their own words. A `CONFIRMED` verdict records
  a `MEDIUM` lead on the call (never `HIGH`, which files a callback and stays
  the flow's decision); every other verdict leaves the call without a lead.
  `declaredLeadIntent` still says what the flow recorded, so a lead the judge
  created can be told from one the flow recorded.
- **A call the judge could not read says why.** `leadVerdictCause` on the call
  record, the campaign attempt and the webhook payload is `RATE_LIMITED`,
  `TIMED_OUT`, `MODEL_ERROR` or `DEADLINE_PASSED` when the verdict is
  `NOT_JUDGED`, and the counter `aicc_campaign_lead_not_judged_total{cause}`
  counts them. A text-model rate-limit answer is retried with a short backoff
  while the call's deadline allows, and a call with a declared `HIGH` or
  `MEDIUM` lead is taken before one read only for its length.
  `AICC_LEAD_JUDGE_MAX_CONCURRENT` (default 8) sets the requests in flight.

### Changed

- **A carrier connects to an installer stack from the files in the install
  directory** (#726). The release bundle now carries `compose.carrier.yml` and
  the two trunk examples under `freeswitch/examples/` (`pstn_gateway.xml`,
  `00_pstn_gateway.xml`), so nothing is fetched from the repository.
  Copy the examples into `carrier/`, set `PSTN_GATEWAY_HOST`,
  `PSTN_GATEWAY_PORT` and, behind an SBC, `PSTN_GATEWAY_PROXY` (and optionally
  `PSTN_GATEWAY_CALLER_ID`) in `.env`, add `compose.carrier.yml` to
  `COMPOSE_FILE` and run `docker compose up -d`. The overlay stops with a
  message when a required setting is missing and never creates a missing
  mount source. `deploy/carrier.md` is now that procedure, and says that the
  trunk rule takes over every 7 to 16 digit destination from the simulated
  customers and that a demo-seeded stack already holds the example numbers.
  `deploy/single-host-sbc.md` step 3 uses the same overlay.
- **A rerun of `install.sh` keeps the entries of `COMPOSE_FILE` it did not
  write**, `compose.carrier.yml` among them, on a plain rerun, with
  `--external-ip` and with `--upgrade`. An upgrade refreshes
  `compose.carrier.yml` and `freeswitch/examples/` and never touches `carrier/`,
  where the operator's gateway and dialplan files live.
- `aicc doctor`'s passing `outbound_gateway` line now says the switch has the
  gateway loaded and its status is UP, instead of "reaches": a gateway with no
  ping reports UP before anything has gone to the carrier, so a call is the
  first proof of the trunk.

### Fixed

- Words of a turn the caller heard none of are no longer judged as said (#754). When qwen started a response and cancelled it before any sound of it reached the call, including a response whose audio was only a silent lead-in sent and audible frames still queued behind it, the call's `unbackedClaims` could list a goodbye nobody heard, an owed closing line could count it as said, and the farewell rules were told of it. The transcript still shows the row; no claim, closing line or goodbye is taken from it, whether the cancellation or the transcript arrives first. A turn of which an audible frame was played, in full or in part, is judged as before.
- The stack no longer creates anonymous Docker volumes (#763). `lua-role` ran
  the PostgreSQL image only for its client and got a data volume it never used,
  and the switch's `storage` directory had no mount, so every container held a
  volume nobody named; `--uninstall` removed the containers and left them, and
  `--uninstall --purge` ended with "Removed the stack, its volumes" while
  anonymous ones remained (two after an `--uninstall`, one after a purge of a
  running stack, on Docker Engine 29). `lua-role` (and the macOS overlay's `netns`) now
  mount a tmpfs there, `storage` is `fs-storage`, `make stack-config` fails if
  a service leaves a volume of its image unmounted, and the installer removes
  its own old anonymous volumes on upgrade and uninstall.
- **The installer's port check no longer stops on a listener that does not
  collide** (#766). It compared ports alone, so an edge SBC listening on
  `127.0.0.3:5060` stopped a fresh install of a switch on `127.0.0.2` with
  `PREFLIGHT_PORT_IN_USE`. On Linux it now compares addresses: a listener
  counts when it is on a wildcard or on the address the stack binds that port
  on, and the failure names the address that holds the port.

### Docs and CI

- **CI spends less time rebuilding what has not changed, and shows where the
  test time goes** (#755). The `go` and `e2e` jobs no longer use setup-go's
  cache, whose key hashed `go.sum` alone: its one entry was saved on
  2026-11-23 and restored, never refreshed, by every run since. They restore
  the module cache by `go.sum` and a Go build cache with a key per commit,
  falling back to the newest entry; only a push to `main` saves them, and a
  `prune` job keeps the newest two of each so they do not crowd the
  repository's cache limit. The `e2e` job no longer runs `go test -race
  ./internal/e2e/` a second time (the `go` job runs that package, with the
  same tags). The `go` job runs `go test -race
  -count=1 -json`, keeps the log as readable as before, puts the 40 slowest
  tests and every package's time and test counts in the job summary
  (`scripts/testsummary`) and uploads the JSON as `go-test-json` for 14 days.
- **The end-to-end cases run in three parallel jobs** (#755). `e2e (daily
  cap)`, `e2e (smoke, campaign, capacity)` and `e2e (caller-first, assistant,
  carrier timeout, frequency)` each build the application image and start an
  environment of their own, so the run takes as long as the longest job
  instead of the sum of all the cases. The cases are unchanged and share no
  state; the check `smoke and campaign` no longer exists, and a failed job
  uploads `e2e-run-<job>`. `make e2e-up` and the `make e2e-*` targets work as
  before.
- **The Go tests of CI run in parallel jobs** (#755). The `go` check is gone:
  `go checks` (build, sqlc, vet, formatting, the allocation benchmarks, and a
  check that the shards below cover every package exactly once) and
  `go (dialer)`, `go (database)` and `go (rest)`, each with its own PostgreSQL
  and its own build cache, upload `go-test-json-<shard>` in place of
  `go-test-json`. `scripts/gotestshards` names the shards; a new package
  lands in `rest` without a workflow edit. The dialer's in-memory capacity
  and provider simulations run as parallel subtests, with the same seeds,
  durations and thresholds.
- **Deployment guides corrected after a live host** (#762). The preflight
  sentence in `deploy/README.md` says the 4 CPUs and 4 GiB minimum is the
  macOS runtimes' and that the installer checks neither on Linux; the Linux
  overlay's row names PostgreSQL on `127.0.0.1:15432`; `--uninstall --purge`
  says the images and Docker stay and how to remove the images.
  `deploy/single-host-sbc.md` says `--external-ip` recreates the application
  too, notes that FreeSBC's SIP port and media range are free to choose and
  how many pairs a call takes, adds a variant for a host where only 443 is
  open (FreeSBC's `ws` listener behind the TLS proxy by path, FreeSBC v0.9.0
  or later), and carries the 2026-12-01 verification.
- **Changelog entries are one file each, so pull requests stop conflicting in
  `CHANGELOG.md`** (#779). An entry goes in `changelog.d/<issue>.<section>.md`
  (`changelog.d/README.md` has the names and sections) and a pull request no
  longer edits `CHANGELOG.md`, which has no `## Unreleased` section any more.
  `scripts/changelog.sh release <tag>` writes the release section from the
  fragments and deletes them in the `release: prepare` commit;
  `make changelog-preview` shows what is pending and `make changelog-check`
  (run by `make lint` and by the `changelog` workflow) validates the files.
- Changelog fragments also take the sections earlier releases used beside the
  usual five: `security`, `breaking` ("Breaking (API)") and `removed` (#779).
- The Ubuntu 26.10 row joins the supported platforms table of
  `deploy/one-line-installer.md` (#725).
- The end-to-end carrier-timeout case compares its `ringSec` check in one unit
  (#752), and two test-only fixes: the mock provider counts a refusal before
  its close frame is sent (#748), and a backchannel test waits for the caller's
  words to reach the call's drive loop before the call closes (#718). Thanks
  @KainanP.

## v0.9.3 - 2026-12-01

### Upgrade notes

- **A new campaign outcome, `MACHINE_ANSWERED`** (#664), below. Consumers of
  the attempts and contacts API (`outcome`, `lastOutcome`) and of
  `GET /campaigns/{campaignId}/outcome-summary` meet a value they have not
  seen: the summary's `attemptsByOutcome` and `contactsByLastOutcome` now hold
  13 items, not 12, and both lists' outcome filters accept the value. It is
  appended as the 13th item, last in `CampaignOutcome` (and last in
  `CampaignRetryOutcome`), so the positions of the twelve existing outcomes are
  unchanged.
  `aicc_campaign_attempts_total` gains the same `outcome` label value. A CDR,
  and its webhook delivery, may carry a new `userData.botMachineKind` key; the
  CDR webhook carries no campaign outcome. The redial is opt-in: the default
  retry policy leaves the outcome out and migration 00053 adds it to no stored
  policy, so an upgrade places no call the release before it would not have
  placed, and a marked call's contact ends `DONE` as before. The migration
  widens the two outcome CHECKs; rolling it back rewrites `MACHINE_ANSWERED` to
  `ANSWERED` and removes it from every stored retry policy. No setting added.
- **`MEDIUM` campaign leads are no longer judged unless you ask for it**
  (#723). The lead judge of v0.9.2 (#661) read every campaign call the bot
  handled alone that ended `HIGH` or `MEDIUM`; it now reads the leads
  `AICC_LEAD_JUDGE_INTENTS` lists, and that defaults to `HIGH`. With nothing
  set, a call that ends `MEDIUM` is recorded and delivered as with the judge
  off: its webhook delivery goes out at once, it carries no `leadVerdict` or
  `declaredLeadIntent`, and its `leadIntent` is the one the flow recorded, so
  the judge no longer turns any `MEDIUM` lead into `NONE`. Set
  `AICC_LEAD_JUDGE_INTENTS=HIGH,MEDIUM` to keep v0.9.2's behaviour. `HIGH`
  leads are judged as before. A deployment with no text model, or with
  `AICC_LEAD_JUDGE_ENABLED=false`, sees no change.
- A `MEDIUM` attempt that v0.9.2 left awaiting its verdict when it stopped is
  settled when this release starts (at its deadline, as before, where this
  release has no text model): `NOT_JUDGED`, the `MEDIUM` lead standing, and
  its held webhook delivery sent then, with no text-model request (#723).
- One setting added: `AICC_LEAD_JUDGE_INTENTS` (default `HIGH`, #723), above.
  An unknown value, a repeated one or an empty item refuses startup. None
  removed. No API contract change and no migration.
- A flow can set the new `global.isOfferInOpening` (#715); a flow that does
  not is judged as before, and no seeded flow sets it. The lead guard's line
  gains `isOpeningHeard` on every flow.
- The seeded `campaign_lead_followup` flow closes a call at the first silence
  (#740), below. A deployment that seeded it earlier keeps its stored copy
  until it adds the rule to the flow's `global.transitions`, saves and
  publishes again. No engine change, no setting, no API contract change and
  no migration.
- One setting added: `AICC_PROVIDER_DIAL_TIMEOUT` (default `3s`, 1s to 15s,
  #240), below. Unset, nothing changes; a malformed or out-of-range value
  refuses startup. `aicc doctor`'s `provider_session` can now be a `WARN`,
  `PROVIDER_SESSION_SLOW`.
- **Behaviour change: a terminal phase without an `announce` says nothing**
  (#739). A terminal phase says its `announce` and nothing else. A move into
  one without an `announce` no longer asks the model for a turn: the caller
  hears what the bot was already saying, and the call then ends, with no
  goodbye or hand-over line of the model's own. The same holds when such a
  phase is the flow's `closingTarget` and the platform moves the call there
  (three silences, `maxTurnsWithoutTool`, `maxDurationSec`): no goodbye is
  asked for. **A flow that relied on the model's own goodbye or hand-over line
  in a terminal phase without an `announce` must give that phase an
  `announce`.** A terminal phase with an `announce` is unchanged, and no
  seeded flow has one without. No setting, API contract or migration change.
- **Behaviour change: a call assistant that plays the customer has its call
  ended** (#743), below. On a Chinese call the platform placed to a
  customer, a callee the platform recognises as such an assistant now has the
  call ended through the flow's `global.closingTarget` once the bot has
  finished its reply, and a `HIGH` or `MEDIUM` lead the call had recorded
  becomes `NONE`. The callee hears the target's `announce`, or nothing when it
  has none, so check that line. A flow without a `closingTarget` is marked
  and runs on. Every seeded flow has one. Such a call's CDR, and its webhook
  delivery, carries `userData.botMachineKind` `CUSTOMER_PLAYING_ASSISTANT`, a
  fourth kind the API contract now documents, and its campaign attempt is
  `MACHINE_ANSWERED` (#664), where it was `ANSWERED`. **A campaign that lists
  `MACHINE_ANSWERED` in `retryPolicy.retryOutcomes` redials these numbers
  too, where the same assistant will most likely answer again.** No setting,
  flow field or migration change.
- Settings, release-wide: two added, `AICC_LEAD_JUDGE_INTENTS` (default
  `HIGH`, #723) and `AICC_PROVIDER_DIAL_TIMEOUT` (default `3s`, #240), both
  above. None removed. The one default that changes what a deployment sees is
  `AICC_LEAD_JUDGE_INTENTS`: `MEDIUM` leads are no longer judged unless it
  lists them. One migration, 00053 (#664), above.
- Metrics, release-wide: new `aicc_bot_tool_talk_total` (#623),
  `aicc_bot_phase_preamble_total` (#739) and
  `aicc_bot_assistant_shape_calls_total` (#743);
  `aicc_bot_machine_answered_calls_total` gains the `category`
  `CUSTOMER_PLAYING_ASSISTANT`, `aicc_bot_lead_guard_total` the `reason`
  `ASSISTANT_SHAPE`, and `aicc_campaign_attempts_total` the `outcome`
  `MACHINE_ANSWERED`. No metric removed or renamed.
- API contract, the whole release: additive only, and no stored flow needs a
  change. `make api-breaking BASE=v0.9.2` reports no breaking change: 0 errors
  and 22 warnings, every one `response-property-enum-value-added` for
  `MACHINE_ANSWERED` (on the outcome fields and in `retryPolicy.retryOutcomes`
  and `retryPolicy.intervalSec` of the campaign operations). `oasdiff
  changelog` against v0.9.2 lists 6 info-level changes besides:
  `MACHINE_ANSWERED` in the request bodies of `POST /campaigns` and
  `PATCH /campaigns/{campaignId}` and in the `outcome` and `lastOutcome` query
  parameters. A client that switches over `CampaignOutcome` or
  `CampaignRetryOutcome` must handle the new value.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image does not change in this
  release: nothing under `freeswitch/` differs from v0.9.2, so it is v0.9.2's
  FreeSWITCH v1.11.4 build under the new tag, and a native switch needs
  nothing copied in and no `reloadxml`.

### Added

- **A call a machine answered is a campaign outcome of its own, and a campaign
  may redial it** (#664). A campaign call the platform marked as answered by a
  machine (a voicemail prompt, a call assistant or a carrier announcement, by
  the built-in wording list) is `MACHINE_ANSWERED` where it was `ANSWERED`: it
  is always recorded and shown apart in the outcome summary, and it counts as
  an answered call for capacity, the breakers, `maxAttempts`, the frequency
  limit and the daily dial cap. The CDR of every call the platform placed to a
  customer that it marked, campaign or not, carries the mark's kind as
  `userData.botMachineKind` (`VOICEMAIL`, `CALL_ASSISTANT` or
  `CARRIER_ANNOUNCEMENT`, and `CUSTOMER_PLAYING_ASSISTANT` from #743, below);
  the kind is kept for reports and never decides the outcome. A campaign that
  lists `MACHINE_ANSWERED` in `retryPolicy.retryOutcomes` dials the number
  again after `intervalSec.MACHINE_ANSWERED` (2 hours by default), on
  `maxAttempts`; a `LOW` or `NONE` lead does not stop the redial, and
  `DO_NOT_CALL` does. An attempt that recorded `HIGH` or `MEDIUM` before the
  mark stays `ANSWERED` and is never dialled again. A flow's own machine tool does not set the outcome:
  the platform's mark does. A machine-answered call was answered at the
  carrier and billed, and a redial is billed again; how often a person is
  marked as a machine by mistake has not been measured, so turning the redial
  on can mean a second call to a person who already answered.
  `docs/flow-authoring.md` section 4.6 says what it means for a flow.

- **The budget for opening the provider's session is a setting** (#240).
  `AICC_PROVIDER_DIAL_TIMEOUT` replaces the fixed 3 s both clients gave the
  dial and upgrade and then the provider's confirmation, for a deployment
  whose route to the provider is slow. A session that does not open in time
  is logged with its budget and the setting, and is a `TIMEOUT` even when
  the provider had said nothing before the socket was closed (it could read as a
  `NETWORK` failure of the closed socket before). `aicc doctor`'s
  `provider_session` says how long the session took against what it was
  given (the budget once per step, so twice the setting), warns
  (`PROVIDER_SESSION_SLOW`) when it took more than half of that, and names the
  setting when it failed on time. A longer budget is longer silence before
  the greeting when the provider is slow: up to twice the setting (thanks
  @KainanP).

- **`global.isOfferInOpening`: no lead before the opening is heard** (#715).
  A flow whose opening line carries the offer says so, and a tool call that
  would record `HIGH` or `MEDIUM` is then refused as a conversation until the
  callee has heard the opening, or its replay, to its final clause: played in
  full, or cut or spoken over inside that clause, by a turn whose own words
  were the opening's. Another line the bot says ("can you hear me?") and the
  callee's answer to it do not count, nor does a turn meant to be the opening
  or its replay in which the engine said something else: the bot's transcript
  of the turn is compared with the opening, loosely enough for a numeral
  written another way, and such a turn logs `the turn taken for the opening
  did not say the opening's words`. So a callee whose opening was cut before
  the offer and who only confirms the line records no lead; a callee who
  hears the opening and agrees still does.
  The refusal says the opening again, at most twice per call, and after that
  the model is told to stop calling the tool and close the call politely, so
  the refusal cannot repeat without end. The flow is refused at load when its
  entry phase has no `announce`, and the bot's runtime panel shows the field.
  Every judged call's `a tool that would record the customer's interest was
  judged` line now says whether the opening had been heard (`isOpeningHeard`),
  on every flow, and a refusal by this rule logs `guard=OFFER` with
  `verdict=OPENING_UNHEARD`. `docs/flow-authoring.md` sections 2.2 and 2.7.1
  say how to write such an opening (thanks @Yshuro).

### Changed

- **The demo campaign flow ends a silent call at the first silence** (#740).
  `campaign_lead_followup` now carries a `NO_INPUT` rule in
  `global.transitions`, `noInput.count GTE 1 → finish`. A callee who answers
  and never says a word hears the opening line, one dead-air wait
  (`AICC_BOT_NO_INPUT_TIMEOUT`) and the closing line; before, the bot asked
  twice whether they were there and closed the call at the third silence. It
  applies in the middle of the conversation too: a callee who goes quiet after
  a question is closed the same way, and a lead recorded before the silence
  stands. A rule in `global.transitions` has always applied in every phase,
  so any flow can do the same. `docs/flow-authoring.md` has a new section on
  silence (5.4): when a silence is counted, what starts the count over, what
  the caller hears, how a phase's own rule and a flow-wide rule combine, and
  what a flow that calls customers should carry. The wall clock is now
  section 5.5 and the standing prompt 5.6.

- **The lead judge reads the declared leads a deployment lists** (#723).
  `AICC_LEAD_JUDGE_INTENTS` is a comma-separated list of `HIGH` and `MEDIUM`;
  `HIGH`, the default, judges `HIGH` leads alone, and `HIGH,MEDIUM` judges both
  as v0.9.2 did. A verdict can only take a `MEDIUM` lead away (`REFUSED`,
  `MACHINE` and `NO_EVIDENCE` leave no lead), so a deployment that uses
  `MEDIUM` as a wide net keeps it whole, and spends no text-model request and
  no webhook hold on it. A call whose lead is not listed is finished exactly
  as with the judge off. The startup line `campaign leads are judged` names
  the intents. `docs/flow-authoring.md` section 2.7.1 says what it means for a
  flow.

### Fixed

- **More machines are told from people on a campaign call** (#742). The
  built-in list of #409 now knows a call assistant's screening lines
  (「我会帮你确认此人是否方便接听」, 「请说出您的姓名和来电原因」,
  「我会通知对方，感谢您的来电」), a voicemail's prompts about the recording
  (「录音超时」, 「重新录制」) and English carrier announcements of a call that
  will not be connected ("your account balance is too low to complete this
  call"). A person's 「感谢您的来电」, 「什么来电原因」 or 「我帮你转达」 is still
  not marked.

- **The lead judge recognises a call assistant that plays the customer**
  (#741). A phone's call assistant that answers for its owner, never says what
  it is and asks one question about the offer after another read as a careful
  customer who had not decided: the judge returned `UNDECIDED`, so its
  `MEDIUM` lead was kept and a `HIGH` one became `MEDIUM`. Two shapes are now
  `MACHINE` without a text-model request, each with a reason that says what
  decided it and gives its counts. First repetition: the callee says the same
  long sentence again word for word, in turns the bot spoke between ("long" is
  10 characters on a Chinese call and 10 words on any other). Then shape: at
  least 6 callee turns, at least 4 of them questions, a median turn of at
  least 10 characters (words off a Chinese call), and at most one short reply
  after the greeting. Both sets of lines are provisional; off a Chinese call
  they are not calibrated. Every other call is sent to the model with facts
  counted over the whole call beside the transcript: the time with the bot, the callee's turns
  and their median length, how many end in a question, how many are short
  replies, the longest sentence said again, and whether a long sentence was
  said again nearly word for word. The `MACHINE` rule describes such an
  assistant: long turns with no short spoken reply set it apart from a person
  who asks many questions, and the other signs are weighed with that one; the
  rest of the prompt is unchanged. Many
  questions alone, or fillers such as "um" or 嗯, never make `MACHINE`, and
  when the signs are not clear the verdict stays `UNDECIDED`. No new verdict,
  setting or migration.

- **A call assistant that plays the customer is recognised during the call,
  and the call is ended** (#743). Such an assistant says none of the wording
  the platform listens for, each of its questions is a tool call the flow
  accepts, and the model answers every one, so the call ran the flow's whole
  question path and recorded a lead; the lead judge (#741) took that lead
  away only after the call. Now, on a Chinese call the platform placed to a
  customer, the call so far is judged after every final transcript of the
  callee's words by the judge's two rules, in code the two now share. First
  repetition: the same long sentence (10 characters or more) said again word
  for word in turns the bot spoke between. Then shape: at least 5 callee
  turns, at least 3 of them questions, a median turn of at least 10
  characters, and at most one short reply after the greeting; the judge's
  own lines (6 turns, 4 questions) are unchanged. A hit marks the call as
  answered by a machine (`aicc_bot_machine_answered_calls_total` gains the
  category `CUSTOMER_PLAYING_ASSISTANT`), turns a `HIGH` or `MEDIUM` lead the
  call recorded into `NONE`, even when the callee has just hung up, refuses
  every later one, even while the call is ending (`aicc_bot_lead_guard_total`
  gains the reason `ASSISTANT_SHAPE`), says the opening again no more, and
  ends the call through `global.closingTarget` after the bot's reply in
  progress, however long it plays: the target's `announce` is said, or the
  call ends in silence when it has none, and nothing the model does replaces
  that ending. Only a bot that holds the floor with no progress for ten
  seconds is cut. The announce is the last thing the callee hears: every other
  turn after it is muted, nothing is asked of the model for what the callee
  says, and the call ends when the line has played. An ending already under
  way is left as it is (a transfer
  the switch never runs leaves the call to be ended then), and a flow
  without a `closingTarget` is marked and runs on. A call marked by its
  wording alone is still not ended; calls in another language, inbound and
  internal calls are never judged. Each recognised call logs the rule that
  decided and counts in the new
  `aicc_bot_assistant_shape_calls_total{rule,outcome,provider}` (`REPETITION`
  or `SHAPE`; `ENDED`, `NO_CLOSING_TARGET` or `ENDING_UNDERWAY`), and the
  lead guard's line gains `isAssistantShape`. A person who says a long
  sentence again word for word after the bot has spoken would be taken for
  an assistant, and the rule's lines are provisional. `docs/flow-authoring.md` section 4.6 says what a flow should
  carry. The end-to-end suite has a case for it (`make e2e-assistant`): a
  scripted callee that repeats a question word for word has its call ended
  without its lead, as `MACHINE_ANSWERED` with the kind
  `CUSTOMER_PLAYING_ASSISTANT`, and a control that rewords it runs on with its
  lead, `ANSWERED` and unmarked. Such a call is a machine-answered call like
  the other kinds: its CDR carries `userData.botMachineKind`
  `CUSTOMER_PLAYING_ASSISTANT` (unless wording marked the call first), and its
  campaign attempt is `MACHINE_ANSWERED` (#664). The lead recorded before the
  call was recognised does not keep it `ANSWERED`, as an interest recorded
  before a wording mark does, because the call no longer holds it. A campaign
  that lists `MACHINE_ANSWERED` in `retryPolicy.retryOutcomes` redials these
  numbers too, where the same assistant will most likely answer again. The API
  contract documents the fourth kind; no new setting or migration.

- **A silent closing phase no longer reads its instructions aloud** (#739).
  On qwen outbound calls whose flow had reported a machine and moved into its
  silent closing phase, the bot sometimes said that phase's instruction to the
  voicemail or call assistant, starting with the platform's own label
  「当前环节：」, and the recording kept it: the move asked the model for a turn
  and played whatever it said. Now no turn is asked for (the tool's result
  goes into the conversation without one), nothing the model says after the
  move is played or written to the transcript, and the call ends as soon as
  what was already queued has played, not after a turn of the model's or at
  the grace cap. As a backstop, a bot turn whose words begin with that label
  and its colon (「当前环节：」, "Current phase:"), in any phase, is held on
  qwen and dropped before the caller hears any of it, logged at WARN with its
  words and left out of the transcript; on the other engines it is played and
  counted. Words that only start with the label ("当前环节需要…") are an
  ordinary turn. The
  new metric `aicc_bot_phase_preamble_total` counts these turns by verdict
  (`DROPPED`, `MISSED`). The flow simulator's tier 2 no longer asks the bot
  model for a reply after a move into any terminal phase. The silent ending is
  verified on live qwen calls; the label backstop and a muted later turn did
  not occur on them and rest on unit tests.

- **The installer's sudo advice for the gateway provider names both
  variables** (#736; thanks @qwist1233-cpu). `--provider gateway` needs
  `REALTIME_API_KEY` and `AICC_PROVIDER_ENDPOINT`, and sudo drops both. The
  errors advised keeping only the key, so the next run failed on the URL with
  no hint about sudo. Both errors, `--help` and the docs now give
  `sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT`, and leave out
  a variable the install's `.env` already holds.

- **The installer's sudo advice works with sudo-rs** (#725; thanks
  @susheelg1197). Ubuntu 26.04 ships sudo-rs, which ignores `sudo -E`, so the
  documented one-line install failed with `no key for <provider>` and the
  error repeated the same advice. The docs and the error now say
  `sudo --preserve-env=<KEY_NAME>`, which works with both sudo and sudo-rs.

- **The end of a bot turn is always reported before the end of its playback**
  (#627, #692; thanks @sanketpatel32). When a turn's audio had almost finished
  playing as the model finished the turn, the call could learn that the caller
  had heard the turn before it learned that the turn was over. Everything that
  acts on a heard turn then judged it without what the turn's end records: the
  turns-without-a-tool wall waited one bot reply too many before the goodbye,
  an armed transfer or hangup could run on a turn that was not the closing
  line, so the caller never heard the line, a promise the bot made without a
  tool call was not asked about when the caller had heard it, and a goodbye
  the bot said without hanging up was ended by the dead-air backstop instead
  of the short grace after it. The turn's end is now reported first on every
  path, including an opening held for a callee who speaks first. Found in
  testing; not seen on a live call.
- **The bot no longer says "工具调用" or a tool's name aloud** (#623, #692;
  thanks @sanketpatel32). On a qwen call the callee once heard the bot say
  "工具调用" ("tool call") right after noise cut the opening. The instruction
  that asks qwen to say a line word for word ended in those words, just before
  the line; it no longer names tool calls, and ends in the demand to say the
  line as written. And a bot turn whose words are only a tool's name, "工具调用"
  or "tool call" is now held on qwen and dropped before the caller hears any of
  it, logged at WARN with its words: the call goes on as after a turn the
  caller cut before hearing it, the dead-air prompt picks up the silence, a
  dropped opening line is said again, and a dropped closing line is asked for
  once more before the call ends. On the other engines such a turn is
  counted and played. The new metric `aicc_bot_tool_talk_total` counts these
  turns by verdict (`DROPPED`, `MISSED`, `CONTAINED` for such words among
  others). Not reproduced on the development stack; the new wording and the
  drop are not yet verified on a live call.

### Docs and CI

- **One host with FreeSBC at the edge is documented**
  (`deploy/single-host-sbc.md`): the stack and FreeSBC on one cloud host
  behind a 1:1 NAT with the switch on `127.0.0.2`, the layout, the ports to
  open, the gateway values, the `.env` lines a browser phone needs and a table
  of checks. The installer's closing message for a switch on a loopback
  address now prints the host's inferred address for the web interface and
  the browser phone's `SIP_WSS_URL` line, instead of a loopback web address
  and an Allow Sites step for it; other addresses print what they
  did before (#727).
- The end-to-end workflow runs the carrier-timeout, frequency and daily-cap
  cases in CI, after the caller-first case, and the cases' README no longer
  says each needs a fresh `make e2e-up` (#590, #681). Thanks @sanketpatel32.
- CI's `Test` step runs PostgreSQL without durability (`fsync`,
  `synchronous_commit` and `full_page_writes` off, read back before the tests
  start) and keeps the pinned sqlc binary between runs; `make sqlc-check`
  still refuses any other version (#755, #756).

## v0.9.2 - 2026-11-25

### Upgrade notes

- **A deployment with a text model configured now judges campaign leads**
  (#661). `AICC_LEAD_JUDGE_ENABLED` is new and defaults to `true`; it takes
  effect only where `AICC_TEXT_LLM_ENDPOINT`, `AICC_TEXT_LLM_MODEL` and
  `TEXT_LLM_API_KEY` are set. Expect fewer `HIGH` leads and callbacks, and the
  webhook delivery of a call with a `HIGH` or `MEDIUM` lead to arrive up to
  35 seconds after the call ends. Set `AICC_LEAD_JUDGE_ENABLED=false` to keep
  leads as the flow records them.
- Migration 00051 runs at startup (#661). It adds four columns to
  `campaign_attempts` (`declared_lead_intent`, `lead_verdict`,
  `lead_verdict_reason`, `lead_judge_deadline_at`), their CHECKs and a partial
  index; the columns are NULL on every existing attempt, and no row is
  rewritten or backfilled.
- Migration 00052 runs at startup (#702). It adds
  `campaign_attempts.sip_status` (NULL for every existing attempt; nothing is
  backfilled) and widens the outcome CHECKs of attempts and contacts to the
  new `LINE_REJECTED`; no attempt or contact is rewritten, so contacts already
  recorded `REJECTED` stay so. Every campaign whose retry policy retries
  `TRANSIENT` is given `LINE_REJECTED` beside it in `retryOutcomes`, so a
  running campaign does not end a contact `EXHAUSTED` on the line's first
  refusal; a policy that does not retry `TRANSIENT` is left as it was. The
  rollback rewrites `LINE_REJECTED` attempts and contacts to `TRANSIENT`, the
  old outcome with the same budget, and takes the value out of the policies.
- API contract (#702): additive only. `CampaignOutcome` and
  `CampaignRetryOutcome` gain `LINE_REJECTED`; a client that switches over
  those enums must handle it. The two outcome breakdowns of the outcome
  summary list twelve outcomes instead of eleven. `CampaignAttempt` gains
  `sipStatus`.
- `AICC_TRUNK_BREAKER_COUNT` now also counts `LINE_REJECTED` attempts, so a
  line that refuses every call pauses its campaign `PAUSED / TRUNK_FAILURE`,
  and `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` does not count them (#702).
  Neither setting's default changed.
- **Dashboards and alerts on a provider quota refusal** (#652). The dialer's
  hold reason `PROVIDER_QUOTA_BACKOFF` in
  `aicc_dialer_admission_blocked_total{reason}` is now three values:
  `PROVIDER_QUOTA_BACKOFF_REQUESTS`, `PROVIDER_QUOTA_BACKOFF_TOKENS`, and
  `PROVIDER_QUOTA_BACKOFF` for a refusal that named neither limit. A query
  that matches the old value alone misses the first two; match
  `reason=~"PROVIDER_QUOTA_BACKOFF.*"`. `aicc_provider_dial_failures_total`
  gains a `limit` label; a query that sums it by its other labels is
  unaffected.
- `AICC_TIME_ZONE` is new (#711): the deployment's time zone, an IANA name,
  `UTC` when unset. The call-record export dates calls in it, and the call
  records listing tells clients which zone it is. Set it to where the
  deployment's operators are (`Asia/Shanghai`, say); an unknown name or
  `Local` refuses startup.
- API contract (#711): additive only. `CDRList` gains the required
  `billSecTotal` and `timeZone`, on `GET /cdrs` and `GET /cdrs/mine` alike;
  `listCDRs` gains the optional `toNumber`, `billSecMin` and `billSecMax`; the
  new operation `exportCDRs` (`GET /cdrs/export`) needs `history:read:all`.
  The listing now breaks a tie of `startedAt` by `callId`, newest first.
- API contract (#661): additive only. The new `CampaignLeadVerdict`, and
  `declaredLeadIntent`, `leadVerdict` and `leadVerdictReason` on
  `CampaignAttempt` and on the CDR, which now also carries `leadIntent`: in
  `GET /cdrs`, `GET /cdrs/mine`, `GET /cdrs/{callId}` and the `cdrDelivery`
  webhook alike. The `CampaignAttempt` description says which clock
  `startedAt` and `finishedAt` come from (#704).
- Two settings added: `AICC_LEAD_JUDGE_ENABLED` (default `true`, #661) and
  `AICC_TIME_ZONE` (default `UTC`, #711), both above. None removed; no default
  changed.
- API contract, the whole release: additive only, and no stored flow needs a
  change. `make api-breaking BASE=v0.9.1` reports no breaking change: 0 errors
  and 13 warnings, every one `response-property-enum-value-added` for
  `LINE_REJECTED` on the campaign operations. `oasdiff changelog` against
  v0.9.1 lists 32 info-level changes besides: the `exportCDRs` operation,
  `LINE_REJECTED` in request bodies and query parameters, and the new
  parameters and properties above, `CDRList`'s two required ones included.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image changes in this release
  (#709): it builds FreeSWITCH v1.11.4 with sofia-sip v1.13.19, and its
  configuration tree changes only in two comments
  (`sip_profiles/internal.xml`, `autoload_configs/verto.conf.xml`); no Lua
  script, dialplan or module changed. A switch installed natively needs no
  file copied in and no `reloadxml`, and the application needs nothing from
  v1.11.4: moving such a switch to v1.11.4 is a FreeSWITCH upgrade of its own.

### Added

- **A text model reads a finished campaign call and decides its lead** (#661).
  After a campaign call the bot handled alone ends with a `HIGH` or `MEDIUM`
  lead, the platform's text model (`AICC_TEXT_LLM_*`, not the voice provider)
  reads the callee's and the bot's words of the transcript, never a tool call,
  and gives a verdict with a one-sentence reason in the call's language:
  `CONFIRMED` keeps the lead, `UNDECIDED` lowers `HIGH` to `MEDIUM`,
  `REFUSED`, `MACHINE` and `NO_EVIDENCE` leave no lead (`NONE`), and
  `NOT_JUDGED` (no usable verdict within 30 seconds) keeps it. A call with no
  words from the callee is `NO_EVIDENCE` without asking the model. The callback
  a `HIGH` lead files waits for the verdict and is filed only if the lead is
  still `HIGH`. The call's webhook delivery is held for the verdict, at most
  35 seconds, and already carries `leadVerdict: NOT_JUDGED` with the declared
  lead, so it is correct if no verdict comes; a verdict in time replaces it and
  releases it at once. Every other call, a call with no lead or one that was
  never answered included, is delivered at once as before. The contract adds
  `CampaignLeadVerdict`, and `declaredLeadIntent`, `leadVerdict` and
  `leadVerdictReason` on `CampaignAttempt` and the CDR, which also carries the
  campaign call's `leadIntent` now. The judge needs the caller's words in the
  transcript, so it is off with `AICC_PROVIDER_TRANSCRIBE_MODEL=off`. The new
  counter `aicc_campaign_lead_verdicts_total{verdict}` counts the verdicts
  written. `docs/flow-authoring.md` section 2.7.1 says what this means for a
  flow's opening and `notes`.
- **A call's ID can be copied from Call records, and a pasted one opens the
  call** (#714). The call page shows the ID in full as its own item with a
  copy button, out of the line under the title. Each row of the list has an
  icon button beside the play button that copies the row's call ID without
  opening the call; the list has no ID column. The list's filter box opens a
  call when it holds a whole call ID, as pasted from a log line or a webhook
  delivery (surrounding spaces and any letter case are fine); an ID no call has
  is said to be not found and leaves the list and its filters as they were.
  Anything else in the box filters by number as before. No contract change.
- **The cuts of the bot's lines are counted**, the measurement step of #626
  (sound on the callee's side taken for the callee); no call behaves
  differently. `aicc_bot_turn_cuts_total{provider,words,line}` counts, once
  each, the cuts an engine that detects turns by itself (qwen, grok, gateway,
  doubao) makes over a bot line: `words` is what the final transcript of the
  words that cut made of them (`WORDS`, `BLANK`, or `MISSING` when no final
  judged the cut), `line` is where it fell, fixed when it was made (`OPENING`,
  `CLOSING` for a turn after the one the armed ending was armed in, `LATER`).
  Nothing is counted on openai, whose client holds the caller's speech until
  the words are known, nor for a keypress or a line the platform cut itself.
  Each call with a cut logs one `ai turn cuts` line with `cutsWords`,
  `cutsBlank`, `cutsMissing`, `cutsOpening`, `cutsLater`, `cutsClosing` and,
  on a campaign call, `campaignId`, so the counts add up per call and per
  campaign. `docs/design/11-backchannels.md` says exactly what is counted
  (#626, #678; thanks @sanketpatel32).
- **Call records filter by called number and billed duration, total the
  billed seconds, and export as a CSV file** (#711). `GET /cdrs` takes
  `toNumber` (a substring of the called number, as `fromNumber` is of the
  caller's) and `billSecMin` / `billSecMax` (inclusive), and answers
  `billSecTotal`, the billed seconds of every call the filters select, beside
  `total`, whatever the page. The new `GET /cdrs/export` writes every call the
  same filters select, in the listing's order, as one CSV file streamed as it
  is read: UTF-8 with a byte order mark, a header row in the request's
  language (`language=en|zh`, else `Accept-Language`), then `callId`, the
  start date and start time in the deployment's time zone, `callType`, the
  two numbers, `status`, `hangupCause`, `ringSec`, `talkSec`, `billSec`,
  `totalSec`, `campaignId` and `leadIntent`. Numbers of the deployment's
  country code are written in national form and every number as text, so a
  spreadsheet keeps a leading 0 and a long number. `from` and `to` are
  required and at most two calendar months apart in the deployment's zone; a
  wider or missing window is answered 400 `VALIDATION_FAILED` (a too-wide one
  with `params.rule` `EXPORT_WINDOW_TOO_LONG`) before any of the file is sent.
  The Call records screen uses all of it: the start shows with its date and
  year in the deployment's time zone, a Billed column sits beside the
  duration, the filters are a start date range (whole days in that zone),
  either end's number (the box that also opens a pasted call ID, #714),
  caller, called number, status and billed duration, a totals line gives the
  filtered calls' count and billed seconds, and Export downloads the filtered
  set. Below 1280 px the Journey column is hidden to make room.
- **The campaign import dialog offers a fill-in template** (#586, #683; thanks
  @sanketpatel32). A Download template button beside the file picker, usable
  before a file is chosen, downloads a CSV file with a header row only: the
  number column as the console's language names it (`number`, 「手机号」), then
  one column for each field the campaign's flow reads, in the flow's order. It
  has no example row, which would be dialled if it were left in. The dialog's
  hint now also says that the first row is a header, that a number column is
  enough, that other columns are ignored unless the flow reads them, and that
  a file edited in Excel can be saved as `.xlsx` and imported as it is.

### Changed

- **The switch image builds FreeSWITCH v1.11.4, up from v1.11.3** (#709).
  Upstream describes the release as security fixes and stability
  improvements; among them is a fix for a crash on mod_lua's concurrent first
  run, and mod_lua renders the directory and `callcenter.conf` and runs every
  call's dialplan actions. sofia-sip moves to its v1.13.19 tag, which v1.11.4
  requires, and the image installs Debian's miniupnpc and libnatpmp libraries,
  which v1.11.4 no longer bundles. The module set is unchanged. The
  configuration tree takes upstream's two comment-only changes
  (`sip_profiles/internal.xml`, `autoload_configs/verto.conf.xml`), so a switch
  installed natively needs no file copied in for this.
- **A provider's quota refusal says which limit refused, and admission holds
  for that limit's own period** (#652, #676; thanks @sanketpatel32). A
  provider refuses a session either for its session-start rate or for its
  token rate, and both were counted and handled as one: the same
  `QUOTA_EXCEEDED` metric, and one hold of campaign admission as long as the
  longer of the two periods. A refusal is now classified `REQUESTS`,
  `TOKENS` or `UNKNOWN` from the provider's own words, only where a vendor
  document or a production log says which limit they speak for; anything
  else, a bare 429 included, is `UNKNOWN`. The value is the new `limit`
  label of `aicc_provider_dial_failures_total` (empty for a failure that is
  not a quota refusal) and is on the log line of a refused start and of a
  quota error during a call. Campaign admission then holds for the session
  period after a `REQUESTS` refusal, for the token period after a `TOKENS`
  one, and as before after `UNKNOWN`; with refusals of both kinds
  outstanding it resumes when the later hold ends. The dialer's hold reason
  and its log line name the limit and the period. Calls, CDRs and the API
  are unchanged: a refused start is still `BOT_START_FAILED`.
- Newer `golang.org/x/net` (v0.62.0) and `github.com/klauspost/compress`
  (v1.20.2), past three advisories the vuln scan lists at module level; none
  of them is in code the server calls (#548, #670; thanks @sanketpatel32).
- In Chinese, a campaign contact in status `EXHAUSTED` reads 「不再重拨」 (not
  redialled) instead of 「已用尽」 ("used up"), which said neither what was used
  up nor what happens to the contact. It holds for both ways a contact ends
  so: a spent attempt budget, and an outcome the retry policy does not retry.
  It shows in the campaign list's state summary, the campaign's counts, the
  contact status filter and the contacts table. Text only: the English label,
  the enum and the contract are unchanged (#653).

### Fixed

- **A campaign attempt no longer finishes before it started** (#704). An
  attempt's `startedAt` is the application's clock when the dialer writes it,
  and its `finishedAt` the switch's stamp of the call's end. With the switch
  on another host whose clock is behind, a call refused at once (a line
  answering 402 before any ring) was listed with `finishedAt` earlier than
  `startedAt`, and a duration computed from the two came out negative. The
  stored `finishedAt` is now never earlier than `startedAt`; the retry is still
  scheduled from the end of the call as the switch stamped it. Attempts
  finished before the upgrade are not rewritten. The `CampaignAttempt`
  description in the API says which clock each stamp comes from.
- **Campaign admission counts an answered call before its AI session has
  started** (#640, #694; thanks @sanketpatel32). Between a callee's answer and
  the moment the call's provider session start was counted, the call was in
  none of the numbers the dialer reads to decide whether to place another:
  no longer ringing, not yet holding a bot slot, not yet a start on the
  provider's rate. Calls placed in that gap could take the bot past the
  places kept for inbound callers, or start more sessions than the provider's
  limit allows, and a session the provider refuses is an answered callee who
  is hung up on and never redialled. The dialer now counts each such call
  itself, from the answer until its start is counted or the call ends, in
  both the bot-capacity rule and the provider-quota rule; a call waiting for
  room in the provider's session window is counted once. Nothing to
  configure, and inbound calls are, as before, counted and never held.
- **A carrier that refuses campaign calls is a line fault, not callees
  declining** (#702). The switch reports a carrier's own refusal of an INVITE
  (402 Payment Required for an account out of credit, 401 or 407 for the
  line's authentication, 403 Forbidden, 608 Rejected) with the same hangup
  cause as a callee's 603 Decline, `CALL_REJECTED`, so such an attempt was
  recorded `REJECTED`: it spent `maxAttempts`, waited 24 hours like a person
  who said no, and never paused the campaign, and a line that refused every
  call used up the whole list in minutes. It is now `LINE_REJECTED`, read from
  the final SIP status whether or not the leg rang: it spends
  `maxSystemRetries` on the transient backoff, never `maxAttempts`, does not
  hold the number from other campaigns, does not count towards the daily dial
  cap (`AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY`; a `TRANSIENT` still does),
  and is a system failure for the trunk breaker, so `AICC_TRUNK_BREAKER_COUNT`
  refusals in a row pause the campaign `PAUSED / TRUNK_FAILURE`. A 603, or a `CALL_REJECTED` with no status, stays
  `REJECTED` on its 24-hour interval. The default retry policy retries
  `LINE_REJECTED`. In the console it reads "Line rejected" (「线路拒绝」), has a
  row of its own in the outcome summary, apart from "Rejected" and after
  "Network error", and is in the outcome filter and among the outcomes a retry
  policy can choose. Each attempt carries the far end's final status (`sipStatus`), which
  the attempts table shows after the hangup cause (`CALL_REJECTED · 402`; a
  603 shows its status too). The new counter
  `aicc_campaign_line_rejected_total{sip_status}` counts the refusals by
  status.
- **A machine that answers a campaign call records no lead** (#409). On a call
  the platform placed to a customer, each final transcript of the callee's
  words is now checked against a built-in Chinese and English list of what a
  voicemail prompt, a phone's call assistant or a carrier announcement says
  ("请在提示音后录制留言", "我是机主的智能助理，机主现在不方便接听",
  "您拨打的用户已关机", "please leave a message after the tone"). A match marks
  the call for the rest of it, and every tool call that would then record a
  `HIGH` or `MEDIUM` lead is refused as a conversation, a call assistant's later
  「好的，我会转告他」 included: no such lead is written and no callback is
  filed, and the model is told that what answered is a recording or an
  automated assistant, not the customer. Nothing configures it and a flow needs
  no change. The call itself goes on as before and still ends as `ANSWERED`;
  inbound and internal calls are never checked. Expect fewer `HIGH` and
  `MEDIUM` leads on campaigns whose numbers often reach voicemail or a call
  assistant. The new counter
  `aicc_bot_machine_answered_calls_total{category,provider}` counts marked calls
  by kind (`VOICEMAIL`, `CALL_ASSISTANT`, `CARRIER_ANNOUNCEMENT`), each logged
  once (`the call is marked as answered by a machine`), and
  `aicc_bot_lead_guard_total` has a new reason, `MACHINE_WORDING`.
  `docs/flow-authoring.md` section 4.6 describes how a flow can also report a
  machine itself and end such a call.
- Docs: `deploy/README.md` names `grok` among the installer's `--provider`
  values, and says the `aicc_bot` gateway reads `Status DOWN` while the AI leg
  is off (an install made with `--provider none`, or `AICC_BOT_ENABLED=false`):
  that is expected, and `aicc doctor` skips the check. It turns `UP` once the
  `AICC_BOT_ENABLED=false` line is removed and `docker compose up -d` has
  recreated the application (#552, #654; thanks @sanketpatel32).

### Docs and CI

- Tests that failed now and then under `make test-stress` no longer race a
  fixed wall-clock deadline: the outbound suite bounds every poll-wait and
  waits on the placement claims instead of a fixed sleep (#584, #671); the
  caller-turn re-ask test calms only the request watchdog, through a deadline
  field of its own that production leaves unset (#540, #673); and the
  provider's unanswered-request and opening-direction tests answer the opening
  inside the fake's request-read loop (#397, #675). Thanks @sanketpatel32.

## v0.9.1 - 2026-11-20

### Upgrade notes

- **A provider quota limit is a count over a period the vendor chooses**
  (#644). Four settings added, all empty by default:
  `AICC_PROVIDER_SESSION_LIMIT` with `AICC_PROVIDER_SESSION_PERIOD`, and
  `AICC_PROVIDER_TOKEN_LIMIT` with `AICC_PROVIDER_TOKEN_PERIOD`, each a count
  and a Go duration (an empty period is `60s`). For a quota of 3 session starts
  per 1 s and 60,000 tokens per 12 s, set `AICC_PROVIDER_SESSION_LIMIT=3`,
  `AICC_PROVIDER_SESSION_PERIOD=1s`, `AICC_PROVIDER_TOKEN_LIMIT=60000` and
  `AICC_PROVIDER_TOKEN_PERIOD=12s`. `AICC_PROVIDER_SESSION_RPM` and
  `AICC_PROVIDER_TOKEN_RPM` still work and mean the same limit over `60s`: a
  deployment that sets them, or keeps the profile's defaults, needs no change.
  Setting both forms of one limit, a period without its limit, or a period that
  is not a positive duration stops the application at startup with a message
  naming the setting. Empty keeps the profile's default and `0` turns a limit
  off, as before.
- The dialer's provider-hold log lines ("dialer: admission held by the
  provider's quota", "dialer: the provider's quota admits calls again") carry
  `starts`, `startsWaiting`, `tokens`, `sessionLimit`, `sessionPeriod`,
  `tokenLimit` and `tokenPeriod` in place of `startsLastMinute`,
  `tokensLastMinute`, `sessionRpm` and `tokenRpm`: a log query or alert that
  reads the old keys needs the new ones. `starts` counts over the window
  admission judges the session limit by (the session period, or 10 seconds
  when that is shorter) and `tokens` over the token period; both are a minute
  unless a period is set (#644).
- No migration.
- API contract: no change. `make api-breaking BASE=v0.9.0` reports "No changes
  detected": `docs/openapi.json` is the same as v0.9.0's.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image's content is the same as
  v0.9.0's: nothing under `freeswitch/` that goes into it changed, so a switch
  installed natively needs no file copied in and no `reloadxml`.

### Changed

- **Campaign admission paces by each limit's own period** (#644). Session
  starts are judged over the session period, or over 10 seconds when the period
  is shorter, with the limit scaled to it; tokens over the token period. After
  the provider refuses a session for its quota, admission holds for the longer
  period of the limits set, not a fixed minute; it is still a minute when no
  limit is set or the limits are per minute.
- **A campaign call's session start waits for room in the provider's session
  period** (#644). Admission paces the calls it places, but their sessions open
  when callees answer, and callees answer together. When the session period
  already holds its limit of starts, a campaign call's start now waits, in
  order of arrival and at most 2 seconds, for the oldest start to leave it;
  past that it starts as before and the provider decides. The callee hears
  silence meanwhile, as during the provider's own setup. A call that ends while
  it waits counts no start. Every other call (inbound, internal, or an AI
  outbound call placed through the API) is counted and never waits. The wait
  needs a session limit: on qwen and doubao the profile's default is one, so
  it applies without a setting; on openai, grok and the gateway it applies
  once the account's session limit is set. Each campaign start's wait is
  recorded on `aicc_provider_session_start_wait_ms{provider,outcome}`
  (`ROOM`, `BOUND`, `CALL_ENDED`), and a start that waited logs `provider
  session start waited for the session window`.
- The startup line and `aicc doctor` state each limit with its period (`60 per
  60s`), and `aicc_provider_quota_per_minute` publishes each limit scaled to a
  minute (#644).
- A running campaign whose next call waits on one of the dialer's limits no
  longer reads as a stopped campaign: its state now says it is at a
  concurrency or rate limit and continues by itself, in English and Chinese.
  Text only: the `AT_CAPACITY` activity is unchanged (#645).

### Fixed

- In the campaign list's State column, the status word (「运行中」, 「已暂停」)
  no longer breaks one character per line when the text after it wraps: the
  word stays on one line, level with that text's first line (#648).

## v0.9.0 - 2026-11-20

### Upgrade notes

- **An AI call ends after 5 minutes unless its flow asks for less** (#637).
  The new setting `AICC_BOT_MAX_CALL_DURATION` (a Go duration, default `300s`,
  `60s` to `3600s`) is the most a bot serves one call. A flow that leaves
  `maxDurationSec` out now ends its calls after 300 seconds instead of 900
  (or at the setting, when that is shorter), flows already published
  included. A flow can no longer turn the limit off: one already published
  with `maxDurationSec` set to `0`, or above the setting, keeps answering and
  ends its calls at the setting, and publishing such a flow, through the API
  or `aicc flowadd`, is refused with `VALIDATION_FAILED` naming the setting
  and its value. Before upgrading, look for flows that set `maxDurationSec` to
  `0` or above 300: lower the field or leave it out, or raise the setting. The
  shipped flows publish unchanged. A bot's detail page shows a stored `0` as
  the deployment maximum.
- **The switch ends a call that outlasts the deployment's maximum, even when
  the application cannot** (#637). The application's own limit runs in the
  application, and a process that died or a call that got stuck kept the
  line up for good. Now the switch holds a deadline on the customer's channel:
  60 seconds after `AICC_BOT_MAX_CALL_DURATION`, counted from the answer, on
  every AI call, outbound and inbound; `AICC_AGENT_MAX_CALL_DURATION` from the
  call's first queue entry, waiting included, on every call that reaches a
  queue (a later transfer to another queue keeps that deadline); and the same
  from the agent's answer on a click-to-dial. An AI outbound call answered and
  never connected to the bot is hung up after 30 seconds
  (`RECOVERY_ON_TIMER_EXPIRE`, `BOT_FAILED` for a campaign). **Calls with an
  agent are now ended after one hour by default**: if yours run longer, raise
  `AICC_AGENT_MAX_CALL_DURATION` (up to `86400s`) before upgrading. Run the
  switch image of this release with this application; a native switch needs
  this release's `dialplan/aicc.xml`, `scripts/aicc_inbound.lua` and
  `scripts/aicc_queue.lua`, then `reloadxml`. A call so ended that was handed
  to a person or placed by an agent has `hangupCause` `MAX_CALL_DURATION`; one
  the bot kept to the end shows only in the metric and the log below.
- Two settings added: `AICC_BOT_MAX_CALL_DURATION` (above) and
  `AICC_AGENT_MAX_CALL_DURATION` (default `3600s`, `60s` to `86400s`), the
  maximum the switch enforces on the part of a call an agent serves. Neither
  has an off value; a value outside its range, or one that is not a duration,
  stops the application at startup. The application gives both to the switch
  each time it connects to it; a switch it has not reached yet uses the
  defaults.
- **Campaigns are paced by the speech provider's per-minute quota** (#604).
  The vendors limit session starts and tokens per minute, not sessions held at
  once, and on qwen a session refused for its quota looked like any other
  failed call. Campaign admission now holds a call while the provider session
  starts or tokens of the last minute, plus what the legs ringing are expected
  to add, would pass the provider's quota, and for one minute after the
  provider refuses any session, inbound included, for its quota. Inbound calls
  are never held. On qwen (`qwen-audio-3.1-realtime-flash`) and doubao this is
  on with the vendors' documented 60 session starts and 100,000 tokens a
  minute; expect campaigns that used to run into refusals to dial more slowly
  and to show `AT_CAPACITY` while they wait. On openai, grok and the gateway no
  limit is known, so only the one-minute hold after a refusal applies until the
  account's limits are set. A refused session is still `BOT_START_FAILED` on
  the CDR and `BOT_FAILED` for the campaign, and still counts towards the
  provider breaker.
- Two settings added, both empty by default: `AICC_PROVIDER_SESSION_RPM` and
  `AICC_PROVIDER_TOKEN_RPM`. Empty keeps the provider profile's documented
  default for its own model (cleared when `AICC_PROVIDER_MODEL` names another
  model, except on doubao, whose client pins its protocol version), `0` turns
  that limit off, and a positive number replaces it with the account's.
  Anything else stops the application at startup. A qwen deployment in another
  region, on another model or with a raised quota sets them.
- No migration.
- API contract: no schema change. `CDR.hangupCause` now says what it holds,
  `MAX_CALL_DURATION` among the platform's own words (#637). `make
  api-breaking BASE=v0.8.9` reports no breaking change and no warning ("No
  breaking changes to report, but the specs are different"), and `oasdiff
  changelog` against v0.8.9 lists no change: only that field's description
  differs.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image changes in this release
  (#637): `dialplan/aicc.xml` has two new extensions first in the `aicc`
  context, `aicc_max_call_duration_bot` and `aicc_max_call_duration_agent`,
  and `scripts/aicc_inbound.lua` and `scripts/aicc_queue.lua` schedule a
  call's transfer to them; `vars.xml` gains only a comment. A switch installed
  natively is not updated by an image: copy those three files in and run
  `reloadxml`. Until this application has connected to it, the switch uses the
  scripts' defaults, 360 seconds from the answer for a call a bot serves and
  3600 seconds from the first queue entry, so an application of an earlier
  release next to this switch has its inbound AI calls ended at the former,
  whatever their flow says.

### Added

- A leg the switch ended at the deployment's maximum call duration is counted,
  `aicc_call_max_duration_kills_total{side}` (`BOT`, `AGENT`), and logged at
  WARN with its `callId` ("the switch ended a call at the deployment's maximum
  call duration"). A `BOT` one means the application's own ending at the
  flow's time limit did not run (#637).
- A provider session that could not be started is counted by what the
  provider said: `aicc_provider_dial_failures_total{provider,status,reason}`,
  where `status` is the HTTP status of a refused upgrade, `CLOSE_<code>` for a
  socket the provider closed during setup (qwen's quota refusal is
  `CLOSE_1007`), `ERROR_EVENT`, `TIMEOUT` or `NETWORK`, and `reason` is
  `QUOTA_EXCEEDED`, `AUTH_REJECTED` or `OTHER`. The log line of a refusal
  carries the request id of the provider's upgrade response, the handle the
  vendor's support asks for; a session that opened logs it once (#604).
- The tokens each provider response reports are counted:
  `aicc_provider_tokens_total{provider,direction}` (`INPUT`, `OUTPUT`, and
  `UNSPLIT` for the part of a reported total the vendor did not split between
  them). Together with `aicc_provider_sessions_started_total` and the new
  `aicc_provider_quota_per_minute{provider,kind}`, a dashboard can show how
  close a minute runs to the provider's two caps (#604).
- `aicc_dialer_admission_blocked_total` has three new reasons:
  `PROVIDER_SESSION_RATE`, `PROVIDER_TOKEN_RATE` and `PROVIDER_QUOTA_BACKOFF`.
  When a provider sends rate-limit headers on its upgrade response, they are
  logged and published as `aicc_provider_ratelimit_limit` and
  `aicc_provider_ratelimit_remaining`; none of the supported vendors was seen
  sending them (#604).
- `aicc doctor` says which per-minute quota campaigns are paced by and where
  each number came from, the request id and any rate-limit header of its
  probe session, and a refused probe's status and reason, with its own fix for
  a spent quota (#604).

### Fixed

- On the engines that cut the bot by themselves (qwen, grok, doubao, gateway),
  an acknowledgement such as 「好」 that cuts the opening says it again unless
  it fell in the opening's last clause, where it used to be its last sentence:
  an opening of a short greeting and one long sentence carrying the offer and
  its question took a 「好」 early in that sentence for an answer to a question
  the callee had not heard. A comma between digits ("1,000") ends no clause.
  The closing line is unchanged. The same last clause decides, on every
  engine, whether the callee's words began before they had heard the opening,
  so that a call recording their interest is refused (#612), where it used to
  be the last sentence too: words early in that long sentence, such as
  background speech transcribed as 「好吧」, no longer record a `HIGH` lead
  (#598, #633).
- A goodbye the bot says in reply to a tool result now ends the call like any
  other goodbye it says without hanging up. After a refused or a successful
  tool call ("好的，那就不打扰您了，祝您生活愉快！" once a refusal was declined,
  or a goodbye after a message was taken), the caller was left on an open line:
  the 2 s rule after a goodbye heard in full, the rule for a second goodbye in a
  row and the dead-air fallback all treated that goodbye as backed by the tool,
  and the fallback asked the model whether the caller was still there instead.
  Only an ending (a `hangup` or another ending in the same reply, or an ending
  already under way) keeps a goodbye from closing the call. A tool result still
  backs what the reply to it reports: a lookup, transfer or message claim right
  after its tool's result is not asked about again. Such a goodbye is now
  logged and counted as an unbacked `FAREWELL` claim, and appears in the CDR's
  `unbackedClaims`, like any other unhung goodbye (#630).

## v0.8.9 - 2026-11-19

### Upgrade notes

- Migration 00050 runs at startup. It adds `campaign_contacts.retry_at`, the
  time a contact's retry policy gave it, kept apart from the time a calling
  window moved it to. A contact that was already waiting for a retry at the
  upgrade gets its due time at that moment, which is never earlier than its
  policy's: a window changed after the upgrade cannot shorten its interval, and
  at worst it waits for the time it was already due at. A contact never tried
  needs none. It is not an API field.
- No application setting added, removed or changed in default. The number
  lookups use indexes that already exist.
- API contract: additive only. `listCampaignContacts` and
  `listCampaignAttempts` gain an optional `phoneNumber` query parameter (#617).
  `make api-breaking BASE=v0.8.8` reports no breaking change and no warning
  ("No breaking changes to report, but the specs are different"); `oasdiff
  changelog` lists only the two parameters, as
  `new-optional-request-parameter`. The descriptions of `updateCampaign` and
  `resumeCampaign` now say that a changed calling window is applied to the
  contacts already waiting, on a paused campaign from the resume on.
- A changed calling window is now applied to every waiting contact of the
  campaign, the ones already tried included (#616). A window widened after it
  closed makes a running campaign dial again at once, each contact no earlier
  than its retry interval allows; a window changed on a paused campaign takes
  effect when it is resumed. After the upgrade, and after every restart, the
  dialer judges the waiting contacts of every running campaign against the
  calling hours once, so a changed `AICC_OUTBOUND_HOURS` takes effect without
  waiting for the old hours' next opening.
- **Some agreements are confirmed once more, and a refusal records no lead**
  (#612). A tool call that would record a `HIGH` or `MEDIUM` lead is now
  checked against the callee's words before it runs, on every engine and on any
  call whose flow records one (in the demo seed, `campaign_lead_followup`).
  Nothing configures it. It is refused as a conversation, and no lead is
  written, when the callee's words began before they had heard the opening to
  its final sentence (the opening is said again, once per call), when the
  transcript of those words is only a refusal, or, once per caller turn, when
  no transcript of them came in time, it was blank, or the callee had said
  nothing yet; the model is then told to ask the callee to confirm, and its
  next call for the same answer runs. Expect fewer `HIGH` and `MEDIUM` leads
  from callees who refused, and on some calls one more confirming question
  before the lead. Write a flow's opening so that its final sentence is the
  offer or the question an agreement answers: words over an earlier part of it
  never record interest, and in an opening of one sentence that is any word
  before its end. The new counter `aicc_bot_lead_guard_total{reason,provider}`
  counts every judged call by its reason. A mock-provider scenario of your own
  for the isolated e2e stack that records a `HIGH` or `MEDIUM` lead needs a
  `HEAR` step before it; the e2e driver now rejects one without.
- The console's notice for a campaign the provider breaker paused reads
  differently in English and Chinese: it names the realtime model provider's
  quota instead of a failing "voice provider", and asks the operator to lower
  the campaign's maximum concurrent calls or raise the quota before resuming
  (#628). The pause reason `PROVIDER_FAILURE` and the contract are unchanged.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release (unchanged since v0.8.2); its tag moves so that the pair still
  matches.

### Added

- The Leads tab of a campaign has an Export button: it downloads a CSV of
  every lead the tab's filter matches, all pages, built in the browser from
  the same list operation the tab reads, so the contract gains no route. The
  columns are the table's (number, intent, notes, callback status, call) and
  the contact's id, headed by their wire names, with enum values as the API
  writes them, so the file is the same in English and Chinese. It is UTF-8
  with a BOM and RFC 4180 quoting. A number of the campaign's default country
  code is written in national form, without the country code, a Chinese
  landline with its leading 0; a number of another country keeps its
  international form. The number is written as text, so a spreadsheet keeps
  the leading 0, and a note that starts like a formula gets a leading
  apostrophe. The file imports back through Import contacts as the same
  numbers. The button shows progress and can be cancelled; a cancel or a
  failed request saves no file (#618).
- A campaign's contacts, leads and attempts can be searched by phone number.
  `GET /campaigns/{campaignId}/contacts` and
  `GET /campaigns/{campaignId}/attempts` take `phoneNumber`: the number as it
  is dialled in the campaign's own country, without a country code (it is
  completed with the campaign's `defaultCountryCode`, else the deployment's),
  or in E.164; spaces, dashes, dots and brackets are ignored. The match is
  exact, on the whole number: part of a number, such as its last digits, finds
  nothing. It narrows together with the listing's other filters, `total`
  counts what it keeps, and a number held by another campaign is never
  returned. Every call to a number is one request on the attempts listing. A
  value that is not a phone number is `400 VALIDATION_FAILED` with
  `params.field` `phoneNumber`, not an empty list. On the campaign page the
  Contacts, Leads and Attempts tabs have a search box: type the number and
  press Enter. The search is kept in the address with the tab's other filters,
  so Back from a call record and a reload return to it, and it clears with one
  click. On Leads, Export follows the search as it follows the intent (#617).

### Fixed

- A callee who refused the offer is no longer recorded as interested. A tool
  call that would record a `HIGH` or `MEDIUM` lead (a move into a phase that
  declares one, or `record_lead` with one) is now judged before it runs, on
  every engine. It is refused as a conversation, and no lead is written, when
  the callee's words it answers began before they had heard the opening to its
  final sentence (the opening is then said again, once per call), or when the
  transcript of those words is only a refusal ("不要不要", "不需要，谢谢",
  "no thanks"). When that transcript is not in yet the call waits for it, for a
  bounded moment; if none comes, if it is blank, or if the callee has said
  nothing yet, the call is refused once and the bot asks the callee to confirm,
  and its next call for the same answer runs. Over an ending already under way
  only a refusal or an opening not yet heard refuses it. A classification tool
  is judged by the move its value makes, so a decline is never held up. A
  question or any other word is not a refusal, and `leadIntent` keeps its
  meaning when the call runs. Each judged call is
  logged without the callee's words and counted in
  `aicc_bot_lead_guard_total{reason,provider}`. The isolated e2e stack's mock
  provider can now play the callee's words (`HEAR`), and its C01 script hears
  an agreement before it records its lead (#612).
- A campaign whose calling window is widened after it closed dials again at
  once. A window ending at 17:30 and changed to end at 18:00 at 17:35 left the
  campaign waiting for the next morning, because the contacts already tried
  stayed at the old window's opening; only the contacts never tried were moved.
  Every waiting contact is now judged again from the time its retry policy gave
  it: it is due at the first moment the new window allows once its retry
  interval has passed, never earlier, in its own time zone. A contact held by
  the frequency window or the daily dial cap stays held, a contact being dialled
  is left to its call, and `nextDialAt` and `activity` follow on the dialer's
  next pass, without a restart. A window changed while the campaign is paused
  takes effect when it is resumed, which it did not before, and a change of
  `AICC_OUTBOUND_HOURS` when the application restarts. A window sent again in
  another order is no change (#616).

### Changed

- A campaign the provider breaker paused no longer says the "voice provider is
  failing", which operators read as the phone line. The console now says the
  realtime model provider's quota is reached, or it is unavailable, and that the
  usual cause is its per-minute quota (tokens or connections), which clears
  within a minute; an invalid API key or a network fault does the same. It asks
  the operator to lower the campaign's maximum concurrent calls or raise the
  quota before resuming. Text only, in English and Chinese: the
  `PROVIDER_FAILURE` pause reason is unchanged (#628).

## v0.8.8 - 2026-11-18

### Upgrade notes

- No migration, and no application setting added, removed or changed in
  default. The comment on `AICC_OUTBOUND_RING_TIMEOUT` in `.env.example` now
  says that it is only the default of a call placed without a ring timeout of
  its own; a campaign's calls ring for the campaign's `ringTimeoutSec`, as they
  already did (#613).
- API contract: wording only. The description of the CDR `tech` object names
  its new `endedBy` key and the 487 status (`tech` is an open object, so the
  schema gains no property), and the two descriptions of a campaign's
  `ringTimeoutSec` say that every call of the campaign rings for that value
  (#613). `make api-breaking BASE=v0.8.7` reports no breaking change and no
  warning.
- A campaign on a carrier that ends a ringing, unanswered call with a 487 of
  its own now records those attempts as `NO_ANSWER`, where they were
  `TRANSIENT`: they count against `maxAttempts`, and a run of them no longer
  pauses the campaign (see Fixed, #613). Nothing needs to be configured.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release (unchanged since v0.8.2); its tag moves so that the pair still
  matches.

### Added

- The CDR `tech` of a call placed to an outside number gains `endedBy`: `PEER`
  when the far end ended the carrier-facing leg, `PLATFORM` when this platform
  did (its ring timeout's CANCEL, for example), absent when the switch did not
  say. The log line of an AI outbound or click-to-dial placement carries
  `ringTimeoutSec`, the ring timeout the call was placed with. `.env.example`,
  `deploy/carrier.md` and the contract now say what was already so: a
  campaign's calls always ring for the campaign's `ringTimeoutSec`, and
  `AICC_OUTBOUND_RING_TIMEOUT` is only the default of a call placed without a
  ring timeout of its own (#613).

### Fixed

- On qwen, the session's own transcriber is told the call's language. It was
  left to guess the language of each utterance, and a lone 「嗯」 on a zh call
  came back in Korean, so the acknowledgement list missed it and the CDR
  transcript was in the wrong language. The opening session configuration now
  names the language, with no model, since the vendor's default transcriber
  varies per session (#602). The language makes such a transcript less likely,
  not impossible.
- A campaign's page keeps its open tab, the tab's filter and its page in the
  address. Going back from a call opened on Leads or Attempts landed on
  Contacts with the filter and page reset; Back, a reload and a shared link
  now return to the same tab, filter and page. Moving between tabs adds no
  history entries, so one Back still leaves the campaign (#606).
- On the engines that cut the bot by themselves (qwen, grok, doubao, gateway),
  a run of different acknowledgements said over the bot, such as 「嗯，可以」,
  「对，是的」 or "yeah, okay", now counts as an acknowledgement, as a single
  「嗯」 already did: it can no longer move the flow, and over a closing line
  that already counts as said it ends the call instead of being answered. A
  model had taken such words for agreement and moved a call to its terminal
  phase. Up to four phrases count, with or without punctuation between them; a
  question mark or any other word makes it words. A caller who meant yes this
  way is asked again. On `openai`, where speech over the bot is held, such a
  run is still answered as words (#607). An acknowledgement followed by a
  cut-off word (「嗯，你。」) is still words (#600).
- On the engines that cut the bot by themselves (qwen, grok, doubao, gateway),
  speech that cuts the opening line can no longer move the call when the
  engine's transcriber writes nothing for it, or nothing in time. Such words
  were taken for an answer: on a call that listens first, a 「好」 said over the
  start of the opening, before its offer was heard, let the model record
  agreement and move the call to its terminal phase, and the call's transcript
  kept no trace of the words. A tool that would move the call is now refused
  and the opening is said again from its start, as for a greeting over it.
  An acknowledgement such as 「好」 that cuts the opening is treated the same
  way: the tool is refused as before, and now the opening is also said again
  instead of leaving the model to carry on without the offer, unless the
  acknowledgement fell in the opening's last sentence. Once the opening has
  been said again, such words are judged as before. The log now notes a blank
  transcript of words that cut the bot, and what was decided whenever a tool
  that could move the call answers a cut (#610).
- A campaign call that the far end ends with a SIP 487 of its own after the
  customer's phone rang is now `NO_ANSWER`, retried by `maxAttempts` like any
  unanswered call, instead of `TRANSIENT`. Some networks end an unanswered call
  this way before the campaign's ring timeout is reached, so the application
  never cancels it; the switch sends no CANCEL and reports the call as
  `ORIGINATOR_CANCEL`. It used to be treated as a system failure: retried
  within minutes without using up an attempt, and enough of them in a row
  paused the campaign as a trunk outage. A 487 with no ringing before it stays
  `TRANSIENT`. The warning logged for a hangup cause the outcome table does not
  know now names the call (`callId`) and carries the far end's SIP status,
  whether the leg rang and which side ended it (#613).

## v0.8.7 - 2026-11-17

### Upgrade notes

- **The daily dial cap is on after upgrading.** `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY`
  defaults to 3: the 4th dial of a local day to one number is not sent, whichever
  campaign or call it would have come from. `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY=0`
  turns it off; the range is 0 to 100. A development setup that dials one phone
  repeatedly needs `0` in its `.env`, as it does for the frequency window.
- Migration 00049 runs at startup. It adds `campaign_contacts.is_daily_cap_held`
  (false for every existing contact), `cdrs.to_number_e164` (NULL for every
  existing call) and two indexes. Ad-hoc dials made before the upgrade are not
  counted toward the cap, because their canonical callee is not backfilled;
  campaign attempts are counted from their first.
- API contract: additive only. The new `activity` value `WAITING_DAILY_CAP`; a
  client that switches over that enum must handle it. `ringSec` on a call placed
  to an outside number changes meaning (see Changed), and the CDR `tech` of such
  a call gains `sipStatus` and `ringStartedAt`.
  `make api-breaking BASE=v0.8.6` reports no breaking change, only 8
  `response-property-enum-value-added` warnings from that value.
- A flow can set the new `global.isCallerFirst`; a flow that does not is
  unchanged. The seeded `campaign_lead_followup` flow sets it.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release (unchanged since v0.8.2); its tag moves so that the pair still
  matches.

### Added

- A callee's pickup greeting ("喂", "你好", "hello?") no longer derails the
  opening line, on every AI call that has one (outbound and inbound, no flow
  field needed). Where the engine lets the client hold speech over the bot's
  audio (openai), a greeting over the opening is declined like a one-word
  acknowledgement and the opening plays on. Where the engine cuts by itself
  (qwen, grok, doubao, gateway), a tool call the model makes in answer to the
  greeting is refused as a conversation instead of moving the flow, the model's
  reply to the greeting is not played, and the opening is said again once from
  its start. It is not said again when the flow has left its entry phase or an
  ending is under way. The opening stays owed after a cut until it has been said
  again or the caller has been answered, so a greeting that arrives after the model
  already replied to its first word is still recognised. Said anywhere else, a
  greeting is still words (#594).
- `global.isCallerFirst` in a flow: on a call the platform places to a customer,
  the bot listens before it speaks. The opening line is generated while the
  callee greets and is played once their own greeting ("hello?") has ended, or a
  fixed wait after the answer has passed with nothing said, so the bot no longer
  starts its line over the callee's first word and does not make them wait for
  it to be generated. Nothing the callee says reaches the model until a short
  grace after the line is released, so the second word of "hello... who is
  this?" does not cut it. Inbound and internal calls ignore the field, and a
  flow without it opens as before. The flow editor shows it in the runtime
  panel. New metric
  `aicc_bot_caller_first_wait_ms` (by `outcome`) and a `caller-first wait ended`
  log line, a `caller-first grace ended` line and a line saying how long the
  opening was held; the call's `aicc_bot_first_audio_ms` is measured when the
  caller can hear the line, so it includes the wait on a flow that sets it (#594).
  The seeded `campaign_lead_followup` flow sets it, so a campaign call from the
  demo seed waits for the callee's greeting, and for up to two seconds when
  nothing is said, before its opening line. The
  end-to-end suite has a case for it (`make e2e-callerfirst`).
- A deployment-wide cap on dials per number per day
  (`AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY`, default 3, `0` off). A day is the
  contact's local calendar day, in its own time zone or else the campaign's. What
  counts: every campaign attempt that was placed, from any campaign and
  including a no-answer, a retry after a system failure and an attempt still in
  flight, and every ad-hoc outbound call to the number; a number skipped for
  the do-not-call list or refused as invalid does not count. A campaign contact
  whose number has reached the cap is not dialled: it waits for the start of its
  calling window on the next local day and spends neither an attempt nor a
  system retry. The campaign's `activity` is `WAITING_DAILY_CAP`, with
  `nextDialAt` the time it is released. A number on the list of test numbers is
  not held by the cap, as it is not by the frequency window, and adding a number
  lifts a hold already in place; the carrier's own limit still applies to it, so
  on a line that refuses the 4th call of the day a test number's 4th dial is sent
  and refused. There is no per-campaign setting: the cap belongs to the carrier
  line (`deploy/carrier.md`) (#577).

### Fixed

- After a restart, a customer no longer answers an AI outbound call into
  silence. A call whose channel the switch created only after the application
  came back, with nothing remembering it, was left parked with nothing to bridge
  it, so the customer heard nothing until they hung up. Such a call is now ended
  the moment it appears, as a call that arrives after its placement was recorded
  as failed already was. A call the restarted application found ringing is
  still picked up and bridged as before (#573).
- A campaign call that the carrier itself ends with a SIP 408 after the
  customer's phone rang is now `NO_ANSWER`, retried by `maxAttempts` like any
  unanswered call, instead of `TRANSIENT`. It used to be treated as a system
  failure: retried within minutes without using up an attempt, and enough of
  them in a row paused the campaign as a trunk outage. A 408 with no ringing
  before it, and a leg our own recovery ended, stay `TRANSIENT` (#576).

### Changed

- `ringSec` on a call placed to an outside number now counts from the first
  180 or 183 on the dialled leg, not from the leg's creation: to its answer
  when it answered, to its release when it did not, and 0 when the leg never
  rang. An unanswered outbound call used to report 0. This changes `ringSec` on
  placed calls in the API and in the CDR webhook; inbound and internal calls
  keep their definition. The CDR `tech` of such a call gains `sipStatus` (the
  SIP status the far end ended the leg with, when the switch reported one) and
  `ringStartedAt` (when the leg first rang, when it did).

## v0.8.6 - 2026-11-16

### Upgrade notes

- Migration 00048 runs at startup. It creates the `test_numbers` table and adds
  two boolean columns with a constant default of false,
  `campaign_attempts.is_test_number` and `campaign_contacts.is_frequency_held`.
  Existing rows are not rewritten or changed: every attempt made so far was to
  a number that was not on a list, and no contact is marked as held.
- API contract: additive only. New operations `GET` / `POST /test-numbers` and
  `DELETE /test-numbers/{number}` (scopes `testnumbers:read` and
  `testnumbers:write`, granted to supervisors and administrators), the
  `isTestNumber` filter on the attempt and contact listings and the outcome
  summary, `isTestNumber` on an attempt, `frequencyHoldEndsAt` on a contact, and
  the new enum values `WAITING_FREQUENCY` (campaign `activity`) and
  `TEST_NUMBER_LIMIT_REACHED` (error code). A client that switches over those
  enums must handle the new values. An API key that should reach the new
  routes needs the new scopes.
  `make api-breaking BASE=v0.8.5` reports no breaking change, only 557
  `response-property-enum-value-added` warnings from those two values.
- **Behaviour change for integrators.** The `prefix` search of
  `GET /dnc-numbers` now reads digits without `+` or `00` in the deployment's
  default country code (`138` searches `+86138` with code 86; it used to search
  `+138`), and a prefix that is not a number is refused `422 VALIDATION_FAILED`
  where it used to be accepted and match nothing.
- No application setting is added, removed or changed in default. The comment
  on `AICC_CAMPAIGN_FREQUENCY_WINDOW` in `.env.example` now mentions the list
  of test numbers.
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release (unchanged since v0.8.2); its tag moves so that the pair still
  matches.

### Changed

- The `prefix` search of the do-not-call list (`GET /dnc-numbers`) reads digits
  without `+` or `00` in the deployment's default country code, as the add form
  reads a number: with code 86, `138` searches `+86138` (it used to search
  `+138` and find nothing). Spaces, dashes and brackets are ignored, a leading
  trunk `0` is dropped, and a prefix that is not a number is refused
  `422 VALIDATION_FAILED` (#578).

### Added

- A list of test numbers, for teams that test campaigns on their own phones.
  The cross-campaign frequency window no longer holds a listed number back, so
  a new campaign on the same few internal numbers dials them at once instead of
  a day later. Nothing else changes for a listed number: the do-not-call list,
  calling windows and `AICC_OUTBOUND_HOURS` still apply, and a number being
  dialled is still skipped. `GET` / `POST /test-numbers` and
  `DELETE /test-numbers/{number}` (scopes `testnumbers:read` and
  `testnumbers:write`, granted to supervisors and administrators, audited) take
  a number in any spelling, as the do-not-call list does. Every entry gives up
  a protection that exists for customers, so the list holds at most 100
  numbers (`409 TEST_NUMBER_LIMIT_REACHED`). Adding a number makes the contacts
  that were waiting out the window for it due at once. The list's `prefix`
  search reads a number as an added one is: digits without `+` or `00` are
  national in the default country code, so `138` finds `+8613800138000`. The
  exemption is this platform's alone: a carrier line's own per-callee limits
  still apply unless the carrier exempts the number too (#578).
- A campaign says why it waits. `activity` is `WAITING_FREQUENCY` (with
  `nextDialAt`) when the first pending contact is held by another campaign's
  call, instead of `WAITING_RETRY`, which read as if the campaign had tried;
  a contact carries `frequencyHoldEndsAt` while it is held.
- An attempt records whether its number was a test number when it was placed
  (`isTestNumber`; delisting later does not change it). `isTestNumber` is a
  filter on the attempt and contact listings and on the outcome summary, so a
  summary can leave test calls out and still equal the filtered listings
  (#578).

### Fixed

- A lead the bot records is no longer lost when its call's campaign attempt was
  finished early. After a restart that closed an attempt as unknown, or after a
  placement was recorded as failed, a slow channel could still ring and be
  answered. The bot then talked to the customer, but `record_lead` was refused:
  a do-not-call request said aloud never reached the do-not-call list, a HIGH
  lead filed no callback, and the contact kept no lead intent. A lead is now
  accepted until the call has its real record, and that record applies it once
  (#559).
- The end-to-end suite for outbound calls (`deploy/e2e/`): the callee
  simulator schedules its 180/183 and 200 responses on its monotonic clock, not
  on a wall-clock stamp of a VM whose clock is stepped, and case C10 reads the
  skipped attempt by its outcome (`DNC_SKIPPED`/`NUMBER_ON_DNC`) instead of
  comparing two wall-clock stamps. No bound changed. `deploy/e2e/README.md`
  says which clock each check reads (#565).

## v0.8.5 - 2026-11-14

### Upgrade notes

- The built-in `hangup` now takes a required argument, `reason`:
  `CALLER_GOODBYE`, `CALLER_DECLINED_MORE_HELP`, `CALLER_ASKED_TO_END` or
  `FLOW_INSTRUCTED`. A flow whose instructions order a hangup for the flow's
  own reasons (a wrong party, a do-not-call request, a refusal to talk) should
  say "call hangup with reason FLOW_INSTRUCTED", as the shipped flows now do,
  and must declare the phase (next note). Flow simulator scenarios: a `hangup`
  step gives the reason in `args`
  (`{"call": "hangup", "args": {"reason": "CALLER_GOODBYE"}}`); one without it
  now fails unless the step expects the refusal (`"isRefused": true`) (#484).
- **Breaking for stored flows.** `hangup` accepts the reason `FLOW_INSTRUCTED`
  only in a phase that declares `"isFlowHangupAllowed": true`. In any other
  phase such a hangup is refused and the call goes on. A phase that orders a
  `FLOW_INSTRUCTED` hangup, in its instruction or through a global rule, must
  now declare the field, or the hangup is refused; there is no compatibility
  default. Stored and published flows are not changed for you: add the field to
  those phases, save and publish again. The shipped flows declare it
  (`campaign_lead_followup` `talk`, `early_collections` `greet` and `remind`,
  `plan_change` `need_transfer`), but a deployment that seeded them earlier
  keeps its stored copies until it does the same. The field is refused on a
  terminal phase. A simulator scenario whose `hangup` step gives
  `FLOW_INSTRUCTED` in a phase without the field now fails unless the step
  expects the refusal (#553).
- No migration. API contract: additive only, an operation and query
  parameters (see Added and Fixed); `make api-breaking BASE=v0.8.3` reports
  no breaking change (#476, #567).
- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release; its tag moves so that the pair still matches. No application
  setting is added, removed or changed in default.

### Changed

- A `hangup` the bot makes in a reply that has already started answering the
  caller is refused: the answer keeps playing, the call goes on, and the bot
  is told not to say the answer again. A refusal made while the answer is
  being heard does not ask the model for another turn: the caller speaks next,
  and if they stay silent after an answer that did not end in a question, the
  first dead-air prompt asks only whether they need anything else instead of
  repeating the current question. The silence is counted as any other (#555).
  The guard judges only the bot's own words, refuses once per caller turn,
  cannot judge a `hangup` that arrives before the reply's first words (that
  case is logged, and counted, see below), and leaves a real goodbye alone
  ("No, that's all, bye" still ends the call, with the closing line heard). A
  `hangup` without a valid `reason` is refused as well and changes nothing. The
  reason is written to the log and, for a call the bot hung up, to the CDR's
  `userData.botReason` (not on a call an agent placed to a bot number, whose
  record the agent's side writes). The tool's description, the platform's
  standing rules and the shipped flows now say when to hang up (the caller said
  goodbye, asked to end the call, or declined more help after being asked)
  rather than to hang up as soon as the caller seems to want to finish. The
  description and `novanet_support` also count a caller who says they have the
  wrong number as asking to end the call (`CALLER_ASKED_TO_END`) (#484).
- A caller who says at the greeting that the call is a mistake (the wrong
  number, a call they did not mean to make, someone else they were looking
  for) now has a sentence of its own in the `hangup` description, stated as
  the caller's intent rather than a list of phrasings: end the call at once
  with `CALLER_ASKED_TO_END`, saying nothing first, without reassuring the
  caller or asking again how the bot can help. The description's rule against
  hanging up in reply to a question now says a question the caller asked, and
  a caller who only asks whether they have the right number is answered.
  `novanet_support` opens its greeting phase with the case, and every shipped
  flow that answers inbound calls names it next to `hangup`; a flow of your own
  can do the same (`docs/flow-authoring.md` 5.3). Flow simulator scenarios can
  check the reason of the last hangup that succeeded (`expect.hangupReason`)
  (#554).
- A `hangup` whose reason is `FLOW_INSTRUCTED` is refused in a phase that does
  not declare `isFlowHangupAllowed` (see Upgrade notes): the bot is told the
  flow orders no ending there and to end the call only when the caller says
  goodbye, declines more help or asks to end it. A bot that answered a
  caller's question with a bare hangup and that reason ended the call on the
  question; it now goes on. A `hangup` from a reply that had said nothing
  before it, which the answer guard cannot judge, is counted in the new metric
  `aicc_bot_wordless_hangups_total{reason,caller_turn,provider}`: `caller_turn`
  is `QUESTION` when the caller's last words ended in a question, `OTHER` when
  they did not, `UNKNOWN` when the call ended before they were transcribed,
  with one `wordless hangup counted` log line each. The count changes nothing
  about the call. On doubao every hangup is counted, since its tool call is a
  turn of its own (#553).

### Added

- A campaign's outcome summary, `GET /campaigns/{campaignId}/outcome-summary`
  (`campaigns:read`): finished attempts by outcome, contacts by the outcome of
  their last call and by lead intent, opt-outs split into the customers who
  asked on the call and the numbers skipped because they were already on the
  do-not-call list, and the callbacks the campaign's HIGH leads filed by status
  (open, claimed, done, dismissed). Every outcome, intent and status is listed,
  zero included. The counts are read from the stored records each time, so a
  revised call record moves its call from one count to another once, and each
  count is the total of the matching listing; for that,
  `GET /campaigns/{campaignId}/contacts` gains a `lastOutcome` filter. The
  campaign page shows the summary on a new Outcomes tab, in English and
  Chinese (#476, from the compliance plan in #468; thanks
  @siyingchao007-maker).

### Fixed

- The CDR pages show a call the platform placed (an AI outbound or campaign
  call) from the line it went out on to the customer it rang. They showed the
  line as both the caller and the number dialed, so the customer's number
  appeared nowhere. The list's columns are now From and To (the DID column
  always repeated one end and is gone), the detail page is titled from → to
  with the DID as a fact of its own, and the number filter on the CDR list and
  on My Calls matches either end. `GET /cdrs` and `GET /cdrs/mine` take a new
  `number` parameter that matches a substring of either end; `fromNumber`
  keeps its meaning. The stored records, the CDR API and the CDR webhook were
  already right (#567).
- A tool call made in a turn the bot has already decided to cancel no longer
  reaches the flow, on the Realtime engines (openai, grok, qwen, gateway). When a
  slot tool moved the call into a phase with a mid-call line and the phase's
  instruction invited `hangup`, the turn the tool's result owed could call
  `hangup` in the moment before the line's cancel reached it, and the call
  ended or moved before the line was said. The same moment is open after a
  barge-in or a keypress cancel. Now a call finished after the cancel was
  decided is neither handed out nor left in the conversation: its item is
  deleted when the turn ends, even if the provider finished the turn first and
  refused the cancel. Calls made before the cancel are answered as usual, and a
  stalled response's late call is handled as before. (#357)
- The end-to-end suite for outbound calls (`deploy/e2e/`) no longer reads a
  duration or an order from two wall-clock stamps of a VM whose clock is
  stepped: the campaign and capacity checks take them from the callee
  simulator's and the driver's monotonic clocks, with no bound changed, and
  the listing check now waits on what it has read instead of on a timestamp.
  `deploy/e2e/README.md` says which clock each check reads (#515).

## v0.8.3 - 2026-11-12

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release; its tag moves so that the pair still matches.
- No migration, and no application setting removed or changed in default. Two
  settings are added, both off by default: `AICC_BOT_ECHO_SUPPRESS` and
  `AICC_BOT_ECHO_DUMP_DIR`; `.env.example` describes both. The server refuses
  to start when `AICC_BOT_ECHO_DUMP_DIR` is set to a relative path (#539).
- With `AICC_PROVIDER=openai`, a one-word acknowledgement no longer interrupts
  the bot and a real interruption waits for its first words to be recognised.
  There is no setting for it (#403, see Changed).
- API contract: wording only. The description of `callbackId` on `POST /calls`
  now says that the callback's last attempt is noted once the call is placed
  (`201`) or its placement is unconfirmed (`202`), and not for a refusal or an
  `isDuplicate` retry (#478). `make api-breaking BASE=v0.8.2` reports no
  breaking change.
- Building from source needs Go 1.27.4 or later (#545).

### Changed

- A one-word acknowledgement ("嗯", "mm-hmm") said over the bot no longer takes
  the floor on `openai`: the bot keeps talking, the words stay in the
  transcript and the model does not answer them. A real interruption now waits
  for its first words to be recognised before the bot stops. The other engines
  cut by themselves and cannot be told not to, so there the bot is still
  interrupted, but an acknowledgement can no longer move the flow, and over a
  closing line that already counts as said it ends the call instead of being
  answered (#403).
- Go 1.27.4, for a reported vulnerability in `net/http` (GO-2026-6859), which
  serves the API, the event stream and the web app and carries the provider
  and webhook clients. The fix reaches a deployment through the rebuilt
  images. Building from source needs Go 1.27.4 or later (#545).

### Added

- Every AI call now measures whether the bot's own voice comes back on the
  uplink (speakerphone without echo cancellation, line echo). Nothing is
  cancelled and no audio changes. The RTP send loop reports what it put on
  the wire, which is compared with what the uplink clock fed the provider:
  the call-end log gets an `ai echo measurement` line (echo found or not, its
  delay and return loss with the range the estimates saw, how many estimates
  ran, how many found an echo and how long the final agreeing run was), and
  the lines `the caller took the floor back` and `the provider took the floor
  back` get, for a speech interruption, a verdict from the waveform: the last
  600 ms of uplink correlated with what the bot sent over delays of 0 to
  1000 ms. They carry `isEchoLikely` when there is a verdict (left out when
  it is unknown) and the peak it was taken from (`echoCorrelation`,
  `echoSecondCorrelation`, `echoLagMs`, `echoUplinkLevelDb`). New
  metrics: `aicc_bot_echo_delay_ms`, `aicc_bot_echo_return_loss_db`,
  `aicc_bot_echo_calls_total` (FOUND, NOT_FOUND, UNMEASURED) and
  `aicc_bot_speech_interruptions_total` (by `verdict`: ECHO, NOT_ECHO,
  UNKNOWN). It is the evidence for deciding whether echo cancellation is
  needed and where (#539).
- `AICC_BOT_ECHO_DUMP_DIR`, a development aid and off by default: an absolute
  directory that receives each AI call's two signals as a time-aligned stereo
  8 kHz WAV named by call id (left: what the bot sent, right: the uplink as
  clocked), for studying echo offline. The files hold call audio (#539).
- `AICC_BOT_ECHO_SUPPRESS`, off by default: keeps the bot's own voice coming
  back on an AI call's uplink out of what the provider hears, so its turn
  detection no longer takes the bot for the caller and cuts it off. Every
  20 ms of uplink is compared with what the bot sent; a slot holding nothing
  louder than the echo the call has been learned to return reaches the
  provider as silence, and a caller louder than that opens it again after a
  slot or two. The echo measurement, its interruption verdicts and
  `AICC_BOT_ECHO_DUMP_DIR` still see the uplink unchanged, and with the
  setting off the provider gets exactly the audio it got before. Costs while
  the bot is speaking: on a call with echo a caller is heard only when at
  least 6 dB louder than the echo itself, so one speaking at about the echo's
  level (typically a speakerphone at full volume) cannot interrupt the bot and
  is heard only between its lines; a caller much quieter than the bot is not
  heard until it stops; the first 20-40 ms of a caller talking over it are
  lost; a callee greeting over the bot's first line on a call with echo may
  not be heard; and a leak louder than the bot at the start of a line can still
  get through the first time.
  It does not help when what comes back is not the bot's own waveform. The
  call-end line `ai echo suppression` reports what it did; new metrics:
  `aicc_bot_echo_suppression_calls_total` (by `state`: OFF, IDLE, ENGAGED,
  FAILED), `aicc_bot_echo_suppressed_frames_total` and
  `aicc_bot_echo_gate_openings_total` (#539).

### Fixed

- Redialling a callback when the call is refused before anything rings (a
  number on the do-not-call list, a number that cannot be dialled, a switch
  still starting up or unreachable) no longer leaves an attempt that never
  happened on the callback. Until now the attempt was written before the dial,
  so the refused redial replaced the previous attempt's call, time and outcome
  with one that no CDR would ever settle, and other screens were not told. The
  claim is now checked first and the attempt written only once the call is
  placed, or its placement is unconfirmed (`202`), which keeps its note
  because the phone may still ring. A retry answering `isDuplicate` no longer
  writes the attempt again either, so it can no longer clear an outcome the
  call's CDR already gave it or put an older call back over a newer one. A
  call that has already ended when its attempt is written gets its outcome at
  once. A claim lost while the call is being placed leaves the callback alone
  and the call is answered as placed. The `createCall` contract says so on
  `callbackId` (wording only). (#478)

## v0.8.2 - 2026-11-10

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. This time the switch image changes too: it
  carries a new script, `aicc_spool.lua`. With S3 recording storage and a
  spool, a v0.8.2 application next to an older switch image keeps every spool
  copy on disk, logs the ERROR "recording spool check failed" at every connect
  to the switch, and `aicc doctor` fails `recording_spool` with
  `RECORDING_SPOOL_NOT_CLEARABLE`. A natively installed switch needs
  `freeswitch/scripts/aicc_spool.lua` copied into its script directory. The
  filesystem backend and S3 without a spool are not affected (#534).
- No migration, no application setting added, removed or changed in default,
  and no change to the API contract.
- The bundled compose stack now takes `AICC_RECORDING_BACKEND` from `.env`;
  until now it forced `FS` whatever `.env` said. A `.env` that already sets
  `AICC_RECORDING_BACKEND=S3` therefore switches the stack to S3 storage with
  this upgrade: check its `AICC_S3_*` lines first, or remove the line to keep
  the filesystem backend. Without the line nothing changes (#534).
- Spool copies of booked recordings that earlier releases left behind are
  removed by the minute sweep once `recording_spool` passes (#534).

### Added

- `deploy/carrier.md` documents a called-number prefix: a trunk that routes
  only when the called number carries a carrier-assigned prefix such as
  `a1b2cc` gets it from the gateway's `destination-prefix` parameter, outbound
  only, while `AICC_OUTBOUND_ENDPOINT` and the dialplan's bridge stay without
  it. The prefix then exists only on the SIP wire; the API, the events, the CDR,
  the webhook and contact matching keep the plain number. The end-to-end
  environment dials every call through a prefixed gateway and its smoke test
  fails when the prefix reaches a CDR, a webhook or an event. No application
  change, no setting, no change to the API contract. (#531)

### Fixed

- S3 recording storage with a spool no longer leaves every spool copy behind.
  The switch creates the dated spool directories with a mode the application
  cannot unlink in, so removing a booked recording failed with "permission
  denied" and the volume grew with every call. The application now asks the
  switch to remove its own copy (a new script in the switch image,
  `aicc_spool.lua`, run through `lua`); the application's mount stays
  read-only and the switch itself is unchanged. Upgrade both images together:
  a switch without the script keeps the old behaviour and the log says so.
  At every connect the application has the switch write and remove a probe
  file in the spool and logs one ERROR, "recording spool check failed", if it
  cannot; `aicc doctor` has a new check, `recording_spool`
  (`RECORDING_SPOOL_NOT_CLEARABLE`, `RECORDING_SPOOL_NOT_SHARED`). The bundled
  compose file now honours `AICC_RECORDING_BACKEND` from `.env` instead of
  forcing `FS`. (#534)

## v0.8.1 - 2026-11-10

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release; its tag moves so that the pair still matches.
- No migration, no application setting added, removed or changed in default,
  and no change to the API contract. Building from a checkout on the
  mainland-China network now also takes `NPM_REGISTRY` (`deploy/.env.example`).
- S3 recording storage. A deployment with `AICC_RECORDING_BACKEND=S3` and a
  spool directory (`AICC_RECORDING_DIR`) now uploads each recording as one
  signed PUT, and its store must accept that and serve GET, HEAD and DELETE.
  At start the application uploads, reads back and deletes a probe under
  `_aicc/selfcheck/`; a store or credential that refuses any of the three
  (including a key that may not delete) is logged as an ERROR, "recording
  storage self-check failed: recordings will not be stored", and calls still
  work. `aicc doctor` has a new check, `recording_storage`, which fails with
  `RECORDING_UPLOAD_FAILED`; it is the only check that writes, and it removes
  what it wrote. See Recordings in `deploy/README.md` (#520).
- Spool files now stay until the recording is booked, and the application
  retries them every minute. A file left in the spool is a recording that could
  not be booked: leave it in place. New metrics:
  `aicc_recording_ingest_failures_total{reason}` and
  `aicc_recording_spool_unbooked` (#519).

### Added

- A flow phase can declare `"isCallerNext": true`: the caller speaks next. A
  slot tool the model calls in a response that already answered the caller, in
  a batch that ends in such a phase, now has its result sent without asking
  the model for another turn, so a question answered from a fact list and
  recorded in the same response is no longer followed by a second turn that
  has nothing to say. It applies to a batch whose tools are all slot tools
  that succeeded, with no closing line owed and no ending armed; every other
  case, and every flow that does not declare the field, keeps the follow-up
  turn as before. Load rejects the field on a terminal phase and on a phase
  with an `announce`. It works on the OpenAI-protocol engines (openai, grok,
  qwen, gateway) and has no effect on doubao. The pattern is in
  `docs/flow-authoring.md` section 4.5. (#387)

### Fixed

- With the S3 recording backend, an S3-compatible store reached over plain HTTP
  (`AICC_S3_SSL=false`) could refuse every recording upload with "Aws
  MultiChunkedEncoding is not supported.", so no recording was ever stored
  while startup and the bucket check looked healthy. The upload was an
  `aws-chunked` streaming request over HTTP and a different request over
  HTTPS, depending on the client library's default. A recording is now
  uploaded as one PUT signed with the file's SHA-256, the same on HTTP and
  HTTPS and at every size, with no multipart upload. A spool deployment also
  checks this at start: the application uploads, reads back and deletes a
  small probe object under `_aicc/selfcheck/` and logs an ERROR saying
  recordings will not be stored if the store refuses it (calls still work),
  and the new `aicc doctor` check `recording_storage` fails with
  `RECORDING_UPLOAD_FAILED`. The store must accept a signed single PUT and
  serve GET, HEAD and DELETE; see Recordings in `deploy/README.md`. (#520)
- A recording whose upload or booking failed was lost without a word: the
  failure was logged as if the call had simply not been recorded, nothing tried
  again, and with an S3 store the local copy was deleted as soon as it was
  uploaded, so a database error right after left audio in the bucket that no
  call listed. A call that started recording and cannot be ingested is now an
  ERROR in the log ("recording not ingested") and is counted in
  `aicc_recording_ingest_failures_total{reason}`. The local copy is removed only
  after the recording is booked, and the application goes through the spool
  every minute, booking every recording older than five minutes that has no row
  (retries back off from one minute to an hour, ten attempts per file until the
  next restart). A file that still cannot be booked stays in the spool and in
  `aicc_recording_spool_unbooked`. Calls that were never recorded stay quiet.
  (#519)
- Building the application image, or installing the web dependencies, downloaded
  every npm package from a mainland-China registry mirror wherever it ran, so a
  slow or failing mirror stalled or failed builds elsewhere. They now come from
  the npm registry, and `NPM_REGISTRY` opts into a mirror the way `GOPROXY`
  does. (#525)

## v0.8.0 - 2026-11-10

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image changed in this release:
  its RTP range is now 20000-25999 (it was 16384-16584) and the image exposes
  that range (#417, #450); the `internal-ipv6` and `external-ipv6` SIP profiles
  are no longer shipped (#422); and it carries the product's own "bot
  unavailable" prompts, `sounds/aicc/<zh|en>/bot-unavailable.wav`, which
  `aicc_inbound.lua` plays when the bot cannot take a call. They ship even
  with `SOUNDS=none`, and an image build fails if they are missing (#485). A
  switch installed natively is not updated by an image: copy the two prompt
  files in once (`docs/dev-stack.md`) and keep its RTP range clear of the
  bot's.
- The application adds one migration, 00047, which runs at startup. It creates
  the function `enforce_call_id_is_uuidv7()` with a before-insert and a
  before-update-of-`call_id` trigger on each of `cdrs` and `campaign_attempts`,
  and adds the check `ck_campaigns_id_uuidv7` (`NOT VALID`, as every campaign
  id was already a v7) on `campaigns`. No row is rewritten: rows written by
  earlier versions keep their v4 call ids and stay updatable, and a new row
  whose call id is not a v7 is refused. Rolling it back drops the triggers, the
  function and the check and loses no data; the database then accepts any call
  id again (#400). A call still in progress across the upgrade, whose v4 id the
  previous version minted, has its CDR refused, so upgrade between calls.
- Settings. Removed: `AICC_BOT_ADVERTISE_IP`; a deployment that still sets it
  starts and logs one warning that it is ignored (#349). Changed defaults:
  `AICC_BOT_RTP_PORT_LOW` and `AICC_BOT_RTP_PORT_HIGH` are now 26000 and 29999
  (they were 40000 and 40999; the Linux overlay set 30000-30999), and a
  deployment that sets them keeps its values (#450). With `AICC_PROVIDER=qwen`
  the default model is now `qwen-audio-3.1-realtime-flash` (it was
  `qwen-audio-3.1-realtime-plus`); set `AICC_PROVIDER_MODEL` to the old name to
  stay on it (#463). The deploy stack's `RTP_START` and `RTP_END` defaults move
  to 20000-20099 (bridge network), 20000-25999 (Linux overlay) and 20000-20199
  (macOS overlay), from 16384-16484, 16384-29999 and 16384-16583; a `.env` that
  sets them keeps its values. No setting is added.
- Media ports and the firewall. The installer rewrites a `.env` range that is
  exactly the previous installer default (16384-29999 on Linux, 16384-16583 on
  macOS) to the new one and prints a note; a range you set yourself is never
  changed. On Linux its firewall note now lists `20000-25999/udp` for the
  switch's media and `26000-29999/udp` for the bot's, where it listed
  16384-29999 and 30000-30999: move your rules. A native switch on
  FreeSWITCH's built-in 16384-32768 overlaps the bot's range: set
  `rtp-start-port` and `rtp-end-port` as `docs/dev-stack.md` says. `aicc
  doctor` fails with `BOT_RTP_RANGE_OVERLAPS_SWITCH`, and `/readyz` answers 503,
  while the two ranges share a port (#450).
- Installer. `install.sh --external-ip`, and an address typed at its prompt,
  must now be one of the host's own addresses, or the run stops with
  `PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST`, in `--check` too (#421); with the flag,
  `FS_LOCAL_IP` follows it (#346). Its image preflight no longer stops on a
  Docker daemon that pulls through a registry mirror (#348).
- Webhooks. A subscription URL that answers with a redirect is now a failed
  attempt, so a subscription pointing at a URL that redirects has to name the
  final URL (#412). A delivery is attempted at most 7 times, the first retry 10
  seconds after the first failure (#446).
- The seeded flows `novanet_support`, `mobile_support`,
  `field_service_appointment` and `early_collections`, and the
  `knowledge_support` example, changed. The seed never replaces a flow that
  exists, so a deployment seeded earlier keeps its revisions; load the new ones
  from `internal/seed/flows/` with `aicc flowadd` if you use them (#350, #466,
  #491).
- API contract: `make api-breaking BASE=v0.7.1` reports one error, pinned in
  `.oasdiff-breaking-ignore.txt`: a client-supplied `callId` on `POST /calls`
  must now be a UUIDv7 (see Breaking (API) above). The rest is additive: the
  `webhooks.cdrDelivery` declaration, `total` on the `GET /callbacks` response
  (always present) and the optional `handledByName` on a callback.

### Breaking (API)

- `POST /calls`: a `callId` sent by the client must now be a UUIDv7 (RFC 9562:
  version 7, the RFC 4122 variant). Any other id, the nil UUID included, is
  refused with 422 `VALIDATION_FAILED` `{"field": "callId", "rule": "UUID_V7"}`
  before anything is dialled or written. Before, any UUID was accepted. Leaving
  `callId` out still works: the server mints one, always a v7 now. An
  integration that mints its own ids switches to a v7 generator, for example
  `uuid.NewV7` in Go or `uuidv7()` in PostgreSQL 18. Recorded in
  `.oasdiff-breaking-ignore.txt`. (#400)

### Added

- Supervisors and administrators have a callbacks screen, `/admin/callbacks`
  under Manage next to Campaigns: the shared callback queue, read-only, with a
  status filter (open by default), who handled each callback by name, and how
  the last attempt went. `GET /callbacks` now answers a `total`, the rows
  matching the `status` and `callId` filters whatever `limit` and `offset` say
  (additive). A callback now carries `handledByName`, the display name of the
  user in `handledBy` (additive; absent when nobody handled it or that user no
  longer exists), in every response and in the `CALLBACK_*` event, so the
  screen names an administrator or a supervisor as well as an agent. Both
  callbacks screens page with 50 rows a page, so a queue past 50 is no longer
  cut off in the agent's view, and a row stays on one line at 1024px: the
  status and the time no longer wrap. (#469; thanks
  @siyingchao007-maker)
- The CDR webhook is in the API contract. `docs/openapi.json` declares a
  top-level `webhooks.cdrDelivery` (`POST`): the `WebhookCdrDelivery` body
  (`deliveryId`, `subscriptionId`, `revision`, `attempt`, `cdr`), the
  `Authorization: Bearer <subscription token>` and `X-AICC-Webhook-Id` headers,
  what acknowledges a delivery (any 2xx), the retry schedule and the
  last-`revision`-wins rule per `callId`, so a rendered reference shows the
  request the platform sends and not only the subscription CRUD. A test in
  `internal/webhook` validates the body and headers the worker really sends
  against that declaration. A new guide, `docs/events.md`, covers the event
  stream (framing, scope, `?types=`, resuming with `Last-Event-ID`,
  `SYSTEM_RESET`, slow consumers) and lists every `SseEventType` value with its
  payload schema; a test fails when a value in the contract has no row in it.
  `info.description` and `streamEvents` link to the guide. (#431)
- When the switch runs out of RTP ports the application now says so: an ERROR
  log line `switch out of RTP ports` (`legId`, `callId` when known, `media`,
  `fix`) and a counter `aicc_switch_rtp_ports_exhausted_total{media}`. `aicc
  doctor` gets a `switch_rtp_range` check that prints the switch's range and
  the legs it carries, fails with `SWITCH_RTP_RANGE_INVALID` (end below start,
  a value outside 1-65535 or not a number, or no pair in the range) and warns
  with `SWITCH_RTP_RANGE_NARROW` when the bot is enabled and the legs are fewer
  than 2 x `AICC_BOT_MAX_CALLS`. (#417)

### Changed

- A contact whose call recorded a lead is never dialled again, whatever the
  call's outcome. Before, a call that recorded a lead and then left no trace
  (the application died and the customer hung up) was reconciled as `UNKNOWN`,
  a retryable outcome, so the contact stayed `ACTIVE` and was called again the
  next day while a person also chased its callback. Now any recorded lead
  settles the contact `DONE` (`DNC` for `DO_NOT_CALL`) with no next attempt,
  whatever the outcome; `UNKNOWN` still spends one of `maxAttempts`. The
  reconcile warning names the attempt, the contact and why it ended. (#264)
- qwen: the default model is now `qwen-audio-3.1-realtime-flash` (it was
  `qwen-audio-3.1-realtime-plus`), after the profile's traits were re-measured
  on it. A deployment that sets `AICC_PROVIDER_MODEL` keeps its model; setting
  it to `qwen-audio-3.1-realtime-plus` returns to the earlier model with no
  rebuild. Flash is weaker on lookup-heavy flows: on a second lookup in the
  same call it can repeat its "let me check" filler instead of reading the
  result (#466); a deployment whose flows lean on HTTP lookups can stay on plus.
  (#463)
- Realtime providers: every tool's `parameters` now carries a top-level
  `required` (an empty list when the flow names none). Flash fails the first
  response of a session whose tool has none; the other engines accept either
  form. (#463)
- Log keys: `callId` now always means the call's own id and nothing else. The
  AI leg's lines (the bot's SIP and RTP lines, and the flow, provider and
  session lines of an AI call) used to log the bot leg's SIP Call-ID as
  `callId`. They now log it as `sipCallId` and carry the call's real `callId`
  next to it, so a log search by a call's `callId` finds its AI leg. The
  `aiccCallId` key on those lines is gone. A provider tool-call id logs as
  `toolCallId`, the callee simulator's SIP Call-ID as `sipCallId`, and an
  unparseable `aicc_call_id` channel variable as `aiccCallId`. A CI gate
  (`internal/callidgate`) fails the build when a `callId` attribute holds
  anything but a call id. (#439)
- The switch image's own RTP range is now 20000-25999 (3,000 legs, one RTP/RTCP
  pair each; a call holds two legs), the Linux installer's range, instead of
  16384-16584 (101 legs). The odd end keeps the last pair's RTCP port inside the
  range; the switch logs one `Rounding odd end port` warning at the first call.
  The manual quick start's default is 20000-20099 (50 legs, every RTCP port
  inside the published range) and the macOS installer's 20000-20199 (100 legs);
  both keep their widths and only move. (#417, #450)
- The bot's RTP range is now 26000-29999 (2,000 pairs for the default
  `AICC_BOT_MAX_CALLS` of 220), moved from 40000-40999 (and, on Linux host
  networking, from 30000-30999). It sits next to the switch's range and below
  Linux's ephemeral ports (32768-60999), so the two ranges never overlap each
  other or an outgoing connection's port. (#450)
- Upgrading: the installer moves a `.env` range that equals the previous
  installer default (16384-29999 on Linux, 16384-16583 on macOS) to the new one
  and prints a note saying so; a range you set yourself is never changed. A
  firewall rule for the old ranges has to move to the new ones
  (`20000-25999/udp` on Linux). A native switch on FreeSWITCH's built-in
  16384-32768 overlaps the bot's range; set `rtp-start-port`/`rtp-end-port` as
  `docs/dev-stack.md` says. (#450)
- `aicc doctor` fails with `BOT_RTP_RANGE_OVERLAPS_SWITCH` when the bot's RTP
  range shares a port with the switch's, and warns with
  `BOT_RTP_RANGE_EPHEMERAL` when it overlaps the operating system's ephemeral
  range; `/readyz` answers 503 with a `bot-rtp-range` line while the ranges
  overlap. The bot also binds its RTP port before it answers the call, so a
  port it cannot take refuses the call instead of answering it with no media.
  (#450)
- `install.sh --external-ip`, and an address typed at the installer's prompt,
  is now refused unless it is one of this host's own addresses (one `ip addr`
  or `ifconfig` lists, or inside a range of the kernel's local table such as
  127.0.0.0/8), with `PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST`, in `--check` too.
  The switch stays on the LAN and public traffic reaches it through an edge
  SBC, so a NAT or public address could only produce a stack that
  `aicc doctor` fails; the LAN address, or a loopback address an SBC on the
  same host forwards to, is what belongs there. Before, any IPv4 address was
  written to `.env`. (#421)
- On a campaign call, while the call is in a phase that declares a `lead`, the
  model's `record_lead` is now refused: it is answered with an error, nothing is
  written, and the phase's lead stands. Before, a stray `record_lead` made after
  the call entered such a phase (or batched after the move into it) replaced the
  declared lead, for instance a `NONE` over a `HIGH` so that no callback was
  filed. The tool is still offered, and a phase without a declared lead is
  unchanged. In the flow simulator such a call comes back `isRefused`. (#358)
- The seeded `novanet_support`, `mobile_support`, `field_service_appointment`
  and `early_collections` flows changed (see Fixed). The seed never replaces a
  flow that already exists, so a deployment seeded earlier keeps its published
  revision; load the new ones from `internal/seed/flows/` with `aicc flowadd`
  if you use them.
- Every id the server mints is now a UUIDv7, so call ids are time-ordered.
  This covers the call ids of campaign calls, callback dials and the bot's
  fallback; the leg ids the app gives the switch; agent, API key and seeded
  ids; and the demo seed's history. A database seeded earlier keeps its
  history. Calls placed by earlier versions keep their v4 ids.
  - Migration 00047: the database now refuses a new `cdrs` or
    `campaign_attempts` row whose call id is not a v7, and a campaign whose id
    is not. Rows written earlier keep their ids and can still be updated.
  - A call still in progress across the upgrade whose v4 id the previous
    version minted (a callback dial, a campaign call, a client-supplied v4)
    has its CDR refused. Upgrade between such calls. (#400)
- At every ESL connect the app asks the switch to mint a UUID (`create_uuid`),
  because the switch mints the call id of every inbound DID call. FreeSWITCH
  1.10 ignores `uuid-version=7`; the shipped `switch.conf.xml` sets it.
  - If the switch mints anything but a v7, `/readyz` answers 503. This is the
    first switch fact that fails readiness.
  - A new `switch-uuid:` line in `/readyz` reads `v7`, `unknown` or
    `NOT_V7 version=N`.
  - `aicc doctor` has a matching `switch_uuid` check (`SWITCH_UUID_NOT_V7`).
    (#400)

### Fixed

- A voice provider dropping its socket while a response was open could crash
  the whole process, and with it every call: the response watchdog fired after
  the read loop had closed the event stream and sent on the closed channel. The
  read loop now stops the watchdog, and waits for a stall in progress, before
  its last events, on the Realtime protocol (openai, grok, qwen, gateway) and
  on doubao. (#508)
- A call whose bot leg answered but whose session never started now gets one
  CDR row, written by the call's switch side. The bot stamps
  `aicc_bot_started` on the caller's channel once its session is up and writes
  no row for a session that never started; the switch side writes whenever the
  marker is absent. The row has the DID's `flowId` and a BOT hop. A caller who
  was not rescued gets `ANSWERED` (the carrier billed the answer) and
  `hangupCause=BOT_START_FAILED`. A caller rescued to a queue gets the queue
  stay, the agent and the status of any queued call, keeps the final leg's
  cause and carries the failure in `userData.botReason`
  (`BOT_START_FAILED`, or the stamped `BOT_LEG_FAILED` on an AI outbound
  call). A campaign attempt that ends in `BOT_START_FAILED` finishes
  `BOT_FAILED`. Rows already written are left as they are. (#334)
- On qwen, a caller who answers while the bot's previous reply is still being
  made is now answered. qwen took the caller's words into the conversation but
  refused to reply to them ("Server VAD turn committed but no response was
  created because a manual response is already in progress"), and the bot said
  nothing until the eight-second dead-air prompt. The reply is now asked for as
  soon as the bot's current turn ends, once, even when a tool result is waiting
  for the same turn. The refusal is no longer logged as a warning. (#197)
- The bot no longer goes silent after the voice provider stops producing a
  reply. A reply that produced no audio for three seconds is now cancelled at
  the provider, and the caller's turn is asked for again once the provider lets
  go of it, once per caller turn; on qwen, a reply left open had refused every
  request, so the dead-air prompt failed too. A caller turn the provider never
  answers at all is asked for three seconds after the caller stops speaking, so
  a caller who keeps saying "hello?" into the silence is answered. A dead air
  after a reply the caller heard none of now asks the bot to answer the caller,
  as for any turn the engine dropped. (#310)
- A call whose bot says goodbye in words and never hangs up now ends on that
  goodbye. Before, the flow's closing line was said on top of it after about
  ten seconds of silence (a double goodbye), and a caller who answered the
  goodbye ("why don't you hang up?") got another goodbye from the model, again
  and again. Now a goodbye the caller heard to its end, followed by two seconds
  of caller silence, hangs the call up; a second goodbye in a row hangs it up
  as soon as it has played. The call still moves to `global.closingTarget`, so
  the final node and the record are unchanged, but the target's `announce` is
  not said and no further goodbye is asked for. A caller who starts speaking
  inside the two seconds, or talks over the goodbye, keeps the call open. This
  now applies to campaign calls, to flows with no `closingTarget`, to closing
  phases without an `announce` and to doubao. The eight-second dead-air timer
  remains as the fallback and closes the same way. The goodbye detector also
  recognises "我就先不打扰您了", "先不打扰了", "那就先这样", "您先忙，有需要随时来电", "I'll let you go",
  "that's all from me" and "feel free to call back anytime", including when the
  condition is a clause of its own ("好的，那如果您没有其他问题，我就先不打扰您了"), and still
  ignores phrases that carry on ("不打扰您的话，我再确认一下", "before I let you go, ...",
  a goodbye followed by "but first ...") and turns that end in a question
  ("请问还有其他问题吗？"), which are not goodbyes. (#453)
- A caller hanging up on an AI call is no longer recorded as a media or
  provider failure. The hang-up closes the model's session, and a send of the
  caller's audio that was in flight at that moment then failed; that error
  used to end the call as `MEDIA_OR_PROVIDER_FAILURE` about half the time and
  try to rescue a caller who had already gone. A send error on a call that is
  still open fails it as before. (#500)
- A caller turn the engine dropped is no longer reported as silence when the
  caller said something. When the dead-air watch fires after a turn the engine
  never answered and the caller's speech was transcribed with words, the model
  is now asked to answer what the caller last said, instead of being told the
  caller has been silent and to repeat the current question. Such a turn no
  longer counts toward the flow's `NO_INPUT` rules or the three-silence default
  to `global.closingTarget`, and a caller who spoke after a goodbye that nothing
  hung up on is answered rather than hung up on. With a standing unbacked claim
  the one cue carries both. Speech with no words in its transcript is still
  treated as silence. (#448)
- The seeded `early_collections` flow asks for the account holder in its
  opening line ("...尾号6666的机主本人吗?"), so the caller's first words answer
  it and the reminder follows in the next turn, instead of a greeting followed
  by silence until the caller spoke. The bot also no longer makes up the
  number's last digits: its instruction asked it to say digits it was never
  given. The tail 6666 is fixed in the flow's text for now (#84 would render it
  from the caller's number). (#491)
- A campaign call's last do-not-call check now looks up the number the contact
  is stored under. With `AICC_OUTBOUND_DIAL_FORM=E164_NO_PLUS`, or `NATIONAL`
  under a campaign country code other than `AICC_DEFAULT_COUNTRY_CODE`, the
  check used the trunk's dial string and so looked up a different number: a
  number added to the list after the dialer picked it, and before the call
  went out, was still dialled. It is now refused and the attempt ends
  `DNC_SKIPPED`, as with the `E164` form. Single calls are unchanged. (#477)
- An AI outbound call no longer drops the customer when the bot leg fails. If
  the bot refuses the leg (503, 486, 480, gateway down) or answers and fails
  before media, a single call goes to its number's fallback queue when that
  queue is enabled and otherwise plays a short "unavailable" prompt in the
  call's language (`zh` or `en`) and hangs up; the prompt files ship with the
  switch image separately and nothing is played until they do. A campaign call
  is hung up without a prompt and never goes to a queue. The call's CDR
  carries `userData.botReason=BOT_LEG_FAILED` beside the switch's own
  `hangupCause`, and a campaign attempt so ended finishes `BOT_FAILED`.
  (#459)
- On the qwen flash model, a second or third lookup in one call could be
  answered with "let me check" again instead of the result. The bot now says
  nothing in a turn that calls an HTTP tool and reads the result when it comes
  back; the wait line still covers a slow lookup. A flow's own instruction
  should not ask for a filler in a lookup turn, and the platform rule wins if it
  does. The `mobile_support` seed flow no longer asks for one. (#466)
- A closing line the caller talks over is no longer said again and again. A
  cut inside the line's final sentence now counts as the line said (the
  sentence's share of the audio is estimated from its share of the text, with
  400 ms of slack), so a caller who declines over the goodbye hears a short
  goodbye and not the whole line a second time. From the second interruption on
  the line is never asked for again and the call's cap stops moving, so a caller
  saying "mm-hm" over the start of the line cannot stretch the call: it ends on
  the next answer or at the cap already running. A caller who interrupts twice
  may not hear all of the line. When the model answers such an interruption
  aloud and calls `hangup` in the same turn, that answer is the goodbye: the
  turn the call's result brings is not played, and the call ends once the
  goodbye has been heard. (#465)
- A caller who talks over a closing line the bot is still producing now counts
  as interrupting it. Providers that stop a reply themselves when they hear the
  caller (qwen, doubao) cut such a line before the call saw the caller speak,
  and the cut went uncounted: a caller saying "mm-hm" over the start of the line
  needed one interruption more before the line stopped being asked for and the
  call's cap stopped moving. The second interruption now does that, whichever
  side noticed it. Such a cut never ends the call at once and never counts as
  the line said, because how long the line would have run is not known yet: a
  caller who declines over the start of a line still being produced is answered
  and then hears the line once more. (#493)
- The agent's live transcript follows the conversation again: it opens at the
  latest line, whether the call is live or has ended, and keeps each new or
  growing line in view until the reader scrolls up on purpose. "Jump to latest"
  appears only then, and a new call always starts at its latest line. Before, a
  long call opened at its first line and stopped following as soon as a line
  arrived, and a reader who had scrolled up carried that position into the next
  call. (#456)
- An inbound caller whose bot cannot take the call, on a number with no
  fallback queue, now hears a short prompt in the number's language ("Sorry, we
  are unable to continue this call right now. Please try again later.
  Goodbye.", or its zh version), then the call ends. Before, every caller heard
  the switch's stock English recording about a number that "cannot be completed
  as dialed", even on a zh number, and an image built with `SOUNDS=none` played
  nothing. The two recordings ship in the switch image, `SOUNDS=none` included,
  at `sounds/aicc/<zh|en>/bot-unavailable.wav`; `zh` plays zh and any other
  language plays en. A switch installed natively needs them copied in once
  (`docs/dev-stack.md`). (#485)
- A webhook subscription's `name` longer than 120 characters or `authToken`
  longer than 1024 is refused with 422 `VALIDATION_FAILED`
  (`{"field": "name"}` / `{"field": "authToken"}`), as the contract says;
  before, both were stored. Characters are counted, not bytes. (#470)
- Webhooks: the retry schedule skipped its first step. The first retry came 1
  minute after the first failure instead of 10 seconds, and a delivery was
  attempted 6 times. It is now attempted at most 7 times: the waits after
  failed attempts 1 to 6 are 10 seconds, 1 minute, 5 minutes, 30 minutes,
  2 hours and 6 hours (about 8.6 hours in all), and the seventh failure marks
  the delivery FAILED. The `attempt` field of a delivery can now reach 7; the
  contract's maximum and the retry text of `webhooks.cdrDelivery` say so. (#446)
- Webhooks: a fuller CDR written for a call while its earlier delivery was in
  flight, or waiting to retry, could be lost or sent under the wrong identity.
  The receiver's 2xx for the old body marked the replaced delivery delivered,
  so the correction was never sent, and a delivery that had already reached the
  receiver unacknowledged was re-sent with a different body under the same
  `deliveryId` and `revision`, which a receiver deduplicating on
  `X-AICC-Webhook-Id` discards. Now only a delivery that has never been
  attempted is replaced in place; once an attempt has been made, the correction
  is a new delivery with a new `deliveryId` and the next `revision`, and the
  earlier delivery keeps its own retries (last revision wins per `callId`, as
  documented). One `deliveryId` always carries one body. A delivery result is
  also recorded only for the attempt that produced it. (#445)
- Web: a page that fails to load (the server restarting, a network blip, a 502
  from a proxy, a page that breaks while rendering) now shows a designed,
  translated error state with "Try again" instead of the router's stock
  "Something went wrong!" with its raw message. Inside the application the
  sidebar, top bar and an agent's call controls stay and the error takes the
  page's place; before sign-in is proved it fills the screen. Once the server
  answers again, "Try again" lands on the requested page without signing in. The
  session check now gives up on a server that never answers after 10 seconds,
  and a proxy's HTML 502 is treated as a server failure rather than a parse
  error. (#327)
- AI calls: a caller no longer hears two goodbyes when the model says its own
  in the response that calls `hangup` and the terminal phase it moves to has an
  `announce`. The announce is the only goodbye now: the response that carried
  the call is muted locally (its unplayed audio flushed, its later audio
  dropped, nothing cancelled), on the Realtime engines and on doubao alike, and
  its words are left out of the transcript. A terminal phase without an
  `announce` keeps the model's own goodbye. The `hangup` tool no longer takes
  `isFarewellSpoken`; a model that still sends it is ignored. (#441)
- AI calls: a caller turn the engine dropped is no longer recorded as a turn
  latency of 8-9 s. When the dead-air check, a cue or a phase's line goes out
  before the engine has answered the caller, the turn is logged as
  `caller turn went unanswered` (with its `reason`: `NO_INPUT`, `CUE` or
  `LINE`) and counted in the new `aicc_turn_unanswered_total{provider}`;
  it no longer feeds `aicc_turn_latency_ms` or `aicc_provider_first_audio_ms`.
  A slow tool call before the reply is still latency. (#404)
- AI calls: a lookup, transfer or message the bot promised without calling the
  tool ("好的，我帮您查询一下 RMA1003 的维修进度。", nothing run) is now acted on
  once. When the caller has heard the promise, the model gets one cue that
  quotes it, says nothing ran and names the tool to call (the flow's backend
  tools for a lookup, `transfer_to_agent`, `take_message`; a phase with none
  gets a cue to say plainly that it was not done). A caller who goes quiet
  instead is no longer sent the dead-air prompt that asked the model to repeat
  "the current question", which was the promise, every ~14 s until they hung
  up; the same cue replaces it. The reply to a cue is never re-asked at its
  own playback, and no re-ask is made with an ending armed, a handover
  settling, a terminal phase, or after the caller talked over the promise. New
  metric `aicc_bot_claim_cues_total{claim,provider,trigger,outcome}`: `BACKED`
  when the turn that answered the cue made a tool call. Goodbyes keep their
  existing handling. No API shape, CDR or database change. (#438)
- A webhook delivery whose subscription URL answered with a redirect (301, 302,
  303, 307 or 308) could be marked DELIVERED without the subscriber ever
  receiving the CDR: the client followed the redirect, which turns the POST into
  a body-less GET, and the page it landed on (an `https://` front for an
  `http://` URL, a moved path, an SSO login page) answered 2xx. A redirect is
  now a failed attempt, retried on the normal schedule and ending FAILED at the
  cap, with `HTTP 301: a redirect, which is not followed; ...` as the delivery's
  last error. Point the subscription at the final URL. (#412)
- The switch image's Docker Hub page listed the RTP ports as 16384-32768/udp,
  a range the image did not ship, and the comment in `switch.conf.xml` named
  variables nothing reads (`AICC_FS_RTP_START`/`AICC_FS_RTP_END`; the real ones
  are `FS_RTP_START_PORT`/`FS_RTP_END_PORT`) and counted ports as legs. Both now
  state the shipped range and how many legs it carries. (#417)
- The bot's calls bound their RTP and RTCP ports on every interface, even with
  `AICC_BOT_SIP_HOST` set to a single address. Each call's RTP and RTCP sockets
  now bind the address the switch sent the INVITE to, and the SDP answer names
  that address; before, the answer named a route probe towards the switch (or
  `AICC_BOT_ADVERTISE_IP`). An INVITE whose destination address cannot be
  determined is refused with 500. (#349)
- A click-to-dial agent or an AI outbound customer could be left on an answered
  leg that stayed silent and was never connected. The transfer was sent the
  moment the leg answered, while the switch was still finishing the originate;
  the originate's own park then replaced it. The transfer now waits for both
  the answer and the originate's result, in either order, and is not sent at
  all if the originate failed or the leg hung up first. A leg found answered
  and parked after an ESL reconnect is still sent on, which also covers a
  result lost with the link. (#333)
- An agent with no call no longer sees the raw key `agent.idle` in the call
  field of the softphone bar; the field is now empty until a call arrives, and
  keeps its width so the call controls do not move. The add-extension dialog's
  title and its Generate button read "Add extension" and "Generate" instead of
  `admin.addExtension` and `admin.generate`, which had no entry in either
  language. A test now fails when a literal translation key used in the SPA is
  missing from either locale. (#396, #337)
- The switch image no longer ships the `internal-ipv6` and `external-ipv6` SIP
  profiles. With host networking (the Linux overlay and the one-line installer,
  or a native install) on a host with a global IPv6 address, both bound that
  public address whatever `FS_LOCAL_IP` said: `external-ipv6` on 5080 in the
  `public` context with no authentication and no inbound ACL, `internal-ipv6`
  on 5060. That was a second way in that did not pass through the edge SBC.
  IPv6 toward carriers or remote phones belongs on the edge SBC. (#422)
- On qwen, a turn later in the call no longer sometimes speaks the opening
  line again. The opening line's direction was kept in the conversation as the
  caller's first message for the whole call, and a turn that answered tool
  results with nothing of its own to say could fulfil it a second time, word
  for word, before the goodbye. It is now removed when the opening turn ends;
  the opener itself is still said in full. The follow-up reference flow's AI
  rule now says to answer "who is this?" and "are you a person?" with the
  company's AI voice assistant, so that answer no longer depends on that
  leftover. (#360)
- Opening a revision in the flow editor's History tab no longer pushes the
  table's other columns, and every row's View and Roll back to this revision,
  off the right edge. The revision's spec now scrolls inside its own box
  instead of widening the table to its longest line. (#363)
- An agent's screens no longer scroll sideways at 1024px, or at 1280px in
  English. Below 1280px the top bar keeps one row: the phone status, the
  stream status and the language name collapse to their dot or icon (the text
  stays in the tooltip and for screen readers), the time in state is hidden,
  and the call field narrows to fit, showing the whole number wherever there is
  room. Every control stays on screen. On every screen, a long record name now
  truncates in the breadcrumb (the full name is in its tooltip) and wraps in
  the page title instead of pushing the page's buttons out of the window.
  (#383)
- An agent's breadcrumb no longer loses its last character while the call
  field in the top bar still has room to give: on a call at 1024px in Chinese,
  the dashboard read "工作台 / 工作…". The call field now takes the whole of a
  shortfall until it is at its narrowest, and only then does the breadcrumb
  truncate. (#405)
- At 1024px the agent dashboard's middle column was about 124px wide, so on a
  call the "Started" clock covered the contact's tags and the caller's details
  wrapped one word per line. Below 1280px the dashboard now has two columns:
  after-call work and today's figures sit under the caller card and the live
  transcript, and the page scrolls. The caller card's name row wraps, so tags
  go under the name, and a long name, tag or userData value truncates with the
  whole value in its tooltip. From 1280px the three columns are unchanged.
  (#406)
- On My Calls, an agent no longer scrolls the table sideways to reach Listen.
  A truncated note held its column at 448px, so the table could not get
  narrower than about 1150px, at 1280px as at 1024px. Across the console, a
  table cell that shows a value someone typed (a name, a number, a note, a URL,
  an error) no longer widens its table: one long value, such as a name without
  spaces or a 40-digit number, used to push the table far past its card and
  the row's buttons out of reach. Such a value now truncates with the whole
  value in its tooltip, or wraps where all of it must be read (a revision's
  publish note, a tool's definition, a webhook filter). A short value, such as
  a phone number, keeps its full width while longer free text gives way.
  (#379, #384)
- At 1024px, the narrowest supported desktop width, every list table now fits
  its card with ordinary data, also when the page shows a classic scrollbar.
  A tool's parameters wrap between their parts. Numbers shows the description
  under the number, and its Language and Recording from 1280px up, as Queues &
  Routing does its Recording; each stays in the edit dialog. The CDR status
  cell, a user's "Assign a phone" cell and contact tags wrap, and the call
  detail's facts are two columns below 1280px. (#386)
- On an AI call, the provider now hears the caller on the call's own clock.
  A phone that stopped sending while its user was silent (silence suppression)
  left the provider with no audio for that stretch, and what followed could
  arrive in a burst, so the provider's input timeline ran short and then
  jumped, which upsets its turn detection and echo cancellation. The provider
  now gets one 20 ms frame for every 20 ms of the call: the oldest frame
  waiting from the caller, or silence in its input format when none is. A
  backlog past 100 ms drops its oldest frames rather than catching up, and
  nothing is sent while a transfer is being settled. The dead-media and
  first-media checks still follow real packets only. Each call logs one
  `ai uplink clock` line when it ends and adds to the new
  `aicc_uplink_frames_*_total` counters. (#393)
- The seeded `novanet_support`, `mobile_support` and `field_service_appointment`
  flows, and the `knowledge_support` example flow, no longer tell the model to
  say goodbye after `hangup`. Their terminal phase already says the goodbye, so
  a caller could hear two closing lines, the model's own and then the flow's
  (#350). They now say the closing line is spoken for the model, as the other
  seeded flows do.
- `aicc doctor` no longer fails `EXTERNAL_IP_NOT_ON_HOST` for an address such
  as 127.0.0.2 that Linux treats as the host's own because it lies in
  127.0.0.0/8, although `ip addr` lists only 127.0.0.1/8. `--host-addrs` now
  accepts IPv4 ranges, the installer passes the ranges of the kernel's local
  table along with the addresses, and without the flag a loopback interface
  covers its whole network; any other network still counts only its own
  address. The PASS line names the entry that matched. (#347)
- `install.sh --external-ip 127.0.0.2` on Linux no longer leaves `FS_LOCAL_IP`
  on the default route's address, which made the switch bind the public
  interface. The address given with the flag (or at the prompt) is now also
  `FS_LOCAL_IP`, and a rerun without the flag keeps what `.env` says. (#346)
- The installer's image preflight no longer aborts a host whose Docker daemon
  pulls through `registry-mirrors` while Docker Hub itself is unreachable.
  `docker manifest inspect`, which reads the registry directly, failed there
  with a network error and the install stopped with
  `PREFLIGHT_IMAGE_UNAVAILABLE` before a pull that would have worked. Now only
  the registry's own "no such manifest" answer stops it; any other failure
  warns, and the image's architecture is checked once the pull has put it in
  the local daemon (`PREFLIGHT_IMAGE_ARCH` if it is wrong). `--check` only
  warns. (#348)
- Webhook subscriptions: the contract described `url` as HTTPS, but the server
  has always accepted `http` as well, by design (a receiver is often integrated
  against before it has a certificate). Both `url` descriptions now state the
  rule the server applies: an absolute `http` or `https` URL with a host, HTTPS
  recommended; any other scheme, or an address with no host, is refused with
  422. A `url` longer than the contract's 2048 characters is now refused with
  422 `VALIDATION_FAILED` `{"field": "url"}`; it used to be stored. (#461)
- Text outside a table that shows a value someone typed now wraps instead of
  running out of its box. A confirmation message, a dialog title, a page title
  or description and a detail card (a campaign's actions, the delete
  confirmations, the issued API key, a CDR's hangup cause, `userData`, journey
  and transcript lines, a flow's persona and rules) used to let a value with no
  break opportunity, such as a long name without spaces or a 40-digit number,
  run out of its popover or dialog or scroll the page sideways. Ordinary
  values render as before. (#385)

### Removed

- `AICC_BOT_ADVERTISE_IP`. The bot's SDP answer now names the address the
  switch sent the INVITE to, which the switch can by definition send media to,
  so there is nothing left to override (#349). A deployment that still sets it
  starts, and logs one warning that the setting is ignored.
  `deploy/compose.linux.yml` no longer sets it.

### Docs and CI

- `web/package-lock.json` is written by npm 11, so CI's three web jobs and the
  image's `web` stage now install with Node 24, which ships it, and
  `devEngines` in `web/package.json` makes any other npm major stop with
  `EBADDEVENGINES`. Before, they ran npm 10, which refused a lock npm 11 had
  written. `CONTRIBUTING.md` says how the lock is kept. (#389)
- A test (`internal/uuidgate`) fails when non-test Go code calls `uuid.New`,
  `uuid.NewString`, `uuid.NewRandom` or `uuid.NewRandomFromReader`.
  - Ids are minted with `uuid.NewV7`.
  - Random tokens that are not ids use `crypto/rand`: the SIP Call-IDs, tags and
    branches of the load and callee simulators, and the audio stream's token
    nonce. (#400)
- The web console has layout tests in a real Chromium (Vitest browser mode),
  next to the jsdom suite: `npm run test:browser` or `make test-browser`, and
  `.github/workflows/web-layout.yml` on pull requests that touch `web/`. They
  render every screen inside the real shell at 1024, 1280 and 1920 px wide, in
  English and Chinese, with hostile values, and assert no sideways scroll, no
  table wider than its card and no button out of reach. A full-width row under
  a table record is a `DetailRow`, and a test fails on a `colSpan` on a cell.
  (#378, #377)
- The development switch on macOS keeps its threads off the throttled
  priority tier.
  `deploy/dev/freeswitch/` gains an interposer library built by `install.sh`,
  `start.sh` to start the switch with it and `check-priority.sh` to check
  before a live round (`docs/dev-stack.md`). Nothing in either image changes.
  (#451)
- The outbound e2e suite takes its dial form as a parameter,
  `E2E_OUTBOUND_DIAL_FORM` (`E164` by default, `E164_NO_PLUS` or `NATIONAL`),
  and the callee simulator's scenario follows it (#496). Checks that compared
  the switch's clock with the host's now read the callee's clock (#504), and
  C07 reads the ring on the simulator's monotonic clock, so a stepped VM wall
  clock no longer fails it (#506).
- Documentation: the switch commands the application sends prefer `bgapi`,
  and `bgapi` gives no ordering (`CLAUDE.md`, #333, #407); a documentation
  audit deleted stale records and corrected drift against the tree.

## v0.7.1 - 2026-10-28

### Security

- Values that reach the switch's command line are now checked before a command
  is built, and a command holding a value the switch would read as syntax is
  refused and never sent. Affects every release up to and including v0.7.0.
  The worst path needed no account: a caller could steer the bot into a
  transfer summary that split a switch command. The others needed an agent
  credential, the `calls:create:ai` or `config:write` scope, or network access
  to the bot's SIP port while `AICC_BOT_ALLOWED_PEERS` is empty.

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release. The application adds three migrations, which run at startup. 00044
  adds three nullable columns (`draft_disposition_code`, `draft_note`,
  `draft_generated_at`) to `wrap_ups` for the AI draft of after-call work;
  nothing is backfilled, and rolling it back drops the columns and any drafts
  in them (the confirmed disposition and note are separate columns and stay)
  (#138). 00045 widens the CHECK on `campaigns.pause_reason` to allow
  `OUTBOUND_NOT_CONFIGURED`; no row is rewritten going up, and rolling it back
  rewrites such rows to `TRUNK_FAILURE` before narrowing the constraint, so the
  specific reason is lost (#293). 00046 widens `api_keys.name` from 120 to 128
  characters; no row is rewritten, and rolling it back cuts a name longer than
  120 characters to its first 120 (#370).
- New settings, all optional: the text model that drafts after-call work,
  `AICC_TEXT_LLM_ENDPOINT`, `AICC_TEXT_LLM_MODEL`, `TEXT_LLM_API_KEY` (a key,
  not an `AICC_*` setting), `AICC_TEXT_LLM_TIMEOUT` (20s) and
  `AICC_TEXT_LLM_CONTEXT_CHARS` (24000), and `AICC_WRAPUP_DRAFT_ENABLED`
  (true). The draft is on only when the endpoint, model, key and
  `AICC_TRANSCRIPTION_ENABLED` are all set; otherwise after-call work opens as
  before. `AICC_DEFAULT_COUNTRY_CODE` now defaults to `1` and
  `AICC_OUTBOUND_ENDPOINT` gains a campaign-start check, both described below.
  The example secret in `.env.example` is now `AICC_TOOL_SECRET_KB_API_KEY`
  (a comment only) (#138, #92, #293).
- API contract: `make api-breaking BASE=v0.7.0` reports no error and 551
  warnings. 550 are enum values added to responses: the error code
  `OUTBOUND_NOT_CONFIGURED` (on the error responses of nearly every operation,
  and as a campaign `pauseReason`) and the SSE type `AGENT_WRAP_UP_DRAFTED`; a
  client that switches over these closed sets needs a default branch. The
  other is `maxLength: 8` on `CreateCallRequest.language`. The breaking changes
  pinned in `.oasdiff-breaking-ignore.txt` for this release are the request
  patterns on `language` (`POST /calls`, `POST /dids`, `PUT /dids/{didId}`) and
  on `TransferRequest.destination`, and `UserData`'s value `maxLength` unset
  (#371); each is a bound the contract always described and the server always
  applied. Additions: `getFlowRevision`, the wrap-up draft fields, the
  `flowFields` of a campaign, and the fields described below.

- The binary's default country code is now `1` (`AICC_DEFAULT_COUNTRY_CODE`), so
  a national number is never ambiguous when nobody says otherwise. The deploy
  stack keeps `86` while its `.env` does not mention the variable, so a stack
  that never set it behaves as before. Two kinds of deployment do change: a
  native deployment that never set `AICC_DEFAULT_COUNTRY_CODE` (it used to
  refuse national numbers), and a stack whose `.env` blanks the variable
  (`AICC_DEFAULT_COUNTRY_CODE=` reaches the application as unset, so `1`
  applies, not the stack's `86`). Both now complete national numbers to `+1`
  for the do-not-call check, contact import and the bot's take_message callback
  numbers: a national `13800138000` no longer matches a list entry
  `+8613800138000` and would be dialled. Set `AICC_DEFAULT_COUNTRY_CODE` to your
  country's code. `aicc doctor` warns about exactly this (`dnc_country_code`,
  `DNC_COUNTRY_CODE_UNSET`, never a failure) when the variable is unset and the
  do-not-call list holds a number outside `+1`. (#293; thanks @javayou13131)
- API contract: `POST /calls` answers `409 OUTBOUND_NOT_CONFIGURED` instead of
  `503 STORAGE_DOWN` when `AICC_OUTBOUND_ENDPOINT` is empty, and
  `POST /campaigns/{campaignId}/start` and `.../resume` answer the same code
  instead of creating, or reporting as running, a campaign whose every attempt
  would fail; the campaign stays `DRAFT` or `PAUSED`. `CampaignPauseReason`
  gains `OUTBOUND_NOT_CONFIGURED` (a migration widens the column's CHECK; its
  rollback rewrites such rows to `TRUNK_FAILURE`), for a campaign the dialer
  stopped because the endpoint was empty. `Campaign` gains the read-only
  `flowFields`, present on a single campaign (`getCampaign` and the responses of
  create, update and every transition), absent from `listCampaigns` pages and
  when the flow could not be read, and `[]` when the number has no published
  flow or the flow reads no business data. (#293; thanks @javayou13131)
- `aicc doctor` gains `outbound_endpoint` (`OUTBOUND_ENDPOINT_UNSET`) when
  `AICC_OUTBOUND_ENDPOINT` is empty, and `outbound_gateway`
  (`OUTBOUND_GATEWAY_MISSING`) when the endpoint names a gateway the switch
  does not have, naming the ones it does. The gateway passes only when the
  switch's trunk table says it would place a call (`REGED`, or `NOREG` for one
  that never registers) and its ping status is `UP`; otherwise the warning names
  the state (`FAIL_WAIT`, or `NOREG` with the ping `DOWN`). A profile-qualified
  endpoint (`sofia/gateway/external::pstn_gateway/%s`) is read correctly. None
  changes the exit status. (#293; thanks @javayou13131)
- A flow key the spec does not declare is now a load problem instead of being
  dropped without a word, so saving or publishing a flow that was accepted
  before can be refused. `POST /flows`, `PUT /flows/{flowId}`, publishing,
  `aicc flowadd` and `aicc flowsim` answer every such key with the flow's other
  problems (`422 VALIDATION_FAILED`, `params.problems`), naming where it is and
  the field it is a near miss of:
  `phase "confirm_upgrade" has unknown field "anounce"; did you mean "announce"?`.
  This covers misspellings, fields in the wrong object, comment keys (the spec
  has none) and keys that differ only in case, which encoding/json used to read
  as the field. A revision already published with such a key keeps answering
  its number: loading it for a call, for a campaign or when a number is bound
  to the flow logs one WARN line per key
  (`published flow has a field the spec does not declare; loading it anyway`).
  Search the log for that line after upgrading and fix those flows before their
  next edit: a misspelt `announce` or `isTerminal` is a line or an ending the
  call has been running without. (#362)
- A migration widens `api_keys.name` from 120 to 128 characters, the limit the
  contract has always stated; no row is rewritten. Rolling it back cuts a name
  longer than 120 characters to its first 120. (#370)
- Values the switch carries are held to their documented shape, and a request
  outside it is refused with `422 VALIDATION_FAILED` naming the field and rule.
  `CreateCallRequest.language` and `DIDWrite.language` are a lowercase BCP 47
  tag of at most 8 characters (`en`, `zh`, `pt-br`, `zh-hans`; rule
  `LANGUAGE_SUBTAG`), checked as sent: a language with a space or a line break
  around it is no longer trimmed. Empty or absent still means the number's
  language on a call and `en` on a number. `aicc flowadd -language` applies the
  same rule. `TransferRequest.destination` is an extension or a number, 1 to 20
  digits with an optional leading `+` (`DESTINATION_FORMAT`). A queue's name
  (`NAME_CHARSET`) and overflow target (`TARGET_CHARSET`) hold no whitespace,
  quotes or any of `\ ^ , | { } $`, and its sounds may name a variable such as
  `$${hold_music}` but hold no other `${…}` (`SOUND_EXPANSION`). Numbers and
  queues stored before this are not rewritten; saving one again asks for a
  valid value. An AI outbound call from a number whose stored language holds
  one of those characters is refused with `409 CONFLICT` before the customer is
  rung.

### Added

- A flow phase can declare the campaign lead the call records when it enters
  that phase: `"lead": {"intent": "HIGH", "notes": "{slots.agree_words}"}`. A
  flow whose classification tool moves straight into the closing phase now
  records its outcome without depending on the model calling `record_lead` in
  the same response. It is one more write to the attempt's lead, ordered with
  the model's `record_lead` calls (the last one wins), made on every entry into
  the phase however the call got there, and ignored on a call that is not a
  campaign call. The callback for `HIGH` and the do-not-call entry for
  `DO_NOT_CALL` still come once, from the final lead, when the call ends. The
  intent and every `{slots.x}` in the notes are checked when the flow is saved
  (`docs/flow-authoring.md` section 2.7.1). The flow simulator records it on
  scenarios with `isCampaign: true` and checks it with `expect.lead`. (#352)
- An earlier revision of a flow can be read and restored.
  `GET /flows/{flowId}/revisions/{revisionId}` (`getFlowRevision`,
  `config:read`) serves a revision with the spec it stored, as stored, even
  when today's loader refuses it; a revision of another flow answers 404.
  Restoring is that read followed by the ordinary draft save
  (`PUT /flows/{flowId}`), which runs the loader and refuses a revision that
  no longer loads with every problem, leaving the draft as it was; the
  ordinary publish then puts it live, checking the deployment's rules again
  and appending a new revision, so the history is never rewritten. In the flow
  editor's History tab each revision opens read-only and offers Roll back to
  this revision, which asks first when the draft holds edits or changes that
  are not published, saves the revision as the draft and opens the publish
  dialog with the note `Restore of <id>` filled in, so one confirm puts it
  live; cancelling the dialog leaves the restored draft unpublished. The audit
  trail records the draft save and the publish as it records any other; the
  draft save does not name the revision it came from (`docs/flow-authoring.md`
  section 8). (#363)
- After-call work can start from an AI draft. When an answered agent leg ends,
  the text model reads that agent's part of the call's transcript and drafts
  the disposition and note; the agent is told through the new SSE event
  `AGENT_WRAP_UP_DRAFTED` (`SseWrapUpDraftPayload`, sent to that agent's stream
  only), and `CurrentWrapUp` and `WrapUp` gain `draftDispositionCode`,
  `draftNote` and `draftGeneratedAt`. The cockpit shows the draft in fields
  the agent has not touched, marks it "AI draft", and offers "Use AI draft"
  on fields they have. The draft never overwrites what the agent confirmed and
  is kept after confirmation. It needs the text model settings in the upgrade
  notes and `AICC_TRANSCRIPTION_ENABLED`; otherwise the form opens blank as
  before. The cockpit also no longer shows the previous call's wrap-up note
  and disposition on a new call's sheet. (#138)
- A flow can answer from aicc-knowledge. `slots.language` holds the call's
  language as `EN` or `ZH` and no flow can write it; `http.modelOnly` hands
  parts of a tool's response to the model and the transcript without putting
  them in a slot, either as a dotted path or as a projection of each element
  of a list; on a 4xx or 5xx answer `errorFrom` names the backend's error code
  in the log (`backendError`) and in the tool's error, never the body. The
  reference flow is `docs/examples/flows/knowledge_support.json`, with
  scenarios and a deterministic `aicc-mockbackend` stand-in, and
  `docs/flow-authoring.md` section 4.2 describes the tools. (#92)
- The Realtime client logs the provider's own session id once per call
  (`provider session created`, `providerSessionId`), so a call can be matched
  to the provider's logs when several overlap. A provider that sends none gets a
  Debug line. (#339)

### Fixed

- `POST /flows` and `PUT /flows/{flowId}` answer a spec whose JSON has the wrong
  shape (a number for a phase `instruction`, a malformed `http.modelOnly`
  entry, a non-text `global.toolWaitLine`) with `422 VALIDATION_FAILED` and a
  `params.problems` entry saying what was expected, instead of
  `503 STORAGE_DOWN`. A body that is not JSON at all is still `400`. (#354)
- A call that ends with a tool and `hangup` in one response (`record_lead` and
  `hangup`, say) no longer ends as if the closing line had been heard when the
  model answered with a confirmation of its own, sometimes with no goodbye at
  all. On the Realtime engines the words of the turn after the closing move are
  held against the phase's line; a turn that does not say it is heard whole and
  the line is asked for once more, so a caller may hear a goodbye of the model's
  own before the line. A second miss is logged at WARN
  (`the closing line was not said; ending the call without it`) and the call
  ends. Doubao, transfers and flows without a closing line are unchanged.
  (#262)
- A refused Publish in the flow editor says what the server named, in the
  notice and in the publish dialog, as a refused Save draft already did: every
  problem when the stored draft no longer loads (`VALIDATION_FAILED`), the
  phases that need a line of their own (`TERMINAL_ANNOUNCE_REQUIRED`), and for
  a revision that can transfer while campaigns that have not finished dial with
  the flow (`CAMPAIGN_FLOW_HAS_TRANSFER`), how many campaigns and the way out:
  finish or cancel them, or remove the transfer. It used to show the error
  code's sentence alone, and for the campaign block the campaign form's advice
  to choose another number. (#361)
- A publish note of up to 200 characters is accepted in any script. The server
  counted the limit in bytes, so a note of 67 or more Chinese characters was
  refused with `422 VALIDATION_FAILED` (`NOTE_TOO_LONG`) although the editor
  let the author type it. A flow name had the same fault against its
  120-character limit (`NAME_TOO_LONG`). Account passwords (at least 8
  characters) and extension passwords (at least 6) are counted the same way,
  so a shorter one is now refused even when its bytes reach the minimum, as
  the contract always said; `AICC_SEED_PASSWORD` is checked to match. (#367)
- The contract's `UserData` and `UserDataPatch` no longer give a value
  `maxLength: 1024`. JSON Schema counts `maxLength` in characters, so a client
  that validated against it accepted 1024 Chinese characters (3072 bytes) that
  the server refuses with `400 USER_DATA_TOO_LARGE`. The limit is 1024 bytes of
  UTF-8, as the server and the `UserData` description always said, and both
  descriptions now state it; the server is unchanged. (#371)
- An API key's name of 121 to 128 characters, which the contract allows, is
  stored instead of failing with `500 STORAGE_DOWN`, and a longer one is
  refused with `422 VALIDATION_FAILED` (`params.field` = `name`,
  `NAME_TOO_LONG`) on create and on rename. A user's locale over 8 characters
  is refused with `422` (`locale`, `LOCALE_TOO_LONG`) on `POST /users` and
  `PUT /users/{userId}` instead of `503 STORAGE_DOWN`. Both are counted in
  characters, as the contract counts them. (#370)
- The bot's RTP pacer no longer stops sending when barge-in empties the TX
  queue between its length check and the dequeue, and `Run` no longer leaks its
  goroutine after `Stop`. (#340; thanks @duongynhi000005-oss)
- An agent's click-to-dial that reached nobody no longer records `answeredAt`
  from their own phone's auto-answer, and its DIALING hop names the number
  dialled, not the agent's extension. (#330, #331; thanks @duongynhi000005-oss)
- A line the bot is asked to say mid-call, in a phase whose instruction invites
  a tool such as `hangup`, is no longer swallowed on the Realtime engines when
  the line's turn calls the tool and says nothing. The call is not carried out,
  the line is asked for once more, and a second miss is logged at WARN
  (`giving it up`) instead of leaving the caller in silence. Measured live on
  qwen only. (#351)

### Changed

- A campaign refuses to start or resume on a deployment that cannot place an
  outbound call, rather than dialling every contact into a trunk it has not been
  given. The SPA says so in English and Chinese and points at
  `deploy/carrier.md`; the deploy guide and the installer's closing output say
  it too. (#293; thanks @javayou13131)
- A campaign that is already running on a deployment with no
  `AICC_OUTBOUND_ENDPOINT` (the application restarted without it) is paused on
  the first attempt it cannot place, as `OUTBOUND_NOT_CONFIGURED`, with that
  attempt voided rather than retried. If the pause itself fails the pass stops
  admitting for that campaign and the next pass tries again, instead of
  refusing the same contacts in a loop. (#293; thanks @javayou13131)
- The contact import offers the field names the campaign's flow reads
  (`flowFields`) in a dropdown per column, and preselects a column whose header
  already names one, ignoring case; the first of two headers naming the same
  field takes it. When the flow reads no fields, only the number and the time
  zone can be mapped; when the server could not read the flow, the field name is
  typed as before. (#293; thanks @javayou13131)
- `AICC_DEFAULT_COUNTRY_CODE=86` is how a Chinese number written nationally
  (`13800138000`) is dialled as `+8613800138000`; a campaign's own
  `defaultCountryCode` does the same for one campaign, and a number written
  `+86…` needs neither.

## v0.7.0 - 2026-10-24

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image has no change in this
  release. The application adds migration 00043, which runs at startup: a
  callback whose `phone_number` has no digit at all (the bot once filed the
  words "the caller's current number") gets the caller's number from its
  call's CDR, which is `to_number` on a call this platform placed to a
  customer and `from_number` on every other call. A value that holds digits,
  a callback whose call has no CDR, and a CDR with no number are left alone.
  Nothing is dropped or narrowed, and the rewrite is not undone on rollback
  (#311).
- No new settings. `.env.example` only gained a comment: the bot's
  `take_message` writes a callback number in the form `AICC_OUTBOUND_DIAL_FORM`
  names, with `AICC_DEFAULT_COUNTRY_CODE` deciding which numbers are domestic
  (#311).
- API contract: transferring a caller can now answer
  `409 TRANSFER_IN_PROGRESS` (a new code) while an earlier transfer of the same
  caller, from this operation or from the bot handing the caller over, has not
  been confirmed by the switch; it clears when the leg's events settle it or
  after a minute (#303). The `202` of every call-control operation now reads
  "sent, possibly unconfirmed": the switch accepted the command, or did not
  answer in time and may still run it, so a client must not send it again
  (#302, #303). `QueueFacts`, `CallSnapshot.queue`, `CDR.queueId`,
  `CDR.queueWaitSec`, `QueueReport.queueId`, `CDR.flowId`, `LegKind` and
  `Leg.note` have new descriptions only (#283, #313). `make api-breaking
  BASE=v0.6.0` reports no breaking change.
- Behaviour change: `POST /calls/{callId}/hangup` from a credential that is
  not an agent, on a call handed to an extension nobody is signed in at, now
  ends the call at that phone's leg. Before, it answered an error (#282).
- A CDR status changes: an agent's call to a bot number the bot never
  answered is now `NO_ANSWER`. Before, it was `ANSWERED` with a zero-second
  bot hop (#313).

### Added

- An HTTP tool that has not returned after one second makes the bot say a
  short wait line, once per batch of tools, only into silence and never as a
  question; the result is never lost, even when the caller talks over the
  line. A flow can word it with the optional bilingual `global.toolWaitLine`.
  The one-second threshold is fixed. doubao is excluded: it drops a tool
  result sent after a spoken line, so HTTP tools stay synchronous there and
  the caller hears no wait line (#316, #286).
- The mock backend gains `POST /api/kb/secure-search`, a bearer-token search
  with a configurable delay, for trying the wait line (#316).

### Changed

- A call through several queues now records one `QUEUE` leg per stay, in time
  order. The row's `queueId` and `queueWaitSec` are the first stay's, and
  `missedReason` reads the last stay (#283).
- A call that was answered and then reached nobody (an AI outbound call whose
  bridge to the bot never ran, an overflow, a recovery) keeps the leg it was
  answered on in its journey, with the span `billSec` measures, instead of a
  `DIALING` hop. A bot hop now needs a bot that answered, and the call's
  `flowId` is stamped from the moment the call is placed or the conversation
  starts (#313).
- A call whose bot leg never answered now gets its CDR row from the human
  path; before, such a call could be left without a row (#313).
- The session-limit documentation now states what the code does: a call the
  bot ends has `hangupCause=SESSION_LIMIT`, a transferred call carries
  `userData.botReason=SESSION_LIMIT` and the final leg's cause (#230).
- A non-401 failure of the session check (a 5xx, a network error) shows the
  same error page at `/` and inside the app and keeps the session, so a
  server restart does not look like a sign-out. This reverses the earlier
  rule that sent the reader to the sign-in form (#324).

### Fixed

- An agent-placed call the agent handed on recorded the hand-over
  (`NORMAL_CLEARING` from the agent's leg) as its `hangupCause`; it is now the
  cause of the leg whose release ended the call (#282).
- A call through two queues kept one set of queue facts, so the second join
  overwrote the name and join time but kept the first stay's bridge and
  cause, and the wait could come out negative (#283).
- A leg to one of our extensions read `TRUNK` in the journey when nobody was
  signed in there; it is now an `AGENT` leg labelled with the extension
  (#284).
- A command to the switch that was written and not answered was reported as a
  failure, or blocked other callers. It is now treated as sent: hangup,
  transfers (the agent's and the bot's), the platform's own endings and the
  bridge to the bot answer `202`, a second transfer is refused with
  `TRANSFER_IN_PROGRESS`, and a bot hand-over that never ran returns the flow
  to the phase it was made from instead of stranding the caller. A bridge to
  the bot that never ran ends the customer leg with
  `hangupCause=BOT_BRIDGE_UNCONFIRMED`. `ErrDown` now means nothing was
  written, and a job result that arrives before the originate returns keeps
  the switch's cause (#302, #303).
- The bot's BYE sent the Record-Route set in reverse, so behind a
  record-routing proxy the far end never saw it. It now keeps the INVITE's
  order, goes to the top of the route set (the strict-router rule applies to
  an entry without `lr`), carries `Max-Forwards: 70`, and has its own random
  Via branch. Folded Record-Route headers are read whole (#250, #325).
- A transcription tap whose stream dialled back before the attach reply was
  read was reported as `STREAM_NEVER_CONNECTED` though it had transcribed, and
  one whose attach command timed out was forgotten although the switch started
  it later. An early arrival is remembered, a timed-out attach is kept as
  sent, and every expectation is per attachment, so a detach stops exactly
  that stream (#287, #312).
- `take_message` stored whatever the model wrote as the callback number, once
  a description of the caller's number. A value that is not a dialable number
  is discarded with a warning and the caller's number is used; a valid one is
  stored normalised. The `mobile_support` flow no longer asks for the "caller's
  number" in a way that led to it, and the log no longer carries the message or
  the full number (#311).
- Opening the site root while signed in landed on the sign-in form instead of
  the role's home, because the entry route swallowed its own redirect (#296).
  The entry route and the app layout now share one session check, so a visit
  makes one `/auth/me` instead of two; signing out or a 401 clears every
  cached query of the previous user, and the event stream no longer refetches
  the session (#324).

## v0.6.0 - 2026-10-21

### Upgrade notes

- Upgrade both images together, as always: they are published under one tag
  and the deploy stack names both. The switch image itself has no functional
  change in this release; only its documentation changed (a trunk needs a
  mounted gateway file, see Fixed). The application adds migration 00042,
  which runs at startup: campaign contacts gain `last_attempt_id` and
  `last_call_id` (new columns with a CHECK that both or neither are set),
  backfilled from each contact's latest finished attempt, and `callbacks`
  gains an index on `call_id`. Nothing is dropped or narrowed.
- On every start the server now gives a phone from `AICC_EXTENSION_RANGE` to
  each AGENT or SUPERVISOR agent identity that has none, suspended accounts
  included, keeping its agent id, and mirrors the repaired agents to
  mod_callcenter. An exhausted pool is logged and does not stop the server.
  A binding cleared on purpose with `PUT /agents/{agentId}` therefore does
  not last for a call-taking account: it gets a phone again on its next save
  or the next start (#268).
- HTTP tools now connect only through the new outbound host policy, do not
  follow redirects (a 3xx fails the tool) and no longer use the
  `HTTP_PROXY`/`HTTPS_PROXY` environment. Private and loopback addresses stay
  reachable without configuration, and the host of `AICC_BOT_BACKEND_BASE` is
  always allowed, so existing flows load and send the same requests as
  before. Link-local, cloud metadata and unspecified addresses are refused
  even for that host. A tool that names a public backend with the new
  `baseUrl` needs that host in `AICC_TOOL_ALLOWED_HOSTS` (#286).
- The server now refuses to start when `AICC_TOOL_ALLOWED_HOSTS` is
  malformed, including a bare `*` or a single-label wildcard such as `*.com`.
  With the AI leg enabled, publishing a flow whose HTTP tool header references
  an unset `AICC_TOOL_SECRET_<NAME>` is refused; saving it as a draft only
  warns (#286).
- API contract: `POST /calls` can now answer `202` (same body as `201`) when
  the switch has not confirmed the placement; the customer may still be
  called, so a client must not place the call again under a new `callId`
  (a retry with the same `callId` answers `200` with `isDuplicate`). A link to
  the switch that is down answers `503 SWITCH_DOWN` there, as every other call
  operation does, instead of `502` (#221). `CampaignContact` gains
  `lastCallId` and `lastAttemptId`, and `GET /callbacks` gains a `callId`
  filter (#188). `User` gains a required `locale`, and `Identity.locale`
  (`/auth/login`, `/auth/me`) is now a string that reads `en` when the account
  never chose one, instead of `null` (#289). `PUT /users/{userId}` gives a
  call-taking account without a phone one, or answers
  `409 EXTENSION_POOL_EXHAUSTED` (#268). Hold, retrieve and transfer declare
  the `409 OPERATION_NOT_ALLOWED_FOR_CALL_TYPE` they already answered on an
  INTERNAL call (#269). A transfer requested by an agent who is not on the
  call is now refused with the declared `403 NOT_CALL_PARTY` (#239). Nothing
  was removed, and `make api-breaking` against v0.5.0 reports no breaking
  change.
- New settings, both optional: `AICC_TOOL_ALLOWED_HOSTS` (empty lists nothing)
  and the `AICC_TOOL_SECRET_<NAME>` family, one variable per secret.
  `.env.example` describes both.
- Building from source needs Go 1.27.3 or later (#294).
- The seeded `campaign_lead_followup` flow changed (see Fixed). The seed never
  replaces a flow that already exists, so a deployment seeded earlier keeps
  its published revision; load the new one from
  `internal/seed/flows/campaign_lead_followup.json` with `aicc flowadd` if you
  use it.

### Added

- HTTP tools can reach a backend of their own, authenticate to it and take
  more time. A tool's `http` block gains `baseUrl` (an absolute `http`/`https`
  URL that overrides `AICC_BOT_BACKEND_BASE` for that tool), `headers`,
  `timeoutMs` (default 5000, from 500 to 10000) and `query`, and `path` may
  reference required arguments and slots. Substituted values are escaped so a
  model-supplied value cannot change the host or leave its path segment; an
  empty, `.`, `..`, object or list value is refused before any connection, as
  a failure the model can correct. A header value references a secret as
  `{secrets.NAME}`, resolved from `AICC_TOOL_SECRET_<NAME>` when the call is
  made; the value is never stored in the flow, returned by the API, logged or
  shown to the model. `Authorization`, `Cookie` and any header whose name
  contains `auth`, `token`, `key`, `secret` or `password` must reference a
  secret, and a secret may appear only in a header value. Logs carry the path
  template and query parameter names, never rendered values. Which hosts a
  tool may reach is the deployment's outbound host policy, decided on the
  resolved address as the connection is made (`AICC_TOOL_ALLOWED_HOSTS`, see
  Upgrade notes); a refusal fails the tool and logs `http tool connection
  refused by the outbound host policy` with the host, address and rule. Every
  field is checked at load. Anyone who can write flows (`config:write`) can
  send any configured secret to any host the policy allows, so grant it only
  to people trusted with those secrets. `aicc flowsim` sends a placeholder for
  every secret. Guide: `docs/flow-authoring.md` 2.4.1 (#286, part A).
- Campaign leads link to their call by id: a campaign contact names its
  latest finished attempt and that attempt's call (`lastAttemptId`,
  `lastCallId`), and `GET /callbacks?callId=` returns the callback a HIGH lead's
  call filed. The Leads tab resolves a HIGH lead's callback this way instead
  of matching phone digits, so two campaigns reaching one number no longer
  show each other's callback, and it links to the call record only when the
  attempt rang (#188).
- "Assign a phone" on the users screen, for an AGENT or SUPERVISOR account
  that has no phone. It saves the account unchanged; `PUT /users/{userId}`
  now provisions the phone for any call-taking account without one, not only
  for a promoted administrator, and keeps the existing agent id with its
  state history and wrap-ups (#268).
- An isolated end-to-end environment for outbound calls (`deploy/e2e/`,
  `make e2e-up`, `e2e-smoke`, `e2e-campaign`, `e2e-capacity`, `e2e-down`):
  PostgreSQL, the published switch image, the application built from the
  checkout, the mock provider and a scripted callee on one internal network
  with no way out, guarded against real keys, real trunks and public
  endpoints before anything starts. It places an AI outbound call through the
  public API and checks the dialog and the CDR; runs campaigns of US and
  Chinese numbers through busy, rejected, invalid, unanswered, early-media,
  do-not-call, answered and retried cases and SIP response probes, with
  run-wide invariants (provider sessions equal answered dialogs, no redial
  after an answer, capacity released, one CDR per placed attempt); and checks
  bot-slot overflow and the DID line limit. It runs in CI on changes to the
  paths it covers. Built on two test tools that are not shipped in the
  release images or bundle: `aicc-calleesim`, a SIP callee that plays a
  scenario per number and attempt, and a scenario mode for
  `aicc-mockprovider` with scripted speech, tool calls and session end
  (#242, #243, #244, #245, #246, #247).
- `make test-stress PKG=... [RUN=...]` for contributors: runs tests with
  `-race -count=20 -cpu 1,2,8` on a few CPUs kept busy by a parallel test run
  and busy loops, as a loaded CI runner would. A change that adds or alters a
  test with goroutines, fakes, sockets or timers runs it, and
  `CONTRIBUTING.md` describes it with the injected-sleep check (#255).

### Changed

- An internal call (one extension calling another) no longer puts either
  agent into after-call work. Wrap-up starts when an agent's own answered leg
  hangs up on a call that is not INTERNAL, decided by the call type stamped at
  creation, so an internal call transferred out to a customer still owes no
  wrap-up. Calls a SIP phone dials by itself are still typed INTERNAL whatever
  they dial (#77), so until that is fixed such a call to a customer number
  opens no wrap-up either; the browser phone cannot place one (#272).
- `isAutoAnswer` on an agent now does only what its new description says: the
  phone answers a call a queue delivers without ringing. A direct dial, a
  transfer or a colleague's click-to-dial to that extension rings and is
  answered by hand; the agent's own click-to-dial still answers their phone by
  itself. Transfers used to auto-answer at every extension, flagged or not,
  only because of the leaked header fixed below (#266).
- Agent-placed calls in the CDR journey: when the agent who placed a call
  handed it on (to a colleague, a queue or an outside number) and left before
  it ended, the journey keeps an `AGENT` leg for them, timed by their own
  bridges, and every journey is now listed in the order its legs joined. A
  call the agent stayed on is still one trunk leg. The `AGENT` leg of an agent
  who dialled a bot now counts their bridged time rather than answered to
  released. The demo history gains such calls, and `AICC_SEED=fresh` removes
  contacts only for the inbound calls the seed created (#267).
- Go 1.27.3 and newer `golang.org/x/net`, `golang.org/x/crypto` and
  `google.golang.org/grpc`, for reported vulnerabilities in code the server
  calls (certificate verification, HTTP/2, `net/http`, `crypto/tls`,
  `html/template`) (#294).

### Fixed

- An AI outbound call or click-to-dial whose originate reply was late, because
  the switch had stalled, was answered `502 SWITCH_DOWN` while the switch went
  on to place it: the customer's phone rang for a call the client had been
  told failed, a retry with the same `callId` would have dialled again, a
  campaign counted `ORIGINATE_FAILED` for a ringing phone, and a click-to-dial
  agent leg could sit parked with nothing to transfer it. A late reply is now
  an unconfirmed placement: `POST /calls` answers `202`, the line, business
  data and answer handling stay held, and the placement is tracked for the
  answer window plus a margin. A channel the switch creates in that time is
  the call, handled like any other; a failure the switch reports is recorded
  with its own cause; if nothing happens, a FAILED CDR with `hangupCause`
  `PLACEMENT_UNCONFIRMED` is written. A channel created after that is hung up
  (`ALLOTTED_TIMEOUT`) and its own record supersedes the failed one.
  Concurrent requests with one `callId` dial once, and a campaign attempt in
  this state stays in flight until it can be settled from a record or as
  `UNKNOWN` (#221).
- A click-to-dial's auto-answer request (`Call-Info: answer-after=0`) no
  longer reaches the carrier or any leg dialled after the agent's: it is
  removed when the agent's own leg answers, so a call transferred to another
  extension rings there instead of being answered without ringing (#266).
- `POST /calls/{callId}/transfer` moved the customer of any call whose id an
  agent held, even one they were not on. It now requires the requesting agent
  to have a live leg on the call and answers `403 NOT_CALL_PARTY` otherwise,
  sending nothing to the switch (#239).
- Saving an account no longer clears the person's UI locale. `User` never
  returned `locale`, so a read-modify-write had nothing to send back; it now
  reads the stored value, or `en`, and the edit dialog and "Assign a phone"
  send it back (#289).
- The Realtime client no longer waits forever on a `response.create` the
  engine silently ignores, which left later lines queued and tool results
  waiting for a turn that never came. An unanswered request is given up after
  a bounded wait: a line waiting behind it is asked for instead, otherwise the
  request is retried once (a line with its direction put in the conversation),
  and a retry that is not answered either is dropped. A request that was only
  late still gets one turn. Each case logs one WARN and counts
  `aicc_provider_response_unanswered_total`. Doubao is unaffected (#231).
- A hangup that moves the call into a terminal phase with a closing line now
  waits for a later turn that played audio: an audio-less turn no longer runs
  the armed ending or counts as the line, and a repeated hangup with nothing
  said since is refused once with `CALL_ENDING`, asking for the line. A model
  that insists is hung up after that turn plays; one that never speaks ends at
  the cap with a warning (#207).
- The seeded `campaign_lead_followup` flow hears a change of mind: after a
  HIGH, MEDIUM or LOW stance the bot confirms in one sentence and asks once
  whether there is anything else, records again if the stance changes, and
  hangs up on "nothing else", a goodbye or silence. A clear no (`NONE`) and
  `DO_NOT_CALL` still end the call at once (#206).
- An audit row is no longer lost when the client disconnects after the
  handler answered: the trail, and the record of a revealed extension
  password, are written on a context detached from the request, with a
  timeout so a stalled database cannot hold the request (#273).
- Copy buttons work over plain HTTP, where the browser has no clipboard API:
  the extension SIP password, the API key shown once and the cockpit's call
  id. "Copied" appears only after a confirmed copy; otherwise the button asks
  for Ctrl+C (⌘C) and selects the value (#290).
- The "Set up your phone" card opens soon after the page loads when the page
  carries no sign of the phone extension, instead of after a full run of
  unanswered hellos, and its first step is already ticked or unticked when it
  opens. A page the extension has marked keeps the full run (#292).
- Docs: the switch's READMEs and its Docker Hub page called
  `PSTN_GATEWAY_HOST`/`PSTN_GATEWAY_PORT` the whole trunk configuration. The
  image ships no gateway: a trunk is a gateway file in
  `conf/sip_profiles/external/` and an outbound route in
  `conf/dialplan/aicc/`, and without the gateway outbound calls fail with
  `INVALID_GATEWAY` (#251).

## v0.5.0 - 2026-10-16

### Upgrade notes

- Upgrade both images together. The switch image changes `aicc_outbound.lua`
  (it stamps and exports `aicc_did` on the outbound trunk leg, which the DID
  line limit counts). The application adds migrations 00035 to 00041, which run
  at startup: post-call transcription, the do-not-call list, campaigns and
  their contacts and attempts, the CDR's `campaign_id`, the DID's
  `max_outbound_channels`, and a data correction that clears `has_recording` on
  CDR rows no stored recording backs (#196). Nothing is dropped or narrowed.
- Breaking: the Gemini provider is removed. A deployment with
  `AICC_PROVIDER=gemini` no longer starts; choose `openai`, `grok`, `qwen`,
  `gateway` or `doubao` and set that provider's key before upgrading (see
  Removed).
- Flows are re-validated at the start of every call. A flow that names a slot
  nothing in it writes no longer loads, so its calls are refused until it is
  fixed; check each custom flow with `aicc flowadd` before moving traffic (see
  Changed).
- The server now refuses to start when `AICC_OUTBOUND_ENDPOINT` is set to
  anything but a `sofia/` dial string holding exactly one `%s`, when
  `AICC_TRANSCRIBE_MODEL` names a model the qwen client does not accept, and
  when any of the new settings below is malformed or out of range.
- API contract: new operations for campaigns (`/campaigns`, `/campaigns/settings`,
  `/campaigns/{campaignId}` and its `start`, `pause`, `resume`, `cancel`,
  `contacts` and `attempts`), the do-not-call list (`/dnc-numbers`) and
  post-call transcription (`/calls/{callId}/transcription`), under the new
  scopes `campaigns:read`, `campaigns:write`, `dnc:read` and `dnc:write`. The
  CDR gains `campaignId`, the DID gains `maxOutboundChannels` and
  `isCampaignReady`, `POST /calls` gains the refusals `NUMBER_ON_DNC`,
  `DID_NOT_OUTBOUND` and `DID_CHANNELS_EXHAUSTED`, and the event stream gains
  `CAMPAIGN_UPDATED`. Nothing was removed. A call that ends without a stored
  recording no longer reports `hasRecording: true`.
- New settings, all optional: `AICC_BOT_NO_INPUT_TIMEOUT`,
  `AICC_OUTBOUND_RING_TIMEOUT`, `AICC_OUTBOUND_SIP_HEADERS`,
  `AICC_DEFAULT_COUNTRY_CODE`, `AICC_OUTBOUND_DIAL_FORM`,
  `AICC_OUTBOUND_HOURS`, `AICC_OUTBOUND_MAX_RINGING`,
  `AICC_CAMPAIGN_FREQUENCY_WINDOW`, `AICC_TRUNK_BREAKER_COUNT`,
  `AICC_PROVIDER_BREAKER_COUNT`, `AICC_BOT_INBOUND_RESERVE`,
  `AICC_OVERFLOW_HOLD`, `AICC_OVERFLOW_TIGHTEN_RATE`,
  `AICC_OVERFLOW_STOP_RATE`, the `AICC_POSTCALL_TRANSCRIBE_*` family and
  `XAI_API_KEY`. `.env.example` lists each with its default. A deployment that
  keeps a do-not-call list and dials national numbers should set
  `AICC_DEFAULT_COUNTRY_CODE`; `aicc doctor` warns when it is empty and the
  list is not.
- An outbound call that rings past the 60 second answer window is now hung up
  when it answers late, and every outbound leg rings for at most
  `AICC_OUTBOUND_RING_TIMEOUT` (default 45 s).

### Added

- Campaigns: AI outbound campaigns. A campaign dials an imported contact list
  from one DID, every answered call talks to that DID's flow, and each contact
  yields a structured lead. The customer is dialled first and the bot leg
  exists only once they answer, so an unanswered call costs no bot session.
  Campaigns are AI-only: a flow that can `transfer_to_agent` is refused on
  create and start, and while a running or paused campaign dials from its DID
  (`CAMPAIGN_FLOW_HAS_TRANSFER`, `CAMPAIGN_DID_NOT_OUTBOUND`). A campaign has a
  calling window checked against the callee's time zone (per contact, else the
  campaign's) and the deployment's outer hours, a ring timeout, a retry policy,
  and a state machine of DRAFT, RUNNING, PAUSED, COMPLETED and CANCELLED, with
  racing transitions decided by the database. The dialer writes each attempt
  before it dials, classifies the outcome (busy, no answer, answered,
  transient and originate failures, bot failures) and schedules retries.
  Consecutive trunk failures or bot failures pause a campaign
  (`AICC_TRUNK_BREAKER_COUNT`, `AICC_PROVIDER_BREAKER_COUNT`). After one
  campaign reaches a number, no other campaign dials it for
  `AICC_CAMPAIGN_FREQUENCY_WINDOW`. Contacts are imported up to 5000 per
  request with a result per row, numbers canonicalised to E.164. API:
  `/campaigns` with `campaigns:read` and `campaigns:write`; the SPA has the
  campaign, do-not-call and line-limit screens. Design:
  `docs/design/10-campaigns.md` (#89, #154, #163, #164).
- Campaigns keep bot capacity for inbound and bound the over-dial: admission
  counts the answers a campaign's ringing legs are expected to bring instead
  of one bot slot per leg, and stops short of `AICC_BOT_INBOUND_RESERVE`
  slots (unset keeps a small default share free). An answered outbound call
  that finds no free bot slot is held for `AICC_OVERFLOW_HOLD` (default
  1500 ms) and then hung up as `OVERFLOW`; a campaign whose answered calls
  overflow beyond `AICC_OVERFLOW_TIGHTEN_RATE` plans more cautiously, and above
  `AICC_OVERFLOW_STOP_RATE` stops over-dialing until the rate falls
  (`AICC_OUTBOUND_MAX_RINGING` bounds the legs ringing at once) (#158, #165).
- Do-not-call list: `GET`/`POST /dnc-numbers` and `DELETE /dnc-numbers/{number}`
  (scopes `dnc:read`, `dnc:write`). A destination on the list is refused with
  `422 NUMBER_ON_DNC` on every outbound path, click-to-dial included, and no
  CDR is written; the campaign dialer checks it before every call. A national
  number is compared after completing it with `AICC_DEFAULT_COUNTRY_CODE`;
  with that empty it cannot be matched and the call goes through, so set it on
  a deployment that keeps a list. A customer who asks not to be called is added
  by the flow (`record_lead` with `DO_NOT_CALL`) (#162).
- Flow tool `record_lead` on campaign calls: the bot records the call's
  conclusion (`intent` `HIGH`, `MEDIUM`, `LOW`, `NONE` or `DO_NOT_CALL`, and
  notes) on the call's attempt. At the end of the call `DO_NOT_CALL` adds the
  number to the do-not-call list and `HIGH` files one callback on the
  campaign's follow-up queue. A campaign call is offered neither
  `transfer_to_agent` nor `take_message`. The seed gains the
  `campaign_lead_followup` flow on 95061 (English) and 95062 (Chinese); no
  campaign is seeded (#166).
- Campaign reporting: the CDR carries `campaignId` and `GET /cdrs` filters on
  it, a webhook subscription can filter on `campaignId`, and `CAMPAIGN_UPDATED`
  events on the stream tell supervisors when a campaign moved (#167).
- `maxOutboundChannels` on a DID (`/dids`): how many outbound calls the number
  may carry at once, as the carrier sells lines per number. Unset is no limit.
  A single call or click-to-dial over the limit answers
  `409 DID_CHANNELS_EXHAUSTED` with no CDR, and a campaign waits. The switch
  stamps the DID on the trunk leg (`aicc_did`) so hand-dialled legs count too
  (#160, #165).
- The campaign contact importer in the web app reads Excel workbooks (`.xlsx`)
  as well as CSV, with the same mapping, preview and rejected-rows download
  (#192; thanks @javayou13131).
- `aicc flowsim`: replays a scripted scenario against a flow on the real flow
  engine with no telephony and no model, and `go test ./internal/flowsim` runs
  it for every seed flow. A second tier lets text models play the bot and the
  caller. Every seed flow ships with scenarios. Guide:
  `docs/flow-authoring.md` section 8 (#85).
- `AICC_OUTBOUND_RING_TIMEOUT` (default `45s`, at least `5s` and below the
  60 second answer window): how long an outbound leg, AI outbound or
  click-to-dial, rings before the switch gives up. A single call used to ring
  for as long as the carrier allowed, and an answer after the window was
  bridged to nobody and left parked; it is now hung up (`ALLOTTED_TIMEOUT`)
  (#155).
- `AICC_OUTBOUND_DIAL_FORM`: how the campaign dialer writes a number to the
  trunk, `E164` (default), `E164_NO_PLUS` or `NATIONAL`, for a trunk that
  refuses the default. Campaigns store and compare E.164 whatever it is
  (#164).
- `AICC_DEFAULT_COUNTRY_CODE` completes a national number for the do-not-call
  check and contact import. The compose stack sets it to `86`; the
  application's own default is empty. `aicc doctor` gains a `WARN` status and a
  `dnc_country_code` check that uses it; a `WARN` does not change the exit
  status (#162).
- `AICC_PROVIDER=grok`: xAI Grok Voice (`grok-voice-3.0`, key in `XAI_API_KEY`)
  as a profile on the Realtime client, with G.711 passed through untouched. The
  client now ignores the `ping` event, treats cumulative
  `...input_audio_transcription.updated` as partial text, and counts a
  `...transcription.completed` as final only when its `status` is absent or
  `completed`, so each caller utterance is one transcript line. A refused
  `response.cancel` with nothing active is no longer reported as an error.
  Grok drops a per-response instruction override once the conversation has a
  turn, so on that profile every mid-call spoken line is first put in the
  conversation as a caller message (profile trait `IgnoresOverrideOnceTalking`).
  `aicc doctor` and the installer (`--provider grok`) know the provider. Findings:
  `docs/design/grok-findings.md` (#226).
- Flow tools can keep a list across their calls: `collect` on an HTTP tool
  appends a rendered value (`{args.x}`, `{slots.y}`) to a list slot after each
  successful call for which its optional `when` condition holds, without
  duplicates and at most 20 values. `{slots.<slot>}` renders the list and
  `<slot>.count` its size, so a transition can branch on it. Checked at load
  (`docs/flow-authoring.md` 2.6.1) (#116).
- Post-call transcription of recordings with `qwen-audio-3.1-asr-flash`, off by
  default (`AICC_POSTCALL_TRANSCRIBE_ENABLED`, plus an HTTPS endpoint and
  `ALIYUN_API_KEY`). A finished call's stereo recording is split into its two
  channels, cut into clips of at most 4.5 minutes and sent to the model; the
  segments are stored apart from the live transcript and read with
  `GET /calls/{callId}/transcription`. Calls whose live transcript already
  covers both channels are skipped, and recordings outside a minimum and
  maximum length are too. A daily audio cap, retries with backoff and a
  concurrency limit bound the cost. `POST /calls/{callId}/transcription`
  (scope `quality:review`) asks for a call to be transcribed or transcribed
  again; it answers `409 TRANSCRIPTION_DISABLED` when the feature is off and
  `429 RATE_LIMITED` at the cap. `aicc transcribe-recordings` plans and runs
  the same work over existing recordings, with a dry run that prints the audio
  minutes (#27).
- `AICC_OUTBOUND_SIP_HEADERS`: `Name=value` pairs, separated by `;`, added as SIP
  headers to the AI outbound customer leg only (not click-to-dial, not the
  bridge to the bot). A deployment behind FreeSBC sets `X-FSBC-Out=1` so the AI
  leg carries the same loop marker the dialplan stamps on click-to-dial legs;
  the application names no SBC vendor itself. Names must start with `X-`, stay
  out of the `X-AICC-` namespace and be unique; values cannot contain `;`,
  braces or control characters. A malformed value refuses startup and names the
  pair (#62).
- `AICC_BOT_NO_INPUT_TIMEOUT`: how long the bot waits for the caller before a
  dead-air `NO_INPUT`, as a Go duration from `2s` to `60s` (default `8s`, the
  old fixed value; it cannot be turned off). A malformed or out-of-range value
  refuses startup (#49).
- `global.temperature` in a flow sets the model's sampling temperature, in
  `0 <= t < 2`, published and versioned with the persona like `global.voice`.
  Absent keeps the provider's default, so existing flows are unchanged. The
  qwen client sends it; openai, grok, gateway and doubao do not (grok accepts
  the field but it showed no effect) and ignore it, and the server logs that
  once. The bot detail page
  shows the value (#11).
- Slot tools: a flow tool with `"kind": "slot"` records a fact the caller
  states into a declared slot (`slot`, optional `enum`), so it survives the
  model's own context and can be read back with `{slots.<slot>}` in an
  instruction, an announce, an HTTP body or a transition condition. An empty
  value, one over 256 characters or one outside the enum is refused and
  nothing is stored. Every tool call also keeps its scalar arguments as
  `<tool>.args.<k>`, and a call placed with business data starts with it as
  `userData.<k>`. The seed `lead_qualification` flow records interest, budget
  and timeline this way. Authoring guide: `docs/flow-authoring.md` §2.8 (#13).
- `GET /campaigns/settings` (scope `campaigns:read`): the deployment's outer
  calling hours (`AICC_OUTBOUND_HOURS`), the defaults a create applies
  (`maxConcurrent`, `ringTimeoutSec`, the retry policy) and the limits the
  server enforces, built from the same values it validates against. `DID`
  gains a read-only `isCampaignReady`: enabled, allows outbound, and a
  published flow that cannot transfer, the same rule `createCampaign` applies.
  Creating a campaign now publishes one `CAMPAIGN_UPDATED` (status `DRAFT`),
  shortly after the `201`. The campaign form reads all three, and pre-validates
  the calling window and numeric limits before sending (#189).
- Authoring guide for flows (`docs/flow-authoring.md`): where business rules,
  knowledge and long operations belong, the closing rule, and how to verify a
  flow. Its worked example is now the seeded `plan_change` flow, reworked to
  match: one `plan_check` decision tool (`OK_TO_CHANGE`, `NEED_ID_VERIFY`,
  `NEED_HUMAN`, `NOT_FOUND`) replaces the account lookup and the in-contract
  prompt rule, `kb_search` answers fee and policy questions, `plan_submit`
  returns a ticket that `plan_status` follows, and a `NEED_HUMAN` or refused
  submit hands over with the decision and reason in the transfer summary. The
  mock backend serves `/api/plan/*` and `/api/kb/search` in place of
  `/api/bb/*`, with a fixture number per decision (#83).

### Changed

- Recovery: on start and on every reconnect to the switch, the application
  reads the switch's live channels and adopts the ones it does not own. A ringing
  outbound leg is re-armed for what is left of its answer window; a leg whose
  window is spent, an answered leg still parked, and a customer leg bridged to
  the bot with no session in this process are hung up. Outbound admission opens
  after the first pass, so a placement made during startup answers `503
  SWITCH_DOWN` if the switch never reports (#157).
- An originate that never made a channel is now recorded with its cause: the
  application consumes the switch's background-job result, so a refused or
  failed dial is a CDR with a reason instead of a call that silently vanished
  (#156).
- An answered AI outbound call reserves its bot slot before it is bridged, and
  waits for a free one instead of being bridged into a refused session (#158).
- Providers: the code kept only for Gemini is gone from the provider
  interface, with no change to any call: the unused tool-result hint, the
  greeting cue, semantic turn detection and its qwen `smart_turn` hold, and two
  event fields nothing read. Every call already used the fixed `server_vad` turn
  detection, and `RequiresTerminalAnnounce` and the tool-result variant of it
  became one capability (#225).
- A flow whose `{slots.x}` (in an instruction, an announce or an HTTP body) or
  transition condition names a slot nothing in the flow writes no longer
  loads. Such a reference used to render as empty or never match. The
  published revision is re-validated at the start of every call, so such a
  flow refuses its calls after the upgrade until it is fixed: check each
  custom flow with the new binary (`aicc flowadd` validates before it stores)
  before moving traffic to it. None of the seed flows is affected (#13).

- The server now refuses to start when `AICC_OUTBOUND_ENDPOINT` is set to
  anything but a `sofia/` dial string holding exactly one `%s` (loopback never
  worked for AI outbound calls). Unset is still allowed.

- Live transcription on the qwen recogniser now defaults to
  `qwen-audio-3.1-asr-flash-message` (was `qwen-audio-3.0-asr-flash-streaming`).
  The client asks this model for live partials and leaves out the parameters it
  does not support. Set `AICC_TRANSCRIBE_MODEL` to keep a `-streaming` or
  `fun-asr-*` model; their parameters are unchanged.
- The server now refuses to start when `AICC_TRANSCRIBE_MODEL` names a model
  outside the DashScope-native families on the qwen client (a typo used to fail
  only after the first call finished, with "Model not exist.").
  `qwen3-asr-flash-realtime` is refused explicitly: it speaks the OpenAI dialect.
- The embedded web app is served gzip-compressed to clients that accept it.
  The build writes a `.gz` beside each compressible file and the server picks
  it by `Accept-Encoding`; nothing is compressed at request time, and the API
  and `/events` are untouched. The index page at `/` is now `no-cache`, like
  the SPA fallback (#64).
- CDR and audit-log listings with an open time bound (`from` only, `to` only
  or neither) now use the time index under a generic query plan too. Results
  are unchanged: `from` is inclusive, `to` exclusive (#63).

### Removed

- The Gemini voice provider. `AICC_PROVIDER` now accepts `openai`, `grok`,
  `qwen`, `gateway` and `doubao`. Gemini could not apply a mid-call instruction change,
  which every other engine does at once (measured live on 2026-10-15), so the
  provider and the machinery that existed only for it are deleted: the client,
  the `PROVIDER_SESSION_EXPIRED` failure cause and its handling, the
  `aicc_provider_sessions_expired_total` metric and `AICC_GEMINI_STRICT_TESTS`.
  Migration: a deployment with `AICC_PROVIDER=gemini` no longer starts and must
  choose another value (`openai`, `grok`, `qwen`, `gateway` or `doubao`) together with
  that provider's key; `GEMINI_API_KEY` is ignored, and the installer no longer
  offers `--provider gemini`. New calls no longer end with hangup cause
  `PROVIDER_SESSION_EXPIRED`, and the metric is no longer produced; call records
  written earlier keep that cause and are still listed and reported as before.
  The evidence record is now an archive note,
  `docs/design/gemini-findings.md` (#224).

### Fixed

- Post-call transcription of a click-to-dial recording no longer swaps the
  speakers: the recording is made on the agent's leg, so the agent's speech
  is labelled as the agent's, as the live transcript labels it (#161).
- An outbound call whose callee declined (`USER_BUSY`) is recorded as
  `BUSY` instead of `NO_ANSWER`. Earlier rows are not rewritten (#180).
- The browser phone's widget is withdrawn whenever the page stops having a
  phone, not only on sign-out: an expired or revoked session, or a role change,
  used to leave a dead phone on the sign-in page or a blank tab. A page whose
  session is gone goes to `/login` (#217).
- A dialled number with a leading `+` (E.164) is accepted by click-to-dial and
  `POST /calls` instead of being refused as not dialable (#159).
- AI outbound calls (`kind: AI_OUTBOUND`, and so every campaign attempt) are
  now recorded when their DID records. The answered customer leg had been
  bridged straight to the bot with no recording started, while the CDR still
  said `hasRecording: true`. The recording now starts on that leg before the
  bridge: one stereo file, the customer on the left and the bot and then any
  agent on the right, filed under the call's start date. `hasRecording` now
  means a recording was stored. The bot ledger no longer writes the DID's
  setting, and a later CDR write cannot clear the flag (#196).
- A silent caller on an engine that takes no text cue (Doubao) is now closed. The
  reprompt after the first dead-air NO_INPUT failed, no turn followed, and
  nothing watched the silence again, so the NO_INPUT count stayed at one and
  neither the flow's rule nor `global.closingTarget` could fire (#228). A
  failed reprompt now restarts the dead-air watch.
- The phone setup card no longer stays up with "Allow this site" unticked
  when an agent reaches the cockpit by typing its address. Chrome had
  prerendered the page, and web-sip-phone up to 1.1.1 withdrew from a
  prerendered page for good. The fix is in the extension and needs
  web-sip-phone 1.1.2 or later; requirement R10 in
  `docs/web-sip-phone-protocol.md` records it (web-sip-phone#30).
- The `mobile_support` flow no longer asks for the order number again, or says
  it did not hear it, when the caller asks about "my order" after looking up
  several. It keeps the orders found, answers for the only one directly, and
  asks which one, naming only those, once two were found; a number that was
  not found is never offered (#116).
- The browser phone's widget no longer shows on administrators' pages or the
  sign-in page, where it read "Not connected / Not configured" as if a phone
  were broken. The page declares that only a page with a phone shows it; agents
  keep theirs, and a ringing or live call shows it on every tab. Needs
  web-sip-phone 1.1.1 or later; an older extension shows it everywhere, as
  before (#204).
- `POST /calls` with kind `AI_OUTBOUND` no longer presents a number that does
  not allow outbound calls as the caller id: it answers `422 DID_NOT_OUTBOUND`
  and places nothing. `aicc flowadd -did` now says that the number it creates is
  inbound only and how to open it for outbound (#179).
- AI calls: a bot no longer says its closing line and then leaves the call
  open until the dead-air timer. The seeded closing phases that asked the model
  to speak a goodbye and then call `hangup` (`lead_qualification`,
  `early_collections`, `campaign_lead_followup`) are now terminal phases with an
  `announce`, or tool-first, and `docs/flow-authoring.md` states the rule. On
  the Realtime clients one batch of tool results now asks for one response, not
  one per result (no more `Cannot create response while another response is in
  progress` WARNs); a non-terminal phase change sends the new instructions
  before the tool answer asks for a turn; the dead-air cue tells a bot that has
  closed the conversation to call `hangup` instead of repeating its question;
  and the unbacked-claim check reads "Thanks for your time", "have a great day"
  and "祝您生活愉快" as farewells. A caller who speaks over the start of the closing
  line (more than 1.5 s of it still unplayed) is now answered before the armed
  hangup or transfer runs, instead of the call ending on their question; speech
  over its last 1.5 s still ends the call at once. The grace cap covers every
  answer to such an interruption, not only the first, and a `transfer_to_agent`
  or `hangup` the armed ending makes pointless is refused (`CALL_ENDING`) so the
  model does not promise a transfer that will not happen; after such an
  interruption the model's first bare `hangup` is refused once, and only a turn
  that played audio runs the ending. A bot that says goodbye in
  words without calling `hangup`, followed by a silent caller, is closed through
  `closingTarget` instead of being asked "are you still there?". `early_collections`
  now has an owner-refuses branch in `greet`, no model-spoken goodbye in its
  `hangup` rule, and `maxTurnsWithoutTool: 10` (#147).
- A call the bot answered and finished alone had its CDR start at the bot
  session's start: `startedAt` equalled `answeredAt` and `ringSec` was 0, so an
  AI outbound call's ringing was missing from the ledger. The row now takes
  `startedAt` from the call's creation (the originate, on an outbound call) and
  `answeredAt` from the carrier-facing leg's answer, so `ringSec` and `totalSec`
  include the ringing and `billSec` runs from the carrier answer. `botSec` and
  the flow's time budget still run from the bot leg. Historical rows are not
  rewritten (#181).
- Installer: on Linux, `.env` is root-owned and mode 0600, so the closing
  message's "the password is `AICC_SEED_PASSWORD` in `/opt/aicc/.env`" led to
  a `Permission denied`. The installer now also prints the command that reads
  it, `sudo grep AICC_SEED_PASSWORD /opt/aicc/.env` on Linux and the same
  without `sudo` on macOS, and `deploy/README.md` says the same (#123, #130;
  thanks @javayou13131).
- Docs: the compose commands for an installed stack (`aicc doctor` in
  `deploy/README.md`, and those in `docs/install-verification.md`) now carry
  `sudo` on Linux, where compose cannot read the root-only `.env` without it;
  the dump check of an upgrade runs its redirect as root too. macOS keeps the
  forms without `sudo` (#131).
- Cockpit: right after signing in, the phone setup card could ask an agent to
  allow a site the extension was already allowed on. The card now opens only
  after a full run of unanswered hellos, never before the extension's first
  answer; the extension removing and re-adding its marker on the page no
  longer reads as it having gone; the page asks again on window focus and
  every 10 seconds while nothing answers, so the card leaves without a reload
  when the extension comes back. Until the first answer the phone chip says
  "Connecting…", and the header's state timer says in a tooltip that it is the
  time spent in the current state (#187).
- Live transcription on `qwen` sends the call's language as `language_hints`
  on `qwen-audio-3.1-asr-flash-message` too. Since that model became the
  default, nothing told the recogniser which language a call was in, and the
  recognised language drifted within a call (an English "Hello." stored as
  `哈喽。`) (#127).

## v0.4.0 - 2026-10-10

### Upgrade notes

- Upgrade both images together. The switch image builds `mod_audio_stream`
  from our fork (see Changed), forwards the call type on a bot overflow in
  `aicc_queue.lua`, and takes the new optional `PSTN_GATEWAY_PROXY` setting.
  The database schema is unchanged. One migration corrects data: it clears
  `cdrs.has_recording` on every call that has no stored recording, so the CDR
  list stops offering recordings that cannot be played (#196).
- API contract: `POST /agent/login` no longer accepts `extensionNumber`. The
  body is optional and a body carrying any property is refused with
  `VALIDATION_FAILED` (422); the agent is always signed in at the extension
  bound to them. `PUT /agents/{agentId}`
  that changes or clears the bound extension of a signed-in agent is now
  refused with `CONFLICT`; the agent signs out first. `Presence` gains the
  optional `sipDomain`. Nothing else was removed.
- New settings, all optional: `AICC_BOT_RTP_DEAD_TIMEOUT` (default `5s`),
  `AICC_BOT_FIRST_MEDIA_TIMEOUT` (default `30s`),
  `AICC_BOT_GREETING_MEDIA_WAIT` (unset keeps the old behaviour), and the
  switch's `PSTN_GATEWAY_PROXY`. A negative or malformed duration is refused
  at startup.
- A bot call that receives no inbound media at all is now ended after 30
  seconds, not 5. A call whose media was flowing and stopped still ends after
  5 seconds.

### Breaking (API)

- `POST /agent/login` no longer accepts `extensionNumber` (#106, recorded as
  breaking in #125). The body is optional and a body carrying any property is
  refused with 422 `VALIDATION_FAILED`; the agent is always signed in at the
  extension bound to them. An integration fixes this by dropping the field, or
  by sending no body. Signing in at an extension other than your own is gone.
  To move an agent, change the binding with `PUT /agents/{agentId}`
  (`config:write`), which is refused with 409 `CONFLICT` while the agent is
  signed in. This shipped without a deprecation release: the customer base is
  small and each existing integration was told directly.

### Added

- Deploy: `AICC_BOT_GREETING_MEDIA_WAIT` holds the bot's first turn until the
  caller's inbound media has started. Behind a carrier that opens its media
  path seconds after the answer, the greeting was spoken into a path that did
  not exist yet and the caller never heard it. The model session still opens
  at call start. Unset greets as soon as the session is ready; `0` waits for
  the first inbound RTP however long; a positive value waits for it or that
  long. The logs now record `first media` and `first bot audio`
  (`isBeforeMedia`), and the metrics `aicc_bot_first_media_ms` and
  `aicc_bot_first_audio_ms{before_media}`, whether or not the setting is
  used (#98).
- Deploy: `AICC_BOT_RTP_DEAD_TIMEOUT` and `AICC_BOT_FIRST_MEDIA_TIMEOUT`
  make the bot's two media timeouts configurable; `0` turns one off (#97).
- Switch: `PSTN_GATEWAY_PROXY` sets the host and port the outbound
  Request-URI names, separately from `PSTN_GATEWAY_HOST`/`PORT`, the next hop
  the datagram goes to. A carrier behind FreeSBC v2 needs the two to differ.
  Unset, it follows the host and port, so existing deployments are
  unchanged (#61).
- API: `Presence.sipDomain` is the SIP domain this deployment's phones
  register at, readable without minting a session (#119).

### Changed

- Agents: the phone (`isDeviceRegistered`, `deviceAccount`) is read from the
  switch at the agent's bound extension on every surface: the `AGENT_*` and
  `DEVICE_*` events, `GET /agent/presence`, `GET /auth/me` and the `GET
  /agents` roster. An agent who is signed out is told about their phone, and
  a `DEVICE_*` event is published only when the state changed. Sign-in is
  only at the bound extension (#106).
- Switch: `mod_audio_stream` is built from our fork,
  `rasonyang/mod_audio_stream`, pinned at a commit whose code is the MIT
  release we already shipped; only the submodule URL changed, so it now
  fetches `libwsc` from our fork too. The image gains `mod_audio_stream.repo`
  as a label. Upstream relicensed the module to AGPLv3 after that commit and
  the fork takes nothing from it.
- Docs: the product has no carrier-line configuration screen or API. The
  switch holds one gateway, the SBC's, set once at install; everything about
  a carrier lives in the SBC's own management. The reference dialplan notes
  that an AI outbound leg carries no `X-FSBC-Out` marker (#62).
- Docs: the installer's "not yet verified" caveats for Docker Desktop and
  Linux distributions other than Ubuntu 24.04 are gone.

### Fixed

- AI calls: a carrier that opens its media path late no longer sends every
  inbound bot call to the fallback queue. The dead-media watch used to count
  from the start of the call, so a call that had received no packet yet was
  ended at 5 seconds; it now waits up to `AICC_BOT_FIRST_MEDIA_TIMEOUT` (30
  s) and logs `media never started` (#97).
- AI calls: speech at the moment playback ends cancels the dead-air watch.
  `NO_INPUT` could be reported over a caller who had just spoken (#95).
- AI calls: when a tool result changes a value the phase's instruction
  quotes without moving the call (a second `repair_status` lookup, say), the
  instruction is pinned again before the tool answer, so the next turn is not
  worded from the previous record (#48).
- CDR: a transfer the bot accepted but never handed over (the caller hung up
  during the closing line) keeps the bot's `botSummary` and `botReason` in
  the row's user data (#57).
- CDR: an agent's call to a bot number is the agent's call. The row is
  `OUTBOUND` from the agent's extension whether the bot hangs up, transfers
  or the agent hangs up first, with the agent as primary and legs
  `AGENT, BOT`; `bill_sec` is 0 because no carrier answered. It was written
  by the bot ledger with no agent, counted as bot containment and billed from
  the bot's answer (#76, #80, #104). The call type also travels on a bot
  overflow from a queue.
- CDR: a carrier call whose caller id equals a signed-in agent's extension
  is no longer written as the agent's call, nor written twice. Who placed a
  call is read from the originating leg's own extension, not from a number
  match (#105).
- Agents: `isDeviceRegistered` was false for an agent whose phone was
  registered but who had not signed in, and a stale true survived a later
  unregister (#37, #106).
- Web: the phone setup card ticks "install the extension" as soon as the
  extension is installed, before the site is allowed, instead of telling the
  agent to install what they already have (#81).
- Web: a browser that moved to another deployment, with the agent on the
  same extension number there, mints a phone session for the new deployment
  instead of staying registered at the old one with a chip saying Voice ready
  (#119).

## v0.3.0 - 2026-10-04

### Upgrade notes

- Existing flows without `maxDurationSec` now end AI calls after 15 minutes.
  Set `"maxDurationSec": 0` in a flow's `global` to keep the old behaviour.
- Upgrade both images together. The switch image adds a dialplan route and
  `aicc_did_route.lua` for an agent's call to a platform number, and sends the
  call's type to the bot as `X-AICC-Call-Type`, which the application now
  reads. The application adds migration 00034 (`unbacked_claims` on the CDR);
  migrations run at application startup.
- API contract: the CDR gains the optional `unbackedClaims` array and the
  `UnbackedClaim` enum. Nothing was removed.
- A queue call now rings the agent's phone for 30 seconds instead of 15
  before it counts as missed.

### Added

- Deploy: the one-line installer accepts `--provider gemini`, the fifth
  engine the application already answers on. Its key, `GEMINI_API_KEY`, is
  read from the environment like the others'.
- Flow DSL: `global.maxDurationSec`, the call's time limit counted from the
  bot answering. Unset (or `null`) means 900 seconds, `0` turns it off, and any
  other value must be between 60 and 3600. Gemini's own provider session cap
  (about ten minutes) comes before the 900 s default, so a gemini flow should set
  a lower limit (docs/provider-extension.md). At 80% of the limit the bot is told to
  wrap up. At the limit the call is transferred to the number's queue with
  reason `SESSION_LIMIT` when that queue is enabled; otherwise it moves to
  `global.closingTarget`, or hangs up after a goodbye (at once, with no
  goodbye asked for, when the bot never gave up the floor). The wrap-up steer
  counts the time left when it is rendered, and offers a transfer to a person
  only when that queue is open. The CDR records hangup
  cause `SESSION_LIMIT` and does not count the call as contained. New metric
  `aicc_bot_session_limits_total{outcome}`.
- AI calls: the bot is told, as a platform rule beside the confidentiality
  rule, never to say it is transferring the caller, looking something up,
  saving a message or ending the call unless it calls that tool in the same
  reply. A claim made anyway is detected from the bot's transcript, logged,
  counted in the new metric `aicc_bot_unbacked_claims_total{claim,provider}`
  and recorded on the CDR as `unbackedClaims` (`TRANSFER`, `LOOKUP`,
  `MESSAGE`, `FAREWELL`; database column `unbacked_claims`, migration 00034).
  It changes no call behaviour and not `isContained`; a containment figure
  that should not count a caller told something that never happened can
  leave those calls out (#44).

### Changed

- Telephony: a call the queue delivers rings the agent for 30 seconds (five
  rings on the browser phone), up from 15. Agents were missing calls they
  were reaching for, and one miss benches them. Benching after one missed
  call is unchanged.
- Click-to-dial types a call by its callee: a provisioned extension or a
  queue's number is `INTERNAL`, any other number (a DID or an external
  number) is `OUTBOUND`. This replaces a four-digit length rule. When the
  lookup fails the dial is refused rather than typed by a guess.
- Demo flows: the repair-status flow looks up a clearly spoken repair number
  at once instead of asking the caller to confirm it in the same turn; an
  unclear number is still read back first.

### Fixed

- Deploy: with `--no-demo` the installer's closing message says how to create
  the first administrator with `aicc useradd` (as root on Linux) instead of
  printing an admin password that was never seeded, and drops the demo-only
  "dial 95001" hint (#72).
- Deploy: `aicc doctor --wait` gives the switch's `aicc_bot` gateway up to 45
  seconds to come back UP after the application is recreated. A provider
  change followed by a rerun could print `FAIL BOT_GATEWAY_DOWN` for a stack
  that was healthy by the switch's next OPTIONS probe.
- Docs: `deploy/one-line-installer.md` now says where the generated admin
  password lives and how the voice provider's key is passed, kept and changed
  (#69, #70).
- AI calls: when the model calls `transfer_to_agent` or `hangup` again while
  the call's ending is already armed, the first ending stands. A repeat used
  to replace it, wait for a turn after the latest call and restart the 10 s
  cap, so the transfer ran ten seconds after the last repeat, and a `hangup`
  after a transfer could hang up a caller who had been told they were being
  put through. The repeat is answered as done and changes nothing (#25).
- CDR: a call the bot decided to transfer but never handed over (the caller
  hung up during the closing line) no longer carries the queue's `queueId`.
  The row was counted in the queue reports as a queue call answered inside
  the SLA, with a wait of 0 s, for a caller who never reached the queue (#44).
- Telephony: an agent who dialled a platform number (95001, say) from the
  browser phone was hung up with `NO_ROUTE_DESTINATION`. The call now reaches
  that number's flow, the same one a carrier's caller reaches, as one call
  with one id; the CDR row is `OUTBOUND` from the agent's extension (#74).
- Agents: an agent benched for a missed call who chooses READY is offered the
  next call at once. The switch kept them idle for up to a minute after the
  miss while callers waited (#51).
- AI calls: when the model asks for several tools in one response, each is
  judged in the phase the response was made in. The second tool used to be
  refused when the first one's result moved the phase, and the new phase's
  line pre-empted the answers still owed (#12).
- AI calls: an armed transfer or hangup whose closing line is queued behind
  other audio waits for the line to finish playing (plus 2 s) instead of
  cutting it off at the 10 s cap (#24).
- AI calls, interruptions and keypresses:
  - The tail of a response cut off by a barge-in is no longer played; a call
    used to hear 40-80 ms of the interrupted answer after every keypress.
  - A keypress while an ending is armed is recorded and leaves the closing
    line alone. It used to cut the line into fragments and delay the action.
  - A keypress takes the floor from a turn that is being generated but has
    not spoken yet, and on openai and gateway it now cancels the turn at the
    provider too (#55).
  - A text cue sent while a response holds the floor is answered when that
    response ends, instead of being refused and left unanswered (#55).
  - A function call cut off by a cancel is removed from the conversation, so
    qwen no longer says it is transferring without calling the tool.
  - The 800 ms echo guard runs from when the caller starts hearing the bot,
    so real speech over the start of a back-to-back answer is no longer
    swallowed (#58).
  - A turn flushed before any of it played is trimmed from the model's
    history. qwen accepts the trim but still behaves as if the line was
    heard (#53 stays open for qwen).
- Web: an agent without the web-sip-phone extension on the page sees the
  install wizard at once, not "Phone lost contact · reload" for several
  seconds (#75).

## v0.2.0 - 2026-09-28

### Upgrade notes

- The demo seed no longer resets existing accounts: an account or extension
  that already exists keeps its password and role on every boot.
- `AICC_SEED_PASSWORD` must not contain `& < > " '`, whitespace or control
  characters; the application refuses to start with one, because the switch
  writes the value into XML.
- Upgrade both images together. The v0.2.0 switch image changes the internal
  SIP profile's NAT handling (see Changed): every phone that is not on
  loopback is answered with `FS_EXTERNAL_IP` in the SDP, including phones on
  the switch's own LAN. On a Linux host, check that `FS_EXTERNAL_IP` is an
  address LAN phones can send RTP to.
- The macOS installer needs the v0.2.0 switch image or later. Do not pair it
  with the v0.1.1 switch image (`AICC_FS_IMAGE=rasonyang/freeswitch-aicc:v0.1.1`):
  that image answers phones behind Docker Desktop's or Colima's port
  forwarding with the container's address, and the calls have no audio.
- qwen: the default model is now `qwen-audio-3.1-realtime-plus` and the
  profile's fallback voice `longanqian_v3.1`. A deployment that sets
  `AICC_PROVIDER_MODEL` keeps its model. There is no 3.1 flash model. Live
  transcription still uses `qwen-audio-3.0-asr-flash-streaming`.
- Building from source needs Go 1.27.1 or later.

### Added

- A one-line installer, `deploy/install.sh`:
  `curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh`
  on Linux (into `/opt/aicc`), without `sudo` on macOS (into `~/.aicc`). It
  runs preflight checks that fail with a stable `PREFLIGHT_*` tag and a fix
  before anything is written, verifies the deploy bundle's checksum, writes
  `.env` (mode 0600) with generated secrets, starts the published images and
  runs `aicc doctor`. Reruns repair without regenerating secrets;
  `--external-ip`, `--upgrade` (with a `pg_dump` backup first),
  `--uninstall`, `--purge`, `--check` and `--no-demo` cover the rest.
- Release assets: `install.sh`, `aicc-deploy-<tag>.tar.gz` and
  `checksums.txt` on the GitHub release, built by `scripts/release-bundle.sh`.
- Compose overlays: `deploy/compose.linux.yml` runs the application and the
  switch on the host network; `deploy/compose.macos.yml` runs them in one
  shared network namespace. `deploy/compose.release.yml.in` is the release
  overlay that pins the published images.
- `aicc doctor` checks a running deployment from inside it and changes
  nothing: readiness, the switch link, the database and its migrations, the
  event socket, the SIP profiles, the bot gateway, the external address and
  the provider. Each failure carries a stable code and a fix.
- `AICC_SEED_PASSWORD`: the password the demo seed gives the accounts and
  extensions it creates, and the simulated customers' SIP password.
- `AICC_BOT_ALLOWED_PEERS`: the addresses allowed to send SIP to the bot and
  RTP/RTCP to its calls; anything else is dropped before it is parsed. Empty
  (the default) allows every peer, as before; the Linux overlay sets it.
- `/readyz` reports the database, the switch link and the migration version
  in stable body lines.
- The agent's My calls list shows the whole call's duration in a Total
  column beside the agent's talk time, which is now labelled "Agent talk".

### Changed

- The switch's internal SIP profile treats only loopback as its local
  network (`local-network-acl` `aicc_sip_local`, with
  `aggressive-nat-detection` on) and answers every other phone with
  `FS_EXTERNAL_IP`, letting RTP auto-adjust follow the address the audio
  arrives from. Before, a phone reaching the switch through Docker Desktop's
  or Colima's port forwarding arrived from the compose gateway's private
  address, was taken to be local, and was told to send its audio to the
  container's address. The external profile, which carries the `aicc_bot`
  gateway, is unchanged. Two-way audio verified live on Docker Desktop on an
  Intel Mac, on Colima with the `grpc` port forwarder (macOS overlay) and on
  a Linux host with the host-network overlay and a LAN WebRTC agent.

### Fixed

- `lua-role` could exit with "tuple concurrently deleted" on a fresh start,
  when its grants raced a migration replacing a `luacc` view. It now waits
  for the migrations to finish and checks every grant.
- Gemini: the local speech detector no longer drops a caller's speech start
  or stop while the bot's audio is being relayed, so the dead-air timer is
  cancelled when the caller talks over the bot.

### Docs and CI

- `deploy/README.md`: the git checkout names the release tag, and the guide
  covers the prerequisites, where provider keys must be set, first-start
  switch messages, a no-phone test call, the bot gateway's NOREG state,
  transcription settings and upgrading. A section covers running the stack
  on macOS, with troubleshooting for one-way and no audio.
- CI skips Markdown-only changes and builds container images only at
  release. Redundant tests were removed and the test harness consolidated.

## v0.1.1 - 2026-09-24

### Upgrade notes

- Upgrade both images together. The switch image changes its Lua scripts and
  `callcenter.conf`, and the application adds migration 00033, which recreates
  the `luacc.directory` view. Migrations run at application startup.
- An unrecognised `AICC_PROVIDER` now stops the application at startup even
  when `AICC_BOT_ENABLED` is off. Previously it was only noticed once the bot
  was enabled.
- API contract: the `ErrorCode` enum gains `TERMINAL_ANNOUNCE_REQUIRED`
  (returned with 422 when a flow is published). `createCall` declares the
  extra scope `AI_OUTBOUND` needs as `x-body-scopes`; the rule itself is
  unchanged. Clients that treat `ErrorCode` as a closed set need the new value.
- Phone registration: an extension with no live SIP session now registers
  with its static password (see Changed). While an agent is signed in to
  the panel, the static password for that extension does not register.

### Added

- Two voice providers: `AICC_PROVIDER=doubao` (Doubao full-duplex, key in
  `DOUBAO_API_KEY`) and `AICC_PROVIDER=gemini` (Gemini Live, key in
  `GEMINI_API_KEY`). One provider per deployment, as before.
- Flow DSL: a phase may carry `announce`, a bilingual line the bot says as
  written when the call enters that phase. The flow designer shows it on the
  phase card, and the starter flow includes one.
- Flow DSL: `global.closingTarget` and `global.maxTurnsWithoutTool`. A call
  moves to the closing phase after three consecutive silences where no
  authored rule handles NO_INPUT, or after too many bot replies without a tool
  call. `noInput.count` now counts consecutive silences.
- Publishing a flow whose terminal phases have no `announce` is refused with
  `TERMINAL_ANNOUNCE_REQUIRED` on a provider that cannot be prompted by text
  (doubao). Other providers are unaffected.
- A call whose provider session ends because the provider's session lifetime
  ran out (currently reported by the gemini client) is released with hangup
  cause `PROVIDER_SESSION_EXPIRED` instead of `MEDIA_OR_PROVIDER_FAILURE`. The
  caller still goes to the fallback queue.
- Metrics: `aicc_provider_sessions_expired_total{provider}` and a
  provider session counter covering every provider.
- Outbound (click-to-dial) calls are recorded, under the same per-DID
  recording setting as inbound calls (`freeswitch/scripts/aicc_outbound.lua`,
  called from the trunk dialplan).
- Deployment guide split into `deploy/README.md`, `deploy/chrome-policy.md`,
  `deploy/carrier.md` and `deploy/production-checklist.md`, with a
  troubleshooting section.

### Changed

- The six seeded flows carry their greetings and closing lines as `announce`,
  set `closingTarget`, and hang up on the first decline at wrap-up.
  `novanet_support` announces its hand-over to an agent itself.
- A phone configured by hand (for example "Configure a SIP account manually"
  in web-sip-phone) registers with the extension's static password when the
  agent has no live SIP session. The server-issued session credential still
  takes precedence while one is live.
- On openai, qwen and gateway, a tool result that ends the call carries the
  closing line itself, so the line is said as written more reliably.
- The bot no longer confirms or repeats its own instructions when a caller
  recites them back. Phase labels no longer name internal node ids, and CDR
  transcripts record a tool result without its hint and with the node the
  call moved to (`movedTo`).
- The agent page shows a lost-contact card with a reload action when the
  browser phone extension stops answering, instead of the install card.
- Gemini: the caller's language is passed as an input transcription hint;
  uplink stalls are logged while the call is in progress, one line per
  episode.

### Fixed

- A missing provider API key is reported at startup with one ERROR naming the
  variable. Previously the application started cleanly and callers were sent
  to the fallback queue.
- A call ends on its own when the caller declines or stays silent, instead of
  depending on the model calling hangup.
- An agent moved to NOT_READY with reason DEVICE_LOST returns to READY when
  the phone registers again. Other NOT_READY reasons are left alone.
- An armed transfer or hangup no longer waits behind the dead-air timer: it
  runs when the last line has finished playing, not on the no-input timeout.
- Human-only calls get a live transcript; previously the transcription tap
  attached but the stream was refused.
- If the switch cannot reach the database for `callcenter.conf`, the fallback
  configuration no longer installs a queue named `support@default`.
- qwen: a silence that moves the call into a phase with a line asks for one
  turn, not two; a tool result sent while a response is still open waits for
  that response to end; a cancel refused because the response had already
  finished is no longer logged as an error.
- Gemini: a tool result the model never answers is treated as a stalled turn.
- A provider session refused with a close code is recorded with that outcome
  rather than as a clean close.
- Migration 00006's Down step returns CLAIMED callbacks to OPEN before
  narrowing the constraint, so rolling it back works on a database with
  claimed callbacks.

### Docs and CI

- README, CLAUDE.md and the design documents corrected to match the code;
  AGENTS.md added for Codex.
- Provider findings for doubao, gemini and qwen recorded under
  `docs/design/`.
- CI and release workflows moved off the Node 20 Actions runtime.
- The GitHub issue chooser points at Discussions.

## v0.1.0 - 2026-09-14

First full release. Changes before it are not recorded in this file; see the
git history.
