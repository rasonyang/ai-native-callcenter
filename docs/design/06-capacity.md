# Design 06 — Capacity Estimates & Load Test Plan

Scope: the single `aicc` Go process. PostgreSQL and FreeSWITCH are external (their impact noted in §5).

**Everything below is an unvalidated engineering estimate.** It exists to size the design and to give the load tests something to aim at — not to describe what the software does. None of it has been measured, none of it is published outside this design set, and no figure from it belongs in a README, a deployment guide or a release note until the campaign in [`../load-tests.md`](../load-tests.md) has actually run. Anything that then misses its estimate is a design bug.

## 1. Per-AI-call cost model

| Resource | Item | Estimate (steady) |
|---|---|---|
| Goroutines | RTP read, media send loop, RTCP report and receive, media watchdogs, the session's audio, event and digit pumps and its watchers, provider read loop and response watchdog | **~15 / call** |
| Heap | RTP TX queue (cap 1,500×~180B, worst 270KB), RX queue (16KB), jitter map (≤4KB), WS+TLS buffers (~48KB), pooled codec/resample scratch (~16KB), flow/session state + live transcript (~16KB) | **~150–200KB typical, ≤600KB worst** |
| CPU | G.711 LUT both ways (~0.02% core), resample ×2 linear + ÷3 sinc (~0.04%), base64 ~0.1MB/s (~0.05%), JSON events incl. audio deltas (~0.1–0.2%, the largest item), RTP packetize + syscalls (~0.1%) | **~0.3–0.5% of one core / call** |
| Sockets/FDs | 2 UDP (RTP/RTCP) + 1 WSS | 3 |
| WAN bandwidth | Qwen: up 16k PCM16 b64 ≈ 360kbps continuous; down 24k PCM16 b64 ≈ 512kbps × ~45% talk duty ≈ 230kbps → **~0.6Mbps avg / 0.9 peak**. OpenAI (G.711 passthrough, **M0-verified for both laws**): **~0.12Mbps avg** (~5× cheaper than the Qwen path) | per call |

## 2. Process totals @ 200 AI calls (+50 agent calls, which cost the Go process only ESL events + SSE)

| Resource | Total | Budget / headroom vs 8c16GB |
|---|---|---|
| Goroutines | ~3,000 + ~100 baseline | trivial for the runtime |
| Heap/RSS | 30–120MB call state + ~20MB stacks + SSE ring (65,536 envelopes ≈ 25–50MB) + runtime/pgx/embedded SPA ≈ **RSS target <500MB, alert 2GB** | >85% of 16GB free |
| CPU | calls ≈ 0.6–1.0 core avg; + GC (pooling keeps churn <50MB/s), SSE fan-out (60 clients), ESL (~30 ev/s), HTTP/reports | **≤3 cores p95 target, alert 4** → ≥2× headroom |
| FDs | ~700 (600 call sockets + SSE + PG pool + listeners) | ulimit 4096 |
| WAN uplink | all-Qwen worst **~120Mbps avg / 180Mbps peak**; 50/50 mix ~70–100Mbps; all-OpenAI-passthrough ~25Mbps | **the #1 external sizing item** |
| LAN (RTP to FS) | 200×2×87kbps ≈ 35Mbps | trivial |

Design levers that keep this honest (already in 02): `sync.Pool` on every per-frame buffer, pre-encoded silence frames, passthrough path for OpenAI, prebuffer 60ms, a bounded TX queue that drops rather than blocks when it is full.

## 3. Concurrency-cost decisions justified by this table (mandate)

- **SIP/RTP in-process (no mod_audio_fork/stream)**: keeps per-call cost at 2 UDP sockets + LUT codecs; an audio-fork design would add a second WS hop per call and put the fork cost on FreeSWITCH. Confirmed choice.
- **G.711 passthrough for OpenAI** chosen over always-PCM for ~5× WAN and ~30% CPU reduction on that path.
- **Windowed-sinc only on downsample** (quality-critical) and linear on upsample (masked by the µ-law channel) — sinc both ways would double resample CPU for inaudible gain.
- **JSON audio deltas accepted** for phase 1 (0.1–0.2%/call) — no custom binary protocol invented.

## 4. External limit: the provider's quota is a rate

**What the vendors limit.** For Qwen-Audio-Realtime over WebSocket the vendor's rate-limit page ([Model Studio rate limits](https://help.aliyun.com/zh/model-studio/rate-limit), "Qwen-Audio-Realtime") states three things: RPM counts **connection establishments** (the turns inside one connection do not count, a reconnect does), there is **no separate limit on connections held at once**, and TPM (input and output tokens together) applies as for any model. For `qwen-audio-3.1-realtime-flash` in the Beijing region that is **60 connects and 100,000 tokens per minute**. Doubao's documentation states the same shape per application id: 60 `session.create` and 100k tokens per minute ([doubao-findings §9](doubao-findings.md)). OpenAI's limits depend on the account's usage tier, and a gateway's on its deployment. So the sizing question for the AI leg is how many sessions a busy minute *opens* and how many tokens it *spends*, not how many run at once: a campaign can sit far below `AICC_BOT_MAX_CALLS` with every concurrency number healthy and still be refused at the door, because 60 connects a minute is one a second. Whichever of the two caps binds first depends on how many tokens a call spends, which only the token counter below can say for a deployment.

**What a refusal looks like.** Qwen accepts the upgrade (101) and then closes the socket with `1007` and "Allocated quota exceeded, please increase your quota limit." A refused upgrade (HTTP 429, what the vendors' HTTP APIs answer) is the other shape a client can meet. Either way the call is not answered by the model: the session start fails, the CDR says `BOT_START_FAILED`, an inbound call is rescued to the number's fallback queue, and an answered campaign call is hung up and counts towards the provider breaker (design 10 §7.4).

**How to read a deployment's limits.**

- The vendor's document, per model and region. The profile carries the number only where that document gives it for the profile's own default model (`Profile.SessionLimit` / `SessionPeriod`, `Profile.TokenLimit` / `TokenPeriod`; table in [provider-extension.md](../provider-extension.md#quota)); any other model, region or a raised quota is the deployment's to state, each limit as a count over the vendor's period (`AICC_PROVIDER_SESSION_LIMIT` / `_PERIOD`, `AICC_PROVIDER_TOKEN_LIMIT` / `_PERIOD`), or per minute with `AICC_PROVIDER_SESSION_RPM` / `AICC_PROVIDER_TOKEN_RPM` (#644). A vendor may state a raised quota over a shorter period: one deployment's read 3 requests per 1 s and 60,000 `total_tokens` per 12 s, which per minute would be 180 and 300,000 but allows no four starts in one second.
- The upgrade response's headers. The client reads `X-RateLimit-Limit/-Remaining/-Reset` and the `x-ratelimit-{limit,remaining,reset}-{requests,tokens}` family when present. On the qwen deployment checked on 2026-11-18 none was sent: the 101 carried only `x-request-id`, and neither a 401 nor the REST API's 200 or 429 carried one either. The header cannot be the only mechanism.
- DashScope's quota endpoint. The same deployment answered `GET /api/v1/quotas?model=<model>` with its key: `request_limit` 60 per 60 s, `usage_limit` 100,000 `total_tokens` per 60 s, and a null concurrency field, which matches the document. Whether that endpoint is a stable public API is the vendor's to say; nothing here reads it.

**What the platform does.**

- *Counts.* `aicc_provider_sessions_started_total{provider}` (every session, counted before it dials), `aicc_provider_tokens_total{provider,direction}` (`response.done` usage), `aicc_provider_dial_failures_total{provider,status,reason,limit}` (a start that failed: the HTTP status of a refused upgrade, `CLOSE_<code>`, `ERROR_EVENT`, `TIMEOUT` or `NETWORK`; reason `QUOTA_EXCEEDED`, `AUTH_REJECTED` or `OTHER`; limit, for a quota refusal, `REQUESTS` or `TOKENS` where the vendor's words name it and `UNKNOWN` where they do not, #652), `aicc_provider_quota_per_minute{provider,kind}` (the limits in force) and, when a vendor sends them, `aicc_provider_ratelimit_limit` / `_remaining{provider,kind}`. A refusal is logged with the upgrade's request id, the handle the vendor's support asks for; a session that opened logs it once.
- *Paces campaigns.* One rate meter per process (`internal/provider/ratemeter`) keeps session starts and tokens, each over its limit's period, for inbound and outbound sessions alike, and the time of the latest quota refusal of each limit. Campaign admission holds a call while the starts or tokens counted, plus what the legs ringing are expected to add, would pass the limits (starts judged over the session period, or over 10 s when it is shorter), and after any quota refusal, inbound ones included, for the period of the limit it named: the session period for `REQUESTS`, the token period for `TOKENS`, and for `UNKNOWN` (or a limit not in force) the longer period of the limits in force, 60 s when neither is (design 10 §6.3, as built for #604, #644 and #652).
- *Paces campaign starts.* Answers arrive when callees pick up, not when the dialer admits, so admission alone cannot keep the starts of a short period inside its limit. A campaign call's session start waits, at most 2 s, FIFO, for room in the session period, and past that is made anyway (#644). Inbound calls are never held and never wait: a caller who rings while the quota is spent meets the refusal and the rescue.
- *Says so.* `aicc doctor` prints the limits in force and where each came from, the request id and any rate-limit header of its probe session, and a refusal's status and reason.

## 5. FreeSWITCH machine impact (informative, per mandate)

250 concurrent calls ≈ 500 channels: bot legs PCMU-pinned (no transcode); agent legs OPUS↔PCMU transcode ≈ 0.5–1 core for 50 calls (optionally pin agent extensions to PCMU to eliminate); recording 250 streams ≈ 4MB/s sequential disk; RTP relay is kernel-bound and comfortable on a 4–8 core host; `max-sessions 1000` / `sessions-per-second 100` (D7) suffice. 500 channels (legs) need 500 RTP/RTCP pairs, 1,000 ports; the ranges the image and the compose files ship are in 01 §7 D7, and `RTP_START`/`RTP_END` widen the narrow ones.

## 6. Metrics (OTel; the budget's runtime enforcement)

The instruments, with what each one counts, are in `internal/obs/callmetrics.go`; the ones a load run reads are listed in [`../load-tests.md`](../load-tests.md).

## 7. Load test & validation plan

[`../load-tests.md`](../load-tests.md): the harness (`aicc-mockprovider`, `aicc-loadgen`) and stages L1–L5. L2–L5 have not been run, so this document's budget stays an estimate.
