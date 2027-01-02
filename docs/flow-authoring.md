# Authoring flows

A guide for writing a flow that stays small and readable when the business behind it is not. It covers what the flow DSL does, where each kind of logic belongs, and what the DSL cannot do yet.

Every field, built-in and behaviour named here exists in the code today. Where something a business may want is not supported, the guide says so and links the issue. It does not describe designs that are not built.

Related reading: the field reference is `internal/flow/spec.go`; the engine design and the live findings that amended it are `docs/design/02-ai-voice.md` §6 and §7; the seeded flows in `internal/seed/flows/` are working examples; the mock backend they call is `cmd/aicc-mockbackend`. The worked example (7) is the seeded `plan_change` flow.

## 1. What a flow is, and what it is not

A flow is one JSON document: a persona, a set of **phases** (`nodes`), the **tools** the model may call in each phase, and **transitions** that move the call from one phase to another.

The division of labour is the whole design:

- **The model owns the conversation.** What to say, how to ask again, how to phrase a number.
- **The flow owns the phase.** Which instruction the model is under now, which tools it may call, and when that changes. The engine never writes dialogue.
- **The backend owns the business rules and the facts.** Eligibility, prices, availability, policy text.

The flow is configuration, not a program. Conditions are a closed set of operators over slots, with no expressions and no derived values (`internal/flow/predicate.go`). That is deliberate, and it is the reason the patterns in section 4 exist: when you need a decision, put it in a service and let the flow branch on the answer.

A flow that has grown past a handful of phases usually has one of three symptoms, and each has a cure in section 4:

| Symptom | Cure |
| --- | --- |
| Chains of phases and `condition` trees spelling out eligibility, pricing or multi-step validation | Thick tools, thin flow (4.1) |
| Policies, tariffs or FAQ text pasted into `persona`, `rules` or an `instruction` | Knowledge through a tool (4.2) |
| An operation that is slow, or that the bot should not complete alone, modelled as an ordinary tool | Long operations (4.3), risky operations (4.4) |

## 2. Anatomy of a flow

The loader (`flow.Load`, `internal/flow/load.go`) rejects a flow that cannot run, and reports every problem at once. Dialect version is `"specVersion": "v2"`.

**Unknown fields are errors.** Every key must be a field this section declares, spelt as it is spelt here, case included. Any other key is a problem that names the object it is in, and suggests a field when exactly one is a near miss: `phase "confirm_upgrade" has unknown field "anounce"; did you mean "announce"?`. A small object lists its fields instead (`phase "close" lead has unknown field "comment"; a lead has intent and notes`). That covers a misspelling (`anounce`, `isterminal`, `maxDurationSecs`), a field in the wrong object (`transitions` inside a tool) and a comment: the spec has no comment field. The refusal comes with the flow's other problems on every write: `POST /flows`, `PUT /flows/{flowId}`, publishing, `aicc flowadd` and `aicc flowsim`. Keys you name yourself are not fields and are not checked: phase and tool names, the keys of `http.query`, `http.headers`, `http.body` and `http.result`, `modelOnly` output names and a projection's `each`, and everything inside a tool's `parameters`, which is a JSON Schema the model receives as written.

A revision stored before this check existed may still carry such a key. It keeps answering its number: loading it for a call, for a campaign or when a number is bound to the flow logs a warning per key (`published flow has a field the spec does not declare; loading it anyway`, with the problem) and the call runs as before. Saving or publishing that flow again is refused until the key is fixed.

### 2.1 Top level

| Field | Meaning |
| --- | --- |
| `id` | Required. The flow's slug; `aicc flowadd` updates an existing flow by it. |
| `specVersion` | Required, must be `"v2"`. |
| `entry` | Optional name of the business entry point. Seeded into the `entry` slot. |
| `initialNode` | Required. A call starts in this phase. |
| `global` | Persona, rules and guards that apply across every phase (2.2). |
| `nodes` | Map of phase id to phase (2.3). At least one. |
| `tools` | Map of tool name to a declarative HTTP tool (2.4). |

### 2.2 `global`

| Field | Meaning |
| --- | --- |
| `persona` | Required. The character the model adopts. Part of the standing instructions on every turn. |
| `rules` | Standing rules, one string each (or a per-language list). Rendered as a bullet list after the persona. |
| `voice` | The bot's voice, versioned with the flow. Empty uses the provider's default. |
| `temperature` | Sampling temperature, `0 <= t < 2`. Providers without the setting ignore it. |
| `fallbackTarget` | A phase the engine moves to when `maxTurns` is exceeded. |
| `maxTurns` | Bound on tool dispatches for the whole call, against a model that loops. |
| `closingTarget` | The flow's own goodbye: a **terminal** phase the engine moves to by itself (5.3), and the one through which the platform ends a call a call assistant answered by playing the customer (4.6). |
| `maxTurnsWithoutTool` | Bound on tool-less replies in one phase (5.3). Requires `closingTarget`. |
| `maxDurationSec` | The call's wall clock (5.5). Absent means 300, or the deployment's `AICC_BOT_MAX_CALL_DURATION` when that is shorter; otherwise 60 to 3600, and no more than `AICC_BOT_MAX_CALL_DURATION`. There is no off: publishing `0` or a value above that setting is refused. |
| `isCallerFirst` | Optional, boolean. On a call the platform places to a customer, the bot listens before it speaks: the opening line is played once the callee's own greeting ("hello?") has ended, or `callerFirstWaitMs` has passed, so the bot never talks over it (5.2). Ignored on inbound and internal calls, so a flow that also serves an inbound number stays valid. |
| `callerFirstWaitMs` | Optional, integer 500 to 4000. With `isCallerFirst: true`, how long after the answer the opening waits for a callee who says nothing before it opens anyway (5.2); absent means 2000. It moves only the timeout for a silent callee: a greeting that has begun is still waited for until its end, and the 4000 ms cap on a callee still speaking does not change. Load refuses a value outside the range, and refuses the field when `isCallerFirst` is not true. Ignored on inbound and internal calls. |
| `isOfferInOpening` | Optional, boolean. Says the entry phase's `announce`, the call's opening line, carries what the caller must hear before an interest can be recorded: the offer itself, not only a greeting. A tool call that would record `HIGH` or `MEDIUM` is then refused until the caller has heard the opening, or its replay, to its final clause (2.7.1). Requires an `announce` on the entry phase; a flow without one is refused at load. Leave it off when the opening only greets or asks for a minute and the offer comes later in the model's own words. |
| `onStart` | Optional. The name of one of this flow's HTTP tools, run once as the call starts, before the opening line, so that the first thing the caller hears can use what the backend knows (2.4.3). |
| `toolWaitLine` | The words of the wait line said while a slow HTTP tool runs (2.4.2). Optional, bilingual, said as written, `{slots.x}` allowed; must be a statement. A language left empty keeps that language's default. |
| `alwaysAllowedTools` | Tools allowed in every phase, so a request for a person is never blocked by the phase. |
| `transitions` | Rules that apply in every non-terminal phase, after the phase's own. A `NO_INPUT` rule here is the flow's silence limit (5.4). |
| `apiBaseEnv` | Parsed but has no effect. The backend address is `AICC_BOT_BACKEND_BASE` (`docs/dev-stack.md`), or a tool's own `http.baseUrl` (2.4.1). |

### 2.3 A phase

| Field | Meaning |
| --- | --- |
| `instruction` | Required. What the model is trying to accomplish now. A brief the model writes from. May reference `{slots.name}`. |
| `announce` | Optional. A line spoken **as written** on entering the phase, also rendered with `{slots.name}`. |
| `tools` | The allowlist for this phase. `"*"` allows every tool. Empty allows only `alwaysAllowedTools`. |
| `transitions` | Rules that move the call out of this phase (2.5). |
| `isTerminal` | The conversation does not leave this phase. A terminal phase may not declare `transitions`. It says its `announce` and nothing else: without one it says nothing at all, and the call ends once what is already playing has been heard (4.6). |
| `isCallerNext` | Optional. The caller speaks next in this phase. A slot tool called in a response that already spoke, in a batch that ends here, gets its result without a new model turn (4.5). Allowed only on a phase that is not terminal and has no `announce`: the load rejects it otherwise, because both owe the caller a turn of their own. |
| `isFlowHangupAllowed` | Optional, `false` when absent. The flow may order a hangup in this phase: its instruction, or a global rule that applies here, tells the model to end the call for the flow's own reasons (a wrong party, a do-not-call request, a refusal to talk). Only here does `hangup` accept the reason `FLOW_INSTRUCTED`; in any other phase a `hangup` with that reason is refused and the call goes on (2.7, 5.3). Judged in the phase the model's response was made in, as the allowlist is. The load rejects it on a terminal phase, where a hangup's reason is not judged. |
| `isCollectingNumber` | Optional, `false` when absent. The caller may be saying a number or a code in this phase, one piece at a time: replies without a tool call do not count towards `maxTurnsWithoutTool` here (4.5.1). A chat in the phase then ends by silence, by the caller or at `maxDurationSec` (300 s when absent), not by the wall. The load rejects it on a terminal phase, which counts no replies. |
| `lead` | Optional. `{"intent": "HIGH", "notes": "{slots.x}"}`: the campaign lead the call records on entering this phase (2.7.1). `intent` is one of `HIGH`, `MEDIUM`, `LOW`, `NONE`, `DO_NOT_CALL`, in capitals; `notes` is optional text (a string or per language) rendered like `announce`. Ignored on a call that is not a campaign call. |

Every user-facing string (`persona`, `instruction`, `announce`, tool `description`) is either a plain string, meaning the same text in both languages, or an object `{"en": "...", "zh": "..."}`. A missing translation falls back to the other language rather than to silence. One flow serves every language; business logic is never duplicated per language, only wording. The call's `language` picks the wording and nothing else; it never selects the provider or the voice.

`{slots.name}` is substituted into `instruction`, `announce`, `global.toolWaitLine`, a declared lead's `notes`, and a tool's `http.path`, `http.query` and `http.body` (2.4). It is not substituted into `persona` or `rules`. A slot that is not set renders as nothing.

### 2.4 A tool

A declarative tool is by default an HTTP call to your backend (a second kind, the slot tool, records what the caller said and calls nothing: see 2.8). The model sees `description` and `parameters` (a JSON Schema object, passed to the model unchanged); the engine runs the `http` block.

| Field | Meaning |
| --- | --- |
| `description` | Required. The model reads this to decide when to call the tool. |
| `parameters` | JSON Schema of the arguments. |
| `http.baseUrl` | Optional. This tool's backend, overriding `AICC_BOT_BACKEND_BASE`: an absolute `http://` or `https://` URL, which may have a path but no user, query or fragment. See 2.4.1. |
| `http.path` | Required. Starts with a literal `/` and is appended to the base URL's path. May reference `{args.x}` (an argument the schema `required`s) and `{slots.y}`; each value is escaped into one path segment (2.4.1). A literal `?query` written in the path is sent as written (prefer `http.query`; a parameter in both is a load error, and a literal query that references a value is read as query templates); a `#fragment` is dropped. |
| `http.method` | Defaults to `POST`. |
| `http.query` | Optional. Map of query parameter to a template (`{args.x}`, `{slots.y}`, text). Each value is encoded as one form value. A parameter that references an argument the model did not pass is left out. |
| `http.headers` | Optional. Map of header name to a literal, or to text with `{secrets.NAME}` references (`"Bearer {secrets.KB_KEY}"`). A credential header must use a secret. See 2.4.1. |
| `http.timeoutMs` | Optional. 500 to 10000; absent means 5000. |
| `http.body` | A template. String values may reference `{args.x}` (the model's arguments) and `{slots.y}` (the call's slots). A value that is exactly one reference keeps its type; a reference inside text becomes text. Absent sends `{}` as JSON for `POST`, `PUT` and `PATCH`, and no body for `GET`, `DELETE`, `HEAD` and other methods. |
| `http.successWhen` | `{ "path": "retCode", "equals": "000000" }`. Absent means any 2xx counts. |
| `http.errorFrom` | Dotted path to the backend's own error. When `successWhen` fails it is the message the model reads. On a 4xx or 5xx answer a scalar at this path (for aicc-knowledge `error.code`) is the backend's error code: it is logged as `backendError` and named in the tool's error (`/v1/search returned 503 (INDEX_UNAVAILABLE)`), cut to 128 characters, and the body and the backend's message are never logged or shown to the model. |
| `http.result` | Map of slot name to dotted path in the response. **Only these fields are exposed.** They reach the model and are written to the slots (`result.<name>`, `<tool>.<name>`). |
| `http.modelOnly` | Optional. Map of output name to part of the response that reaches the model and the call transcript but is **never written to a slot**. Each entry is a dotted path (a string), passed through as it is (object, list or scalar), or a projection `{ "path": "items", "each": { "answer": "answer", "sourceRef": "sourceRef" } }`: `path` names an array, and each element that is an object is cut down to the `each` fields (a field that does not resolve is left out of that element; other elements are skipped). Applied on success only; a name that does not resolve is omitted. |
| `collect` | Optional, HTTP tools only (a slot tool with `collect` does not load). Keeps a list of values across the tool's calls: `{ "slot": "repair_status.foundOrders", "value": "{args.rma}", "when": { "slot": "result.found", "op": "EQ", "value": "1" } }`. See 2.6.1. |

Runtime behaviour worth designing around (`internal/flow/httptool.go`):

- A call that has not returned **1 second** after it started is covered by the wait line, once per batch of tool calls and only if the caller is not already hearing the bot (2.4.2).
- A call is bounded by `http.timeoutMs`, **5 seconds** unless the tool says otherwise and never more than 10. A timeout, a connection failure, a connection the host policy refuses (2.4.1), a redirect (3xx, never followed), a status of 400 or above, or a body that is not a JSON object is a tool failure: the model is told the operation could not be completed and, per the built-in hint, to offer a person if it fails again.
- A path value that cannot be a path segment (empty, `.`, `..`) or any path or query value that is an object or a list is refused before a request is made, as `ok: "0"` naming the reference (`{args.id}`) and not the value, with no recovery hint: the model can call again with a proper value.
- A `successWhen` that does not hold is a **refusal**, not a failure: the result is `ok: "0"` with the `errorFrom` message. No `result` field is mapped on a refusal.
- Only the fields in `http.result` and `http.modelOnly` ever reach the model, and only `http.result` reaches the slots. A whole backend response is never handed over.
- Use `modelOnly` for what the model should read once and the flow should forget: a list of passages kept as a slot would stay for the rest of the call and could be rendered into a later instruction. The price is that no transition, template or `collect` can read a `modelOnly` name (`result.<name>` and `<tool>.<name>` are refused at load, saying it is handed to the model only); map a field in `result` as well, under another name, when a condition needs it. A `modelOnly` name may not be `ok`, `error` or `hint`, nor a key of `result`.
- A tool is offered to the model only if some phase's allowlist, or `alwaysAllowedTools`, names it. A tool called outside its phase is answered with `ok: "0"` and the current phase's instruction, not an error.

#### 2.4.1 Another backend, credentials, templates in the URL, and the host policy

A tool that needs its own service, a key, or more time says so in its `http` block:

```json
"kb_search": {
  "description": { "en": "Search the knowledge base.", "zh": "检索知识库。" },
  "parameters": {
    "type": "object",
    "properties": {
      "collection": { "type": "string" },
      "query": { "type": "string" },
      "top": { "type": "integer" }
    },
    "required": ["collection", "query"]
  },
  "http": {
    "baseUrl": "http://kb.internal:8000/v1",
    "path": "/collections/{args.collection}/search",
    "method": "GET",
    "query": { "q": "{args.query}", "top": "{args.top}", "lang": "{slots.lang}" },
    "headers": { "Authorization": "Bearer {secrets.KB_KEY}" },
    "timeoutMs": 8000,
    "result": { "answer": "answer", "found": "found" }
  }
}
```

**Templates in the URL.** Every value substituted into `path` goes through URL path escaping, so `/`, `?`, `#` and `%` stay inside its one segment: the model passing `a/b` sends `/collections/a%2Fb/search`, and `@evil.com/x` cannot change the host, because the URL is assembled from its parts with the host taken only from the base. A `query` value is encoded as a form value (`&`, `=`, `+`, spaces and Chinese characters arrive intact). A path reference must be an argument the schema lists in `required`, or a slot, because a path segment cannot be left out; an optional argument belongs in `query`, where its parameter is dropped when the model does not pass it (`top` above). The log records the path template and the query parameter names, the base and the timeout, never the rendered values: a phone number or an order id in a URL reaches the backend's access log and no other.

**Secrets.** A flow never holds a credential: every `config:read` holder can read it, and its revisions are kept. A header value references one as `{secrets.NAME}`, alone or inside text, and it resolves from the environment variable `AICC_TOOL_SECRET_<NAME>` (`NAME` is capital letters, digits and underscores) when the call is made. Rules, checked at load:

- `Authorization`, `Cookie`, and any header whose name contains `auth`, `token`, `key`, `secret` or `password` (case-insensitive) must reference a secret; a literal there does not load.
- `{secrets.NAME}` may appear only in a header value: not in `baseUrl`, `path`, `query`, `body` or a `collect` value. A backend that wants its key elsewhere, or a signed request, is not supported.
- A header may not reference `{args.x}` or `{slots.y}`, and `Host`, `Content-Length`, `Transfer-Encoding`, `Connection` and the other headers the HTTP client sets itself cannot be given.
- A reference to a variable that is not set on this deployment is refused at **publish** (the problem names the tool, the header and the variable) and only logged as a warning when a **draft** is saved, since the operator may set it after the draft is written.

The value never appears in the stored flow, an API response (`GET /flows/{flowId}` shows the reference), a log line, an error or what the model is told about the call; an error names the header and the variable. Secrets live only in the environment, so rotating one takes a restart. A variable unset at call time fails the tool.

**Who can use a secret.** Keeping the value out of the flow does not limit who can use it. A secret is not tied to a host: anyone who can write flows (`config:write`) can give a tool any configured secret in a header, point it at any host the deployment's host policy lets tools reach (the whole LAN, by default), and map whatever that backend echoes back into what the bot says or the slots record. So `config:write` amounts to the use of every tool secret on the deployment. Grant it only to people you would trust with those secrets, and give each secret the least privilege at its backend: a read-only key scoped to the one service the tool calls, never an administrator credential.

**The host policy.** Which hosts a tool may reach is the deployment's decision, not the flow author's. It is decided on the address the host resolves to, as the connection is made:

- Private and loopback addresses (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `127.0.0.0/8`, `::1`, `fc00::/7`) need no configuration.
- A public address is reached only when the tool's host is listed in `AICC_TOOL_ALLOWED_HOSTS` (`host`, `host:port`, `*.domain` for subdomains, or an IP address). The host of `AICC_BOT_BACKEND_BASE` is always allowed.
- Link-local addresses (`169.254.0.0/16`, `fe80::/10`, the cloud metadata address `169.254.169.254` among them), AWS's IPv6 metadata range `fd00:ec2::/32` (instance metadata and EKS Pod Identity, refused before the private check), unspecified ones (`0.0.0.0`, `::`) and multicast are refused even when listed. An IPv4-mapped or NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48`) IPv6 address is judged by its IPv4 part, and a host written as an IP in a non-standard form (`2130706433`, `0x7f.1`) is refused.
- Redirects are never followed; a 3xx is a tool failure.

A refusal is a tool failure, decided before any connection is opened, and the log line `http tool connection refused by the outbound host policy` names the host, the resolved address and the rule (`PUBLIC_NOT_LISTED`, `LINK_LOCAL`, `CLOUD_METADATA`, `UNSPECIFIED`, `MULTICAST`, `NON_CANONICAL_ADDRESS`). The simulator (8) always calls its mock backend, whatever a tool's `baseUrl` says, and sends a placeholder for every secret; with `-backend URL` it applies `AICC_TOOL_ALLOWED_HOSTS` and reads secrets from its environment, like a call.

#### 2.4.2 The wait line

A caller must not sit in silence while a backend works. When an HTTP tool has not returned **1 second** after it started, the bot says a short wait line: by default "One moment, let me check that." in English and "请稍等，我查一下。" in Chinese. The threshold is fixed, not a setting. The rules:

- **Once per batch.** One model response can call several tools; two slow ones in it get one line.
- **Only into silence.** If the caller is still hearing the bot at the 1-second mark, nothing is added. That includes a turn still being generated, a turn asked for and not started yet, and audio still playing after its turn has finished. The model often says its own filler ("let me look that up") in the turn that calls the tool. No line is said over an armed transfer or hangup either.
- **A statement, never a question.** A filler phrased as a question gets answered, and the answer talks over the result. The loader refuses a `global.toolWaitLine` with a `?` or `？` in it.
- **The result is never lost.** A result that arrives while the line is playing is answered after the line, in a turn of its own. A caller who talks over the line still gets the result. The model answers them with the result in view.
- **Not a reply and not a closing line.** The line's turn does not count towards `maxTurnsWithoutTool`, is not checked for unbacked claims, and never ends a call whose ending is armed. The call still waits for the turn after it.
- **Built-in tools, slot tools and `record_lead`** answer at once and never get it.
- **Not on doubao or gemini.** On these engines a line spoken while a tool call is still owed ends the round the call belongs to, and the result sent afterwards is never answered: the caller would hear the line and then silence (`docs/design/doubao-findings.md` W-D10). A deployment on either therefore says no wait line, and `global.toolWaitLine` has no effect there. A caller waits through a slow tool in silence, so keep tools there well under their `timeoutMs`.

**The model says nothing in a turn that calls an HTTP tool.** The platform adds a rule to the standing instructions of every phase that allows an HTTP tool: in the reply that calls it, only call the tool and say nothing, not even "let me check"; when the result comes back, tell the caller the result directly. The wait line above is what covers a slow tool. A filler said in the tool-call turn was repeated on qwen flash as the result turn of a later lookup, so the caller heard "let me check" again instead of the result (#466). Do not write an instruction that asks for a filler ("say one moment, let me check while calling") in a lookup turn: the platform rule wins over it.

`global.toolWaitLine` replaces the wording, per language: `{"en": "Bear with me a second.", "zh": "稍等片刻，马上就好。"}`. Like an `announce`, the line goes through `VoiceSession.SpeakText`, best effort on the Realtime engines (5.2). A phase's `announce` that the slow tool's result leads into pre-empts the wait line if it is still playing, as an announce pre-empts anything. The transcript records the line as the bot's words. The log has one line for each slow tool, naming the tool and never its arguments: `a tool is running long; said the wait line`, or why it was not said (`no wait line, the caller is hearing the bot`, `no wait line over an armed ending`).

The mock backend's `POST /api/kb/secure-search` is a slow, authenticated backend to try this against (`docs/dev-stack.md`).

#### 2.4.3 A lookup before the first word: `global.onStart`

```json
"global": { "onStart": "appt_lookup" }
```

The platform runs the named tool once, on every call the flow answers or places, and only then renders the opening. The result is an ordinary tool result: its fields are in `{slots.appt_lookup.<field>}`, with `appt_lookup.ok` and `appt_lookup.calls`, and the transcript shows the call and its result ahead of the opening line. `field_service_appointment` is the example.

- **A rule can choose the opening.** The entry phase's and the flow-wide `TOOL_RESULT` rules apply to the result. When one moves the call, the opening line is the new phase's `announce`, and the entry phase's is never said: give the phase a known caller lands in a line of its own that greets. A move into a terminal phase ends the call: its `announce` is said, or nothing if it has none, and the bot hangs up.
- **The caller hears nothing while it runs.** The call is already answered, and the wait line cannot cover this wait. Set a small `http.timeoutMs` on the tool; the default is far too long here. What the caller says meanwhile is not heard.
- **A failure is not an error of the call.** After a timeout, an error status, a `successWhen` that does not hold or a deployment with no backend, `<tool>.ok` is `"0"` and the mapped fields are empty; a success whose response lacks a field leaves that field empty. The call goes on in the phase its rules leave it in, so word the entry phase for all of it. "The lookup failed" is not "there is no record": tell the model which, with `{slots.<tool>.ok}`.
- **What it may send.** Only what a call has at its start: `{slots.caller}`, `did`, `entry`, `lang`, `language` and `userData.*`. Load refuses `{args.x}` (no model is there to pass it) and any other slot. A withheld number is an empty `caller`: in the body or the query it is sent as an empty text, which the backend must answer as unknown; in the path the call is not made and `ok` is `"0"`.
- **It is not offered to the model** unless a phase's `tools` or `alwaysAllowedTools` names it too. Name it when the model should be able to look again after a failure. The same rules then apply in the middle of the call, so word the `announce` of a phase it leads to for both moments, and do not let the caller do what depends on the answer (a second booking) until a lookup has given one. `timeoutMs` is the tool's, so the second lookup has the same small budget.
- **It counts** as one tool dispatch toward `maxTurns`, and `result.*` holds its fields until the next tool runs.
- **`http.modelOnly` is of no use to it**: no model reads this result. Map what the opening needs in `http.result`.
- **A caller id is no proof of who is calling.** Do not put an address, a balance or anything else private in an opening line that only the number has chosen.
- On a campaign call, a phase's `lead` (2.7.1) is recorded when the lookup moves the call into it, before the callee has said a word. Load refuses a rule that lets it move the call into a phase that declares `HIGH` or `MEDIUM`.
- With `isCallerFirst`, the wait for the callee's greeting is counted from the answer, not from the end of the lookup: a lookup that outlasts it leaves the opening nothing to wait for, and a greeting said while it ran is not noticed.
- With `isOfferInOpening`, every phase the lookup can move the call to needs an `announce`, a terminal one excepted; load checks it.

### 2.5 Transitions and conditions

A transition has `on`, `tool`, `condition`, `target` and `priority`.

- `on` is `TOOL_RESULT` (a tool ran, whatever its outcome) or `NO_INPUT` (the caller said nothing, 5.4; a caller turn the engine dropped is not a silence when it was transcribed with words: the model is asked to answer it and no rule fires). Empty matches any event. Nothing else is an event: there is no event for what the caller said, and none for a keypress (see 6).
- `tool` narrows a `TOOL_RESULT` rule to one tool. A `NO_INPUT` rule that names a tool is refused at load, because a silence carries no tool.
- `target` must be an existing phase.
- Rules are tried in ascending `priority`, equal priorities in declared order, the phase's own rules before the flow-wide ones. The first whose event and condition both hold wins. If none holds, the call stays in the phase and the model tries again, which reads to the caller as being asked again, not as an error.
- A rule whose `target` is the current phase is an explicit stay.
- A model can ask for several tools in one response. All of them are judged in the phase the response was made in; moves apply one at a time and the last one wins.

A condition is a leaf `{ "slot", "op", "value" }`, or `{ "all": [...] }`, or `{ "any": [...] }`. Omitted means always true. The operators are `EQ NE GT LT GTE LTE IS_NULL IS_NOT_NULL IS_EMPTY IS_NOT_EMPTY IN NOT_IN CONTAINS NOT_CONTAINS`. A mistyped operator is a load error. `EQ` compares numbers by value, so a backend returning `"1"` matches a rule written `1`.

### 2.6 Slots

Slots are the call's structured state. They live in this application, not in the provider's history, and are re-pinned into the model's standing instructions on a phase change, so they survive a provider truncating a long conversation. The names the engine maintains:

| Slot | Value |
| --- | --- |
| `caller`, `did`, `entry`, `lang` | Seeded at the start of the call. `lang` is `en` or `zh`. |
| `language` | The call's language in the form a service expects: `EN` or `ZH`, derived from `lang`. Reserved: no slot tool, `collect` or mapping can write it, and the model never chooses it. Send it as `"language": "{slots.language}"`. |
| `node` | The current phase id. |
| `result.<field>` | The mapped fields of the **last** tool result, including `result.ok` (`"1"` or `"0"`). Replaced wholesale on every tool result. Before the first turn they are those of the lookup at the start, if the flow has one (2.4.3). |
| `<tool>.<field>` | The same fields, kept per tool until a later result of that tool carries the same field. |
| `<tool>.calls` | How many times that tool has run. |
| `lastTool`, `turns` | The last tool that ran; the count of tool dispatches. |
| `<node>.visits` | How many times a phase has been entered. |
| `noInput.count` | Consecutive silences (5.4). Reset by the caller's words, a keypress or a tool result; not by `record_lead`, a refused tool call or a phase change. |
| `turnsWithoutTool` | Tool-less replies in the current phase (5.3). |

A tool result that changes what the current phase's instruction renders from slots re-pins the instruction without a phase change, so an instruction never quotes a superseded value.

A value becomes a slot in five ways: a `http.result` mapping over a backend response; a slot tool recording a fact the caller said (2.8); the arguments of any tool call, stored as `<tool>.args.<k>`; a `collect` list over an HTTP tool's calls (2.6.1); and the business data an outbound call was placed with, seeded as `userData.<k>`.

| Slot | Value |
| --- | --- |
| `<slot>` | What a slot tool (2.8) recorded. |
| `<tool>.args.<k>` | The scalar arguments of the tool's **last** call. Replaced wholesale on every call, so an argument left out this time is not read from the time before. Strings are cut to 256 characters; objects and arrays are not stored. |
| `<collect.slot>`, `<collect.slot>.count` | What a tool's `collect` list (2.6.1) holds, joined with `, `, and how many values it holds. |
| `userData.<k>` | Business data the call was placed with. Read-only: the model cannot write it. Nested objects are flattened with dots (`userData.order.id`); arrays are skipped. |

#### 2.6.1 `collect`: a list of values across calls

Every other slot keeps only the latest value, so "which orders did the caller look up?" would be left to the model's memory of the conversation, which recalls numbers that were not found, or never asked. An HTTP tool can instead declare a `collect` rule, and the engine keeps the list:

```json
"collect": {
  "slot": "repair_status.foundOrders",
  "value": "{args.rma}",
  "when": { "slot": "result.found", "op": "EQ", "value": "1" }
}
```

After the tool's result is recorded (`result.*`, `<tool>.<field>`, `<tool>.calls`, `<tool>.args.*`), and before any transition is evaluated, so a condition or the re-rendered instruction already sees the new list:

1. Nothing happens unless the call succeeded (`result.ok` is `"1"`).
2. If `when` is present it is evaluated like a transition condition against the slots (`result.*` included); the value is skipped when it does not hold.
3. `value` is rendered like an `http.body` string (`{args.x}`, `{slots.y}`) and trimmed; an empty result is skipped.
4. It is appended unless an equal value (exact match after trimming) is already in the list; the first occurrence keeps its place.
5. Bounds: at most 20 values (a new value is dropped, and logged, once the list is full, so the first 20 are kept) and each value at most 256 characters (`MaxSlotValueLen`; a longer one is cut, and logged).

`{slots.<slot>}` renders the values joined with `, `, and renders empty while nothing was collected. `<slot>.count` is the number of values (0 at the start), so a transition can say `"slot": "repair_status.foundOrders.count", "op": "GTE", "value": 2`. Both exist from the start of the call.

Rendering the list is not enough on its own. On live calls (qwen, issue #116) a model handed the list and told "one order: answer it; several: ask which" still counted from the conversation and offered a number that was not found. Let the flow do the counting: branch the phase on `<slot>.count`, so each phase's instruction states one case without a condition. The seed `mobile_support` flow stays in `repair_report` ("the order they mean is {slots.repair_status.foundOrders}") while one order was found, and moves to `repair_report_multi` ("ask which of these") once `count` reaches 2. Word the rule about the list as a rule about answering, not looking up: "choose only from the orders found" made a model refuse to look up a new number.

Checked at load: only an HTTP tool may declare it; `slot` is required and made of letters, digits and underscores (dots allowed between segments); neither `slot` nor `<slot>.count` may be a name something else writes (the engine's own slots, `result.*`, `userData.*`, `<tool>.calls`, `<tool>.ok`, `<tool>.args.*`, a tool's `http.result` field, `<node>.visits`, a slot tool's slot, another tool's `collect`); `value` is required, every `{args.x}` in it must be a declared parameter of the tool and every `{slots.y}` a slot the flow writes; `when` must use known operators and slots the flow writes.

### 2.7 Built-in tools

Three tools exist in every flow, and a fourth on campaign calls. They are not HTTP calls; they act on the call itself. A phase allows them by name, or `alwaysAllowedTools` does.

| Tool | Arguments | Behaviour |
| --- | --- | --- |
| `transfer_to_agent` | `queue` (an enum of the deployment's queues, narrowed to the number's own queue when it has one), `reason`, `summary` (at most 600 characters, caller's language), `slots` (an object) | Arms a transfer that runs after the caller has heard the model's line. The `summary`, `reason` and `slots` ride the caller's channel to the agent. A closed or unknown queue is a refusal (`QUEUE_CLOSED`, `QUEUE_UNKNOWN`) with a hint to offer a message. A transfer the switch accepted and never ran (a stalled switch) puts the call back in the phase the tool was called in, without its `announce` and without counting a visit, and the model is told to offer a message; from then on the tool answers `TRANSFER_FAILED`. |
| `take_message` | `message`, `callerName` (optional, at most 80 characters; longer is cut), `callbackNumber` (optional) | Records an open callback request, defaulting the number to the caller's. The caller's name is stored as the model gave it, trimmed and cut to 80 characters; empty when they gave none, and never parsed out of `message`. Called again in the same call, it adds to the callback already filed while that is still to be done, claimed by an agent or not: a new `message` goes on a new line below the old one, unless the same text is already there; a `callerName` or a `callbackNumber` the caller gives replaces the old one, and leaving one out keeps it. A caller who gave another number and goes back to the one they are calling from is `callbackNumber` `CALLING_NUMBER`; a prompt that tells the model to leave the argument empty for that keeps the number they withdrew. Once an agent has completed or dismissed that callback, a new one is filed. |
| `hangup` | `reason` (required: `CALLER_GOODBYE`, `CALLER_DECLINED_MORE_HELP`, `CALLER_ASKED_TO_END` or `FLOW_INSTRUCTED`) | Ends the call once the goodbye has been heard. Into a terminal phase that has an `announce`, the announce is the only goodbye: whatever the model said in the response that called `hangup` is not played (5.2). A terminal phase without an `announce` says nothing: no turn is asked of the model after the `hangup`, and the call ends once what the response already queued has played (4.6); a flow that wants a goodbye there gives the phase an `announce`. The `reason` says why the model ends the call: the caller said goodbye, declined more help after being asked, asked to end the call or said this call is a mistake (the wrong number, a call they did not mean to make, someone else they were looking for: `CALLER_ASKED_TO_END`), or the phase's instructions say to end it now. The description tells the model to end a mistaken call at once, with no words first, and that a caller who only asks whether they have the right number is asking a question. It is recorded (the `tool ran` log line, and the CDR's `userData.botReason` when the bot writes the call's row; a call an agent placed to the bot number is written by the human path without it); a hangup without it, or with another value, is refused (`ok` is `0`, the error names the four values) and runs nothing, so no rule on `hangup` fires and nothing is armed. `FLOW_INSTRUCTED` is accepted only in a phase that declares `isFlowHangupAllowed` ([#553](https://github.com/rasonyang/ai-native-callcenter/issues/553)); anywhere else it is refused the same way, and the error tells the model the flow orders no ending here, to answer or carry on with the caller, and to hang up only on one of the three caller reasons, which it names. Over an ending already under way, or in a terminal phase, the reason is not checked. A `hangup` in a response that was already answering the caller is refused once per caller turn (5.3). |
| `record_lead` | `intent` (`HIGH`, `MEDIUM`, `LOW`, `NONE` or `DO_NOT_CALL`), `notes` (optional, at most 1000 characters; longer is cut) | **Campaign calls only.** Records what the call concluded about the customer on the call's campaign attempt; the last call wins, so call it again when the customer changes their mind. It is bound to no phase: it is offered and callable in every phase whatever `tools` and `alwaysAllowedTools` say, it never moves the phase and never counts as a turn, and it is not offered on any other call. A model that calls it there anyway, because the flow's instructions name it, is refused (`ok` is `0`): the answer says that this call records no lead and nothing was stored, not to call it again, and not to promise a call back or say the wish was noted, and to correct such a promise already made. It carries no `hint`, since the phase's instruction would ask for both again. A flow that offers `take_message`, `transfer_to_agent` or an HTTP tool of its own on that call, in any phase, may still get the caller a person or a call back, so there the model gets the refusal of any tool outside its phase, with the phase's instruction. An intent outside the enum comes back as a tool error and nothing is written. The call is not ended by it. The side effects run once, when the call ends: `DO_NOT_CALL` puts the number on the do-not-call list, `HIGH` files one callback on the campaign's follow-up queue (design 10 section 11). A campaign call is offered neither `transfer_to_agent` nor `take_message`, so a flow meant for campaigns lists neither (`seed/flows/campaign_lead_followup.json` is the reference). A phase can also record the lead itself when the call enters it (2.7.1); both are writes to the same lead, and whichever came last is kept, with one exception: while the call is in a phase that declares a lead, `record_lead` is refused (`ok` is `0`, nothing is written) and the declared lead stands, unless it says `DO_NOT_CALL`, which is accepted there and, once the call is closing, is replaced by nothing (2.7.1). The tool is still offered there. |

Two details that matter when authoring:

- `slots` in `transfer_to_agent` is an argument the **model** fills in. The engine's slots are not attached automatically. If the agent must receive a decision or an id, say so in the phase instruction so the model passes it, or put it in the `summary`.
- `reason` is a free string, not an enum.

A built-in's refusal is a conversation, not an error. When a queue is closed the model explains and offers a message, so a flow needs no branch for it. A queue is closed when it is disabled; nothing closes it by the clock.

#### 2.7.1 A lead the phase declares

`record_lead` depends on the model calling it, and one flow shape leaves the model no turn to do so: a tool classifies the customer and its transition moves straight into a terminal phase whose `announce` is the goodbye. Asking for `record_lead` in the same response as the classification is a request the model may ignore; on a live qwen call it called only the classification tool, the call closed, and the attempt finished with no lead, so no callback was filed (a do-not-call request would have been lost the same way). For that shape, let the phase record the lead:

```json
"close_interested": {
  "instruction": "The customer wants the offer.",
  "announce": {"en": "Great, we will send you the details. Goodbye.", "zh": "好的，我们会把详情发给您。再见。"},
  "isTerminal": true,
  "lead": {"intent": "HIGH", "notes": "Agreed: {slots.agree_words}"}
}
```

- **When it is recorded.** Every time the call enters the phase, on a campaign call: a tool's transition, a `NO_INPUT` rule, the guards that move the call to `closingTarget` or `fallbackTarget` (5.3), the time limit (5.5), the platform ending a call a call assistant answered (4.6, where a `HIGH` or `MEDIUM` lead is not stored), and the initial phase when the call starts. A phase entered twice records twice. Returning to a phase after a transfer the switch never ran (2.7, `transfer_to_agent`) is not entering it and records nothing.
- **Last write wins.** A declared lead is one more write to the same lead `record_lead` writes, in the order things happened: entering a phase that declares a lead replaces what the model recorded before. The reverse does not hold: while the call is in a phase that declares a lead, the model's `record_lead` is refused with any intent but `DO_NOT_CALL` (`ok` is `0`, nothing is written, an Info line `lead refused: the phase declares its own` is logged), so a stray call cannot overwrite the outcome the phase stands for. `record_lead` stays in the tool list, and a phase without a declared lead accepts it as ever. The phase judged is the one the call is in when the tool is dispatched, not the one the response was made in: a `record_lead` ahead of the move in the same response is written and then replaced on entry, one after a move into a declared phase is refused, and one after a move out of it is accepted. Inside one response the tools are taken in order, as for phase moves. A `DO_NOT_CALL` is the exception, next.
- **A do-not-call request counts while the call is closing ([#1234](https://github.com/rasonyang/ai-native-callcenter/issues/1234)).** A customer who says "I don't need it" and, a moment later, "don't call again" has closed the call with the first sentence. The second is still recorded, on a campaign call, in two ways. `record_lead` with `DO_NOT_CALL` is accepted in a phase that declares its own lead, terminal or not. And in a terminal phase a slot tool is taken when its value would have led, by the rules of the phase the call closed from and then the flow-wide ones, into a phase that declares `DO_NOT_CALL`: that phase's lead is recorded, its `notes` rendered at that moment, also when only the phase the call closed from lists the tool. The call stays where it is, and the platform adds no line for the request: the closing line already chosen is the one said. A customer who cuts in on that line with the request hears the model's answer to it, in the model's words, and the call ends after that answer: the line is not said again. Every other value and intent does during the closing what it did before. Once the call is closing a recorded `DO_NOT_CALL` stays: no later lead replaces it, and moving into a terminal phase that declares `NONE` or `LOW` does not either, so a request and a refusal in one response count in either order. Before the closing the last lead wins, as above: a customer may change their mind. Each such request logs `do-not-call request recorded while the call is closing` with the phase, the intent it replaced and who had written that, or `do-not-call request taken while the call is closing, still to be stored` when its write failed (next).
- **A do-not-call request is not lost to a failed write ([#1248](https://github.com/rasonyang/ai-native-callcenter/issues/1248)).** When the database does not take it, by any of the ways in (a phase that declares it, a slot tool while the call is closing, `record_lead`), the tool is answered as if it had been stored, the call goes on the same way, and the platform writes it again until it is stored or the call is over. A flow needs nothing for it. If it cannot be stored at all, the log has an error with the call id (`do-not-call request not stored`). A failed write of any other intent is not tried again: `record_lead` is answered with `ok` `0`, and a declared lead is lost and logged.
- **The model has to report it.** During the closing the model reads the terminal phase's instruction, which says nothing about a request. A flow that classifies with a slot tool therefore needs the rule in `global.rules`: whenever the customer asks not to be called again, call the tool with that value, also while the call is ending. A customer who begins to speak in the last 1.5 seconds of the closing line is heard out before the call ends ([#1245](https://github.com/rasonyang/ai-native-callcenter/issues/1245)): the rest of the line is not played, and if the model reports a request, the customer hears its answer and the call ends. After anything else, a question included, the call ends with nothing more said, at the latest 10 seconds after they began. A customer who talks for most of those 10 seconds before asking may have the request recorded and not hear the answer; one who talks past them is cut off. A request that begins after the line has been heard to its end, or that the model does not report, is not recorded.
- **Same effect as the tool.** It is stored on the attempt exactly as a `record_lead` call would store it; the side effects still run once, from the final value, when the call ends (`DO_NOT_CALL` to the do-not-call list, one callback for a lead the campaign files for: `HIGH` unless its `callbackLeadIntents` says `MEDIUM` or both).
- **`notes`** is rendered from the slots when the phase is entered, in the call's language, then trimmed and cut to 1000 characters. It may be left out, and a rendering that comes out empty records empty notes.
- **Not a campaign call.** The same flow may serve single outbound calls, so the declaration is not an error there; it is ignored (logged at debug level).
- **Interest is checked against the caller ([#612](https://github.com/rasonyang/ai-native-callcenter/issues/612)).** A tool call that would record `HIGH` or `MEDIUM` (a move into a phase that declares one, or `record_lead` with one) is judged before it runs, on every engine and on any call. For a slot tool the move its value makes is what counts, so one classification tool can have `agree` lead into a `HIGH` phase and `decline` into a `NONE` one: only the `agree` is judged. It is refused as a conversation (`ok` is `0`, nothing runs, no lead is written, the phase's instruction as the way on) when the caller's words it answers began before they had heard the opening to its final clause, the text after its last comma or stop (the opening is then said again, once per call, as for a greeting over it), when the transcript of those words is only a refusal ("不要不要", "不需要，谢谢", "no thanks"; a question or any other word is not one), or, once per caller turn, when no transcript of them came within a second or it was blank; the model is then asked to have the caller confirm, and its next call for the same caller turn runs. It is also refused, every time, when those words began over the bot's speech and the platform judged them to be the bot's own voice coming back, as on a loudspeaker ([#1259](https://github.com/rasonyang/ai-native-callcenter/issues/1259)): the customer has not answered the question. The model is told to ask its question again, twice per call at most, and after that to stop asking and close the call politely with nothing recorded, so give such a phase a way to end; a yes the customer then says by themselves is still recorded. The cost is that a customer who did say yes may be asked again: when they began to say it over a strong echo, or when the bot answered their yes aloud before calling the tool and its own echo cut that reply. Write the opening so its final clause is the question the agreement answers: words over any earlier part of it are no answer, even in the same sentence as the question, and an opening with no comma or stop before its end is one clause, so words anywhere before its end are refused. A comma between two digits (`1,000`) does not end a clause. On a call the platform placed to a customer that a machine answered (a voicemail prompt, a call assistant, a carrier announcement: 4.6), it is refused every time, and the model is told that what answered is not the customer and that no interest was recorded. On a call the platform recognised as a call assistant that plays the customer (4.6) it is refused while the call is ending too, and no move stores such a lead, the phase's own declaration included. On a flow that sets `global.isOfferInOpening` ([#715](https://github.com/rasonyang/ai-native-callcenter/issues/715)) it is also refused, whatever the caller said and whenever they said it, until the caller has heard the opening, or its replay, to its final clause: played to them in full, or cut or spoken over inside that clause, from a turn whose words were the opening's (the bot's transcript of it, compared loosely: punctuation, spacing and a numeral written another way do not matter, but a line that is mostly something else does; on an engine that reports no transcript of the bot's words, the opening counts by its audio as it plays). Nothing else counts, not another line of the bot's played in full ("can you hear me?"), not a turn meant to be the opening in which the engine said something else, and not the caller's answer to either, and once heard it stays heard for the call. The first such refusal says the opening again; the opening is said again at most twice per call in all, counting the replay a greeting over it brings. While the opening or a replay is still being said, a refusal asks for nothing more. Once it cannot be said again (twice already, or the call has left the entry phase) the model is told to stop calling the tool and close the call politely, and the call ends by the flow's ordinary endings with no lead: give the entry phase a way to end, a `hangup` the phase allows or a `closingTarget`. Write such an opening so the offer is said before its final clause and the question is that clause. Each judged call logs `a tool that would record the customer's interest was judged`, with `isOpeningHeard` saying whether the opening had been heard to its final clause by then (on every flow), and counts in `aicc_bot_lead_guard_total{reason,provider}`, where `reason` is `WORDS` or `UNCONFIRMED` for a call that ran and `OPENING_UNHEARD`, `DECLINED`, `NO_FINAL`, `BLANK_FINAL`, `NO_CALLER_TURN`, `ECHO`, `MACHINE_WORDING` or `ASSISTANT_SHAPE` for one refused (`MACHINE_WORDING` also counts one that ran while the call was ending). The flow simulator does not run this check.
- **A text model reads the finished call.** On a deployment with a text model configured (`AICC_TEXT_LLM_*`, `AICC_LEAD_JUDGE_ENABLED`), a campaign call the bot handled alone is judged after it ends when it recorded a lead the deployment judges, by a phase or by `record_lead`, or when it lasted long enough. Which leads are judged is the deployment's `AICC_LEAD_JUDGE_INTENTS`: `HIGH` by default, `HIGH,MEDIUM` to judge `MEDIUM` too; a flow cannot change it. On a judged call the model reads the callee's and the bot's words of the transcript (never a tool call) with the intent and the rendered `notes`, and its verdict decides the lead. `CONFIRMED` (the callee accepted in plain words, or asked for a person to call them back about the offer) keeps it; `UNDECIDED` (talked about the offer without deciding, or a conditional, joking or bare "yes" to a pitch that asks for the decision in the same line) lowers `HIGH` to `MEDIUM`; `REFUSED` (declined, put off without asking for a person to call, or took it back), `MACHINE` (voicemail, call assistant, including one that plays the customer without saying what it is and is known by its shape: question after question in long turns with no decision, the same long sentence said again, no short spoken reply; IVR, carrier announcement) and `NO_EVIDENCE` (no callee words that bear on the offer) leave no lead; `NOT_JUDGED` (no verdict in time) keeps it. So on a flow where `HIGH` means "agreed to sign up", a customer who only asks for a call back keeps `HIGH` too: choose your intents knowing it. The callback is filed only if the lead after the verdict is one the campaign files for (`Campaign.callbackLeadIntents`, `HIGH` by default), so an `UNDECIDED` call files one only on a campaign that includes `MEDIUM`, and the call's webhook delivery waits for the verdict, at most 35 seconds. The declared intent, the verdict and its reason stay on the attempt (`CampaignAttempt.declaredLeadIntent`, `leadVerdict`, `leadVerdictReason`) and on the CDR. So write `notes` that say what was agreed, and an opening whose question the callee can answer with words of their own: a bare "yes" to a line that presents and asks at once is `UNDECIDED`. A call handed to an agent is not judged.
- **Long calls are judged whatever they recorded.** `AICC_LEAD_JUDGE_MIN_DURATION` (default `20s`, a Go duration) judges every campaign call the bot handled alone whose billed duration, answer to end, is at least that long, whatever lead the flow recorded, including none; a shorter call is judged only for a lead the list above names. A call that recorded no `HIGH` or `MEDIUM` lead has nothing to confirm, so the model is asked whether the callee agreed to the offer or showed clear interest in it, in their own words (asking how to order, or to have it sent or explained because they want it, or for a person to call them back about it, counts; politeness, a bare "yes" to "do you have a minute?" or a question about the price alone does not). `CONFIRMED` records a `MEDIUM` lead on the call, carried by the API, exports and the webhook like any other `MEDIUM` lead; `declaredLeadIntent` keeps what the flow recorded (`NONE` when it recorded nothing), so a lead the judge created can be told from one the flow recorded. On a campaign that files callbacks for `MEDIUM`, such a lead files one, with an empty message when the flow recorded no notes. The judge never creates `HIGH`, which stays the flow's decision, and never changes `DO_NOT_CALL`. Every other verdict, and `NOT_JUDGED`, leaves the call as the flow recorded it.
- **Checked at load.** `lead` must be an object with `intent` and optionally `notes`, and nothing else; `intent` must be one of the five values exactly as written (`high` is refused); every `{slots.x}` in `notes` must be a slot the flow writes. A refusal names the phase, alongside the flow's other problems.

When to declare and when to leave it to the model: declare the lead on a phase whose meaning is the outcome (the customer agreed, asked to be called later, asked never to be called again), above all on a terminal phase the classification moves into, where the model has nothing left to say. Leave it to `record_lead` where the stance is the model's judgement of a conversation that goes on, or changes as it goes ("I'll think about it", then "send me the offer"); `campaign_lead_followup` records that way, in its one working phase. The two combine: a phase records the outcome its meaning implies, and while the call is in a phase that declares a lead its `record_lead` is refused, except with `DO_NOT_CALL`, so the declared outcome is not the model's to change there.

### 2.8 Slot tools: facts the caller states

A fact the caller merely said ("my budget is 5000", "next month") lives only in the model's conversation history, which a long call can truncate. A slot tool writes it down. It is declared in `tools` with `"kind": "slot"` and calls nothing:

```json
"record_budget": {
  "kind": "slot",
  "slot": "budget",
  "description": {
    "en": "Record the budget the caller gave, in their own words, as soon as they answer. Do not call it if they did not answer.",
    "zh": "记录用户说的预算，用用户自己的说法。用户没回答就不要调用。"
  }
},
"record_interest": {
  "kind": "slot", "slot": "interest", "enum": ["high", "mid", "low", "none"],
  "description": { "en": "...", "zh": "..." }
}
```

| Field | Meaning |
| --- | --- |
| `kind` | `"slot"`. Absent or `"http"` is an HTTP tool; anything else is a load error. |
| `slot` | Required. The slot written: `slots.<slot>`. A single name of letters, digits and underscores, unique among slot tools, and never one the engine owns (`caller`, `did`, `entry`, `lang`, `language`, `node`, `turns`, `turnsWithoutTool`, `lastTool`, `result`, `userData`, `noInput`). |
| `enum` | Optional. The only values accepted; passed to the model as the enum of its one argument. |
| `description` | Required, bilingual like any tool. Say when to call it and when not to. |

A slot tool has no `http` and no `parameters`; declaring either is a load error. The model is offered one string argument, `value`, generated from the declaration. List the tool in the allowlist of each phase where the fact may be stated, like any other tool.

How it behaves (`internal/flow/slottool.go`):

- **Reading it back.** `{slots.<slot>}` in an `instruction`, an `announce` or an `http.body` renders the value, and a condition can test it (`IS_EMPTY`, `IS_NOT_EMPTY`, `EQ` and the rest). A tool that stays in the phase but changes what the instruction renders re-pins the instruction (2.6), so the bot can be told what is already answered: `Recorded so far (blank means not answered yet): budget={slots.budget}; ...`. A fact recorded in one phase is still there in every later phase and in an HTTP tool's body.
- **Branching.** A slot call is a tool result: `result.ok` is `"1"` and `<tool>.calls` counts calls, so a `TOOL_RESULT` transition on the tool fires, with or without a condition on the slot.
- **The latest call overwrites.** Recording a correction ("not 5000, 8000") replaces the earlier value.
- **Refusals.** An empty or whitespace-only value, a value over **256 characters**, and a value outside the `enum` are answered with `ok: "0"` and the reason. The slot keeps the value it had, and a `TOOL_RESULT` rule that requires `result.ok` of `"1"` does not fire. Over-long is rejected, not truncated: half a fact is never recorded. The model reads the reason and can retry.
- **A declined question stays blank.** If the caller will not answer, the model should not call the tool (say so in its `description`), and the slot stays unset. Write the instruction so a blank is a state: do not ask again, submit what you have. In an `http.body`, a value that is nothing but `{slots.<slot>}` arrives as JSON `null` when the slot is unset (a lone reference keeps the value's type, and there is none); a reference inside other text renders as an empty string. The backend should read `null` as "not answered".
- **A late answer is lost.** A slot tool is an ordinary tool, so it is refused (`ok: "0"`, the current phase's instruction) in any phase whose allowlist does not name it. Once the flow has moved on, for example from the question phase to `done` after the submit, a late answer or correction from the caller is refused and lost. A flow that must accept corrections keeps the slot tools allowed in the later phase and submits again; the seed `lead_qualification` flow does not do that.
- **Models record what you do not mean.** On qwen a model has recorded "it depends" as a budget, invented a value from a noisy transcript, re-asked a declined question, and offered example amounts. Say in the `description` and the instruction what counts as an answer (a concrete amount or range, a concrete time), that "don't know" is a decline, that only the caller's own words are recorded, and that a declined question is not asked again. `lead_qualification` is the reference wording.
- **Say a number, an amount or a date back before it is recorded** ([#198](https://github.com/rasonyang/ai-native-callcenter/issues/198)). A model can hear 4000 where the caller said 5000, and a caller who never hears the value cannot correct it. Tell the model to say the value back in one short question, to wait for the answer, and to call the tool only once the caller has confirmed; to say a corrected value back once more; and never to put forward a value of its own. If the flow also says "ask each question only once" or "never ask a recorded question again", say that the confirmation is not asking again, or the model follows one of the two at random. Put the condition in the tool's `description` as well. The rule holds for an argument of an HTTP tool too (`early_collections` says a payment date back before `promise_record`). `lead_qualification` is the reference wording. A value said back once is enough: do not add a second confirmation to a phase that already restates it.
- **The value is compared with the caller's words.** When a slot tool with no `enum` is called with a number, an amount or a date (a day of the month, a weekday, last, this or next week or month), the platform compares it with the caller's transcript before it is recorded, on every engine; it waits up to a second for the transcript. A value that contradicts it is refused once per slot and call: `ok` is `0`, nothing is recorded, and the model is asked to say the value back and call the tool with what the caller confirms. The next value is recorded whatever it is. So the check never blocks a call. A yes to a read-back confirms the value the bot said, as far as the caller heard it before they spoke, a denial ("嗯，不对", "no, that's wrong") contradicts it, and only what follows a correction counts ("5000, no, 4000" is 4000). "5000", "five thousand" and "五千" are the same value. The transcript can be wrong, so one that is missing, garbled or not understood ("a few thousand") refuses nothing, and neither does one that names several values without correcting any. While the call is ending nothing is refused, and a refused value is recorded, flagged, when a tool that can move the call runs before the caller has spoken again. Keypresses are not compared, and neither is a code piece by piece: a slot that takes a long code can be questioned over a piece of it, so look a code up with an HTTP tool. A value recorded although it contradicts the transcript has `isValueContradicted: true` on its `TOOL_RESULT` line in the call's transcript. Each comparison logs `a slot value was compared with the caller's words` and counts in `aicc_bot_slot_values_total{verdict,provider}`: `AGREED`, `ASKED_AGAIN` (refused), `FLAGGED` (recorded, contradicted) or `UNVERIFIED` (recorded, the transcript settled nothing). Neither carries the value or the words. A tool that also records interest (2.7.1) is judged for that first. HTTP tools are not compared, and the flow simulator does not run this check.
- **Normalisation.** Surrounding space is trimmed and line breaks become spaces, so a value cannot add lines to the instruction it is rendered into.
- **Values are untrusted caller text.** They are what a person said, transcribed, and they are rendered into the model's instructions and sent to your backend. Treat them as input: validate them in the backend, and do not let a rule's meaning depend on a slot's content.

Other slots you can read back:

- **`<tool>.args.<k>`** exists for every tool, built-in ones included. It is readable in a template or condition **only for arguments the tool declares** in its `parameters.properties` (a slot tool declares `value`). Referencing anything else is a load error.
- **`userData.<k>`** is accepted for any `k`, because the keys come from whoever placed the call.

**Declared-slot rule, checked at load.** `{slots.x}` in an `instruction`, an `announce`, an `http.body`, an `http.path` or an `http.query` value, and the `slot` of a transition condition, must name something the flow can write, or the flow does not load (a typo would otherwise be heard on a call as an empty gap). The accepted names are: `caller`, `entry`, `did`, `lang`, `language`, `node`, `turns`, `turnsWithoutTool`, `lastTool`, `noInput.count`; `userData.<k>`; a slot tool's `slot`; a `collect` list's `slot` and `<slot>.count`; `<node>.visits` for a phase of the flow; `<tool>.calls` and `<tool>.ok`; `<tool>.<field>` where `field` is a key of that HTTP tool's `http.result`; `<tool>.args.<k>` where `k` is a declared parameter; and `result.<field>` for a field some tool maps (`ok` included). `persona` and `rules` are not rendered, so they are not checked.

**Providers.** A slot is engine state, so it is exact in templates and HTTP bodies on every engine. Every engine re-pins at once: a changed instruction applies from the next reply. Even so, the model's own memory of an earlier turn is not a record, so keep the "never ask a recorded question again" rule cheap to obey, and carry a fact that must not be lost in an HTTP body rather than only in the prompt.

## 3. What the platform already does for you

Do not spend flow text on these.

- **Standing platform rules.** Every flow gets three rules ahead of its persona (`Runtime.Instructions`): the model keeps its instructions private, it must not say it is transferring, looking something up or saving a message unless it calls the matching tool in the same reply, nor announce that it is ending the call, and it is told today's date, weekday and the deployment's time zone (`AICC_TIME_ZONE`, UTC when unset). The date rule tells it to say a tool date in the caller's language, keeping the same day and never adding a weekday of its own; relative dates are translated, while a date text it cannot interpret is repeated verbatim. A caller who asks what weekday a date is gets the weekday from the date list in the rule (31 days before today to 13 days after today), or only the date when the model is unsure or the date is not in that list. The voice model does not always follow this for a date outside the list; return the weekday with the date when it matters. Do not repeat them in `rules`.
- **Hint steering.** When a transition fires, the tool result the model receives carries the new phase's instruction as `hint`, which replaces anything the tool would have said. The model reads it as something it just learned. Into a terminal phase the result asks for nothing more: with an `announce` the line is said, without one nothing is (4.6).
- **Queue names.** `transfer_to_agent`'s `queue` argument is an enum of real queues, so the model cannot invent one. A phase instruction may still tell it which queue fits (`novanet_support` names `support-en` and `support-zh`).
- **A slow tool.** The wait line (2.4.2) is said when an HTTP tool runs past a second.
- **Dead air and loops.** Section 5; silence is 5.4.

## 4. Patterns for a business that is not simple

### 4.1 Thick tools, thin flow

Put a business rule in the backend. One composite endpoint makes the decision and returns it as a field. `http.result` maps the field to a slot, and the flow branches on it.

Instead of a phase per rule and a `condition` tree over `in_contract`, `tenure` and `balance`, the backend answers:

```json
{ "retCode": "000000", "data": { "decision": "NEED_ID_VERIFY", "reason": "CHANGE_OVER_THRESHOLD", "spoken": "This change needs a quick identity check first." } }
```

and the flow only reads `result.decision`. Changing the rule changes the backend; the published flow does not change and does not need re-publishing.

Guidance:

- **Return the decision on a success envelope.** A backend that answers `NEED_HUMAN` as a failure (`successWhen` not holding) loses every mapped field, because a refusal maps none. Use the failure path for "the backend could not decide", and a field for "the backend decided no".
- **Use a small closed vocabulary** of decision values (`OK_TO_CHANGE`, `NEED_ID_VERIFY`, `NEED_HUMAN`) and one transition per value. A phase with a transition for every value the backend can return, plus a fallback rule with a higher `priority` number, cannot dead-end silently.
- **Let the backend also return what the model should say**, in a short spoken-ready field (`spoken`, `reason`), mapped into the result. The model reads it from the tool result, so the wording of a rule lives next to the rule.
- **Keep the model out of the arithmetic.** A rule such as "if `in_contract` is 1, transfer" in an instruction is a business rule held in prompt text, and it is the shape this pattern replaces: a `decision` field and one transition make it deterministic. The seeded `plan_change` flow reads `NEED_HUMAN` from `plan_check` (7).
- **Return dates unambiguously.** A date a tool returns is spoken to a caller, so return it as an ISO date (`2026-10-13`) or with its weekday (`2026-10-13（星期二）`); never expect a "translate dates naturally" instruction to fill in a weekday, which invites invention and a wrong appointment day. The platform tells the model today's date and weekday and forbids adding a weekday of its own, but a weekday in the data leaves nothing to guess.

### 4.2 Knowledge through a tool

Policies, tariffs and FAQs do not belong in `persona`, `rules` or an `instruction`. A long standing prompt costs instruction-following and is resent whenever the instructions are re-pinned, which is every phase change.

The knowledge base is a service that lives **outside this repository** (the same boundary as the speech gateway: the extension point is a service behind the flow's backend URL, never code in this tree). The reference service is [aicc-knowledge](https://github.com/rasonyang/aicc-knowledge); its contract is its `docs/openapi.json`. It does **retrieval only**: the realtime model writes the answer, so no second generation runs inside the tool call. It has two operations, each one an ordinary HTTP tool with a `baseUrl`, a secret `Authorization` header and a `timeoutMs` (2.4.1). A complete flow that uses both is the reference flow `knowledge_support` (see below).

**The reference flow.** `docs/examples/flows/knowledge_support.json` (bilingual, three phases: `help`, `finish_transfer`, `farewell`) carries both tools below, plus the instruction pattern. It lives outside `internal/seed/flows` on purpose: the demo seed publishes every embedded flow and must not depend on aicc-knowledge running. Its scenarios are `docs/examples/scenarios/knowledge_support.json`, and `go test ./internal/flowsim` replays them against the mock backend, which answers `/v1/search` and `/v1/facts/plans/lookup` in the service's shapes (`internal/mockbackend/knowledge.go`; a search for `kb-down` answers 503 `INDEX_UNAVAILABLE`). In development, with aicc-knowledge on its default `127.0.0.1:18480` and `AICC_TOOL_SECRET_KB_API_KEY` set in `.env` (publishing a flow that references an unset secret is refused), publish it on two test numbers:

```sh
/tmp/aicc flowadd -file docs/examples/flows/knowledge_support.json -did 95077 -language en
/tmp/aicc flowadd -file docs/examples/flows/knowledge_support.json -did 95078 -language zh
```

**Search the FAQ (`searchFaq`).** The model supplies only the question; the language comes from the call, never from the model.

```json
"search_kb": {
  "description": {
    "en": "Search the FAQ and policy knowledge base. Call it for any question about prices, terms, fees or policy before answering.",
    "zh": "检索常见问题与政策知识库。凡涉及价格、条款、费用或政策的问题，先调用本工具再回答。"
  },
  "parameters": {
    "type": "object",
    "properties": { "query": { "type": "string", "description": "The caller's question, in a few words" } },
    "required": ["query"]
  },
  "http": {
    "baseUrl": "http://127.0.0.1:18480",
    "path": "/v1/search",
    "headers": { "Authorization": "Bearer {secrets.KB_API_KEY}" },
    "timeoutMs": 3000,
    "body": { "query": "{args.query}", "language": "{slots.language}", "topK": 3, "timeoutMs": 2500 },
    "errorFrom": "error.code",
    "result": { "kbStatus": "status" },
    "modelOnly": {
      "status": "status",
      "items": { "path": "items", "each": { "answer": "answer", "sourceRef": "sourceRef" } }
    }
  }
}
```

When the deployment configures scope keys in the service, add `"scope": { "<key>": "<value>" }` to the body as a literal. `topK` is 1 to 3.

**Look up a fact (`lookupFact`).** One HTTP tool per fact table, which declares that table's key columns as typed parameters. A single `lookup_fact(table, key)` would leave the model guessing the column names.

```json
"lookup_plan": {
  "description": {
    "en": "Look up the price and terms of a plan from the plan table. Use it for any question about what a plan costs or includes.",
    "zh": "查询套餐表中某个套餐的价格与条款。凡问到套餐多少钱、包含什么，都用本工具。"
  },
  "parameters": {
    "type": "object",
    "properties": {
      "plan": {
        "type": "string",
        "enum": ["Basic", "Plan 59", "Plan 59 Plus", "Plan 99", "Fiber 500", "Fiber 1000"],
        "description": "Plan key. 基础套餐 = Basic; 59元套餐 = Plan 59; 59元Plus套餐 = Plan 59 Plus; 99元套餐 = Plan 99; 光纤500 or 500兆光纤 = Fiber 500; 光纤1000 or 千兆光纤 = Fiber 1000."
      }
    },
    "required": ["plan"]
  },
  "http": {
    "baseUrl": "http://127.0.0.1:18480",
    "path": "/v1/facts/plans/lookup",
    "headers": { "Authorization": "Bearer {secrets.KB_API_KEY}" },
    "timeoutMs": 3000,
    "body": { "key": { "plan": "{args.plan}" } },
    "errorFrom": "error.code",
    "modelOnly": { "status": "status", "row": "row", "validFrom": "validFrom", "validTo": "validTo" }
  }
}
```

- **Key values are an enum, maintained by hand.** A lookup matches exactly, but a caller says "基础套餐" while the table holds `Basic`. Declare each key parameter's valid values as an `enum` with zh and en descriptions, so the model can map what the caller said. When the table gains a row the enum does not list yet, the lookup answers `NOT_FOUND` and the bot handles it as an ordinary conversation; publish does not check the enum against the service.
- **Name the units in the tool's description.** A `row` holds bare numbers (`"monthly_fee": 129`), and the service does not say what they count. A model left to guess supplies a unit of its own: on a live call an English bot quoted a yuan fee as "$129". Say in the description what each value column is measured in (yuan, GB, minutes, months), as the reference flow does.
- **`at` is never sent.** Every lookup uses the service's today. A question about a future date would need the model to work out a date, which it cannot do reliably; the instruction should say the bot can quote today's price only.
- **A fact table holds facts shared by every caller.** A question about the caller's own data ("my plan", "my bill") goes to a business API tool or to a person, never to a fact lookup.

**Credentials and hosts.** The key is `Authorization: Bearer {secrets.KB_API_KEY}`, read from `AICC_TOOL_SECRET_KB_API_KEY` (2.4.1). A service on the LAN or on the same host needs no entry in `AICC_TOOL_ALLOWED_HOSTS`; a public one does.

**What the model gets.** The results go through `modelOnly`, so the passages reach the model for that turn and are not kept in any slot for the rest of the call. Search hands the model `status` (`HIT` or `NO_MATCH`) and each item's `answer` and `sourceRef`. `score` is withheld on purpose: the service decides `NO_MATCH` against a per-index threshold, so its `status` already applies it, and a flow must not apply a threshold of its own. A fact lookup hands over `status` (`FOUND` or `NOT_FOUND`), `row`, `validFrom` and `validTo`. The only slot written is what `result` maps (`kbStatus` above, readable by a condition as `result.kbStatus`).

**Two budgets, set together.** The body's `timeoutMs` is the service's own bound on the search; the tool's `http.timeoutMs` is the engine's. Set the body's below the tool's (2500 and 3000 above), so a slow upstream is answered by the service as 504 `UPSTREAM_TIMEOUT` and not by the engine dropping the connection. The engine does not check the pair (the body is opaque to it). A search slower than 1 second gets the wait line (2.4.2); there is no retrieval-specific filler.

**Failures.** A 4xx or 5xx is a tool failure the model reads as `ok: "0"`, and the service's error code is in the log, so `INDEX_UNAVAILABLE`, `UPSTREAM_UNAVAILABLE`, `UPSTREAM_TIMEOUT`, `UNAUTHORIZED` and `UNKNOWN_SCOPE_KEY` can be told apart: the log line `http tool answered with an error status` carries `status` and `backendError`.

**The instruction pattern.** Say in the phase instruction (or `rules`):

- On `HIT`, answer only from the `answer` texts, and never state a price, date or limit that is not in them.
- An answer limited in time ("until 30 June 2026", "this offer has ended") is said with its limit, never as if it applied now, and when answers disagree the one with no end date wins. The platform tells the model today's date and weekday (issue [#153](https://github.com/rasonyang/ai-native-callcenter/issues/153)), so it can tell that a stated limit has passed; say the limit as the answer gives it and do not invent a date the answer does not carry.
- On `NO_MATCH` or a failure, say so honestly and offer a transfer or a message.
- A fact comes from the lookup tool, never from FAQ text.
- A question about the caller's own data ("my plan", "my bill") goes to a business API tool or to a person, never to a fact lookup.

Further guidance:

- **Allow the tools in the phases where questions arise** and no wider. A search tool in a phase does not move the call: with no transition for it, the call stays put and the conversation goes on.
- **Do not map passages into `result` on purpose.** Mapped fields are slots, and a slot named in an instruction is re-pinned into the standing instructions; that is what `modelOnly` avoids.
- Other backends (a vendor-neutral search contract, per-vendor templates, a signing proxy) are not built: see 6.

### 4.3 Long operations

An HTTP tool is bounded by its `timeoutMs` (5 seconds by default, 10 at most) and a caller is waiting on the line. Never write a tool that blocks on a slow job. Two shapes work with what exists:

1. **Submit and check.** One tool starts the work and returns at once with a ticket; a second tool reports its status. The phase instruction says to submit, read out the ticket, and check status when the caller asks. The instruction should say what to tell the caller when the state is still pending. Both calls are ordinary tools, so a pending state is just a field the model reads.

   ```json
   {
     "tools": {
       "plan_submit": {
         "description": "Submit the confirmed plan change. Returns a ticket immediately; processing continues in the background. Only call after the caller explicitly confirms.",
         "parameters": {
           "type": "object",
           "properties": {
             "service_no": { "type": "string" },
             "plan_id": { "type": "string", "enum": ["1", "2", "3"] }
           },
           "required": ["service_no", "plan_id"]
         },
         "http": {
           "path": "/api/plan/submit",
           "body": { "serviceNo": "{args.service_no}", "planId": "{args.plan_id}" },
           "successWhen": { "path": "retCode", "equals": "000000" },
           "errorFrom": "retMsg",
           "result": { "ticket": "data.ticket", "state": "data.state" }
         }
       },
       "plan_status": {
         "description": "Check the progress of a submitted plan change by its ticket.",
         "parameters": {
           "type": "object",
           "properties": { "ticket": { "type": "string" } },
           "required": ["ticket"]
         },
         "http": {
           "path": "/api/plan/status",
           "body": { "ticket": "{args.ticket}" },
           "successWhen": { "path": "retCode", "equals": "000000" },
           "errorFrom": "retMsg",
           "result": { "state": "data.state", "eta": "data.eta" }
         }
       }
     }
   }
   ```

2. **Call back.** When the work cannot finish during the call, tell the caller they will be called back and use `take_message`, which records an open callback an agent works later. Say so in the phase instruction, and offer the same when a tool fails twice.

The wait line (2.4.2) covers a tool that runs past a second; it is a bridge over a few seconds, not a reason to write a slow tool. Do not rely on the caller waiting through silence. `NO_INPUT` fires after the dead-air timeout (5.4: `AICC_BOT_NO_INPUT_TIMEOUT`, 8 seconds by default), counted only once the tool has been answered, and `maxDurationSec` (5.5) still runs.

### 4.4 Risky operations

Whether a step needs a person is a business decision, so the backend makes it, not the prompt. Have the decision tool return `NEED_HUMAN` and let a transition send the call to a phase whose only job is to hand over:

```json
{
  "nodes": {
    "need_transfer": {
      "instruction": {
        "en": "This cannot proceed via self-service. Apologise briefly, then immediately call transfer_to_agent. Put the decision and the reason in the summary.",
        "zh": "当前业务无法自助办理：向用户简短道歉，立即调用 transfer_to_agent，并把判定结果和原因写进 summary。"
      },
      "tools": []
    }
  }
}
```

`tools: []` is enough because `transfer_to_agent` is in `alwaysAllowedTools` in the seeded flows. The global transition on a successful `transfer_to_agent` then moves the call to a terminal phase whose `announce` is the hand-over line (the seeded `finish_transfer`). The same phase is the right `fallbackTarget`: a model that loops, or a tool that fails repeatedly, ends in a person. The seeded flows do this by counting calls (`plan_verify.calls GTE 2`, priority 1).

Do not let a prompt rule such as "never change a plan over 200" be the only guard. The model can be talked past a prompt; it cannot call a tool the phase does not allow, and it cannot make the backend return a different decision.

### 4.5 Answer a question, record it, and let the caller speak

A phase that classifies the caller often has a second job: a caller who asks a question gets a short answer from a fact list, and the question is recorded with a slot tool (2.8) that moves the call on. By default every tool result asks the model for another turn. Here that turn has nothing to say, and the model says something anyway.

What was measured (qwen, `qwen-audio-3.1-realtime-plus`, zh, synthetic caller speech, 15 questions of which 3 were an acknowledgement followed by a question, 2 voices; #387):

- **Answer first, then the tool, with the usual follow-up turn:** the answer matched the fact list in 58 of 58, but the follow-up turn spoke in 42 of 44 sessions where the tool was called. It almost never repeated the answer (1 of 41). In about 30 sessions it fell back on an earlier phase's fixed prompt ("can you hear me? ..."), and in about 8 it pushed a topic the phase forbids. An instruction such as "if you have already answered, say nothing and wait for the caller" did not stop that turn.
- **Answer first, then the tool, no follow-up turn requested:** nothing was said after the answer in 30 of 30 sessions, and the tool was called in 24 of 30.

The rule has been measured on qwen only. openai, grok and gateway get it because they share the client and the protocol, not because they were measured.

So the flow declares where the caller speaks next, and the platform leaves the follow-up turn out when that is true. Mark the phase the slot tool moves the call into with `isCallerNext`:

```json
"after_first_question": {
  "isCallerNext": true,
  "instruction": {
    "en": "One question has been answered; one more is allowed. Answer it in one short sentence from the fact list and call record_second_question in the same response: the answer first, the tool in the same response, never the tool first. ...",
    "zh": "..."
  },
  "tools": ["record_second_question", "classify"]
}
```

`internal/flowsim/testdata/flows/renewal_offer.json` is a complete example: a renewal offer with a fact list of 16 entries, up to two questions answered, and the decision (agree or decline) classified into closing phases with an `announce`.

When the result goes out without a turn. All of these hold, for the whole tool batch of one model response, decided when that response ends:

- every tool of the batch is a slot tool and succeeded (`ok: "1"`); a refusal still gets a turn, so the model can correct itself;
- the batch ends in a phase with `isCallerNext` (after every move of the batch);
- the response spoke: it queued audio for the caller, or the caller cut it in;
- no line is owed and no ending is armed: the batch did not enter a phase with an `announce`, and the call is not closing.

In every other case the results are answered as always and the model gets its turn: a response that only called the tool (the follow-up turn is then the answer), a batch with an HTTP tool or a built-in, a call into a closing phase. A flow that declares no `isCallerNext` phase behaves exactly as before, and so does a flow on an engine that cannot do it. Only the OpenAI-protocol engines (openai, grok, qwen, gateway) can; on doubao and gemini the field has no effect (`docs/provider-extension.md`).

On qwen a batch that enters a non-terminal phase with an `announce` also has its results sent without a turn, `isCallerNext` or not, but the next turn is the line's, not the caller's (5.2).

After such a result the next turn is the caller's. Speech gets the provider's own reply; silence goes through the dead-air path. The bot's next reply counts towards `maxTurnsWithoutTool` and its claims are judged, like any reply to the caller. The log line `tool results sent without asking for a turn` says when this happened on a call.

Things to keep in mind:

- Write the instruction so the answer comes first and the tool call is in the same response. A model that calls the tool first has said nothing, and the follow-up turn is then its answer, at the price of the extra round trip.
- Do not use `isCallerNext` where the next question comes from the follow-up turn. `lead_qualification` relies on that turn ("got it", then the next question under the phase's instruction), and with the field its caller would be left in silence. The flow has to say that the caller speaks next; the platform cannot tell.
- The simulator's tier 2 (`aicc flowsim -tier 2`) honours the rule: a spoken response that records a slot and ends in an `isCallerNext` phase gets no further model round. Tier 1 replays scripted steps and does not model turns, so it can only check the phases and slots.

#### 4.5.1 A number the caller spells

A caller who reads a number off a slip says it in pieces. Each pause ends their turn, so each piece is a caller turn of its own with a reply of its own, and the engine cannot join them: it never sees what the caller said. The model joins them, and the flow says how ([#220](https://github.com/rasonyang/ai-native-callcenter/issues/220)):

- **A whole number said in one go is looked up at once**, with no "go on" and no read-back. Say what whole means: the length, and whether the digits alone count.
- **A number given in pieces is joined, read back, then looked up.** While digits are missing the model asks for the rest in a few words, guesses nothing and calls nothing; with the last digit in, it reads the number back character by character and calls the tool when the caller confirms. A digit lost on the way is caught there.
- **Declare `"isCollectingNumber": true` on every phase where a number may be given**, a later phase that takes a second one included. Each piece gets a reply with no tool call, and without the field `maxTurnsWithoutTool` closes the call on a caller who is still spelling.

```json
"identity": {
  "isCollectingNumber": true,
  "instruction": {
    "en": "The service number has 8 digits. If the caller says all 8 in one go, call plan_check right away without reading it back. Callers often say it in pieces with pauses: join the digits of consecutive replies in order and, once you have 8, read them back digit by digit and ask whether they are right; when the caller confirms, call plan_check at once ...",
    "zh": "..."
  },
  "tools": ["plan_check"]
}
```

With the field the phase has no limit on replies without a tool call, whatever they are about. A phase that takes a number and also answers questions (`mobile_support`'s `welcome`) can then hold a chat that calls nothing until the caller falls silent, ends it, or `maxDurationSec` does (5.4, 5.5). Leave the field off a phase that takes no number. Keypad entry is not supported yet (6).

### 4.6 A machine answers a call the platform placed

A call the platform places to a customer is sometimes answered by a machine: a voicemail prompt, a phone's or a carrier's call assistant, a carrier announcement. A call assistant answers in natural sentences and reacts to what the bot says ("好的", "明白了，我会转告他的"), so a model told only to find out whether the customer agreed hears agreement, and the flow records a lead from a recording.

**What the platform does on its own ([#409](https://github.com/rasonyang/ai-native-callcenter/issues/409)).** On such a call every final transcript of the callee's words is checked against a built-in list of wording only a machine says: a voicemail's "请在提示音后录制留言" or "please leave a message after the tone", a call assistant's "我是机主的智能助理" or "我稍后会将您的来电情况转到机主", a carrier's "您拨打的用户已关机" or "暂时无法接通". A match marks the call for the rest of it, and from then on every tool call that would record `HIGH` or `MEDIUM` interest is refused as a conversation (2.7.1): no such lead is written and no callback is filed. It needs nothing in the flow, and a flow needs no change to benefit. It does not end the call (the one rule that does is the next paragraph's), it cannot judge a callee whose words were not transcribed, and it does not know wording outside its list, which is kept conservative so that a person is not marked: "我会转告他" or "我是机主" alone marks nothing. Inbound and internal calls are never judged: a caller who asks to leave a message is a person. Each marked call logs `the call is marked as answered by a machine` and counts in `aicc_bot_machine_answered_calls_total{category,provider}`, `category` being `VOICEMAIL`, `CALL_ASSISTANT` or `CARRIER_ANNOUNCEMENT`.

**A call assistant that plays the customer ([#743](https://github.com/rasonyang/ai-native-callcenter/issues/743)).** Some call assistants never say what they are: they greet like a person and then ask one question about the offer after another, often the same ones again. They say none of the wording above, each question is a tool call the flow accepts, and the model answers every one, so the call walks the flow's whole question path and records a lead. On a Chinese call the platform placed to a customer, the platform therefore also judges the callee's side of the call so far, after every final transcript of their words, by its shape rather than its wording: the same long sentence said again word for word after the bot has spoken, or a run of long turns, most of them questions, with hardly a short reply after the greeting. When it recognises one it does four things by itself:

- It marks the call as above, with the `category` `CUSTOMER_PLAYING_ASSISTANT`, unless the callee's wording marked it first. The call's CDR carries that kind, and a campaign attempt is `MACHINE_ANSWERED` (below).
- It turns a `HIGH` or `MEDIUM` lead the call has already recorded into `NONE`, even when the callee has just hung up, and from then on no tool call and no move records one (2.7.1; the refusal counts as `ASSISTANT_SHAPE` in `aicc_bot_lead_guard_total`); a `LOW`, `NONE` or `DO_NOT_CALL` lead stays. A lead turned into `NONE` is not read by the text model after the call. The opening is not said again on such a call, whatever the flow declares about it.
- It **ends the call through `global.closingTarget`**, once the bot has finished the reply it is giving: what the callee hears is the target's `announce`, or nothing at all when the target has none (the silent ending below). It never cuts in on a reply, however long: a reply that keeps playing, or a lookup and its answer, is heard to its end first. The announce is the last thing the callee hears: any other turn the model makes after it is muted and its words are not recorded, nothing is asked of the model for anything the callee says, and the call ends when the line has played (at once if the callee talks over it). Only a bot that holds the floor and makes no progress at all for ten seconds (no audio, no new turn) is cut: the target's line cuts in then, or a target with no line ends the call once what was already queued has played. Nothing the model does afterwards replaces this ending, and the target's own `lead`, if it declares one, is recorded only when it is not `HIGH` or `MEDIUM`.
- It logs `a call assistant playing the customer was recognised` with the rule that decided, and counts the call in `aicc_bot_assistant_shape_calls_total{rule,outcome,provider}` (`rule` `REPETITION` or `SHAPE`; `outcome` `ENDED`, `NO_CLOSING_TARGET` or `ENDING_UNDERWAY`).

A flow without a `closingTarget` is marked and not ended: the call runs on, with no lead above `LOW`. An ending already under way (a `hangup` armed, a terminal phase, the time limit) is left as it is; so is a transfer under way, unless the switch never runs it, in which case the call is ended once the bot has told the callee so. Only this rule ends a call: a call marked by its wording alone goes on as before, and a call in any other language, an inbound call and an internal call are never judged. The cost of the rule is a person taken for an assistant: someone who says the same long sentence again word for word after the bot has answered has their call ended, so write the target's `announce` as a line a person can hear without offence (a short thanks and goodbye), or leave it out to end in silence. It needs nothing in the flow beyond a `closingTarget`, and the flow simulator does not run it.

**What a campaign records.** A campaign attempt whose call the platform marked is `MACHINE_ANSWERED`, an answered outcome of its own, and it is always recorded. The mark travels in the call's CDR as `userData.botMachineKind`: `VOICEMAIL`, `CALL_ASSISTANT` or `CARRIER_ANNOUNCEMENT` for the wording that matched, or `CUSTOMER_PLAYING_ASSISTANT` for a call assistant that plays the customer, the kind of whatever marked the call first, kept for reports; the key is absent on a call that was not marked. The platform's mark is the only signal: a flow's own machine tool (below) records a lead and a note, never the outcome. A `HIGH` or `MEDIUM` lead recorded before a wording mark keeps the attempt `ANSWERED`, because a customer who showed interest is never dialled again. A call assistant that plays the customer keeps no such lead: the platform turns it into `NONE` when it recognises the call, so that call is `MACHINE_ANSWERED` (unless writing the `NONE` failed, when the lead and `ANSWERED` stand). The number is not dialled again unless the campaign lists `MACHINE_ANSWERED` in its `retryPolicy.retryOutcomes`, which the default policy does not. Listed, the redial waits `intervalSec.MACHINE_ANSWERED` (2 hours by default) and spends `maxAttempts` like `NO_ANSWER`; a `LOW` or `NONE` lead does not stop it, and a `DO_NOT_CALL` lead does. Such a call was answered at the carrier and billed, and a redial is billed again. How often a person is marked as a machine by mistake has not been measured, so turning the redial on can mean a second call to a person who already answered. It also redials the numbers where a call assistant played the customer, and the same assistant will most likely answer again.

**What a flow can add.** To end such a call early instead of talking to the machine until a guard closes it, or to tag the attempt, give the model a slot tool that reports a machine, offer it everywhere, and move on it into a terminal phase:

```json
"global": {
  "alwaysAllowedTools": ["hangup", "report_machine"],
  "transitions": [
    {"on": "TOOL_RESULT", "tool": "report_machine",
     "condition": {"slot": "machine_kind", "op": "EQ", "value": "voicemail"}, "target": "leave_message"},
    {"on": "TOOL_RESULT", "tool": "report_machine",
     "condition": {"slot": "result.ok", "op": "EQ", "value": "1"}, "target": "machine_end"},
    {"on": "TOOL_RESULT", "tool": "hangup", "target": "finish"}
  ]
},
"tools": {
  "report_machine": {
    "kind": "slot", "slot": "machine_kind",
    "enum": ["voicemail", "carrier", "ivr", "screener"],
    "description": {
      "en": "Call this only when what answered is a recording or a machine, not a live person. Give the kind. Never call it for a live person, however curt.",
      "zh": "仅当接听的是录音或机器而不是真人时调用,填写类型。真人接听(即使很冷淡)绝不调用。"
    }
  }
},
"nodes": {
  "leave_message": {
    "announce": {"en": "Hello, this is StarCom Mobile. We will try you again later. Goodbye.", "zh": "您好,这里是星讯手机,我们稍后再与您联系,再见。"},
    "instruction": "Recording reached; the line hangs up after the message.",
    "tools": [], "isTerminal": true,
    "lead": {"intent": "NONE", "notes": "machine: {slots.machine_kind}"}
  },
  "machine_end": {
    "announce": "", "instruction": "Machine reached; hang up silently.",
    "tools": [], "isTerminal": true,
    "lead": {"intent": "NONE", "notes": "machine: {slots.machine_kind}"}
  }
}
```

Things to keep in mind:

- **An assistant's "好的" is not agreement.** Say so in the tool's description and in the instruction of the phase that classifies the customer: whatever answers in the owner's place ("我是机主的助理", "我会转告他", "好的，明白了") is not the customer, and only the customer can agree. Without that sentence the model takes the assistant's acknowledgement for a yes.
- **A wrong report ends a call with a person.** The move into a terminal phase cannot be undone, so the description says never to call the tool for a live person, however curt. If live calls show false reports, move into a non-terminal phase that listens once more before the terminal one, rather than loosening the platform's check.
- **The silent `machine_end` is the safe default.** `leave_message` says a line to a recording, which some regimes treat as a problem of its own. A deployment on doubao refuses to publish a terminal phase without an `announce` (5.2).
- **What the platform guarantees for a terminal phase without an `announce`.** It says nothing, on every engine, whatever its instruction says. An `announce` that renders to nothing for the call (only `{slots.x}` that are empty, or only white space) counts as none. Once a tool call has moved the call there, no model turn is asked for: the tool's result goes into the conversation without one, and nothing the model says from then on is played or kept as a bot line in the transcript, even if the engine produces a turn by itself; what is guaranteed is that the caller hears nothing more, not that the engine generates nothing. The response that made the move is not cut: what it said before and after the tool call plays to its end, and then the call ends, at once if nothing is playing. The ending is the one the move armed: the flow's own hangup, the model's `hangup`, or `transfer_to_agent`. The same holds when the platform moves the call there itself because it is `global.closingTarget` (three silences, `maxTurnsWithoutTool`, `maxDurationSec`, 5.3, 5.4, or a call assistant that plays the customer, above): no goodbye is asked of the model and the call ends. The phase's `instruction` is still sent to the model with the result, so the conversation stays consistent; write it for the model ("say nothing and call no tool"), never for the callee.
- **Condition a move on `transfer_to_agent` into such a phase on the result.** A transition on a tool's result with no `condition` fires on every result, a refused transfer (a closed queue, an unknown one) included. Into a terminal phase without an `announce`, a refusal then ends the call in silence, on the flow's own hangup, and nobody is transferred. Write `"condition": {"slot": "result.ok", "op": "EQ", "value": "1"}` on it, as the seeded flows do, so a refusal stays in the phase and the model explains it.
- **A machine is a `NONE` lead.** The `machine:` note is a reporting tag: the lead counts a machine with customers who said no, and reports separate them by the note's prefix, or, on a call the platform marked, by the outcome. The flow's lead does not decide whether the number is dialled again: a call the platform did not mark is `ANSWERED` and never dialled again, whatever the flow recorded, and a marked one is redialled only when its campaign asks for it (above).
- **The platform's check does not depend on the tool.** A flow without it is kept from recording a machine's lead the same way, and a flow with it is still guarded on a call where the model never calls it.

## 5. Rules the platform already enforces for flows

### 5.1 Tool allowlists

Keep each phase's allowlist small. A tool that is not allowed cannot run, so the allowlist is what stops the model booking before it has identified the caller. Prefer naming tools to `"*"`, and put only the tools a person could ask for at any time (`transfer_to_agent`, `hangup`) in `alwaysAllowedTools`.

### 5.2 Lines a business has signed off: `announce`

An `announce` is spoken as written, in the call's language, with `{slots.x}` rendered. Use it for a regulated disclosure, the hand-over line or the goodbye, where improvising is not acceptable. For the entry phase it is the opening line (`SessionConfig.OpeningText`); afterwards it is `VoiceSession.SpeakText`. It pre-empts and never queues. How exact it is depends on the engine: exact on doubao, best effort elsewhere (`docs/provider-extension.md` has the per-engine table). On the engines where it is best effort, a goodbye that ends the call is checked: the platform holds the words of the turn after the closing move against the line, and a turn that does not say it (a model that answers `record_lead` and `hangup` in one response with its own confirmation, issue [#262](https://github.com/rasonyang/ai-native-callcenter/issues/262)) is answered by asking for the line once more, so the caller may hear a goodbye of the model's own and then the line. A second miss is logged at WARN (`the closing line was not said`) and the call ends. The flow simulator runs only the flow, so it cannot show this; it checks that such a batch reaches the terminal phase and its `announce`.

**A line in a phase the call goes on from.** The same two questions, how it is asked for and whether it was said, have an answer on each kind of engine ([#797](https://github.com/rasonyang/ai-native-callcenter/issues/797)).

- *Asked for.* On qwen the line goes in the conversation as a caller message carrying the say-exactly direction, ahead of the request that carries it as the override, and the message is taken out when the line's turn ends, so the caller's next reply is judged as before. A goodbye keeps its message for good, as it always did. The one exception is the wait line of a slow tool (`global.toolWaitLine`), which keeps the override alone. When a tool call moved the call into the phase, qwen also gets the results of that model response without being asked for a turn, once the response has ended, and the line's turn is the next one, so nothing the model makes in reply to a result can be heard ahead of the line. On grok every mid-call line goes in the conversation the same way, because the engine drops an override alone once the call has a turn. On openai and gateway the override alone is used. On doubao the line is committed as text and is exact.
- *Checked.* On every engine the turn that was asked to say the line is judged when it ends: its words against the rendered line, by the rule the opening line is judged by (a turn with no transcript counts as said if it played). A line that was not said is asked for once more, after the caller has heard that turn, or at once if nothing played. It is not asked again when the caller cut the turn or spoke, when the flow has left the phase, when an ending is armed or under way, or when the session is sealed; a model that is already asking for the line again after a tool call (below) is not asked on top of it. A second turn that does not say it is logged at WARN (`the phase line was not said`) and nothing more is done. On doubao the line is exact, so the check passes. The outcome is recorded when the line turn has been played out, so a caller who cuts it first counts as a cut, not as said (`aicc_bot_phase_line_total{outcome,provider}`). A turn whose words are the line is not judged as the model's own claim or goodbye, as the wait line is not: an author may write a line such as "I have registered your request" without the bot taking it back afterwards. A turn whose words are something else is judged as before.
- *Read aloud.* A model sometimes reads the direction out instead of obeying it. A bot turn whose words contain the direction's wording is cut at that wording on an engine whose transcript leads its audio (qwen): the rest of its audio is dropped as it comes and the words from there on never reach the transcript. A turn none of which was played is dropped. Other engines only count it (`aicc_bot_direction_leak_total{outcome,provider}`). The words stay in the model's own history.
- *Measuring whether your line was heard.* To see how often a non-terminal phase's `announce` is actually heard in full versus cut short ([#758](https://github.com/rasonyang/ai-native-callcenter/issues/758)), read three counters labelled by your flow slug (`flow`), phase id (`node`) and `provider`:
  - `aicc_bot_phase_line_started_total{flow,node,provider}` — how many times the platform asked for the phase's `announce` (a retry after a miss does not count as a second start; opening and terminal lines are excluded).
  - `aicc_bot_phase_line_heard_total{flow,node,provider}` — how many of those played out to the caller in full (`PLAYBACK_DONE` with audio, unmuted, not dropped, with no tool call or provider re-ask on that turn, and words matching the line or absent). Comparing `heard / started` per `(flow, node)` shows how often callers actually hear the full line; the gap `started - heard - cuts` covers lines that did not finish as a clean heard announce without an audible speech cut (the flow moved on before the line spoke, the call ended mid-line, the line was not said, or its turn also called a tool / was re-asked by the provider without a subsequent clean playback).
  - `aicc_bot_phase_line_cuts_total{flow,node,position,utterance,provider}` — real speech cuts on engines that cut by themselves (qwen, grok, gateway, doubao, gemini), broken down by whether the cut landed before or inside the final clause (`BEFORE_FINAL_CLAUSE`, `IN_FINAL_CLAUSE`) and what cut it (`ACKNOWLEDGEMENT`, `GREETING`, `OTHER`, `BLANK`, `MISSING`). On openai the client holds caller speech until its words are known, so this cut counter stays zero there while `started` and `heard` still count (a held acknowledgement declined over your line finishes and counts in `heard`; other words that take the floor show in `started - heard`).
  - For call-level inspection against CDRs, every call that started at least one mid-call `announce` writes one `"ai phase lines"` log line when it ends, carrying `callId`, `flow`, `nodes`, `started`, `heard`, `cuts`, the clause and utterance breakdown, and `campaignId` on campaign calls.

On qwen a non-terminal `announce` is still best effort. Text that must be heard as written is most dependable in the opening line and in a terminal phase. The flow simulator cannot show any of this: it runs the flow, not the model's compliance with a say-this request.

An entry `announce` that only greets leaves the caller in silence: the model does not take a turn of its own after the opening line and waits for the caller to speak ([#491](https://github.com/rasonyang/ai-native-callcenter/issues/491)). When the first phase needs an answer, ask the question in the opening line, as the seeded flows do (`early_collections` names the account and asks for its holder).

**Listening before the opening line (`global.isCallerFirst`).** An outbound call is answered by a person who says "hello?" first, and an opening line that starts at the same moment talks over it. With `"isCallerFirst": true` in `global`, a call the platform placed to a customer (a campaign call or an ad-hoc outbound dial to a customer) holds the entry phase's opening line back from the callee, while it is already being generated, until one of three things happens: the callee's greeting has ended (the callee spoke and was then silent for a moment), a wait after the answer has passed with nothing said, or the callee has been speaking so long that the bot starts anyway. The wait for a silent callee is `"callerFirstWaitMs"` in `global`: 500 to 4000 milliseconds, or 2000 when the field is left out. It moves only that timeout: a greeting that has begun before the wait is waited for until its end, and the 4000 ms cap on a callee still speaking stays a platform constant. Load refuses a value outside the range, and refuses the field when `isCallerFirst` is not true; a flow that leaves the field out behaves as before. Meanwhile nothing the callee says reaches the model, and for a short grace after the line is released nothing does either, so it cannot answer "hello?" by itself and a second word ("hello... who is this?") does not cut it; the line is the one the flow wrote. The wait is judged from the level of the audio alone (no transcription), and it counts toward `maxDurationSec` and toward the time the callee waits for the bot. On an inbound or internal call both fields do nothing, and the call opens as it always did. A deployment's `AICC_BOT_GREETING_MEDIA_WAIT` still applies: the line waits for both. The load does not check the fields against the DID a flow is served on.

Leave `announce` off phases where the model is answering the caller. It exists for the two ends of a call.

On the Realtime engines (openai, grok, qwen, gateway), a line in a phase the call goes on from can still lose to a tool call, even where the check above would ask for it once more: the turn asked to say it calls a tool instead. The usual trigger is the phase's own instruction. "After the line, on any reply, call `hangup`" invites the call, and the caller's last words, often the agreement that moved the call into the phase, read as that reply ([#351](https://github.com/rasonyang/ai-native-callcenter/issues/351), on qwen). The platform never runs a call made in a line's turn. If that turn said nothing, the line is asked for once more, by the client, with the tool named as not to be called now, and the phase-line check waits for that turn instead of asking on top of it. If the second turn calls a tool too, the line is given up (a `giving it up` WARN in the log), and the caller hears nothing until they speak or the dead-air prompt comes. Two ways to stay clear of it:

- Word the instruction so that it holds while the line is still to be said: the reply it acts on is the caller's answer *to the line*, not whatever they said before it. Above all, do not tell the model it has already said the line itself. In the test flow of #351, turning "the system has played the line; output nothing until the caller speaks" into "you told the caller in your last sentence; neither speak nor call a tool until they reply" took the line from said in 9 of 9 runs to 5 of 9 on qwen (`docs/design/qwen-findings.md` W-Q10).
- When nothing needs to follow the line, make the phase terminal and append the goodbye to its `announce`. A terminal phase's line entered through a tool travels in the tool's result, not in a turn of its own.
A deployment whose provider cannot be cued by text (doubao) refuses to **publish** a flow whose terminal phases have no `announce` (422 `TERMINAL_ANNOUNCE_REQUIRED`, naming the phases). Loading is unaffected. Writing an `announce` on every terminal phase makes a flow portable.

### 5.3 Closing phases and their guards

Rule for a closing phase (`docs/design/02-ai-voice.md` §6): after "anything else?", a decline ("no", "that's all") means call `hangup` (`reason` `CALLER_DECLINED_MORE_HELP`) without asking a second time; a follow-up or a new request is handled normally; a request to repeat is honoured. Write it into the phase instruction, as `plan_change`'s `submitted` does. Say what is *not* a decline as well: an acknowledgement or filler ("okay", "um", "嗯", "好的") or an utterance the model did not catch. On a live qwen call a caller's "嗯" before a follow-up question, cut off as a turn of its own by the server VAD, was taken as a decline and the call was hung up; one sentence in the instruction ("only a clear decline ends the call; a filler or something you did not catch is not one, ask what else they need") fixed it.

A model-spoken goodbye followed by `hangup` is unreliable ("say the closing line, then call hangup"). Some models, qwen among them, speak the line, end the turn without the tool call and leave the call open until dead air (issue [#147](https://github.com/rasonyang/ai-native-callcenter/issues/147)). Two shapes work:

- **A phase whose whole job is to close is a terminal phase with an `announce`.** The platform arms the ending before the line is said, speaks the line as written and hangs up after the caller has heard it; the model does no part of it. Reach it with a transition on the tool that finishes the work. Everything the line needs must be renderable in `announce` (`{slots.x}`, `{slots.<tool>.<result field>}`, `{slots.<tool>.args.<k>}`); when the line depends on a result, branch with conditioned transitions to separate terminal phases (the seeded `lead_qualification` goes to `finish_advisor` on `result.lead_grade EQ A` and to `finish_thanks` otherwise, `early_collections` ends in `promised` and `no_bill`). On qwen a closing line without `{slots.…}` that a tool led to is played from a recording in the bot's own voice, so the caller does not wait for the model to say it: write the line without a slot where it works as well without one ([#382](https://github.com/rasonyang/ai-native-callcenter/issues/382)).
- **In a phase where the conversation goes on, call the tool first.** Word the instruction as the seeded flows do: call `hangup` only when the caller says goodbye, asks to end the call, or says they need nothing more after being asked, never in the same reply as an answer or in reply to a question the caller asked; do not thank the caller or say goodbye yourself, the closing line is spoken for you (`global.closingTarget`'s `announce`, or a phase-local `hangup` transition to a more specific terminal phase, as `early_collections` does for a caller who refuses to talk). Name a mistaken call as well, in a sentence of its own and as the caller's intent rather than a list of phrasings: a caller who says this call is a mistake (the wrong number, a call they did not mean to make, someone else they were looking for) is asking to end it, so call `hangup` with `reason` `CALLER_ASKED_TO_END` straight away, saying nothing first: no reassurance, and no asking again how you can help. In the entry phase make it the instruction's first sentence, and say that a caller who only asks whether they have the right number is asking a question, to be answered. `novanet_support` opens `welcome` with it and gives it its own sentence in the hangup rule; the other shipped flows that answer inbound calls name it in their hangup rule (`plan_change`, which has none, opens `identity` with it). Do not write "call hangup immediately" for a caller who "wants to finish": on qwen flash that wording, with `hangup` offered from the greeting on, had the model answer the caller's first question and end the call in the same response ([#484](https://github.com/rasonyang/ai-native-callcenter/issues/484)). Where the flow itself orders the hangup (a wrong party, `DO_NOT_CALL`, a refusal to talk), say "call hangup with reason FLOW_INSTRUCTED", and declare `"isFlowHangupAllowed": true` on every phase where that order applies, whether it is in the phase's instruction or in a global rule, as `early_collections` (`greet`, `remind`), `campaign_lead_followup` (`talk`) and `plan_change` (`need_transfer`) do. A phase without the field refuses a `FLOW_INSTRUCTED` hangup and the call goes on: it is the one reason that needs no act of the caller, so it is the reason a wrong hangup carries ([#553](https://github.com/rasonyang/ai-native-callcenter/issues/553)). Leave the field off phases where the conversation is the caller's to end; `novanet_support` declares it nowhere. A rule that says "apologize and call hangup" has the same defect as "say goodbye and call hangup". So does "call hangup, then say goodbye": the model takes the goodbye as its own to compose, says one (often a thank-you in the response that calls the tool), and the caller then hears the `announce` as a second closing line ([#350](https://github.com/rasonyang/ai-native-callcenter/issues/350)).

`closingTarget` and the dead-air path remain backstops, not the normal ending.

**The answer guard** ([#484](https://github.com/rasonyang/ai-native-callcenter/issues/484)). A `hangup` that arrives in a response that has already said something of substance (four words or more, a Chinese character counting as half a word, and no goodbye; a turn that ends in a question is no goodbye) is refused as a conversation before it runs: a `hangup` whose only words announce the ending, with the bot's lead-in and the act together (「我这就结束通话」, "I'll end the call"), is not refused ([#561](https://github.com/rasonyang/ai-native-callcenter/issues/561)): those words do not count toward the four, while a bare 「挂断」 or "hang up" is not subtracted because it may be advice to the caller, nothing is subtracted in a conditional or questioning sentence or when the turn ends in a question, and an answer followed by the announcement is still refused. `ok` is `0`, the error tells the model the call was not ended because it was answering the caller, not to repeat the answer, and to call `hangup` only once the caller says goodbye or declines. The answer is not muted and keeps playing, nothing is armed and no rule on `hangup` fires. On a provider that can answer a tool call without asking for a turn, the refusal waits for the response to end and is then sent without asking for a turn, whatever the answer ended in ([#555](https://github.com/rasonyang/ai-native-callcenter/issues/555)): the model reads it with the caller's next words and is told to answer them. If the caller then stays silent after such an answer, the first dead-air prompt does not ask the model to repeat the current question: it asks only whether the caller needs anything else and says not to repeat the answer. The silence is counted as any other, and your `NO_INPUT` rules run as before. Where the refusal cannot go without a turn (a response that queued no audio, or a later tool call of the same response that asks for a turn of its own), it asks for one, and the model asks whether anything else is needed. **On a call where the caller has only been silent** ([#1186](https://github.com/rasonyang/ai-native-callcenter/issues/1186)), after the first `NO_INPUT` and until the caller speaks or presses a key, a `hangup` whose `reason` names an act of the caller (`CALLER_*`) is refused whatever the response said, wordless, with a goodbye or after another tool call included. The model is told that the caller has not spoken, to check that they are there and to repeat the current question; the prompt that asks whether anything else is needed does not follow. The refusal of a wordless `hangup` asks for a turn once; a repeat before the next `NO_INPUT` is refused without one, so the silences are counted and your `NO_INPUT` rules or the default of 5.4 end the call. When the response said goodbye and the refusal can go without a turn, the call ends as after a goodbye with no hangup (below), with no caller's reason recorded. Where the refusal cannot go without a turn (on doubao and gemini, after another tool call of the same response, or when the `hangup` arrives after its response has ended), a `hangup` with a goodbye in the same response and a repeated one run, and the caller's reason is recorded; an earlier `hangup` of the response that was itself refused does not count as another tool call. On doubao a tool call is a turn of its own, without the words said before it, so a `hangup` that follows a spoken goodbye there is refused the first time, and the bot asks again. The guard judges only the bot's words, never the caller's (the check of a tool that records interest, 2.7.1, is the one that does). An answer's `hangup` is refused once per caller turn: a second `hangup` before the caller has said anything with words goes through (logged), so a false refusal costs one exchange. Neither rule applies over an ending already under way or in a terminal phase, and the first does not apply to a `hangup` after another tool call of the same response (`record_lead` and `hangup` together, [#262](https://github.com/rasonyang/ai-native-callcenter/issues/262)). The first rule's blind spot is a response whose `hangup` arrives before any of its words: nothing has been said to judge, and, unless the caller has only been silent, the call is let through and logged (`a hangup arrived before any words of its response`), whether or not the response had queued audio. The reason is still judged there, so a wordless `FLOW_INSTRUCTED` in a phase without `isFlowHangupAllowed` is refused. The flow simulator runs no model audio and does not exercise the guard; it does check the `reason`, `isFlowHangupAllowed` included.

The engine cannot see a caller's decline, only tool results and silence, so three guards back the rule up. All go to `global.closingTarget`, a terminal phase that should have its own `announce`: a target without one ends the call with no goodbye at all, because the model is not asked for one (4.6):

- **Silence.** In a phase where no authored rule can fire on `NO_INPUT`, three consecutive silences move the call to `closingTarget`. A rule you wrote that can fire on `NO_INPUT` in that phase, the phase's own or one in `global.transitions`, however it is conditioned, switches this default off for the phase. A caller turn the engine dropped that was transcribed with words is not a silence and is not counted (issue [#448](https://github.com/rasonyang/ai-native-callcenter/issues/448)). Section 5.4 covers silence in full, the flow-wide limit included.
- **Tool-less replies.** Except in a phase that declares `isCollectingNumber` (4.5.1), `maxTurnsWithoutTool` bounds replies in one phase that follow the caller speaking and make no tool call. When the count exceeds it, the call moves to `closingTarget` after the caller has heard the reply. It resets on a tool call and on any phase change. Set it above the longest tool-less stretch any phase is meant to hold; the seeded flows that set it use 10.
- **A goodbye with no hangup.** If the model said goodbye in words and made no tool call, its goodbye is the goodbye (issue [#453](https://github.com/rasonyang/ai-native-callcenter/issues/453), after [#147](https://github.com/rasonyang/ai-native-callcenter/issues/147)). That includes a goodbye said in reply to a tool result, whether the tool succeeded or was refused (issue [#630](https://github.com/rasonyang/ai-native-callcenter/issues/630)): only an ending (a `hangup` or another ending tool call in the same reply, or an ending already under way) makes a goodbye one the call is not left on. A goodbye the caller heard to its end, followed by 2 s of caller silence, ends the call; a second such goodbye in a row (no tool call and no other bot turn between them) ends it as soon as it has played, whatever the caller said in between. The caller speaking inside the 2 s, or talking over a goodbye, cancels the rule and the conversation goes on. The call moves to `closingTarget` for the final node and the record, but the target's `announce` is not said and the model is not asked for another goodbye: the caller has just heard one. A flow with no `closingTarget`, a terminal phase without an `announce`, a campaign call and doubao (whose terminal `announce` is otherwise required) are hung up the same way. The 8 s dead-air timer remains as the fallback for what the 2 s did not catch and ends the call the same way, unless a `NO_INPUT` rule of the flow fires at that silence: the flow's rules are judged first, so the call moves to the rule's target and its `announce` is said after the model's goodbye (5.4). It does not apply to an armed ending or a handover in progress, nor when the caller spoke after the goodbye and the engine dropped their turn with words in it (the model answers them instead, issue [#448](https://github.com/rasonyang/ai-native-callcenter/issues/448)). A goodbye is recognised from the model's words (`FAREWELL` in `internal/aicall/claims.go`): "再见", "祝您…愉快", "我就先不打扰您了", "那就先这样", "I'll let you go", "that's all from me" and the like; a phrase that carries on ("不打扰您的话，我再确认一下", "before I let you go, …", or a goodbye followed by "…，不过先确认一下" / "…, but first …") is not one, and neither is a turn that ends in a question ("感谢您的配合。请问还有其他问题吗？"): the caller is expected to answer, so the call is not hung up on.

The platform also moves a call to `closingTarget` by itself when it recognises a call assistant that plays the customer (4.6) or when a caller cuts the bot five times in a row with bare acknowledgements only ("好的", "嗯", "okay", "mm-hmm"), with no other words, keypress, silence or tool call that succeeds or moves the call between them ([#635](https://github.com/rasonyang/ai-native-callcenter/issues/635)). The second rule waits for the bot's reply to the last cut to be heard, and a question, or a tool call that succeeds or moves the call, before then keeps the call going. An answer spoken over the end of the bot's question is such a cut. Once that closing line has started, whatever the caller says over it ends the call at once. A flow without a `closingTarget` is not ended by either rule.

These are backstops for a model that ignores the closing instruction, not the mechanism that normally ends a call. `maxTurns` with `fallbackTarget` is the equivalent backstop for a model that calls tools in a loop.

### 5.4 Silence

**The deployment's bound under it.** However a flow handles `NO_INPUT`, a call with no bot audio played and no caller speech, keypress or transcript for `AICC_BOT_SILENCE_LIMIT` (30 seconds by default, or the dead-air timeout plus 22 seconds when that is longer; a value the deployment sets is longer than the dead-air timeout plus 10 seconds and shorter than `AICC_BOT_MAX_CALL_DURATION`; no off) is hung up with `hangupCause=SILENCE_LIMIT`, without a goodbye and never as contained. It is one setting for the deployment: a flow cannot raise or turn off it, and no rule or phase sees it coming. It is a backstop for a turn that produced no audio, not a way to end a call: end calls with `closingTarget` and `NO_INPUT` rules.

**When a silence is counted.** `NO_INPUT` is the event for a caller who says nothing. The wait for it starts when the caller has heard the bot's last word, at the end of that turn's playback, not when the model finished producing it, or, after a tool call, at its answer when that comes later. Speech from the caller, a keypress or a new bot turn ends the wait; if none comes within `AICC_BOT_NO_INPUT_TIMEOUT` (8 seconds by default, 2 to 60 seconds, no off), the flow gets a `NO_INPUT`. The timeout is one setting for the whole deployment: a flow cannot set its own, so the inbound and the campaign flows of one deployment share it. Each silence logs `dead air` with the timeout in effect (`afterMs`). Not counted: the wait before the opening line on a flow with `isCallerFirst` (5.2), where no timer runs and nothing is transcribed, so the first silence is timed from the end of the opening line; a caller turn the engine dropped that was transcribed with words (the model is asked to answer it, 2.5); a silence while the caller is being put through to a person; and a silence once the time limit (5.5) has been reached, which lets the limit's own ending go at once instead.

**The count.** `noInput.count` is the run of consecutive silences. It starts over at the caller's words (a final transcript with words in it: noise or a blank transcript is nothing), at a keypress, and at a tool result: any tool the phase allows that ran, whatever its outcome. It does not start over at `record_lead`, which is bookkeeping (2.7), at a tool call the phase or a guard refused, at a one-word acknowledgement the platform declined while the bot was speaking (on openai), or at a phase change: a silence that moves the call into another phase carries its count there.

**What the caller hears.** Below the limit the model is cued to check gently that the caller is still there and to repeat the current question briefly. Three cases differ: after a goodbye the model said without calling `hangup` the call is ended with no further line (5.3); after a lookup, transfer or message the model promised and did not make, the cue is about that promise; after an answer whose `hangup` the answer guard refused, the first cue asks only whether anything else is needed (5.3). On doubao, which takes no text cue, nothing is said: the silence is watched again and the next one is counted. At the limit the call moves to the rule's target. A terminal target with an `announce` says it as written, and the call ends once the caller has heard it, so that line is part of the call's length. A terminal target without one ends the call with no further line (doubao refuses to publish such a phase, 5.2). A target that is not terminal is an ordinary phase: its `announce` if it has one, otherwise the cue, and the count goes on there. The flow's rules are judged before the goodbye rule of 5.3, so a silence at the limit moves the call even after a goodbye the model said without `hangup`, and a terminal target with an `announce` then says it as a second goodbye.

**The default.** In a phase where no authored rule can fire on `NO_INPUT` (neither the phase's own nor one in `global.transitions`; a rule with no `on` counts, one that names a `tool` does not), the engine closes the call at the third consecutive silence, moving it to `closingTarget`; the first two are cued. A flow with no `closingTarget` is cued at every silence until `maxDurationSec` ends the call (5.5).

**The flow-wide limit.** A `NO_INPUT` rule in `global.transitions` is tried in every phase that is not terminal, so it sets in one place how many silences end the call, and it switches the default off in every phase:

```json
"global": {
  "closingTarget": "finish",
  "transitions": [
    {"on": "TOOL_RESULT", "tool": "hangup", "target": "finish"},
    {"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "GTE", "value": 2}, "target": "finish"}
  ]
}
```

A phase can still have a rule of its own. The engine tries the phase's rules first and the flow-wide ones after them, each set in its own `priority` order (2.5), and the first rule whose condition holds at this silence decides:

- A phase rule that holds at a silence takes it: a phase rule at `GTE 2` into a phase that asks once more wins over the flow-wide `GTE 2` at the second silence.
- A phase rule that does not hold yet does not hold the flow-wide one back: a phase rule at `GTE 3` under the flow-wide `GTE 2` still ends the call at the second silence. The lower count decides.
- To give one phase more silences than the limit, write a rule that holds first and stays in the phase (a rule whose `target` is its own phase is an explicit stay, 2.5). Below, the first three silences in `collect_address` are cued, and the fourth falls through to the flow-wide rule:

  ```json
  "collect_address": {
    "transitions": [
      {"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "LT", "value": 4}, "target": "collect_address"}
    ]
  }
  ```

- `priority` orders the rules of one set only: a flow-wide rule never comes before a phase's own, whatever its `priority`.
- A terminal phase has no rules, and the flow-wide ones do not apply in it: nothing moves the call out of it. A do-not-call request is still recorded there, without a move (2.7.1).

A `NO_INPUT` rule cannot name a `tool` (2.5).

**A flow that calls customers.** A callee who answers and never says a word (a phone answered in a pocket, a voicemail box recording after its tone, someone who listens and waits) hears the opening line, a prompt after each silence below the limit and the closing line after the last, with a full timeout of silence before each, and all of it is call time. On a flow the platform uses to call customers:

- Keep the count low, in `global.transitions`. The seeded `campaign_lead_followup` closes at the first silence: `{"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "GTE", "value": 1}, "target": "finish"}`.
- Keep the target's `announce` short, a thank-you and a goodbye. It is said in full before the call ends; do not repeat the offer or how to order in it.
- The engine cannot tell a callee who never spoke from one who went quiet in the middle of the conversation: the same count applies to both, so a limit of 1 also ends a call where the callee is silent after a question. A lead the model recorded before the silence stands; a call that ends before any stance was recorded has no lead, which is not `NONE`.

**Testing it.** The simulator (8) has a `noInput` step and runs the engine's count and rules exactly; it does not run the timer, the cue or any audio. A callee who never speaks, against the seeded campaign flow:

```json
{"name": "a callee who never speaks", "lang": "en", "isCampaign": true, "caller": "18688886666",
 "steps": [{"noInput": true, "expect": {"phase": "finish"}}],
 "expect": {"path": ["talk", "finish"], "ending": "none", "lead": {"isUnrecorded": true}}}
```

Below a limit, assert the phase and the count (`{"noInput": true, "expect": {"phase": "collect_address", "slots": {"noInput.count": 1}}}`), and use `repeat` for several silences in a row. Cover a silence in each phase that has a rule of its own, and one after the caller has spoken or a tool has run, where the count starts over.

### 5.5 The wall clock

`maxDurationSec` counts from the moment the bot answers. At 80% a wrap-up line is added to the standing instructions; at 100% the call goes to the number's queue with `reason=SESSION_LIMIT` if that queue is open, otherwise to `closingTarget`, which says its `announce`, or ends the call without a word when it has none. Absent means 300 seconds, not unlimited. Long-running flows (4.3) should keep this in mind. With no open queue and no `closingTarget`, the call gets a plain goodbye and a hangup.

Every call is bounded by the deployment's `AICC_BOT_MAX_CALL_DURATION` (default 300 seconds, at most 3600), the maximum for the part of a call a bot serves. A flow may ask for less, never for more, and cannot turn the limit off: publishing a flow whose `maxDurationSec` is `0` or above that setting is refused with `VALIDATION_FAILED`, and the problem names the setting and its value. A flow that leaves the field out runs at 300 seconds, or at the setting when it is shorter. A revision published before this rule with `0` or a larger value keeps answering and runs at the setting. Behind it, the switch ends the bot's leg 60 seconds after the setting if the platform has not ended the call by then.

### 5.6 Keep the standing prompt short

`persona` and `rules` are part of the standing instructions, which are re-pinned on every phase change, and `{slots.x}` is not rendered in them. Put in them only what holds for the whole call: who the bot is, the spoken style, the languages, and the handful of rules that apply everywhere (spoken output only, never invent numbers, confirm before a transaction). Everything else belongs in a phase instruction, a tool description, or the backend.

A rule that says "never invent plans, prices or order numbers; they must come from tool results" is worth keeping in `rules`, and is the reason a tool, not the prompt, should hold the facts.

## 6. What the DSL does not do yet

Say these to the business rather than working around them in the prompt.

| Need | Status |
| --- | --- |
| **Facts the caller states.** "I'm calling about order 1234", "my budget is 200". | Supported: a slot tool records the fact, see 2.8. Still absent: a list of values the caller merely said (a slot tool keeps only the latest). |
| **Collecting digits, a keypad menu, masked secrets.** | Not supported. Keypad input is not a flow event. Today each key reaches the model as a text cue (`(The caller pressed 5 on their keypad.)`), interrupts the bot, and asks for a reply; the model assembles the digits and follows your prompt. That is not deterministic, and digits pass through the model, the transcript and the logs. Do not collect PINs or card numbers this way. Issue [#91](https://github.com/rasonyang/ai-native-callcenter/issues/91). |
| **Knowledge retrieval as a platform feature.** | Supported against aicc-knowledge only: FAQ search and fact lookup are ordinary HTTP tools (4.2), issue [#92](https://github.com/rasonyang/ai-native-callcenter/issues/92). Other backends, a vendor-neutral contract and store templates are not built. |
| **Expressions, derived slots, arithmetic.** | By design the DSL has none; use a decision field (4.1). |
| **Asynchronous tools.** | A tool call is synchronous, bounded by its `timeoutMs` (10 seconds at most); there is no way to be notified when a background job finishes. Use submit and check, or a callback (4.3). |
| **Transitions on what the caller said.** | The only events are `TOOL_RESULT` and `NO_INPUT`. To branch on the caller's intent, have the model call a tool whose result carries the branch. |

## 7. A worked example

The worked example is a real flow: `internal/seed/flows/plan_change.json`, a broadband plan change (DIDs 95021 English and 95022 Chinese). It is served by the mock backend (`go run ./cmd/aicc-mockbackend`, handlers in `internal/mockbackend/mockbackend.go`), walked by `internal/seed/scenarios/plan_change.json`, and replayable with no database or model:

```sh
aicc flowsim -flow internal/seed/flows/plan_change.json -scenario internal/seed/scenarios/plan_change.json
```

It uses the patterns of section 4 together: a decision tool (4.1), a knowledge tool (4.2), submit-and-check (4.3), a backend-decided hand-over (4.4) and the closing rule (5.3). Read the file for the full text; this section shows the parts that carry the design.

### 7.1 The call

Seven phases:

| Phase | Job | Leaves on |
| --- | --- | --- |
| `identity` (initial) | Announce, take the service number, call `plan_check`. `kb_search` allowed. | `OK_TO_CHANGE` to `confirm`; `NEED_ID_VERIFY` to `verify`; `NEED_HUMAN` to `need_transfer`; a third `plan_check` that decided none of those (an unknown number, `NOT_FOUND`) to `need_transfer`. A `NOT_FOUND` earlier stays here and the model asks again. |
| `verify` | Explain the check, ask the last 4 digits of the registered phone, call `plan_verify`. | `match` of `1` to `confirm`; a second call that did not match to `need_transfer`. |
| `confirm` | Read the options, restate the choice, get a yes, call `plan_submit`. `kb_search` allowed. | A submit that worked to `submitted`; a refused or failed one to `need_transfer`. |
| `submitted` | Read the ticket, answer `plan_status`, ask "anything else?". | Global `hangup` rule to `finish`. |
| `need_transfer` | Apologise, call `transfer_to_agent` with the decision and reason in the summary. `take_message` allowed for a closed queue. | Global rule on a successful transfer to `finish_transfer`. |
| `finish_transfer`, `finish` | Terminal, each with an `announce`. | |

The business rules are the backend's, so there is one decision tool and one transition per decision value.

### 7.2 The decision tool and what the flow does with it

`plan_check` answers on a success envelope, with the decision, the reason, a sentence the model can say, the plan options as a field of their own, and the current plan. The backend answers in the call's language (`lang` in the body), so no wording is duplicated in the flow:

```json
"plan_check": {
  "http": {
    "path": "/api/plan/check",
    "body": { "serviceNo": "{args.service_no}", "caller": "{slots.caller}", "lang": "{slots.lang}" },
    "successWhen": { "path": "retCode", "equals": "000000" },
    "errorFrom": "retMsg",
    "result": {
      "decision": "data.decision", "reason": "data.reason", "spoken": "data.spoken",
      "options": "data.options", "current_plan": "data.current_plan"
    }
  }
}
```

The entry phase branches on it. The last rule is the guard behind the decisions: rules are tried in ascending `priority`, so it only fires when no decision rule did, which for an unknown number means the third failed attempt:

```json
"identity": {
  "tools": ["plan_check", "kb_search"],
  "transitions": [
    { "on": "TOOL_RESULT", "tool": "plan_check", "condition": { "slot": "result.decision", "op": "EQ", "value": "OK_TO_CHANGE" },   "target": "confirm" },
    { "on": "TOOL_RESULT", "tool": "plan_check", "condition": { "slot": "result.decision", "op": "EQ", "value": "NEED_ID_VERIFY" }, "target": "verify" },
    { "on": "TOOL_RESULT", "tool": "plan_check", "condition": { "slot": "result.decision", "op": "EQ", "value": "NEED_HUMAN" },      "target": "need_transfer" },
    { "on": "TOOL_RESULT", "tool": "plan_check", "condition": { "slot": "plan_check.calls", "op": "GTE", "value": 3 }, "target": "need_transfer", "priority": 1 }
  ]
}
```

`NOT_FOUND` has no rule of its own on purpose: the call stays in `identity` and the instruction tells the model to ask for the number again.

`confirm` and `verify` render what the backend said into their instructions:

```json
"verify":  { "instruction": { "en": "An identity check is needed first. Tell the caller: {slots.plan_check.spoken} Ask for the last 4 digits ..." } },
"confirm": { "instruction": { "en": "The change is allowed. Current plan: {slots.plan_check.current_plan}. Available plans: {slots.plan_check.options} Let the caller pick plan 1, 2 or 3 ..." } }
```

`spoken` and `options` are separate fields because they say different things.

### 7.5 The mock backend's fixtures

| Service number | `plan_check` decision | Last 4 of phone | Notes |
| --- | --- | --- | --- |
| `10086001` | `OK_TO_CHANGE` | `3333` | Plan 3 is refused at submit (not available at the address). |
| `10086002` | `NEED_HUMAN`, `IN_CONTRACT_EARLY_TERMINATION_FEE` | `7777` | Inside the contract term. |
| `10086003` | `NEED_ID_VERIFY` | `5555` | Verify, then any plan. |
| `10086004` | `NEED_HUMAN`, `ARREARS` | `9999` | Overdue balance. |
| anything else | `NOT_FOUND` | | The flow asks again; the third failed check hands over. |

A ticket's first `plan_status` is `PROCESSING` with an `eta`; every later one is `DONE`. `kb_search` matches keywords (plan prices and speeds, installation fee, early-termination fee, when a change takes effect, contract term) and answers in the request's `lang`; anything else is `found` of `0`.

### 7.6 What to notice

- **No business rule is in the flow.** The thresholds behind `NEED_HUMAN` and `NEED_ID_VERIFY` live in the backend. The flow has one transition per decision value and a guard.
- **`<tool>.<field>` slots persist**, `result.*` does not. `{slots.plan_check.options}` still renders in `confirm` after `plan_verify` has run, because `plan_check.options` stays until a later `plan_check` returns `options` again.
- **A refusal is a branch.** A refused `plan_submit` goes to the hand-over rather than leaving the model to improvise.
- **The standing prompt is short.** No tariff is in it; every price the bot says came from a tool result.
- **A number arrives in pieces.** Callers pause while reading a number, and the server VAD ends a turn at each pause, so the model sees "100" and then "86003". The `identity` instruction says the number has 8 digits, to join consecutive pieces and to call `plan_check` only with all 8; without it the model looked up the fragment, got `NOT_FOUND` and spent one of the three checks the guard allows.
- **A progress question is asked again.** `submitted` tells the model to call `plan_status` on every progress question and never reuse an earlier answer; a status is a fact that changes, and a model that has one in its history will otherwise repeat it.
- **Every `{slots.x}` in the file is checked at load** (2.8), and the scenarios assert the rendered instruction (`instructionContains`), so a slot that stops being filled fails the test.

## 8. Verifying a flow

- **Load.** `aicc flowadd -file <flow>.json -did <number>` loads and publishes (the same slug updates and republishes). With `-did`, a number that does not exist is created **inbound only** (`allowInbound=true`, `allowOutbound=false`), and the command prints that; it cannot be the caller id of an AI outbound call (`POST /calls` with `AI_OUTBOUND` answers `422 DID_NOT_OUTBOUND`) until `allowOutbound` is set on it with `PUT /dids/{didId}` (`updateDID`). A number that already exists keeps all its flags and only its flow changes; the command prints the flags it kept. The same validation runs on `POST /flows` and `PUT /flows/{flowId}` (a spec the loader rejects is refused with 422 listing every problem, unknown fields included). Publishing can additionally refuse with `TERMINAL_ANNOUNCE_REQUIRED` (5.2).
- **Roll back.** A publish never changes an earlier revision; it appends one, and calls in progress keep the revision they started on. To go back, restore the earlier revision to the draft and publish it. In the SPA: the flow's History tab, **View** to read a revision, then **Roll back to this revision**. It asks first when the draft holds edits or changes that are not published, saves the revision as the draft, and opens the publish dialog with the note `Restore of <id>` filled in; confirming it puts the revision live. Cancelling that dialog leaves the restored draft unpublished, with **Publish** one press away. Through the API it is the same two calls: `GET /flows/{flowId}/revisions/{revisionId}` (`getFlowRevision`, `config:read`) serves the revision with the spec it stored, and `PUT /flows/{flowId}` with that `spec` saves it as the draft. The flow's `publishedRevisionId` names the revision new calls run, so the same read shows what callers hear while the draft holds other changes. The save runs today's loader, so a revision published before a rule existed can be refused with every problem, and the draft is left as it was: read the revision, fix it in the editor and save. Publishing checks the deployment's rules again: `TERMINAL_ANNOUNCE_REQUIRED` (5.2), and `CAMPAIGN_FLOW_HAS_TRANSFER` for a revision that can transfer while a campaign that has not finished dials with the flow. Nothing republishes an old revision without passing through the draft.
- **Backend.** Run `go run ./cmd/aicc-mockbackend` and point `AICC_BOT_BACKEND_BASE` at it to walk the seeded flows against deterministic fixtures (`docs/dev-stack.md`). For a new flow, write the equivalent handlers for your endpoints. Test the failure paths on purpose: a tool that times out, a `found: 0`, an unknown decision value.
- **Scenarios (the flow simulator).** `aicc flowsim` replays a scripted call against your flow on the real `flow.Engine` and `flow.Runtime`, with the flow's real HTTP tools served by the mock backend, and needs no database, switch or model:

  ```sh
  # add -v for every step, -only "name" for one scenario
  aicc flowsim -flow my_flow.json -scenario my_flow.scenarios.json
  go test -race ./internal/flowsim/                                   # every seed flow against internal/seed/scenarios/
  ```

  A scenario fixes the call's metadata (`lang`, `caller`, `did`, `userData`), whether it is a campaign call (`isCampaign`: `record_lead` is offered, the leads phases declare are recorded, `transfer_to_agent` and `take_message` are withdrawn), the queues the deployment has, the answers of the built-ins (`actions`), and a list of `steps`. A step is exactly one event: `say` (a caller utterance), `keypress`, `exchange` (the caller speaks and the bot answers in words with no tool call), `noInput`, `botTurn` (`reply` or `interrupted`), `sessionLimit`, `call` with `args` (a tool the bot calls) or `batch` (several tools in one response; the last move wins). `repeat: N` runs a step N times. A step may carry `expect`: `phase`, `isOk`, `isRefused` (the phase's allowlist refused the tool, `record_lead` was called in a phase that declares its own lead, or `hangup` was called without a valid `reason`, or with `FLOW_INSTRUCTED` in a phase that does not declare `isFlowHangupAllowed`: a `hangup` step gives one in `args`, `{"call": "hangup", "args": {"reason": "CALLER_GOODBYE"}}`, and one the application would refuse fails the scenario unless the step expects the refusal), `result` (a subset of what the model receives), `slots` (a subset), `announce`, `instructionContains` (the rendered instruction, so a lost `{slots.x}` is caught). The scenario's own `expect` checks the whole call: `path` (phases entered, in order), `phase`, `ending` (`hangup`, `transfer_to_agent`, `take_message` or `none`), `hangupReason` (the `reason` of the last `hangup` that succeeded, as the runtime passed it on), `transfer` (`queue`, `reason`), `toolsRun`, `slots`, `lead` (`intent`, `notes`, or `isUnrecorded` for a call that never recorded one; the last write wins, `record_lead` or a phase's declared lead, and a `record_lead` made while the call is in a declared-lead phase is refused and writes nothing). Unknown fields are an error, so a misspelt expectation cannot pass by checking nothing.

  ```json
  {"scenarios": [{
    "name": "caller disputes the bill",
    "lang": "en", "caller": "90000000", "queues": ["support-en"],
    "steps": [
      {"call": "bill_lookup", "expect": {"phase": "remind", "result": {"days_overdue": "21"}}},
      {"call": "dispute_record", "args": {"reason": "already paid"}, "expect": {"phase": "disputed"}},
      {"call": "transfer_to_agent", "args": {"queue": "support-en", "reason": "BILL_DISPUTE", "summary": "paid"}, "expect": {"phase": "finish_transfer"}}
    ],
    "expect": {"path": ["greet", "remind", "disputed", "finish_transfer"], "ending": "transfer_to_agent"}
  }]}
  ```

  What to cover: the main path, each failure (a tool answering `found: 0` or `ok: 0`, a refused transfer, an unknown queue), silence (`noInput` up to the flow's limit, three by default: 5.4), the turn limits (`repeat` a tool past `maxTurns`; `exchange` past `maxTurnsWithoutTool`), and a tool called in a phase that does not allow it (`isRefused`). The run prints each scenario's phase path and ending, then the phases and phase-local transitions no scenario reached. The reference flow's scenarios (`docs/examples/scenarios/knowledge_support.json`) cover a covered and an uncovered question, a fact found and not found, a plan outside the enum, a question about the caller's own account and a backend that is down, each in en and zh. Seed scenarios live in `internal/seed/scenarios/<flow>.json` (outside the embedded `flows/` directory), and `go test` requires a scenario file per seed flow that reaches every phase.

  The simulator checks the flow's logic: transitions, allowlists, slot rendering, built-in results, the guards. It is deterministic, so it cannot tell you what a model would say or whether it would call the tool you scripted; it does not exercise audio, barge-in, playback timing or provider quirks either. Passing it does not verify a call-path change.

- **Model in the loop (tier 2, opt-in, spends money).** A scenario with a `callerPersona` and a `model` block is also run by a text model playing the bot against a second text model playing the caller. The bot's model sees what a real call's model sees, taken from the same public `Runtime` methods the voice path uses: `Instructions()` (the platform rules, persona, rules and the phase) as the system prompt, `Tools()` as the tool list, `Announce()` as the line said as written, and every tool call goes through `Dispatch`, so phase moves, hints, allowlist refusals and the guards are the real ones. The caller model sees only its persona and what the bot said. It is told to stay on the line while the bot connects it or does something for it, to answer the bot's last question, and to hang up only once it has said goodbye and been answered, or gives up.

  ```json
  {"name": "model: english caller asks for a person", "lang": "en", "caller": "8005550100",
   "queues": ["support-en", "support-zh"],
   "callerPersona": {"goal": "Your internet is down; ask for a human agent.", "behaviour": "Slightly impatient, but polite."},
   "model": {"ending": "transfer_to_agent", "transfer": {"queue": "support-en"}, "phase": "finish_transfer", "passRate": 0.67}}
  ```

  `callerPersona` is `goal`, `persona` (facts the caller knows), `behaviour` (cooperative, declining, off-topic, or silent: the caller model answers `<silence>` and the engine gets a `NO_INPUT`) and an optional `maxTurns`. `model` states outcomes, because a model varies: `phase`, `ending`, `transfer`, `visits` (phases the call must enter), `avoids`, `slots`, `lead`, and `passRate` (default 0.67). Each scenario is run `-runs N` times and passes when that share of runs meets every expectation. A scenario with `steps` still runs in tier 1; one with only a persona is skipped there.

  ```sh
  export ALIYUN_API_KEY=...            # exported, not read from .env
  AICC_LIVE_FLOWSIM=1 aicc flowsim -tier 2 -runs 3 -flow my_flow.json -scenario my_flow.scenarios.json
  AICC_LIVE_FLOWSIM=1 go test -count=1 -run Live -v ./internal/flowsim/    # every seed flow, 1 run each
  ```

  Settings, read by the simulator only (not by the server, so they are not in `.env.example`): `AICC_LIVE_FLOWSIM=1` (required; nothing is requested without it), `ALIYUN_API_KEY` (the qwen profile's key), `AICC_FLOWSIM_BOT_MODEL` (default `qwen-plus`), `AICC_FLOWSIM_CALLER_MODEL` (default `qwen-plus`, the bot's model: the `qwen-turbo` alias answers 404 on some accounts and hosts, and the dated versions that replace it differ per host), `AICC_FLOWSIM_ENDPOINT`. Without an endpoint it is the host of `AICC_PROVIDER_ENDPOINT` when that names a Qwen one - an endpoint containing `dashscope`, which is a public DashScope host or a proxy in front of one, or a `<workspace>.<region>.maas.aliyuncs.com` workspace deployment - else of the qwen realtime profile, with the OpenAI-compatible chat path; an endpoint for another provider is left alone, and another Aliyun host, such as a self-hosted pai-eas engine, counts as another provider. Flags override: `-bot-model`, `-caller-model`, `-endpoint`. Caps against a looping model: `-max-turns` (caller turns per run, default 20, and at most 6 model rounds inside one bot turn), `-max-calls` (model requests per invocation, default 300) and `-max-tokens` (default 1,000,000); the invocation stops at the first API error or when a cap is reached, and says what it did not run. Every tier 2 run (and every tier 1 scenario) gets a fresh in-process mock backend, so a booking one run makes is not found by the next. With `-backend URL` the simulator cannot reset the backend, so state carries between runs; it prints a warning when `-runs` is above 1 (tier 1: when the file has several scenarios). Output is stdout only: the phase path and ending of every run, the failure and transcript of a failing one (`-v` for all), and the requests and tokens spent.

  A text model is not the deployment's voice provider, so a tier 2 pass predicts a call only as far as the two resemble each other. It catches an instruction the model misreads, a tool description it misuses, and a branch it never reaches; it still cannot see audio, barge-in or provider quirks.
- **Live.** A flow is not verified until real calls have walked every branch, including the failure and transfer paths, and the logs and CDRs have been read. The number (DID) a caller dials picks the flow.

## 9. Checklist before publishing

- Is every business rule in the backend, with the flow branching on a field?
- Is every fact the bot may state coming from a tool result? Is anything long pasted into `persona`, `rules` or an `instruction`?
- Does each phase allow only the tools it needs, and does each tool's `description` say when to call it?
- Does the instruction ever ask the model to recall "all the X so far" from the conversation? Use a `collect` list (2.6.1) so the engine holds them.
- Does every decision value the backend can return have a transition, and is there a fallback with a higher `priority` number?
- Does an operation that can exceed its tool's `timeoutMs`, or that a bot should not complete alone, have a submit-and-check, callback or hand-over path?
- Does every terminal phase have an `announce`, and does `closingTarget` name one of them? A terminal phase without one ends the call without another word, which is right only for a machine or a deliberate silent hangup (4.6).
- Does any rule or instruction tell the model to say goodbye, or to thank the caller, around `hangup` while a terminal `announce` says the goodbye? The caller hears two closing lines (5.3).
- Does the closing phase tell the model to hang up on a decline?
- Does every phase whose instruction, or a global rule, orders a hangup with reason `FLOW_INSTRUCTED` declare `"isFlowHangupAllowed": true`, and no other phase (2.3, 5.3)?
- On a campaign flow: does every phase a classification moves into, and the call then closes in, declare its `lead` (2.7.1), rather than depend on the model calling `record_lead` in the same response?
- On a flow that calls customers in Chinese: does it have a `closingTarget`, without which a call assistant that plays the customer is not ended, and is the target's `announce` a line a person taken for one could hear, or none (4.6)?
- Is every number, amount and date said back to the caller before it is recorded (2.8), and a number given in pieces before it is looked up (4.5.1)?
- Is `maxTurnsWithoutTool` above the longest legitimate tool-less stretch, and does every phase that takes a number declare `isCollectingNumber` (4.5.1)?
- Does the flow say how many silences end the call, with a `NO_INPUT` rule in `global.transitions`, or is the default of three right for every phase (5.4)? On a flow that calls customers: a low count and a short `announce` on its target.
- Does the flow avoid collecting secrets or digits through the model (6)?
- Are both languages written, with the same meaning?
- Did a save list an unknown field? Fix its spelling, or move it where it belongs, rather than delete it: a misspelt `announce` or `isTerminal` is a line or an ending the published flow has been running without (2).
