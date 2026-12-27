# AGENTS.md

Rules for every coding agent (`CLAUDE.md` imports this file). Read the document named beside a rule before changing that area.

## What this is

An open-source AI-native call center: one Go binary (chi/pgx/sqlc/slog/OTel) serving a REST API, an SSE stream and an embedded React SPA. It drives FreeSWITCH over ESL for human agents (web-sip-phone browser phones, mod_callcenter queues) and terminates its own SIP/RTP for AI calls. Single tenant: no `tenant_id`. New Go, SQL, Lua and script files start with `SPDX-License-Identifier: Apache-2.0`.

Owner decisions (A1, A6, A7, …): `docs/phase1-decisions.md`. Design: `docs/design/NN-*.md`, overridden by live findings in `docs/design/*-findings.md`. `docs/design/07-naming.md` is **mandatory**: Go `CallID` ↔ JSON/TS `callId` ↔ DB `call_id`; SCREAMING_SNAKE enum values byte-identical across JSON/TS/DB; `xxxAt`/`xxxMs`/`xxxSec`; `is_`/`has_` booleans; no upstream FreeSWITCH/Genesys tokens outside boundary layers.

## The API is the product; the UI is optional (owner directive)

`docs/openapi.json` is the product; the SPA is one consumer, no more privileged than any integration. No undeclared route; every operation routed. Whatever a session cookie reaches, a scoped API key reaches. Authorization is scopes (each operation's `security`); no role guards on routes, a role only picks a login's scopes (`docs/design/04-api-sse.md` §2).

## Language

Commits, code comments and docs are in English (owner directive; public repository). Other languages only in product content: `zh` flow halves, prompts, UI labels, `README.zh-CN.md`, `zh` i18n.

## Commands

```sh
go build ./...
go test -race ./...  # always -race; one test: -run TestName ./internal/x/
make test-stress PKG=./internal/x RUN=TestY
go test -run XXX -bench . -benchmem ./internal/media/ ./internal/aicall/  # 0 allocs/op or CI fails
make lint  # go vet + gofmt + oxlint
sqlc generate  # after internal/store/sql/*.sql or a migration; CI: make sqlc-check
cd web && npm run build && npm run test
```

Migrations: `internal/store/migrations/NNNNN_name.sql` (goose), run at startup. Dev server and CLI `docs/dev-stack.md`, stack `deploy/README.md`, e2e `deploy/e2e/README.md`, load `docs/load-tests.md`, live provider tests `docs/provider-extension.md`.

A PR touching a test with goroutines, fakes, sockets or timers runs `make test-stress` and the injected-sleep check, and says so (`CONTRIBUTING.md`).

## Database and migrations

PostgreSQL runs in a container (`make dev-up`), never on the host. Database tests skip unless `AICC_TEST_DATABASE_URL` is set; CI sets it. **A migration is not reviewed until it has run.** Narrowing a CHECK rewrites existing rows first; changing an enum's values gets a fixture test in `internal/store/migrate_test.go` or a sibling (`CONTRIBUTING.md`).

## Config

`AICC_*` env vars; `.env` is loaded, the real environment wins. `.env.example` registers every setting and its real default, in step with `internal/config/config.go`. Empty means unset; no inline comments. Provider keys (`OPENAI_API_KEY`, the rest in `.env.example`) are not `AICC_*`. ESL: `127.0.0.1:18021`.

## API contract: spec-first (mandatory)

`docs/openapi.json` (OpenAPI 3.1) is the single source of truth. Always: edit the contract → generate → implement → test. `make api-lint`, `make api-generate` (commit the output with the spec), `make api-check` (CI gate), `make api-breaking BASE=main`.

- No code-first tooling; never sync the contract from code. Generated files are committed, not hand-edited; `scripts/api-generate.sh` is the only generator.
- A new operation needs its `OPS` line in `docs/auth/scopemap.py`.
- Wire types come only from `web/src/generated/api.ts`; sqlc and `internal/store` types are never API types.
- Every route is mounted through the generated wrapper with the contract operation as handler: no shims, never re-read a raw parameter (`docs/design/04-api-sse.md` §6).

## Architecture

Two telephony paths in one process (`AICC_BOT_ENABLED` turns the AI path off). FreeSWITCH is on the LAN behind an edge proxy or SBC, the app beside it; no proxy between (`docs/design/00-overview.md` §2).

1. **Human path.** `esl.Link` → `telephony.Normalize` (raw FreeSWITCH events are read only inside `internal/telephony`) → `telephony.Coordinator` + `Registry` (an actor per call), `agents.Service`, `outbound.Service`. Every switch command is a `*telephony.Adapter` method; prefer `bgapi`, result from its `BACKGROUND_JOB`; ordered commands await each job or stay on `api` (`docs/design/01-telephony.md` §1).
2. **AI path.** `aicc_bot` gateway → `voice.UAS` → `aicall.Session` ↔ `provider.VoiceSession`, steered by `flow.Engine`; `aicall.Orchestrator` maps DID → published flow, transfers with `uuid_transfer` (`docs/design/02-ai-voice.md`).

### Providers (read `docs/provider-extension.md` first)

- **One provider per deployment, chosen at startup** (A1, `AICC_PROVIDER`); `language` never selects provider or voice.
- **The extension point is the wire protocol, not Go** (A6): a new Realtime-protocol engine is a new `Profile`, never a new client; cascade never enters this repo. Only a new protocol earns a client, sharing only transport and audio plumbing, never a protocol event, decoder or dispatch. Do not generalise `VoiceSession`.
- A quota refusal is `errors.Is(err, provider.ErrQuotaExceeded)`.

### Events (`docs/design/04-api-sse.md` §4)

REST + SSE only; no application WebSocket.

- **A leg event goes only to the agent whose leg it is** (owner directive). Never widen a party's scope to rescue a missing event.
- **A state event means a state changed.** Never publish an event to make a client refresh: the missing event is the defect.

### FreeSWITCH configuration (`freeswitch/README.md`)

Directory and `callcenter.conf` come from PostgreSQL through mod_lua; the Go↔Lua contract is the `luacc.*` views. mod_callcenter has its own `aicc_fs` database.

### Flow DSL (`internal/flow`; fields in `spec.go`)

- The model owns the conversation, the flow owns the phase; everything checkable is validated at load.
- The flow owns the bot's voice (`global.voice`, A7), never an env var.
- A built-in's refusal (a closed queue, a failed save) is a conversation, not an error.
- Before changing `internal/flow` or `internal/aicall` read `docs/design/02-ai-voice.md` (§6 lines, endings, terminal phases, dead air, `isCallerNext`, recorded interest; §4 `global.isCallerFirst`; §7 `global.maxDurationSec`, silence), `docs/flow-authoring.md` §5.3 (goodbyes, `hangup`), `docs/provider-extension.md` (lines per engine), `docs/design/11-backchannels.md` (acknowledgements, the opening, `global.isOfferInOpening`).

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

Node 24 / npm 11 own `web/package-lock.json` (`CONTRIBUTING.md`). `web/AGENTS.md` is binding; read it before UI work. i18n: react-i18next, en (default) and zh, no hardcoded user-facing strings. Routes: `web/src/routes/` (TanStack Router; a parent needs `<Outlet/>` or `_app.section.index.tsx`); screen guards: `requireRole` in `beforeLoad`.

## Packaging and release

A PR that changes behaviour adds its changelog entry, `changelog.d/<issue>.<section>.md` (`changelog.d/README.md`), and never edits `CHANGELOG.md`. `freeswitch/` holds nothing site-specific; deviations from vanilla go in `freeswitch/CONF-DEVIATIONS.md`. Stack, overlays, installer, `AICC_SEED`: `deploy/README.md`. Releases: `CONTRIBUTING.md`.

## No performance claims (owner directive)

No capacity or latency figure in the README, deployment guide, release notes or commits until L2–L5 of `docs/load-tests.md` have run off a laptop against a non-development switch. Estimates and shakedown numbers are not results. Capacity instrument names live only in `internal/obs/callmetrics.go`.

## Related repositories

Read for lineage, never import: `~/workspaces/cc/` `golang-bot` (SIP/RTP), `java-bot` (providers, flow DSL), `cti-server` (domain protocol; ESL mappings unverified); `~/workspaces/github/ui-test` (UI). `~/workspaces/github/web-sip-phone` is integrated as-is; changes to it go only through the session that owns it.
