# AGENTS.md

The rules every coding agent follows live in this file; `CLAUDE.md` imports it and adds only what applies to Claude Code alone.

## What this is

An open-source AI-native call center: one Go binary (chi/pgx/sqlc/slog/OTel) serving a REST API, an SSE stream and an embedded React SPA. It drives FreeSWITCH over ESL for human agents (WebRTC agents on the web-sip-phone Chrome extension, queues on mod_callcenter) and terminates its own SIP/RTP for AI calls. Single tenant: no `tenant_id` anywhere. Apache-2.0: new Go, SQL, Lua and script files start with an `SPDX-License-Identifier: Apache-2.0` line.

Requirements and owner decisions (A1, A6, A7, …): `docs/phase1-decisions.md`. Design: `docs/design/NN-*.md`. Live findings that amended the design: `docs/design/*-findings.md`; check them before trusting a design doc's original claim. `docs/design/07-naming.md` is the **mandatory naming spec**: Go `CallID` ↔ JSON `callId` ↔ TS `callId` ↔ DB `call_id`; SCREAMING_SNAKE enum values byte-identical across JSON/TS/DB; `xxxAt`/`xxxMs`/`xxxSec`; `is_`/`has_` booleans; no upstream FreeSWITCH/Genesys tokens outside boundary layers.

## The API is the product; the UI is optional (owner directive)

`docs/openapi.json` is the product surface. The embedded SPA is one consumer of it, with no more privilege than a customer's integration. When a screen and the contract disagree about what an operation means, the contract is right.

- No route exists that the contract does not declare, and every operation is routed (`TestEveryMountedRouteDeclaresItsAuthorization` in `internal/httpapi/contract_gate_test.go`, `TestEveryContractOperationIsRouted`).
- Anything a session cookie can reach, a properly scoped API key can reach (`TestASystemCanReachWhatAPersonCan`, two registered exceptions). A rule written because "the panel does not need it" is in the wrong place.
- Authorization is scopes. Each operation's `security` block is generated into `api.OperationSecurityByRoute` and enforced by one middleware inside the generated wrapper. There are no role guards on routes; a role only decides which scopes a login is granted (`grantedScopes`, derived by `docs/auth/scopemap.py`). A session cookie and `Authorization: Bearer <key>` are equal credentials. Design: `docs/design/04-api-sse.md` §2.

## Language

Commit messages, code comments and documentation are in English (owner directive; the repository is public). Other languages appear only in product content: the `zh` half of bilingual flows, prompts and UI labels, `README.zh-CN.md`, and the `zh` i18n resources.

## Browser

OpenCode only: for any browser task in this project, prefer OpenCode Browse over Browser Harness. Other agents are not bound by this.

## Commands

```sh
go build ./...
go test -race ./...                               # always -race (`make test` runs this, then the web tests)
go test -race -run TestName ./internal/voice/     # one test
make test-stress PKG=./internal/x RUN=TestY       # -race -count=20 -cpu 1,2,8 on 4 CPUs kept busy as on CI (CONTRIBUTING.md)
go test -run XXX -bench . -benchmem ./internal/media/ ./internal/aicall/  # hot paths: 0 allocs/op, CI fails otherwise
make lint                                         # go vet + gofmt + oxlint
sqlc generate                                     # after editing internal/store/sql/*.sql or a migration (pinned version: SQLC_VERSION in Makefile)
make sqlc-check                                   # the CI gate: regenerate + empty git diff
# migrations: add internal/store/migrations/NNNNN_name.sql (goose); they run at server startup

# dev server; prerequisites, order and ports: docs/dev-stack.md
make dev-up                                       # PostgreSQL 18 + SeaweedFS containers
deploy/dev/restart.sh                             # build web/dist and /tmp/aicc, restart, wait until it serves
/tmp/aicc useradd -username admin -password … -role ADMIN
/tmp/aicc flowadd -file internal/seed/flows/x.json -did 95001   # load + publish; same slug = update + republish
/tmp/aicc flowsim -flow internal/seed/flows/x.json -scenario internal/seed/scenarios/x.json   # deterministic scenario replay on the real engine (docs/flow-authoring.md section 8); go test ./internal/flowsim runs every seed flow
go run ./cmd/aicc-mockbackend                     # business APIs the reference flows call (127.0.0.1:8770); the app uses it when AICC_BOT_BACKEND_BASE points there
# logs: stderr and logs/aicc-<starttime>.log (read the file to analyse a run)

# live provider tests: real money (OPENAI_/XAI_/ALIYUN_/DOUBAO_/GEMINI_API_KEY)
AICC_LIVE_PROVIDER_TEST=1 go test -count=1 -run Live -v ./internal/provider/...

cd web && npm run dev                             # Vite on 5173
cd web && npm run build                           # web/dist, embedded via go:embed
cd web && npm run test                            # vitest
cd web && npm run test:browser                    # layout tests in headless Chromium (make test-browser; once: npx playwright install chromium)

make stack-up                                     # the whole product in containers, seeded (deploy/README.md)
make e2e-up && make e2e-smoke; make e2e-down    # isolated outbound-call smoke test: internal network, mock provider, callee simulator (deploy/e2e/README.md)
```

Load harness: `docs/load-tests.md`.

A PR that adds or changes a test with goroutines, fakes, sockets or timers runs `make test-stress` on the touched packages and the injected-sleep check, and its description says so (`CONTRIBUTING.md`).

## Database and migrations

PostgreSQL runs in a container (`make dev-up`), never as a host install. Database tests (store, seed, httpapi) skip unless `AICC_TEST_DATABASE_URL` is set; CI sets it.

```sh
AICC_TEST_DATABASE_URL='postgres://aicc:aicc@127.0.0.1:5432/aicc?sslmode=disable' go test -race ./internal/store/
```

**A migration is not reviewed until it has run.** The store tests apply every migration from zero, roll them all back, re-apply them, and migrate databases that already hold rows. A migration that narrows a CHECK must rewrite existing rows before installing the constraint, or PostgreSQL rejects it ("is violated by some row") on every deployment with history. A migration that changes an enum's allowed values gets a fixture test in `migrate_test.go` or a sibling `migrate_*_test.go`: migrate to the previous version, insert old-shape rows, migrate up, assert.

## Config

`AICC_*` environment variables; `.env` in the working directory is loaded and the real environment wins. `.env.example` is the registry of every setting with its real default, kept in step with `internal/config/config.go`. An empty value means unset, so a non-empty default cannot be blanked. There is no inline-comment syntax. Provider API keys are not `AICC_*`: `OPENAI_API_KEY`, `XAI_API_KEY` (grok), `ALIYUN_API_KEY`, `REALTIME_API_KEY` (gateway), `DOUBAO_API_KEY`, `GEMINI_API_KEY`. ESL is at `127.0.0.1:18021`, not the stock 8021.

## API contract: spec-first (mandatory)

`docs/openapi.json` (OpenAPI 3.1) is the single source of truth for every HTTP endpoint. The order is always: edit the contract → generate → implement → test.

```sh
make api-lint                 # Redocly, zero errors or warnings (pinned exceptions: .redocly.lint-ignore.yaml)
make api-generate             # regenerate internal/api/*.gen.go and web/src/generated/*; commit them with the spec
make api-check                # the CI gate: lint + scope map check (docs/auth/scopemap.py) + regenerate + empty git diff
make api-breaking BASE=main   # oasdiff: no undeclared breaking change
```

- Never introduce code-first OpenAPI tooling (swaggo or any annotation/reflection generator), and never sync the contract from code. Generated files (`DO NOT EDIT`) are committed and never edited by hand. `scripts/api-generate.sh` is the only generation entry point.
- `httpapi.Server` must implement the generated `api.ServerInterface` (asserted in `internal/httpapi/api_server.go`), so a new operation breaks the build until the server has its method.
- A new operation also needs its `OPS` line in `docs/auth/scopemap.py` (scopes, rank floor, bearer alternative): `make api-check` fails while the map and the contract's `security` blocks differ.
- Go initialisms (`CallID`, `ListCDRs`) come from `name-normalizer` + `additional-initialisms` in `oapi-codegen.yaml`; extend that list rather than adding `x-go-name`, which is reserved for genuine one-offs (the `Last-Event-ID` header/query collision).
- Frontend wire types come only from `web/src/generated/api.ts`, re-exported by `web/src/lib/*.ts`. No handwritten DTOs, except the flow spec types in `web/src/lib/flows.ts` (the contract keeps the spec opaque).
- sqlc models and `internal/store` types are never API types; handlers map to `api.*` at the boundary. Groups that still write `store.*` or domain types straight out move onto `api.*` when they next change.
- SSE: the envelope is `SseEvent`; stable payload shapes are `Sse*Payload` components, lint-ignored as "unused". No AsyncAPI.
- Every route is mounted through the generated wrapper (`s.apiWrapper()`), and the contract operation is the handler, in the file that owns its subject (`UpdateExtension` in `catalog_handlers.go`). Parameters arrive parsed: never re-read a raw parameter, never add a delegating shim. `api_server.go` holds only the interface assertion, the wrapper and `writeParamError`. One exception: `StreamEvents` (`/events`) is mounted by hand and parses its own parameters, because an EventSource retries a rejected request forever and a mangled resume point must degrade to a fresh stream, not a reconnect loop.

## Architecture

Two telephony paths in one process; the AI path can be switched off (`AICC_BOT_ENABLED`).

Topology: FreeSWITCH always sits on the LAN and reaches the public network only through an edge proxy or SBC (OpenSIPS, Kamailio, an SBC). The app is on the LAN beside the switch, so nothing sits between the switch and the bot: the bot's INVITE comes straight from the `aicc_bot` gateway. A proxy between the switch and the app is not a supported topology; the record-routing hop that matters is carrier ↔ edge ↔ switch.

1. **Human path.** `esl.Link` (one ESL inbound connection, auto-reconnecting) → `telephony.Normalize` (the only place raw ESL events become domain `SwitchEvent`s; raw FreeSWITCH events are read only inside `internal/telephony`) → `telephony.Coordinator` + `Registry` (an actor per call: one goroutine mutates it, snapshots go through its mailbox), `agents.Service` (presence FSM, mirrored into mod_callcenter) and `outbound.Service`. Every api/bgapi command to the switch is a `*telephony.Adapter` method. Prefer `bgapi`, with the result taken from its `BACKGROUND_JOB`: a blocking `api` runs on the switch's ESL listener thread and holds the one connection the events share, and a `BACKGROUND_JOB` fires only after the command has finished (an originate's `+OK` means the originate has let go of the leg, #333). `bgapi` gives no ordering, because each job runs on its own thread: commands that must apply in order (`uuid_setvar_multi` before `uuid_record`, `callcenter_config agent add` before its `set`s) await each job's result before the next is sent, or stay on `api`. A read whose caller needs the reply inline (`uuid_getvar`, `show channels`) stays on `api`. Which writes still block the link: #407.
2. **AI path.** FreeSWITCH bridges the caller to the `aicc_bot` gateway → `voice.UAS` (SIP on :6060, RTP 26000–29999) → `aicall.Session` bridges the leg to a `provider.VoiceSession` (OpenAI: G.711 passthrough; the other engines: PCM16 through `media.Converter`) while `flow.Engine`/`Runtime` steer phases and tools. `aicall.Orchestrator` resolves DID → flow (published revision only) and transfers by `uuid_transfer`-ing the caller's channel (named in the `X-AICC-Channel-ID` SIP header) to a queue extension.

### Providers (`docs/provider-extension.md`)

- **One provider per deployment, chosen at startup** (A1): `AICC_PROVIDER` = `openai` | `grok` | `qwen` | `gateway` | `doubao` | `gemini`, with `AICC_PROVIDER_ENDPOINT` / `AICC_PROVIDER_MODEL`, resolved once by `provider.ProfileFor`. A call's `language` sets the greeting and the prompt language; it never selects the provider or the voice. A language→provider mapping is a regression.
- **The extension point is the wire protocol, not Go** (A6). A new engine on the OpenAI Realtime protocol is a new `Profile` and a new `AICC_PROVIDER` value, never a new client; `gateway` (a separate service composing ASR + LLM + TTS behind Realtime events) attached that way. Cascade never enters this repo.
- Only a new protocol earns a client. There are three: `provider.Realtime` (openai, grok, qwen, gateway), `internal/provider/doubao` (reasons in `docs/design/doubao-findings.md`) and `internal/provider/gemini` (`docs/design/gemini-findings.md`). A new client lives in its own sub-package behind `provider.VoiceSession` and shares only transport and audio plumbing (`wsconn`, `Watchdog`, `MergeHint`, `SayExactly`, `pacer`, `Quota`), never a protocol event, decoder or dispatch. Do not generalise `VoiceSession`. The name→client choice is in `cmd/aicc/wiring.go`.
- A provider's quota is a rate, not a population (#604): session starts and tokens, each a count over a period the vendor chooses (`Profile.SessionLimit`/`SessionPeriod`, `TokenLimit`/`TokenPeriod`, set only from a vendor document for the default model; the deployment's `AICC_PROVIDER_*_LIMIT`/`_PERIOD`, or `_RPM` for per minute, #644). Every client hands each failure before its session is confirmed to `provider.Quota.Refused` and each response's usage to `Quota.Spent`; tell a quota refusal apart with `errors.Is(err, provider.ErrQuotaExceeded)`, never by vendor text outside `internal/provider`. The one rate meter (`internal/provider/ratemeter`) paces campaign admission, and a campaign call's session start waits on it, FIFO and at most `ratemeter.StartWaitBound`, for room in the session period (`aicall.Orchestrator.startSession`); inbound is counted and never held.

### Events

The domain model is Genesys-lineage: a Call aggregates Parties; leg events are `PARTY_*`, call-scoped events `CALL_*`; `CallType` is stamped at creation and never changes, even across transfers. `events.Hub` delivers to browsers: a global sequence from DB-reserved blocks, an in-memory ring for `Last-Event-ID` resume, `SYSTEM_RESET` when the resume point has left the ring, slow consumers disconnected. REST + SSE only; no application WebSocket (`internal/streamin` only ingests the switch's audio).

- **A leg event goes only to the agent whose leg it is** (owner directive). An agent's stream carries their own party's `PARTY_*` states and nobody else's, not a colleague's and not the customer's; otherwise a cockpit cannot tell which party is its own. A party with no agent reaches no agent's stream (it is in the CDR and the supervisor view). `CALL_*` events reach every agent on the call; supervisors and administrators see everything. **Never widen a party's scope to rescue a missing event**: a customer hanging up ends the agent's leg too, so if the agent's own `PARTY_RELEASED` does not arrive, that is the defect (`TestTheAgentIsToldTheirOwnLegEnded`).
- **A state event means a state changed.** The party FSM logs and drops an illegal or duplicate transition (`transition`); re-bridging a leg that is already TALKING publishes nothing (`establish`); `CALL_USER_DATA` is silent when nothing moved (`UserDataChange.IsEmpty`). Never publish an event to make a client refresh: if a screen is stale, the missing event is the defect. Two `PARTY_ESTABLISHED` on one call are two parties; check the `partyId`.

### FreeSWITCH configuration

FreeSWITCH gets its directory and `callcenter.conf` from PostgreSQL through mod_lua's XML handler; the Lua actions of its static dialplan (`freeswitch/scripts/*.lua`) query PostgreSQL through mod_pgsql on each call. The Go↔Lua contract is the `luacc.*` views (jsonb flattened; mod_lua has no JSON parser), read by a confined role (`deploy/sql/lua_role.sql`). mod_callcenter uses a dedicated `aicc_fs` database, because its tables are unqualified in `public` and would collide.

### Flow DSL (`internal/flow`; fields in `spec.go`)

- The model owns the conversation; the flow owns the phase. Phases carry instructions and tool allowlists. Everything checkable is validated at load, not mid-call.
- The flow owns the bot's voice (`global.voice`, versioned with the persona, A7), never an env var.
- A built-in's refusal (a closed queue, a failed save) is a conversation, not an error.
- The rest is in the design set; read the section before changing `internal/flow` or `internal/aicall`:
  - `docs/design/02-ai-voice.md` §6: lines (`announce`), terminal phases, endings, dead air, `isCallerNext`, the guards on a recorded interest; §4: `global.isCallerFirst`; §7: `global.maxDurationSec`, the silence limit.
  - `docs/flow-authoring.md` §5.3: goodbyes, the `hangup` guards.
  - `docs/provider-extension.md`: what each engine does with a line.
  - `docs/design/11-backchannels.md`: acknowledgements and greetings over the opening, `global.isOfferInOpening`.

## Invariants from live debugging: do not regress

Each is stated in full where named; read it before changing the code.

- **Turn end ≠ playback end.** `TURN_DONE` means the model stopped producing; `PLAYBACK_DONE` means the caller heard it. An armed transfer or hangup waits for the caller to hear its turn; a turn the caller heard none of is no claim, goodbye or closing line; a turn that played nothing leaves the silence watched (`docs/design/02-ai-voice.md` §6).
- **A one-word acknowledgement does not take the floor** (`docs/design/11-backchannels.md`).
- **Barge-in's boundary is the last frame heard.** Never send `response.cancel` after generation has ended. A turn that is only tool talk is never played; echo suppression is off by default and sits after the echo measurement (`docs/design/02-ai-voice.md` §5).
- Codec wiring is all-or-nothing per law, and the AI leg's uplink is a 20 ms wall clock (`docs/design/02-ai-voice.md` §2).
- **An abandoned response is cancelled, and it still holds the floor**; Qwen rejects `response.create` on an empty conversation (`docs/design/qwen-findings.md` W-Q14, W-Q21).
- ESL: transfer with `uuid_transfer … inline`, never originate + `uuid_bridge`; browser phones get `uuid_phone_event`, never `uuid_answer` (`docs/design/01-telephony.md` §1).
- **The switch holds each call's maximum**, so a call ends with the application dead or stuck (`docs/design/10-campaigns.md` §8.2, `freeswitch/CONF-DEVIATIONS.md`).
- `$${aicc_bot_host}` is an IP address the switch can send to: never loopback, never a `sip:` scheme (`freeswitch/README.md`).

## Frontend

Node 24 / npm 11 own `web/package-lock.json`: CI and the image install with them and `devEngines` rejects another npm major (`CONTRIBUTING.md`, #389). `web/AGENTS.md` is the binding design system; read it before any UI work. i18n: react-i18next, en (default) and zh, no hardcoded user-facing strings. Routes live under `web/src/routes/` (TanStack Router; a parent route needs `<Outlet/>`, or use `_app.section.index.tsx`). Screen guards use `requireRole` in `beforeLoad`.

## Packaging and release

- `deploy/` is the one-command stack (`make stack-up`, `deploy/README.md`): PostgreSQL, this repository's switch image and the app on one compose network. The app is built from the checkout unless `AICC_IMAGE` names a published image. `deploy/install.sh` is the one-line installer: it installs a release's bundle with the published images and runs `aicc doctor` (`make installer-check` runs shellcheck, its unit tests, the compose validation and a dry release bundle). Two overlays change the topology: `compose.linux.yml` puts the app and the switch on the host network, `compose.macos.yml` puts them in one shared network namespace (`make stack-config` validates all combinations).
- A release is two Docker Hub images under one tag, `rasonyang/ai-native-callcenter` and `rasonyang/freeswitch-aicc`, built by `.github/workflows/release.yml`, plus three assets on the GitHub release of the same tag, built by `scripts/release-bundle.sh`: `install.sh`, `aicc-deploy-<tag>.tar.gz` and `checksums.txt`. A full release (no hyphen in the tag) also deploys the API reference to this repository's GitHub Pages site, `https://rasonyang.dev/ai-native-callcenter/api/`, built by `scripts/api-docs.sh` (`make api-docs` renders it from the working tree): Scalar's read-only page and `docs/openapi.json` byte for byte. Each full release replaces the whole site, so it holds the latest one's contract only, with no per-tag archive; a pre-release leaves it as it was. Nothing else is published.
- Changelog: an entry is a file `changelog.d/<issue>.<section>.md` (`changelog.d/README.md`); a feature PR never edits `CHANGELOG.md`. `make changelog-preview` shows what is pending, `make changelog-check` validates the files (`make lint` runs it). The `release: prepare vX.Y.Z` commit runs `scripts/changelog.sh release vX.Y.Z`, which writes the release section and deletes the fragments.
- `freeswitch/` is the switch: the complete v1.11.5 `conf/` tree (deviations from vanilla recorded in `CONF-DEVIATIONS.md`), `modules.conf`, and a `Dockerfile` that builds FreeSWITCH with `mod_audio_stream`. Nothing site-specific is baked in; the entrypoint injects a deployment's DSNs, addresses and passwords. A trunk belongs to a deployment; the development machine's is in `deploy/dev/freeswitch/`.
- `AICC_SEED`: `demo` (the stack's default) seeds accounts, queues, published bilingual flows and a week of history; empty (the binary's default) seeds nothing; `fresh` removes exactly what the seed created. `AICC_SEED_PASSWORD` is the password of the accounts and extensions the seed creates; the seed never overwrites an existing account.

## No performance claims (owner directive)

No capacity or latency figure goes in the README, the deployment guide, a release note or a commit message until the benchmark campaign (L2–L5 in `docs/load-tests.md`) has run on a host that is not a developer laptop, against a switch that is not the development one. The estimates in `docs/design/06-capacity.md` stay inside the design set, and numbers from the load harness's shakedown runs are not results.

Capacity metrics live in `internal/obs/callmetrics.go`: one place for every instrument name.

## Related repositories

On the owner's machine; read them for lineage, never import them: `~/workspaces/cc/golang-bot` (SIP/RTP), `~/workspaces/cc/java-bot` (realtime providers, flow DSL), `~/workspaces/cc/cti-server` (domain protocol; its ESL mappings are unverified), `~/workspaces/github/ui-test` (UI). `~/workspaces/github/web-sip-phone` is the browser phone, integrated as-is; changes to it go through the session that owns that repository, never from here.
