# Design 00 — System Overview

Binds to [phase1-decisions.md](../phase1-decisions.md). Reading order: 00 → 01
(telephony) → 02 (AI voice) → 03 (data) → 04 (API/SSE) → 05 (frontend) → 06
(capacity) → 07 (naming — mandatory for every layer) → 08
([transcription](08-transcription.md)) → 09 ([CDR webhooks](09-webhooks.md)) →
10 ([AI outbound campaigns](10-campaigns.md)) → 11
([backchannels](11-backchannels.md)).
Live providers and packaging have evidence records alongside: [m0-findings.md](m0-findings.md),
[m5-findings.md](m5-findings.md), [qwen-findings.md](qwen-findings.md),
[doubao-findings.md](doubao-findings.md), [gemini-findings.md](gemini-findings.md)
and [grok-findings.md](grok-findings.md).
`AGENTS.md` is the architecture reference the code is kept in step with; this
document explains the shape, not the package inventory.

## 1. System context

```
                       PSTN / SIP trunk (via an SBC, production only)
                                   │
                            ┌──────▼──────┐  SIP/WSS (agents' browser phones)
  Agent browser ────────────►             ◄──────────────┐
  ├─ SPA (React, SSE) ──┐   │ FreeSWITCH  │              │
  └─ web-sip-phone ext ─┘   │  1.11.5     │   G.711 RTP  │
     (SIP.js, audio only)   │ mod_callcenter  ┌──────────▼─────────┐
                            │ mod_lua ────────►                    │
                            └──────▲──────┘   │   aicc (Go, one    │
                                   │ ESL      │   process, 8c16g)  │
                          inbound  │ :18021   │  ┌──────────────┐  │
                                   └──────────┤  │ SIP UAS :6060│  │
        PostgreSQL 18 ◄────────────────────────┤ │ RTP pool     │  │
        (schema owned by Go migrations;        │ └──────┬───────┘  │
         mod_lua reads views read-only)        └────────┼──────────┘
                                                        │ WSS — one provider
                                                        │ per deployment
                                        ┌───────────────┴───────────────┐
                                        │ AICC_PROVIDER, resolved once: │
                                        │ openai | grok | qwen | gateway│
                                        │  (the Realtime client's       │
                                        │   profiles)                   │
                                        │ doubao | gemini (a client     │
                                        │   each, own wire protocols)   │
                                        └───────────────────────────────┘
```

- **FreeSWITCH owns**: SIP registration (agents), trunks, bridging, mod_callcenter queues (waiting/MOH/distribution), recording capture, transcoding on non-bot legs.
- **aicc (Go) owns**: call control (ESL), agent/queue/flow/user configuration, the AI voice leg (SIP UAS + RTP + provider bridge), flow engine, SSE fan-out, CDR/transcripts/reports, recording storage/lifecycle, SPA.
- **PostgreSQL owns**: all durable state. mod_lua reads dedicated `luacc.*` views (contract, see 03).
- **The provider is chosen at startup, not per call (A1)**: `AICC_PROVIDER` picks one value for the whole deployment; a DID's `language` sets the greeting and the prompt language only, never the provider or the voice (the flow's `global.voice` owns the voice, A7). Four values (`openai`, `grok`, `qwen`, `gateway`) are profiles of the OpenAI-Realtime client; `doubao` and `gemini` each speak a protocol of their own and have a client of their own (A6 as amended, `doubao-findings.md`, `gemini-findings.md`).
- **Outside this repo, by design (phase1-decisions A6)**: any cascaded speech pipeline. ASR + LLM + TTS compose inside a separate *OpenAI Realtime Gateway* service that exposes the Realtime protocol; aicc reaches it as `AICC_PROVIDER=gateway` and carries no cascade code, interface, stub or TODO.

## 2. Runtime topologies

**Production**: single `aicc` binary (SPA embedded via go:embed) + PostgreSQL + FreeSWITCH (+ S3-compatible store). TLS/reverse proxy is the deployer's concern (`deploy/`).

**Several hosts**: one `aicc` and one FreeSWITCH per host on one shared PostgreSQL, with phones and carriers behind an edge and API clients behind a front proxy ([deploy/README.md](../../deploy/README.md#several-hosts-on-one-database)).

**Topology**: FreeSWITCH always sits on the LAN and reaches the public network only through an edge proxy or SBC (OpenSIPS, Kamailio, an SBC). The app is on the LAN beside the switch, so nothing sits between the switch and the bot: the bot's INVITE comes straight from the `aicc_bot` gateway. A proxy between the switch and the app is not a supported topology; the record-routing hop that matters is carrier ↔ edge ↔ switch.

**Dev (reference setup, documented as-is)**: `go run ./cmd/aicc` on :8080 (HTTP), `vite dev` on :5173 proxying `/api` → :8080; user-managed Caddy outside this repo maps `app.aicc.test`→5173, `api.aicc.test`→8080, `ws.aicc.test`→FS wss :7443 (TLS→TLS, skip_verify — sofia drops REGISTERs whose Via transport mismatches the socket). The repo itself never handles TLS. The SPA origin (`app.aicc.test`) must be in web-sip-phone's Allow Sites. Details: [dev-stack.md](../dev-stack.md).

## 3. Layering rules

Dependencies point downward only: `internal/httpapi` sits at the top and is
imported by nobody but the composition root (`cmd/aicc`); `media`/`esl` sit at the bottom. `internal/voice`
and `internal/provider` never import `telephony` (they are driven by `aicall`);
raw FreeSWITCH event names never escape
`internal/telephony` (the normalization boundary).

Non-Go deliverables: `freeswitch/` (Lua scripts, config tree, install notes —
see 01), `web/` (SPA — see 05 and `web/AGENTS.md`), `deploy/` (compose stack,
installer).

## 4. Third-party dependencies (per "no undiscussed deps")

`minio-go/v7` is an any-S3 *client* library — no MinIO server ships anywhere; the stack uses the filesystem backend. Explicitly avoided: SIP libraries (custom UAS), Redis/MQ (mandate), heavyweight media stacks.

## 5. Cross-cutting conventions

- **IDs**: UUIDv7 everywhere; `callId` client-mintable (idempotent originate); a party's id is the FreeSWITCH channel UUID, pre-assigned via `origination_uuid` (FS `uuid-version 7`).
- **Errors**: API returns `{"error":{"code":"NOT_FOUND","message":"…","params":{…}}}`; codes are the contract's `ErrorCode` enum (SCREAMING_SNAKE) and the i18n contract (04 §5); the backend never localizes.
- **Naming**: [07-naming.md](07-naming.md) is normative for every identifier in every layer (Go `CallID` ↔ JSON `callId` ↔ TS `callId` ↔ DB `call_id`).
- **Logging**: slog, JSON in `prod` and text in `dev` (`AICC_ENV`); a log in a call context carries `callId`/`partyId`/`agentId`; `traceId` is correlated through the OTel handler.
- **OTel**: the HTTP handler is traced (`otelhttp`); turn latency is the `aicc_turn_latency_ms` histogram (02 §8); the instrument names live in `internal/obs/callmetrics.go`. There is no pgx tracer and no per-ESL-command span.
- **Config**: every setting is an `AICC_*` variable, with `.env.example` the registry of names and defaults. Key defaults for a dev box: `AICC_ESL_ADDR=127.0.0.1:18021`, `AICC_BOT_SIP_PORT=6060`, `AICC_BOT_RTP_PORT_LOW=26000`, `AICC_BOT_RTP_PORT_HIGH=29999`, `AICC_HTTP_ADDR=:8080`. Provider API keys are env-only (never DB) — those are credentials *this* system presents to a vendor. The keys integrations present to *us* are the opposite direction and live in the `api_keys` table, issued and revoked through the API (04 §2, 03 §2).
- **Licensing**: Apache-2.0; ported code needs no third-party attribution (phase1-decisions O1). MIT/BSD deps are Apache-compatible and live as Go modules with their own license files; no GPL-family deps anywhere.
