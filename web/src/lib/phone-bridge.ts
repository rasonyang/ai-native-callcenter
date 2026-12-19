import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react'

import { ApiError, agentApi, type ErrorCode, type SipSession } from './api'

/**
 * The page's half of the conversation with the web-sip-phone extension.
 *
 * The extension owns the microphone and the SIP registration; this page owns
 * the session that entitles the agent to one. The two meet over
 * `window.postMessage` on this origin only: the content script runs in the
 * page's own window, so there is no other window to address and no reason to
 * widen the target beyond it.
 *
 * Credentials pass through `provision()` and are gone the moment the message
 * leaves. They are never held in React state, in a query cache, in storage or
 * in a log — a1Hash is a registration password, and a page that keeps one has
 * turned a session-scoped secret into a durable one.
 */

/** Bumped only for a change the extension and the page cannot both survive. */
export const PHONE_PROTOCOL_VERSION = 1

/** Who each side says it is; a message from anyone else is not ours. */
const PAGE_SOURCE = 'aicc'
const EXTENSION_SOURCE = 'web-sip-phone'

/**
 * The published extension id. The extension's manifest carries the Web Store
 * public key, so this id is the same for the store copy and an unpacked build
 * of the same source. A deployment running a differently keyed build sets
 * `VITE_WEB_SIP_PHONE_ID` at build time.
 *
 * Neither is the first answer. An extension that has said hello announces its
 * own `chrome.runtime.id`, and that is the one a link is built from: an
 * unpacked build has an id nobody could have put in the bundle, and a page
 * that guessed instead sent the agent to
 * `chrome-extension://replace_with_web_store_id/…`, which Chrome blocks
 * outright (seen live).
 */
export const WEB_SIP_PHONE_EXTENSION_ID = 'dkhaojcfjdcdpldokeokajkmambkbacp'

/** A Chrome extension id: 32 letters from the first half of the alphabet. */
const EXTENSION_ID_PATTERN = /^[a-p]{32}$/

/**
 * The id this build addresses when nothing has announced one: the build-time
 * override if it looks like an id, else the published id. Null only if
 * neither does, which a shipped build cannot produce.
 */
function configuredExtensionId(): string | null {
  const configured = import.meta.env.VITE_WEB_SIP_PHONE_ID
  if (configured && EXTENSION_ID_PATTERN.test(configured)) return configured
  return EXTENSION_ID_PATTERN.test(WEB_SIP_PHONE_EXTENSION_ID) ? WEB_SIP_PHONE_EXTENSION_ID : null
}

/**
 * Whether the extension is installed, whether or not this site is allowed.
 *
 * The hello handshake cannot say: a content script only runs on a site its
 * owner allowed, so an installed extension that has not been given this site
 * is as silent as none at all. The manifest exposes `options.html` to web
 * pages (web_accessible_resources, extension 1.0.8 and later), and a fetch of
 * it succeeds only when that extension is installed and enabled — a missing
 * one fails the request outright. The response is opaque and never read.
 *
 * Only the id this build is configured with can be probed: nothing has
 * announced another, because nothing is allowed to speak yet. A differently
 * keyed build, or an extension older than the manifest entry, answers false
 * here, which means "not known", not "not installed".
 *
 * Fails closed: no fetch, no id, a blocked or failed request, or an abort is
 * all false.
 */
export async function probeExtensionInstalled(signal?: AbortSignal): Promise<boolean> {
  const id = configuredExtensionId()
  if (!id || typeof fetch !== 'function') return false
  try {
    await fetch(`chrome-extension://${id}/options.html`, {
      mode: 'no-cors',
      cache: 'no-store',
      signal,
    })
    return true
  } catch {
    return false
  }
}

/**
 * The probe, kept current. It runs once on mount, watched or not, so a card
 * that opens a moment later opens with its answer already in hand rather than
 * changing under the agent's eyes. While `isWatching`, it runs again when
 * watching starts and whenever the agent comes back to the tab, because
 * installing happens in another one and the card promises not to ask for a
 * refresh. A newer probe supersedes an older one still in flight; leaving
 * unmounts cancel it. Nothing polls.
 */
export function useExtensionInstalled(isWatching = true): boolean {
  const [isInstalled, setInstalled] = useState(false)
  /** A probe has answered since mount; until one has, the first is still owed. */
  const hasAnswered = useRef(false)
  useEffect(() => {
    if (!isWatching && hasAnswered.current) return
    let controller: AbortController | null = null
    const run = () => {
      controller?.abort()
      const mine = new AbortController()
      controller = mine
      void probeExtensionInstalled(mine.signal).then((found) => {
        if (mine.signal.aborted) return
        hasAnswered.current = true
        setInstalled(found)
      })
    }
    run()
    if (!isWatching) return () => controller?.abort()
    const onVisible = () => {
      if (document.visibilityState === 'visible') run()
    }
    window.addEventListener('focus', run)
    document.addEventListener('visibilitychange', onVisible)
    return () => {
      controller?.abort()
      window.removeEventListener('focus', run)
      document.removeEventListener('visibilitychange', onVisible)
    }
  }, [isWatching])
  return isInstalled
}

/**
 * The id to address the extension by: what it announced about itself first,
 * what this build was told second, and nothing at all if neither exists. A
 * link that cannot be built is not rendered — a dead one teaches the agent
 * that the instructions are wrong.
 */
export function extensionIdFor(announced: string | null): string | null {
  return announced ?? configuredExtensionId()
}

/**
 * Where an agent installs it. This link exists for the case where nothing has
 * answered, so it can only ever use the build-time id.
 */
export function webStoreUrl(): string | null {
  const id = configuredExtensionId()
  return id ? `https://chromewebstore.google.com/detail/${id}` : null
}

/**
 * The extension's own options page.
 *
 * `site` opens the site list, which is what decides whether a content script
 * runs on this deployment at all; `microphone` opens the permission it holds
 * on the agent's behalf; `account` opens the manual account, which is where a
 * manual override is undone.
 */
export function optionsUrl(
  section: 'site' | 'microphone' | 'account',
  announced: string | null,
): string | null {
  const id = extensionIdFor(announced)
  if (!id) return null
  if (section === 'site') {
    return `chrome-extension://${id}/options.html?site=${window.location.hostname}`
  }
  return `chrome-extension://${id}/options.html#${section}`
}

/**
 * The marker a content script writes on the document. It proves an extension
 * injected something here; it does not prove which version, or that it is
 * listening yet — the hello handshake is what answers that.
 */
export const PRESENCE_MARKER = 'webSipPhone'

/** The marker as an attribute name, for observing it on the root element. */
const PRESENCE_ATTRIBUTE = 'data-web-sip-phone'

/**
 * How long a hello may go unanswered before it is asked again. A live content
 * script answers within the same task; the margin is for a busy tab, not for
 * a slow extension.
 */
export const HELLO_TIMEOUT_MS = 2000

/**
 * How many times one question is asked before silence is taken for an answer.
 *
 * A single miss is not proof of absence. A tab that has just woken from a
 * machine asleep runs its timers late and its listeners later, and latching
 * "no extension" on the first miss told an agent whose phone was registered
 * the whole time to go and install it. Removing the marker is no shortcut
 * either: an update that replaces the extension removes the old marker and
 * writes a new one a task later, and a page that dropped to "not installed"
 * in between put the whole setup wizard in front of an agent whose phone was
 * fine (issue #187). A removed marker starts a fresh run of hellos instead.
 */
export const HELLO_ATTEMPTS = 3

/**
 * How long the first hello of a page no content script has marked may go
 * unanswered before it is taken for absent, counted from the moment the
 * document has loaded and one more task has run.
 *
 * The extension's content script is injected at `document_idle`, which Chrome
 * reaches no later than just after `load`, and it writes its marker
 * synchronously as it is injected. So a page still unmarked by then has no
 * content script on it, and waiting out a whole run of hellos to confirm that
 * kept an agent without the extension looking at a working-looking cockpit for
 * six seconds (issue #292). The run's own reasons — a busy tab, a tab woken
 * from sleep — are reasons about a content script that is there, and a marked
 * page still gets the whole run. A guess that is wrong corrects itself: the
 * marker landing later turns the silence back into a question.
 */
export const FIRST_HELLO_TIMEOUT_MS = 500

/**
 * How often an extension that is not answering is asked again. Nothing else
 * would: a content script that comes back by itself (an allowed site, a
 * worker that woke, a reinjection that wrote no marker this page could see)
 * says nothing unprompted until it is asked, and the setup card promises not
 * to need a refresh. It is slow on purpose, and longer than a whole run of
 * hellos so two never overlap; it stops the moment the extension answers.
 */
export const HELLO_RECHECK_MS = 10000

/** Whether a content script has left its marker on this document right now. */
function hasPresenceMarker(): boolean {
  return document.documentElement.dataset[PRESENCE_MARKER] !== undefined
}

export type PhoneRegistration = 'UNREGISTERED' | 'REGISTERING' | 'REGISTERED' | 'FAILED'

/** Where the phone's credentials came from: nowhere, a person, or this page. */
export type CredentialSource = 'NONE' | 'MANUAL' | 'PROVISIONED'

export type MicrophonePermission = 'UNKNOWN' | 'GRANTED' | 'DENIED'

export type PhoneErrorCode = 'REGISTRATION_FAILED' | 'WSS_LOST' | 'MIC_UNAVAILABLE' | 'MEDIA_FAILED'

/**
 * What has become of the session this page provisioned.
 *
 * `ACTIVE` is the ordinary case, the held provision being the one in use.
 * `OVERRIDDEN` is a manual account saved in the extension's Options while a
 * provisioned session is still held: the manual one is applied and ours is
 * kept but dormant. `NONE` is nothing held at all.
 *
 * Absent on builds older than this field, which is why every reading of it
 * has to work with `undefined`.
 */
export type ProvisionStatus = 'ACTIVE' | 'OVERRIDDEN' | 'NONE'

const PROVISION_STATUSES: ProvisionStatus[] = ['ACTIVE', 'OVERRIDDEN', 'NONE']

/** The field as reported, or undefined for an older build or a value we do
 *  not know. An unreadable status is the same as no status. */
function readProvisionStatus(value: unknown): ProvisionStatus | undefined {
  return PROVISION_STATUSES.find((status) => status === value)
}

/**
 * Why the phone's last REGISTER failed, when it says the cause: the server
 * refused the credential, the server refused for some other reason, or the
 * request never left. `null` is no failure, and absent on an older build.
 */
export type RegistrationFailure = 'CREDENTIAL_REJECTED' | 'SERVER_REFUSED' | 'NOT_SENT'

const REGISTRATION_FAILURES: RegistrationFailure[] = [
  'CREDENTIAL_REJECTED',
  'SERVER_REFUSED',
  'NOT_SENT',
]

/** The failure cause as reported, `null` when there is none, or undefined
 *  for an older build or a value we do not know. An unreadable value is the
 *  same as no value. */
function readRegistrationFailure(value: unknown): RegistrationFailure | null | undefined {
  if (value === null) return null
  return REGISTRATION_FAILURES.find((failure) => failure === value)
}

/** The SIP status of a rejected REGISTER, `null` when none arrived, or
 *  undefined for an older build or a value we do not know. */
function readSipStatus(value: unknown): number | null | undefined {
  if (value === null) return null
  return typeof value === 'number' ? value : undefined
}

/** Everything the extension reports about itself, in one message. */
export interface ExtensionState {
  registration: PhoneRegistration
  account: string | null
  sipDomain: string | null
  credentialSource: CredentialSource
  microphone: MicrophonePermission
  error: PhoneErrorCode | null
  /** Absent on an extension older than the field; see `ProvisionStatus`. */
  provisionStatus?: ProvisionStatus
  /**
   * Why the phone's registration failed, or null when there is none. Absent
   * on builds older than web-sip-phone 1.2.1; only CREDENTIAL_REJECTED says
   * the server refused the credential.
   */
  registrationFailure?: RegistrationFailure | null
  /** The SIP status of a rejected REGISTER; absent on an older extension. */
  sipStatus?: number | null
}

/**
 * What this page knows about the extension, in four honest readings.
 *
 * `UNKNOWN` is no answer yet and no run of hellos exhausted: the first
 * question is still in the air, or the agent has only just signed in. It
 * proves nothing either way, so nothing may be told to the agent on it.
 *
 * `PRESENT` is an answer: a hello reply carrying one of our own nonces, or a
 * state the extension reported. It stays until a whole run of hellos has gone
 * unanswered — a marker removed, or a tab coming back, only starts a new run.
 *
 * `LOST` and `ABSENT` are both a run exhausted, told apart by the marker (a
 * page nothing has marked by the time it has loaded is given a short first
 * run instead: `FIRST_HELLO_TIMEOUT_MS`). With the marker on the document a
 * content script is there and not answering: it is still installed, still
 * holding the registration in its own worker, and out of reach of this page
 * (its context was invalidated or its worker is asleep). Telling the agent to
 * install it would be a lie; the honest instruction is to reload. Without the
 * marker there is nothing to reload into, however it got that way: the answer
 * is to install or to allow the site.
 */
export type ExtensionPresence = 'UNKNOWN' | 'PRESENT' | 'LOST' | 'ABSENT'

export interface PhoneBridge {
  /** See `ExtensionPresence`; `detected` and `isLost` are readings of it. */
  presence: ExtensionPresence
  /** The extension is answering: `presence` is `PRESENT`. */
  detected: boolean
  /** A content script has marked this page and is not answering: `presence` is `LOST`. */
  isLost: boolean
  extensionVersion: string | null
  /** The id the extension announced for itself, if it announced one. */
  extensionId: string | null
  /** The last state the extension reported, or null while it has said nothing. */
  state: ExtensionState | null
  sendHello: () => void
  provision: (credentials: SipSession) => void
  deprovision: () => void
  /** Mints a fresh session and hands it over again, after a refusal or a move. */
  reprovision: () => void
  /** The server's refusal of the last attempt to mint a session, if any. */
  provisionErrorCode: ErrorCode | null
  /**
   * The setup card. The platform opens it while setup is incomplete; this is
   * the agent asking for it themselves, which is the only case they may also
   * close it.
   */
  isOnboardingForced: boolean
  openOnboarding: () => void
  closeOnboarding: () => void
}

/**
 * Outside the provider the bridge is inert rather than absent: a screen that
 * does not belong to an agent still renders the components that ask for it,
 * and signing out must not depend on a phone being there.
 */
const INERT: PhoneBridge = {
  presence: 'UNKNOWN',
  detected: false,
  isLost: false,
  extensionVersion: null,
  extensionId: null,
  state: null,
  sendHello: () => {},
  provision: () => {},
  deprovision: () => {},
  reprovision: () => {},
  provisionErrorCode: null,
  isOnboardingForced: false,
  openOnboarding: () => {},
  closeOnboarding: () => {},
}

const PhoneBridgeContext = createContext<PhoneBridge | null>(null)

export const PhoneBridgeProvider = PhoneBridgeContext.Provider

export function usePhoneBridge(): PhoneBridge {
  return useContext(PhoneBridgeContext) ?? INERT
}

function newNonce(): string {
  return globalThis.crypto?.randomUUID?.() ?? `n${Math.random().toString(36).slice(2)}`
}

/** The shape of an extension message we are willing to read. */
type ExtensionMessage =
  | {
      type: 'hello'
      nonce: string
      extensionVersion: string
      protocolVersion: number
      /** Its own `chrome.runtime.id`, so the page can link into its options. */
      extensionId?: string
    }
  | ({ type: 'state' } & ExtensionState)

function readExtensionMessage(event: MessageEvent): ExtensionMessage | null {
  // Same window, same origin, our protocol, their name. A page-scripted
  // message from anywhere else is not the extension, whatever it claims.
  if (event.source !== window) return null
  if (event.origin !== window.location.origin) return null
  const data = event.data as Partial<ExtensionMessage> & {
    source?: unknown
    protocolVersion?: unknown
  }
  if (!data || typeof data !== 'object') return null
  if (data.source !== EXTENSION_SOURCE) return null
  if (data.protocolVersion !== PHONE_PROTOCOL_VERSION) return null
  if (data.type !== 'hello' && data.type !== 'state') return null
  return data as ExtensionMessage
}

/**
 * The bridge itself, computed once below the session gate.
 *
 * `enabled` is the phone test: only an account with an agent identity has a
 * phone to provision, and only its session can mint one. That is decided by
 * presence (an account without an identity gets a 403), never by role: a
 * supervisor with an identity has a phone too, to listen in on. `myExtension`
 * is the number that account is bound to, which is what decides whether the
 * account the phone reports is theirs. `mySipDomain` is this deployment's SIP
 * domain, which decides whether a credential for that account was issued by
 * *this* deployment or by another one the same browser has visited.
 *
 * The bridge also deprovisions when it stops having a phone: when `enabled`
 * goes from true to false, and when the page that holds it unmounts while
 * enabled. A session can end without anyone pressing sign out (it expires,
 * an administrator revokes it), and an extension whose widget is controlled
 * by the page would otherwise leave it on screen for a user who is gone.
 * A full page reload runs no cleanup and so sends nothing; the reloaded page
 * asks again.
 */
export function usePhoneBridgeValue(
  enabled: boolean,
  myExtension?: string,
  mySipDomain?: string,
): PhoneBridge {
  /**
   * What the hellos have established. `SILENT` is a run gone unanswered to its
   * last attempt, or an unmarked page's first hello gone unanswered past its
   * short deadline (`FIRST_HELLO_TIMEOUT_MS`); whether that reads as lost or
   * absent is the marker's to say, at any moment, not a verdict frozen when
   * the run ended.
   */
  const [answer, setAnswer] = useState<'UNKNOWN' | 'PRESENT' | 'SILENT'>('UNKNOWN')
  /** The marker is on the document; read at mount, then kept by the observer. */
  const [isMarked, setMarked] = useState(hasPresenceMarker)
  const [extensionVersion, setExtensionVersion] = useState<string | null>(null)
  const [extensionId, setExtensionId] = useState<string | null>(null)
  const [state, setState] = useState<ExtensionState | null>(null)
  const [isOnboardingForced, setOnboardingForced] = useState(false)
  const nonces = useRef(new Set<string>())
  /** The outstanding question's clock: it ticks once per unanswered hello. */
  const helloTimer = useRef<ReturnType<typeof setInterval> | null>(null)
  /**
   * The extension has been told to drop the phone, and this bridge has not
   * been enabled again since. Nothing may bring the widget back until it is:
   * a hello shows the widget, and signing out leaves the bridge enabled for
   * the length of the logout request.
   */
  const isDeprovisioned = useRef(false)
  /** Whether the bridge has had a phone since it was last stopped. */
  const wasEnabled = useRef(false)
  const stopTimer = useRef<ReturnType<typeof setTimeout> | null>(null)

  /** Cancels the pending first verdict, if one is; see `FIRST_HELLO_TIMEOUT_MS`. */
  const cancelFirstVerdict = useRef<(() => void) | null>(null)

  const clearHelloTimer = useCallback(() => {
    if (helloTimer.current === null) return
    clearInterval(helloTimer.current)
    helloTimer.current = null
  }, [])

  const clearFirstVerdict = useCallback(() => {
    cancelFirstVerdict.current?.()
    cancelFirstVerdict.current = null
  }, [])

  /**
   * The extension has spoken — a hello reply or a state, either is proof it
   * is listening. Whatever question was outstanding has been answered.
   */
  const noteAnswered = useCallback(() => {
    clearHelloTimer()
    clearFirstVerdict()
    setAnswer('PRESENT')
  }, [clearHelloTimer, clearFirstVerdict])

  const post = useCallback((message: Record<string, unknown>) => {
    window.postMessage(
      { source: PAGE_SOURCE, protocolVersion: PHONE_PROTOCOL_VERSION, ...message },
      window.location.origin,
    )
  }, [])

  const sendHello = useCallback(() => {
    if (isDeprovisioned.current) return
    const ask = () => {
      if (isDeprovisioned.current) return
      const nonce = newNonce()
      nonces.current.add(nonce)
      post({ type: 'hello', nonce })
    }
    // An extension that was answering and has stopped — disabled, removed,
    // or invalidated by an update that left its old marker behind — says
    // nothing at all, so silence past the last attempt is the answer. Each
    // call restarts the run: it is the latest question that is waiting. What
    // the page believed before the run stays believed until the run ends.
    clearHelloTimer()
    let attemptsLeft = HELLO_ATTEMPTS - 1
    helloTimer.current = setInterval(() => {
      if (attemptsLeft > 0) {
        attemptsLeft -= 1
        ask()
        return
      }
      clearHelloTimer()
      // Whether silence means "lost" or "absent" is the marker's to say, not
      // this timer's: see `ExtensionPresence`.
      setAnswer('SILENT')
    }, HELLO_TIMEOUT_MS)
    ask()
  }, [post, clearHelloTimer])

  /**
   * The first run's early verdict, for a page no content script has marked.
   *
   * It runs beside the ordinary run rather than instead of it, and can only
   * end that run sooner: once the document has loaded and one more task has
   * passed, a page still unmarked asks once more, and silence for
   * `FIRST_HELLO_TIMEOUT_MS` after that is the answer. The deadline is fixed
   * when it is set. A focus or a tab coming back in the meantime restarts the
   * ordinary run, as it always does, and moves nothing here — clicking into
   * the window during load used to push the card back by a whole run.
   *
   * Anything that settles the question first cancels it: an answer, the
   * marker landing (the run that starts then is the ordinary one), signing
   * out or unmounting.
   */
  const awaitFirstVerdict = useCallback(() => {
    clearFirstVerdict()
    let timer: ReturnType<typeof setTimeout> | null = null
    const conclude = () => {
      cancelFirstVerdict.current = null
      // A marker written earlier in this task has not reached the observer.
      if (hasPresenceMarker()) return
      clearHelloTimer()
      setAnswer('SILENT')
    }
    const probe = () => {
      timer = null
      // A content script that is here has marked the page by now, and the
      // observer has already asked it.
      if (hasPresenceMarker()) {
        cancelFirstVerdict.current = null
        return
      }
      sendHello()
      timer = setTimeout(conclude, FIRST_HELLO_TIMEOUT_MS)
    }
    // One task after `load`: Chrome injects `document_idle` scripts no later
    // than just after it, so the task is what lets one that is due land.
    const onLoad = () => {
      window.removeEventListener('load', onLoad)
      timer = setTimeout(probe, 0)
    }
    if (document.readyState === 'complete') {
      timer = setTimeout(probe, 0)
    } else {
      window.addEventListener('load', onLoad)
    }
    cancelFirstVerdict.current = () => {
      window.removeEventListener('load', onLoad)
      if (timer !== null) clearTimeout(timer)
    }
  }, [sendHello, clearHelloTimer, clearFirstVerdict])

  const provision = useCallback(
    (credentials: SipSession) => {
      if (isDeprovisioned.current) return
      // Posted and dropped. Nothing above this line remembers the hash.
      post({ type: 'provision', nonce: newNonce(), ...credentials })
    },
    [post],
  )

  const deprovision = useCallback(() => {
    isDeprovisioned.current = true
    clearHelloTimer()
    clearFirstVerdict()
    post({ type: 'deprovision' })
  }, [post, clearHelloTimer, clearFirstVerdict])

  /**
   * The bridge no longer has a phone. Once per stop: an explicit
   * `deprovision()` (signing out) has already said it.
   */
  const stop = useCallback(() => {
    if (stopTimer.current !== null) {
      clearTimeout(stopTimer.current)
      stopTimer.current = null
    }
    if (!wasEnabled.current) return
    wasEnabled.current = false
    if (isDeprovisioned.current) return
    deprovision()
  }, [deprovision])

  useEffect(() => {
    if (!enabled) {
      stop()
      return
    }
    // Enabled again: a new sign-in may talk to the extension. Cancelling the
    // pending stop is what keeps StrictMode's simulated unmount, which runs
    // this cleanup and then the effect again on the same instance, from
    // deprovisioning a bridge that never went anywhere.
    if (stopTimer.current !== null) {
      clearTimeout(stopTimer.current)
      stopTimer.current = null
    }
    if (!wasEnabled.current) isDeprovisioned.current = false
    wasEnabled.current = true
    return () => {
      // Runs when `enabled` flips (the effect above then stops it at once)
      // and when the page unmounts, where there is no later render to ask.
      // Deferred, so a remount in the same tick finds the stop cancelled.
      stopTimer.current = setTimeout(stop, 0)
    }
  }, [enabled, stop])

  useEffect(() => {
    const onMessage = (event: MessageEvent) => {
      const message = readExtensionMessage(event)
      if (!message) return
      if (message.type === 'hello') {
        // A reply to a hello we sent, and to no other page's.
        if (!nonces.current.has(message.nonce)) return
        nonces.current.delete(message.nonce)
        // A hello answers "is it there", and nothing else. It is sent again
        // on every tab switch and every late injection, so anything that
        // hangs off it happens on every tab switch too — and minting a
        // session flushes the registration the last one was holding.
        noteAnswered()
        setExtensionVersion(message.extensionVersion)
        // Optional, and only believed when it looks like an id at all. An
        // older extension announces none and the build-time id answers for it.
        if (message.extensionId && EXTENSION_ID_PATTERN.test(message.extensionId)) {
          setExtensionId(message.extensionId)
        }
        return
      }
      // A state is an extension talking, so it proves presence exactly as a
      // hello reply does — and it is the one message that keeps arriving
      // unprompted. A page that only believed replies could watch the phone
      // report a live registration while telling the agent there was no
      // extension at all.
      noteAnswered()
      // Only the state's own fields: the envelope is how the message got
      // here, not something a consumer should be able to read back off it.
      setState({
        registration: message.registration,
        account: message.account,
        sipDomain: message.sipDomain,
        credentialSource: message.credentialSource,
        microphone: message.microphone,
        error: message.error,
        provisionStatus: readProvisionStatus(message.provisionStatus),
        registrationFailure: readRegistrationFailure(message.registrationFailure),
        sipStatus: readSipStatus(message.sipStatus),
      })
    }
    window.addEventListener('message', onMessage)
    return () => {
      window.removeEventListener('message', onMessage)
      clearHelloTimer()
    }
  }, [clearHelloTimer, noteAnswered])

  useEffect(() => {
    if (!enabled) {
      // Signing out forgets what was learned: the next sign-in starts from
      // not knowing, not from the last agent's answer.
      clearHelloTimer()
      setAnswer('UNKNOWN')
      return
    }
    // Read afresh: the marker may have landed between the first render and
    // this effect, before the observer below existed to hear it.
    const isMarkedNow = hasPresenceMarker()
    setMarked(isMarkedNow)
    sendHello()
    // The first run after signing in is the only one that may conclude early,
    // and only on a page nothing has marked: a marked page is a content
    // script that may be busy or just woken, and gets the whole run.
    if (!isMarkedNow) awaitFirstVerdict()

    // The content script may be injected after this page mounted — a fresh
    // install, a site allowed while the tab was open, or an update that
    // re-injects into open tabs. The marker landing on the document is the
    // only warning of that, so it is watched rather than polled. Its removal
    // is not a verdict: an invalidated instance takes its marker with it
    // (protocol R8), but so does an update that re-injects a task later, and
    // the page cannot tell the two apart by looking. So a removal records the
    // fact and asks again; what the page believed stands until that run is
    // answered or exhausted.
    const observer = new MutationObserver(() => {
      // A content script came or went, so "nothing has marked this page" no
      // longer holds: what follows is the ordinary run.
      clearFirstVerdict()
      if (hasPresenceMarker()) {
        setMarked(true)
        // Silence heard before the marker landed was silence from nothing.
        setAnswer((previous) => (previous === 'SILENT' ? 'UNKNOWN' : previous))
      } else {
        setMarked(false)
      }
      sendHello()
    })
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: [PRESENCE_ATTRIBUTE],
    })

    // Coming back to the tab is the other moment an extension may have
    // changed underneath us: installed, disabled, or updated in place.
    // A window can regain focus without the tab having been hidden (another
    // window in front, a devtools panel), and the extension's allow-list is
    // edited in exactly such a window. Neither moves a first verdict still
    // pending, and a page loaded in a background tab has had its verdict
    // there, so the card is up when the tab is first shown.
    const onVisible = () => {
      if (document.visibilityState === 'visible') sendHello()
    }
    document.addEventListener('visibilitychange', onVisible)
    window.addEventListener('focus', sendHello)

    return () => {
      observer.disconnect()
      clearFirstVerdict()
      document.removeEventListener('visibilitychange', onVisible)
      window.removeEventListener('focus', sendHello)
    }
  }, [enabled, sendHello, clearHelloTimer, awaitFirstVerdict, clearFirstVerdict])

  // The slow recheck. An extension that is not answering is asked again now
  // and then, so a card that came up on silence leaves by itself when the
  // content script returns. Answered, signed out or unmounted, it stops.
  useEffect(() => {
    if (!enabled || answer !== 'SILENT') return
    const recheck = setInterval(sendHello, HELLO_RECHECK_MS)
    return () => clearInterval(recheck)
  }, [enabled, answer, sendHello])

  const presence: ExtensionPresence =
    answer === 'SILENT' ? (isMarked ? 'LOST' : 'ABSENT') : answer

  const openOnboarding = useCallback(() => setOnboardingForced(true), [])
  const closeOnboarding = useCallback(() => setOnboardingForced(false), [])
  const provisioning = usePhoneProvisioning(
    enabled,
    state,
    myExtension,
    mySipDomain,
    provision,
    isDeprovisioned,
  )

  return {
    presence,
    detected: presence === 'PRESENT',
    // The one reading the setup card must not treat as "nothing installed".
    // It needs the marker (something to reload into) and a run of hellos that
    // went unanswered, so a content script that is merely about to answer, or
    // no content script at all, never reads as lost. No marker, however the
    // extension went, is the install wizard.
    isLost: enabled && presence === 'LOST',
    extensionVersion,
    extensionId,
    state,
    sendHello,
    provision,
    deprovision,
    isOnboardingForced,
    openOnboarding,
    closeOnboarding,
    ...provisioning,
  }
}

/**
 * What a phone that needs the page to act looks like, named so it can be
 * compared with the last one that was acted on.
 *
 * The page fixes three readings on its own: a phone with no credentials at
 * all (just installed or emptied), a manually configured one (the thing this
 * feature retires — an agent typing an extension and a password into a
 * handset is what zero-config replaces, so a provisioned session always
 * wins), and a provisioned session for somebody else's extension or another
 * deployment's domain (a phone that was rebound while this page was not
 * looking, or left over).
 *
 * A provisioned session at this agent's own extension and SIP domain that is
 * FAILED or UNREGISTERED is not acted on here. The phone cannot tell why the
 * switch refused its credential: the server may have dropped or revoked the
 * session, or another browser may hold a live one that a new session would
 * displace. When the phone reports `registrationFailure: "CREDENTIAL_REJECTED"`,
 * the caller asks the server first (`GET /agent/sip-session`) and provisions
 * only if the server holds no live session; with one, taking the phone back is
 * the agent's decision — the Re-provision button — as it is for an older
 * phone that sends no cause. `SERVER_REFUSED` and `NOT_SENT` are not
 * credential problems and are left alone entirely. Nor is a manual override,
 * which is somebody having said, in the extension's own Options, which
 * account this browser is to use.
 */
function provisioningTrigger(
  state: ExtensionState,
  myExtension: string | undefined,
  mySipDomain: string | undefined,
  hasHeldOurs: boolean,
): string | null {
  // A manual account saved over a held provision. Ours is still there and
  // deliberately not in use, so there is nothing to replace — and minting
  // anyway would flush the registration the manual account is holding, for a
  // credential the extension has already been told to keep dormant.
  if (state.provisionStatus === 'OVERRIDDEN') return null
  if (state.credentialSource === 'NONE') return 'NONE'
  if (state.credentialSource === 'MANUAL') return `MANUAL:${state.account ?? ''}`
  // An account we cannot judge is not an account we act on: without knowing
  // this agent's own extension, a mismatch is unknowable rather than wrong.
  if (myExtension && state.account && state.account !== myExtension) {
    return `PROVISIONED:${state.account}`
  }
  if (
    !hasHeldOurs &&
    myExtension &&
    state.account === myExtension &&
    isForeignDomain(state, mySipDomain)
  ) {
    return `PROVISIONED:${state.sipDomain}:${state.account}`
  }
  if (
    state.credentialSource === 'PROVISIONED' &&
    state.registrationFailure === 'CREDENTIAL_REJECTED' &&
    myExtension &&
    state.account === myExtension &&
    !isForeignDomain(state, mySipDomain)
  ) {
    return `REJECTED:${state.account}`
  }
  return null
}

const sameDomain = (a: string, b: string) => a.toLowerCase() === b.toLowerCase()

/** True only when both domains are known and differ. */
export function isForeignDomain(state: ExtensionState, mySipDomain?: string): boolean {
  return Boolean(state.sipDomain && mySipDomain && !sameDomain(state.sipDomain, mySipDomain))
}

/**
 * Mints a SIP session only when the phone has none it can use, and recovers a
 * server-dropped session only when the server says there is none to replace.
 *
 * Minting is destructive. The server replaces the agent's session and flushes
 * the registration the previous one was holding; the switch reports
 * `sofia::unregister`, and a registration lost while the agent is READY takes
 * them out of the queue with reason DEVICE_LOST. So the question is never
 * "has something happened that might mean the phone needs credentials" but
 * "has the phone said it has none".
 *
 * That is why nothing hangs off the page's own lifecycle. Signing in is not a
 * reason: the extension keeps provisioned credentials in
 * `chrome.storage.session` across reloads, so pressing F5 while READY found a
 * phone already registered, replaced its session anyway and dropped the agent
 * to DEVICE_LOST before the new hash re-registered (seen live). Neither is
 * the hello handshake, which goes out again on every tab switch; the page
 * does not ask for a phone session at sign-in.
 *
 * So it mints on a `state` that says the phone holds nothing usable (NONE, a
 * manual account, another extension's credential, a credential from another
 * deployment) and when the agent asks. A provisioned credential at this
 * agent's own extension and SIP domain that the server refused
 * (`registrationFailure: "CREDENTIAL_REJECTED"`) is first checked with
 * `GET /agent/sip-session`: 404 means the server holds no live session (it
 * was dropped, revoked or expired) and the page mints one; 200 means another
 * browser holds a live session, or something a new session would not cure, so
 * the page leaves the decision to the agent and the chip's Retry still
 * provisions; 401 already ran the page's session-expired handling in
 * `request()`; any other failure does nothing. After one automatic provision
 * the page makes no second automatic one until the phone reports
 * `registration: "REGISTERED"` for this account, so repeated rejections never
 * loop. The agent's Retry is never limited by that and never sends the read.
 *
 * The last condition acted on is remembered, so a phone that ignores a
 * provision and keeps reporting the same thing is asked once, not forever —
 * and the last state is kept, so a state that arrived before this agent's own
 * extension was known (the content script posts its state as soon as it
 * attaches; presence loads async) is judged again when it is.
 */
function usePhoneProvisioning(
  enabled: boolean,
  state: ExtensionState | null,
  myExtension: string | undefined,
  mySipDomain: string | undefined,
  provision: (credentials: SipSession) => void,
  isDeprovisioned: { readonly current: boolean },
): Pick<PhoneBridge, 'reprovision' | 'provisionErrorCode'> {
  const [provisionErrorCode, setProvisionErrorCode] = useState<ErrorCode | null>(null)
  // Whether this page still has a phone; a read finishing after the page was
  // disabled must judge the value now, not the one captured when it started.
  const isEnabled = useRef(enabled)
  isEnabled.current = enabled
  // A mint POST is in flight. A read deliberately does not hold this, so the
  // agent's Retry can still mint while a read is outstanding.
  const inFlight = useRef(false)
  /** The last condition a mint or read was fired for, so the same one fires once. */
  const lastTrigger = useRef<string | null>(null)
  // Bumped whenever the occasion that started a read is no longer current:
  // the trigger changed, the page was disabled, or the agent pressed Retry.
  // A read only acts when the occasion it started for is still current.
  const readOccasion = useRef(0)
  // A CONFLICT means no extension is bound to this account. No amount of
  // retrying binds one, so the refusal stands until something changes.
  const isRefused = useRef(false)
  // Whether, since this page was enabled, the phone has been seen holding
  // our own credential (our account at our domain). After that, a credential
  // from another deployment is a takeover, not a stale leftover.
  const hasHeldOurs = useRef(false)
  // One automatic recovery per rejection loop: after a read found no live
  // session and the page minted, it makes no second automatic mint until the
  // phone reports REGISTERED for this account. The agent's Retry ignores it.
  const hasAutoProvisioned = useRef(false)

  const mint = useCallback(async () => {
    if (!enabled || inFlight.current || isRefused.current || isDeprovisioned.current) return
    inFlight.current = true
    try {
      const credentials = await agentApi.createSipSession()
      // `provision` drops it too once deprovisioned; the check here keeps the
      // success from clearing an error the next sign-in has not earned.
      if (isDeprovisioned.current) return
      provision(credentials)
      setProvisionErrorCode(null)
    } catch (error) {
      if (error instanceof ApiError) {
        setProvisionErrorCode(error.code)
        if (error.code === 'CONFLICT') isRefused.current = true
      } else {
        setProvisionErrorCode('INTERNAL')
      }
    } finally {
      inFlight.current = false
    }
  }, [enabled, provision, isDeprovisioned])

  /**
   * A rejected own credential: ask the server whether it holds a live session
   * before minting. A 404 is "none", so the page replaces it once. A 200 means
   * another browser holds the phone (or a new session would not cure it), so
   * nothing happens here and the agent's Retry decides. A 401 already told
   * `request()` the web session ended; any other failure decides nothing.
   *
   * The read does not hold `inFlight`, so the agent's Retry mints at once
   * while it is outstanding; the Retry bumps `readOccasion`, and a late 404
   * then acts only if the occasion it started for is still the current one
   * (and the page is still enabled and provisioned for this phone).
   */
  const recoverRejected = useCallback(async (occasion: number) => {
    if (!enabled || inFlight.current || isRefused.current || isDeprovisioned.current) return
    let hasNoLiveSession = false
    try {
      await agentApi.getSipSession()
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) hasNoLiveSession = true
    }
    if (
      !hasNoLiveSession ||
      occasion !== readOccasion.current ||
      !isEnabled.current ||
      hasAutoProvisioned.current ||
      isRefused.current ||
      isDeprovisioned.current
    ) {
      return
    }
    hasAutoProvisioned.current = true
    await mint()
  }, [enabled, isDeprovisioned, mint])

  useEffect(() => {
    if (!enabled) {
      // Signing out clears the refusal with everything else it clears.
      lastTrigger.current = null
      isRefused.current = false
      hasHeldOurs.current = false
      hasAutoProvisioned.current = false
      readOccasion.current += 1
      setProvisionErrorCode(null)
      return
    }

    if (!state) return
    // The phone registered for this account: the next rejection is a new
    // occasion, and one automatic recovery is allowed again.
    if (state.registration === 'REGISTERED' && myExtension && state.account === myExtension) {
      hasAutoProvisioned.current = false
    }
    if (
      state.credentialSource === 'PROVISIONED' &&
      myExtension &&
      state.account === myExtension &&
      state.sipDomain &&
      mySipDomain &&
      sameDomain(state.sipDomain, mySipDomain)
    ) {
      hasHeldOurs.current = true
    }
    const trigger = provisioningTrigger(state, myExtension, mySipDomain, hasHeldOurs.current)
    if (!trigger) {
      // The phone is holding something usable. Whatever was wrong before has
      // been answered, so the next time it goes wrong is a new occasion.
      if (lastTrigger.current !== null) {
        lastTrigger.current = null
        readOccasion.current += 1
      }
      return
    }
    if (trigger === lastTrigger.current) return
    lastTrigger.current = trigger
    readOccasion.current += 1
    const occasion = readOccasion.current
    if (trigger.startsWith('REJECTED:')) {
      void recoverRejected(occasion)
    } else {
      void mint()
    }
  }, [enabled, state, myExtension, mySipDomain, mint, recoverRejected])

  const reprovision = useCallback(() => {
    isRefused.current = false
    lastTrigger.current = null
    readOccasion.current += 1
    void mint()
  }, [mint])

  return { reprovision, provisionErrorCode }
}
