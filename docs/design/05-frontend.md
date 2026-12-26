# Design 05 — Frontend (SPA)

## 1. Stack & principles

React 19 + TypeScript, Vite, TanStack Router (file-based, code-split) + TanStack Query 5, Tailwind CSS 4 (CSS-first config), the consolidated `radix-ui` package, lucide icons, recharts, Inter variable font, oxlint. The visual system is fixed by [`web/AGENTS.md`](../../web/AGENTS.md), and its tokens live in `web/src/index.css`. There is no dark mode. Identifier and file naming follow [07-naming.md](07-naming.md) §3.

## 2. Routes

The routes are `web/src/routes/` and the menus `web/src/lib/nav.ts`. Two absences are deliberate: a trunk has no screen (it is configured where the switch reads it and reported read-only by `/admin`), and `/supervisor/quality` is in the nav with `isReady: false` and has no route file, because the review UI is deferred (03 §2 `quality_reviews`).

**`/admin/keys`.** It sits under **System** rather than Manage for the same reason the audit log does: Manage changes how a call is handled, and a key changes nothing about any call — it changes *who may ask the platform to handle one*. The capability checkboxes are not written here; they are read from `web/src/generated/scopes.ts`, generated from the contract's `x-scopes`. They are grouped by the scope's own resource segment — the group headings are derived from the names, not from a list, so a new resource brings its own group — with select-all *within* a group and deliberately **no global select-all**: a key holding everything is `keys:manage` plus `users:write`, which is the all-powerful shared secret this whole model exists to prevent. The plaintext secret lives in a `useRef` for the one dialog that shows it and never enters page state or the query cache. A revoked row stays in the list, greyed to secondary text (grey is this design system's Offline; a strikethrough would read as deleted and red as failed, and revocation is neither) and renders **no action buttons at all** — a permanently disabled pencil is furniture that invites a click nothing comes of.

**Role guards in the browser are not the authorization model.** `requireRole` in `beforeLoad` decides which pages a login may open, and that is all it decides: it is navigation, and the same person's cookie is checked against the contract's scopes on every request it makes. The server has no role guards (04 §2). A page guard that disagreed with a scope would be a bug in the page, never a way past the API.

**The agent workspace.**

- **`/agent/calls` — My Calls.** `GET /cdrs/mine`, the agent resolved from the session and never from a parameter. Each row carries the agent's *own* wrap-up; the ledger listing (`GET /cdrs`) stays supervision.
- **`/agent/contacts` — Contacts.** A deliberately small customer record (number, name, company, email, tags, notes, last call), keyed by phone number so the cockpit's caller card can answer "who is this" with an exact-match lookup. Not a CRM: the interaction-history / orders / notes tabs of the reference stay out, and a deployment that needs them integrates one.
- **Cockpit "My queue".** `GET /calls/waiting` plus live `QUEUE_JOINED` / `QUEUE_LEFT` / `QUEUE_COUNT`, scoped to the queues the agent staffs. A wait turns red against *the queue's own* `slaThresholdSec`, never a constant in the browser.
- **Cockpit after-call work.** The record arrives already filled in — the platform opened it when the call ended — so the ordinary call is one press of Done; the disposition and the note are there to change, not to supply. It is read from `GET /agent/wrap-up` rather than held in the page, so a reload restores both the draft and the fact that it is unconfirmed; while it is unconfirmed the cockpit greys out *Go ready* and the dialler with a line saying why (guidance, not a lock — Break, Lunch and signing out stay open). Confirmed through `POST /agent/wrap-up`. The note can be started during the call, and the sheet waits for the record when the call ends. A call that gets no record (nobody answered it, or it was a colleague's; 01 §2) takes its sheet and what was typed on it along, and the card is as it was before that call.
- **Cockpit "Today"**: calls handled, AHT, ACW average and occupancy from `GET /reports/me`.

## 3. Data layer

TanStack Query owns all server state (queries keyed by resource; mutations invalidate). **One `EventSource`** (app-level provider) feeds: (a) invalidation of the queries an event touches, so the authoritative answer is refetched rather than reconstructed in the browser (`CAMPAIGN_UPDATED`, whose payload is the campaign's new state, patches the cache instead); (b) transcript append streams (per-call buffer). A stream opening, and `SYSTEM_RESET`, invalidate every query but the session. Realtime tickers (elapsed timers) run client-side off timestamps.

## 4. Softphone bar & cockpit integration

`web/src/lib/phone-bridge.ts` is the adapter between the SPA and the extension, over a same-origin message channel ([../web-sip-phone-protocol.md](../web-sip-phone-protocol.md)). After-call work is read from `GET /agent/wrap-up`, counts **up** (no deadline — 01 §2) and ends when the agent confirms it. Ringing → Answer button → `POST /calls/{callId}/answer` (backend does `uuid_phone_event talk`; the extension answers — the SPA never touches audio).

**The phone configures itself (2026-09-12).** The SPA talks to the extension for one purpose: credentials. On login the SPA calls `POST /agent/sip-session`, gets `{sipDomain, wssUrl, account, a1Hash, expiresAt}` and hands it to the extension over same-origin `window.postMessage`; `DELETE /agent/sip-session` and signing out revoke it. The channel carries credentials and status only — no dialling, answering or hangup crosses it, so call control stays backend-driven exactly as this section describes. Three consequences for these screens:

- **An onboarding card** in the cockpit, with the three steps a person still has to take: install the extension, allow this site, allow the microphone. What each step reads, and when the card opens and closes, is on `PhoneOnboarding` (`web/src/components/phone-onboarding.tsx`); registration is not one of its steps (the phone chip reports that). A managed fleet that pre-approves all three by Chrome policy sees no card at all (`deploy/chrome-policy.md`).
- **A phone chip in the softphone bar**, rendering `isDeviceRegistered` / `deviceAccount` from `GET /agent/presence`, `GET /auth/me` and the `AGENT_*` payload rather than from the extension, because the switch is the authority on whether a phone is registered and the extension is only the thing claiming it. *Go ready* is refused without one (409 `DEVICE_NOT_REGISTERED`), and a registration lost while READY shows as NOT_READY reason `DEVICE_LOST`, which clears itself back to READY when the phone registers again.
- **"Phone moved to another browser"** when a second login for the same agent displaces this one's session — one active SIP session per agent, so this browser's phone is deliberately no longer valid, and saying so is better than a chip that silently stops being ready.

## 5. i18n (mandate)

`i18next` + `react-i18next`, languages `en` (default) / `zh`, detection: `localStorage` key `aicc.language` → browser language. One `translation.json` per locale (`web/src/locales/{en,zh}/`), one group per screen or vocabulary (enum-valued keys use the SCREAMING_SNAKE values verbatim, e.g. `states.READY`, `callTypes.INBOUND`, `errors.SWITCH_DOWN`). Every call surface badges the call's `callType` so agents instantly see whether the customer called in or was called. Rules: zero hardcoded user-visible strings in components (review); API errors rendered via `errors.<CODE>` with `params` interpolation; dates/numbers/durations via `Intl` with the active locale; flow *content* stays bilingual data (`{en,zh}`) rendered by the Designer's language toggle, independent of UI locale. `web/src/test/locales.test.ts` fails on a missing key.

## 6. Build & embedding

`web/` builds to `web/dist` → `go:embed` in `web/embed.go`, served by `internal/httpapi/spa.go` (SPA fallback, immutable asset caching). Dev: Vite on :5173 proxies `/api` → :8080, so the browser always sees one origin and the session cookie and event stream behave exactly as they do in the embedded build.
