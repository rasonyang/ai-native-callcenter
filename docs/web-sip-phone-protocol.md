# Page ↔ web-sip-phone protocol, version 1

Date: 2026-09-12.

The agent's phone is the [web-sip-phone](https://github.com/rasonyang/web-sip-phone)
Chrome extension, and nobody configures it. This document is the contract
between the SPA served by this platform and that extension: how a page hands
the extension the credentials the platform minted, and how the extension
reports what its registration is doing. The extension lives in its own
repository and is not edited from this one; this file states what the page
sends, what it expects back, and why each requirement exists.

Nothing here is call control. The extension's own `design.md` §20 rules out
page-driven dialling, answering and hangup, and this protocol keeps that rule:
it adds credential provisioning and read-only status, and no message in either
direction starts, answers or ends a call. Call control stays where design
[01 §3](design/01-telephony.md) puts it — FreeSWITCH is the authority and the
platform drives it over ESL (`uuid_phone_event talk|hold`, auto-answer
origination), while the SPA renders what the event stream reports.

## 1. Transport

`window.postMessage`, in the same window and the same origin only.

- The page posts with `targetOrigin = window.location.origin` and never `"*"`.
- Both sides drop a message whose `event.source !== window` or whose
  `event.origin !== window.location.origin`. A credential that may be read by
  a frame the page did not put there is not a credential.
- Every message carries `source` and `protocolVersion: 1`. A receiver ignores
  a message with a `source` it does not know and a `protocolVersion` it does
  not implement, silently — a future version must be able to appear without
  breaking this one.

## 2. Presence marker

The extension's content script sets `document.documentElement.dataset.webSipPhone`
on every site it is allowed to run on. The page reads it to know whether the
extension is installed at all, and watches for it with a `MutationObserver` on
the root element's attributes, because the content script may be injected after
the page's own script has run and a single read at startup would report "not
installed" for an extension that is.

The page also reads the marker's removal. An extension instance that stops
running removes it (R8), and the page then treats the extension as not
detected until a later `hello` is answered. A `hello` the page sends — on
mount, when the marker appears, when the tab becomes visible — that is not
answered within 2 seconds has the same effect. That is one timer per `hello`,
cancelled by its reply, not a poll.

The marker answers *installed*; only a `state` message answers *working*.

### Widget visibility

The extension draws its widget, a headset button docked in the top-right
corner, on every page of an allowed site unless the page declares otherwise.
`web/index.html` declares otherwise:

```html
<meta name="web-sip-phone" content="widget=page" />
```

With it, the widget is hidden from the first frame, appears when the page sends
`hello`, and hides again on `deprovision`. A dialing, ringing, active or held
call always shows it, whatever the page said, so a call is never left without a
way to see or end it (a reload mid-call, an administrator's tab while an agent
tab rings). Only a page with a phone says `hello` (an agent's, `_app.tsx`), so
an administrator, the sign-in page and a signed-out tab show no widget. Signing
out sends `deprovision`, which takes it away.

The declaration needs **web-sip-phone 1.1.1 or later**
([web-sip-phone#26](https://github.com/rasonyang/web-sip-phone/issues/26)). It
must be in the served HTML: the extension reads it once, at injection, and
ignores a tag added by script. An older extension ignores the tag and shows the
widget everywhere, as before, and nothing else changes. An extension updated
from 1.1.0 in place keeps an already-shown widget up until the page sends
`deprovision` or is reloaded. The page never hides or removes the extension's
DOM itself.

## 3. Messages

### Page → extension, `source: "aicc"`

| Type | Fields | Meaning |
|---|---|---|
| `hello` | `nonce` | Is the extension there, and what does it speak. |
| `provision` | `nonce`, `sipDomain`, `wssUrl`, `account`, `a1Hash`, `expiresAt` | Register with these credentials. Replaces whatever the extension held. |
| `deprovision` | — | Forget the provisioned credentials and unregister. |

The five `provision` fields are the response body of `POST /agent/sip-session`,
passed through unchanged: `sipDomain` is the digest realm and the domain of the
address of record, `wssUrl` the WebSocket the phone connects to, `account` the
extension number, `a1Hash` the digest hash it authenticates with, and
`expiresAt` when the platform stops accepting it.

### Extension → page, `source: "web-sip-phone"`

| Type | Fields |
|---|---|
| `hello` | `nonce`, `extensionVersion`, `protocolVersion`, `extensionId` (optional) |
| `state` | `registration`, `account`, `sipDomain`, `credentialSource`, `microphone`, `error`, `provisionStatus` (optional), `registrationFailure` (optional), `sipStatus` (optional) |

`nonce` is echoed from the `hello` that asked, so a page with more than one
outstanding question can tell the answers apart.

`extensionId` is the extension's own `chrome.runtime.id`. It is optional and
recommended: the page deep-links into `chrome-extension://<id>/options.html`
to send an agent to the site list and the microphone permission, and an
unpacked build has an id that no bundle could have carried — it differs per
machine. A page that guesses instead sends the agent to a
`chrome-extension://` origin Chrome blocks outright (`ERR_BLOCKED_BY_CLIENT`,
seen live on 2026-09-12). The page prefers the announced id, falls back to its
build-time `VITE_WEB_SIP_PHONE_ID`, and where neither exists renders no link
at all — it tells the agent to open the options page from
`chrome://extensions` instead, because a dead button teaches them the
instructions are wrong. An id is believed only when it looks like one: 32
letters in `a`-`p`.

| Field | Values |
|---|---|
| `registration` | `UNREGISTERED` \| `REGISTERING` \| `REGISTERED` \| `FAILED` |
| `credentialSource` | `NONE` \| `MANUAL` \| `PROVISIONED` |
| `microphone` | `UNKNOWN` \| `GRANTED` \| `DENIED` |
| `error` | `null` \| `REGISTRATION_FAILED` \| `WSS_LOST` \| `MIC_UNAVAILABLE` \| `MEDIA_FAILED` |
| `provisionStatus` | `ACTIVE` \| `OVERRIDDEN` \| `NONE` (optional) |
| `registrationFailure` | `null` \| `CREDENTIAL_REJECTED` \| `SERVER_REFUSED` \| `NOT_SENT` (optional) |
| `sipStatus` | number \| `null` (optional) |

`account` and `sipDomain` are what the extension is currently registered as, so
a page can tell a registration it provisioned from one left over from a manual
configuration or another agent's session.

`provisionStatus` says what has become of the session the page provisioned,
and is absent on builds older than the field. `ACTIVE` is the held provision
being the one in use. `NONE` is nothing held. `OVERRIDDEN` is a manual account
saved in the extension's Options while a provision is still held: the manual
account is applied, the provisioned one is kept and dormant, and
`credentialSource` reads `MANUAL` with the manual account. **The page must not
provision under `OVERRIDDEN`.** A provision posted then is accepted and not
applied, while the `POST /agent/sip-session` behind it still replaces the
agent's session and flushes, server-side, the registration the manual account
is holding. The SPA shows "Manual override in extension" and links to the
Options page that set it, and offers no Re-provision — an override is undone
where it was made.

`registrationFailure` and `sipStatus` come from web-sip-phone 1.2.1 and later,
and are absent on older builds. `registrationFailure` is `null` when the phone
is not reporting a refused registration, and non-null only while `error` is
`REGISTRATION_FAILED`:

- `CREDENTIAL_REJECTED` is a final 401/403/407 on a REGISTER that carried the
  phone's credential. It is the one cause that may mean a new credential is
  needed.
- `SERVER_REFUSED` is any other final refusal (a 503, another 4xx/5xx/6xx).
  It is not a credential problem; a new credential would be refused the same
  way.
- `NOT_SENT` is no response at all: the server could not be reached.

`sipStatus` is the SIP status of the rejected REGISTER, or `null` when no
response arrived. The phone clears `registrationFailure` when it is handed a
different credential or a REGISTER is accepted, and retries a rejected
credential at growing intervals (30 s, 2 min, 5 min, then every 10 minutes);
it sends `state` only when the state changed, so the same failure is reported
once. A page reads an unknown value of either field as absent.

## 4. The sequence

1. A person signs in to the SPA.
2. The SPA posts `hello` and reads the extension's `state`. It does not mint a
   session at sign-in: the extension keeps provisioned credentials in
   `chrome.storage.session` across reloads, and replacing a live session
   flushes the registration it held, which drops a READY agent to
   `NOT_READY`/`DEVICE_LOST` before a new credential registers. The same is
   true of a page load and of the hello handshake, which is repeated on every
   tab switch.
3. When the phone's `state` says it holds nothing usable — `credentialSource:
   NONE`, a manually configured account, a provisioned credential for another
   extension, or one from another deployment's SIP domain — the SPA calls
   `POST /agent/sip-session` once for that condition. The platform generates a
   password for that agent's extension, stores
   `md5(account:sipDomain:password)`, discards the plaintext, replaces any
   session the agent already had and flushes the registration that one was
   holding. It then posts `provision` with the response. The agent's Retry
   also calls this operation whenever they ask.
4. The extension registers over `wssUrl` and posts `state` with
   `registration: REGISTERED`, `credentialSource: PROVISIONED` and
   `registrationFailure: null`.
5. FreeSWITCH emits `sofia::register`. The platform sets `isDeviceRegistered`
   and `deviceAccount` for the agent, and the change reaches every subscriber
   as an `AGENT_*` event (`SseAgentPresencePayload`).
6. The phone chip in the softphone bar shows ready, and `POST /agent/ready` is
   now something the platform will accept.

### A rejected credential

When the phone reports `state` with `registrationFailure:
"CREDENTIAL_REJECTED"` for a provisioned credential at this agent's own
extension and SIP domain, the page sends `GET /agent/sip-session`, once for
that occasion, to learn whether the server still holds a live session for the
agent. The read answers with the extension and expiry and never with a
credential. What the page does with the answer:

- `404 NOT_FOUND` — the server holds no live session (none was issued, it was
  revoked or it expired; an expired row counts as none before the sweeper
  removes it, and a deployment that issues no phone credentials answers 404
  too). The page calls `POST /agent/sip-session` and posts `provision`, once,
  without a click. After one automatic provision the page makes no second
  automatic one until the phone reports `registration: "REGISTERED"` for this
  account, so repeated rejections do not loop.
- `200` — the server still holds a live session. Another browser has taken
  the phone, or a new session would not cure what happened. The page does
  nothing; the chip keeps its Retry, which provisions as it does today, and
  the agent decides.
- `401` — nothing here: the page's existing handling of an ended web session
  applies.
- Any other failure of the read — nothing.

An older phone that sends no `registrationFailure` is not read at all for a
failed own credential; its Retry remains the way to recover.

The page never acts on `SERVER_REFUSED` or `NOT_SENT`: they are not credential
problems, and the phone retries them itself with growing delays. A manual
override (`provisionStatus: OVERRIDDEN`) and a signed-out page do not read or
provision either. The agent's Retry is never limited by the one-automatic-
provision rule and never sends the read.

`DELETE /agent/sip-session` reverses it: the credentials stop being accepted,
the registration is flushed from the switch, and the page posts `deprovision`.

Signing out of the page does the same, with presence first. `POST /auth/logout`
signs the agent out of presence, then revokes the SIP session and flushes the
registration, then ends the web session. An agent on a call is refused with
`409 AGENT_ON_CALL` before any of it: the credentials, the registration and the
web session stay, and the page posts no `deprovision`. The order is not cosmetic: the flush
makes the switch emit `sofia::unregister`, and an agent who is READY when their
phone disappears is moved to `NOT_READY` with reason `DEVICE_LOST` — the right
story for a phone that died, and a misleading one for a person who pressed Sign
out. Ending presence first leaves that unregister with nobody READY to report
on. An agent who was already signed out of presence is in the state this asks
for, and the phone is revoked just the same.

Two failures are ordinary and both are visible. A registration lost while the
agent is READY moves them to `NOT_READY` with reason `DEVICE_LOST`, because an
agent with no phone cannot be sent a call — and the same registration coming
back puts them straight back to READY, since `DEVICE_LOST` is the platform's
own reason to withdraw and no reason the agent or a supervisor chose is touched. A second login for the same agent
elsewhere issues a new session, which displaces this one — the read answers
200, the page leaves the phone alone, and the page says "phone moved to another
browser" with Retry rather than showing a registration that is quietly no
longer valid.

## 5. Security properties

- **The plaintext password never leaves the server, and is never stored.** It
  is generated, hashed into `a1Hash` and discarded inside the one request; no
  response, log or table holds it.
- **The hash is bound to the realm.** `a1Hash = md5(account:sipDomain:password)`
  is only usable against a challenge for `sipDomain`. The internal profile
  challenges with `challenge-realm=auto_from`, so the realm is exactly the
  domain the phone puts in its `From` header, which is the `sipDomain` it was
  issued.
- **It expires with the person.** `expiresAt` is the web session's expiry, so
  the phone is signed in for as long as the agent is and not a minute longer.
- **One active session per agent.** Issuing a session replaces the previous one
  and flushes its registration (`sofia profile <profile> flush_inbound_reg <account>@<domain>`), so
  a credential handed to a browser that is no longer in use stops working the
  moment a new one is issued.
- **The credential stays in the browser that was given it.** Same-window,
  same-origin `postMessage` is the only path; nothing is written to
  `localStorage`, a URL or a request to a third party.
- **The session credential takes precedence over the static one.** The switch
  is offered one credential per extension: an active session's a1-hash where
  there is one, and `extensions.password` (readable through
  `GET /extensions/{extensionId}/password`) where there is not. So a phone
  configured by hand still registers when nobody is signed in, and stops being
  the credential in use the moment somebody is.

## 6. What the extension has to do, and why

| # | Requirement | Why |
|---|---|---|
| R1 | The content script sets the presence marker and answers `hello` on **every** site it is allowed to run on. | A page cannot detect an extension that only answers on some of them; a silent site is indistinguishable from a missing extension, and the onboarding card would tell a person to install what they already have. |
| R2 | `state` is sent once after `hello` and again on **every** change. | The page holds no timer and polls nothing. A state that is only sent on request means a chip that is right when the page loads and wrong for the rest of the shift. |
| R3 | `options.html` is a `web_accessible_resource`, together with the deep links `?site=<hostname>` — the Allow Sites section, pre-filled with that hostname — and `#microphone`, the microphone test. | Without it a page cannot link to the extension's own options at all, and the onboarding card's two remaining steps ("allow this site", "allow the microphone") become instructions to go and find a settings page. |
| R4 | A stable extension ID: a `key` in the manifest, or a Web Store listing. | The ID is part of every `chrome-extension://` deep link. Done 2026-09-12: the manifest carries the Web Store public key, so the store copy and an unpacked build share the id `dkhaojcfjdcdpldokeokajkmambkbacp`, which is the SPA's build constant; `VITE_WEB_SIP_PHONE_ID` overrides it for a differently keyed build. Chrome refuses to run the store copy and an unpacked copy side by side. |
| R5 | Provisioned credentials are not persisted beyond the session, and `PROVISIONED` wins over `MANUAL`. | The credential is session-bound by design (§5); an extension that wrote it to disk would outlive the expiry it was given. Preferring the provisioned one means an agent who once typed credentials in by hand still gets the phone the platform issued, without being asked to clear anything. The exception is deliberate and is reported: saving a manual account in Options while a provision is held applies the manual one and reports `provisionStatus: OVERRIDDEN`, which is how the page knows to leave it alone rather than mint over it. |
| R6 | Registration uses the a1-hash against realm `sipDomain`, taking the realm from what was provisioned rather than deriving it from the WebSocket URL. | The WebSocket host and the SIP domain are the same value in the default deployment and different ones behind a proxy; the hash only verifies against the realm it was computed for. |
| R7 | No call control arrives over this channel, and none is accepted. | The extension's `design.md` §20. Answer, hangup and hold stay the platform's, driven over ESL, and a page that could dial would be a second authority over the same phone. |
| R8 | The extension injects its content script into already-open allowed tabs after a site is allowed or the extension is installed or updated, and an invalidated instance (an update, a reload, a disable) removes its presence marker and its host element. | Chrome runs a content script only in pages loaded after the fact, so without it the onboarding card could only be completed by reloading the page. The page watches the marker (§2): it appearing makes the page say `hello`, and it disappearing — or a `hello` unanswered within 2 seconds — takes the extension back to not detected, so steps 1 and 2 tick and untick without a refresh. An invalidated instance that leaves its marker behind is only noticed on the next unanswered `hello`, and one that leaves its host behind leaves a dead widget on the page. Until every installed build does this, the card keeps a Reload button on both steps. |
| R9 | A page carrying `<meta name="web-sip-phone" content="widget=page">` gets the widget only after its `hello`, until its `deprovision`, and whenever a call is dialing, ringing, active or held (1.1.1 and later, §2). | Without it, an administrator with no phone and the sign-in page show a "Not connected / Not configured" card that reads as a broken phone. The page cannot fix this itself: it does not know its role when the content script injects, and hiding the extension's element would be a workaround for the extension's defect. |
| R10 | A page that Chrome prerendered keeps its content script, presence marker and widget once it is activated. While `document.prerendering` is true the extension answers `hello` itself and asks the service worker nothing until `prerenderingchange`. A `provision` or `deprovision` posted meanwhile is held, latest wins, and sent once on activation; the page never resends it (1.1.2 and later, [web-sip-phone#30](https://github.com/rasonyang/web-sip-phone/issues/30)). | Chrome prerenders a URL typed into the omnibox before Enter is pressed, and the page says `hello` while still invisible. Up to 1.1.1 the worker answered a prerendered sender with a decline, which the content script read as "site no longer allowed": it removed the marker and detached for good, so the activated page read the extension as absent and kept the setup card up with step 2 unticked until a reload. The page has no part in the fix: it only mints on a `state` that says the phone holds nothing usable (§4), so a prerendered page flushes no registration the agent is holding. Verified on the real cockpit with omnibox prerender (`activationStart` > 0) on 1.1.2. |

## 7. Versioning

`protocolVersion` is `1`. A change that adds a message type or an optional
field keeps the version; a change to the meaning of an existing field or the
removal of one raises it. Both sides ignore what they do not recognise, so an
extension speaking version 1 and a page speaking version 2 degrade to nothing
happening rather than to a half-provisioned phone.

## See also

- [design/01-telephony.md](design/01-telephony.md) §3 and §5 — the registration
  path and the Lua directory handler that serves the a1-hash.
- [design/05-frontend.md](design/05-frontend.md) §4 — the softphone bar and the
  onboarding card.
- [../deploy/README.md](../deploy/README.md) — what an operator does.
- [../deploy/chrome-policy.md](../deploy/chrome-policy.md) — the Chrome policy
  path for a managed fleet.
