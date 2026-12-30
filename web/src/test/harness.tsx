import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter,
} from '@tanstack/react-router'
import { act, cleanup, render, type RenderResult } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { I18nextProvider } from 'react-i18next'

import { EventStreamProvider } from '@/lib/use-event-stream'
import type { ComponentProps, ReactElement } from 'react'
import { vi } from 'vitest'

import i18n from '@/lib/i18n'
import {
  onSessionExpired,
  type CallSnapshot, type CurrentWrapUp, type Identity, type Presence, type SipSession,
  type StaffedQueue, type WaitingCall,
} from '@/lib/api'
import { endExpiredSession } from '@/lib/session'
import type { ExtensionState } from '@/lib/phone-bridge'
import type { Contact } from '@/lib/contacts'
import type { CDR, RecordingRow } from '@/lib/ledger'
import type { AgentToday, Disposition } from '@/lib/ledger'

/**
 * Component-test harness for the agent cockpit.
 *
 * The cockpit's whole job is turning a click into one REST call against a live
 * switch, so the tests assert on the request that leaves the browser rather
 * than on a mocked module: if a handler is deleted or rewired, the recorded
 * request changes and the test fails.
 */

interface RecordedRequest {
  method: string
  path: string
  body: unknown
}

export interface Backend {
  requests: RecordedRequest[]
  /** Requests that changed something, i.e. everything but GET. */
  commands: RecordedRequest[]
  /** Who is signed in, as /auth/me answers it. */
  session: Identity | null
  /** The credentials POST /agent/sip-session mints, or null to refuse. */
  sipSession: SipSession | null
  /**
   * The account's own presence, or null for an account with no agent identity:
   * then every `/agent/*` request, presence and the phone's session included,
   * is refused 403 AGENT_REQUIRED, as the server refuses it. The default is the
   * usual account of each kind: an agent has an identity, an administrator or
   * a supervisor has none unless the test gives them one.
   */
  presence: Presence | null
  calls: CallSnapshot[]
  /** Callers queued in the agent's own queues. */
  waiting: WaitingCall[]
  /**
   * The queues the agent staffs. Defaults to the ones the waiting callers are
   * in, so a test that only cares about the line itself need not name them —
   * but a test about staffing can, including the empty list that says the
   * agent is on no queue at all.
   */
  staffedQueues: StaffedQueue[]
  /** The wrap-up vocabulary the server offers. */
  dispositions: Disposition[]
  /** The agent's own numbers for the day. */
  today: AgentToday
  /** The after-call record waiting to be confirmed, if any. */
  currentWrapUp: CurrentWrapUp | null
  /** The contact book, matched by exact number the way the server does. */
  contacts: Contact[]
  /** The agent's own finished calls. */
  myCDRs: CDR[]
  /** The audio artifacts behind any call, served for every callId asked. */
  recordings: RecordingRow[]
  /** Rows the transcript snapshot serves, and the state it reports. */
  transcript: unknown[]
  transcriptState?: string
  /** Delays the transcript snapshot, so a test can land it after an event. */
  slowSnapshotMs?: number
  /**
   * Whether a `chrome-extension://` fetch (the install probe) resolves. Off by
   * default, as in a browser without the extension: the request fails.
   */
  isExtensionInstalled?: boolean
  /**
   * Answers the paths the built-in routes do not know (the admin screens'
   * endpoints), ahead of them. Return a `Response`, any other value to be sent
   * as JSON, or `undefined` to fall through to the defaults; or a promise of
   * one of them, which is waited for (one that never settles holds the request).
   */
  handle?: (request: RecordedRequest) => unknown
}

const BASE = '/api/v1'

const json = (value: unknown) =>
  new Response(JSON.stringify(value), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  })

/** The server's error envelope, with the status it is sent with. */
export const refusal = (status: number, code: string) =>
  new Response(JSON.stringify({ error: { code, message: code.toLowerCase() } }), {
    status,
    headers: { 'content-type': 'application/json' },
  })

export const AGENT_ID = '00000000-0000-4000-8000-0000000000a1'
export const CALL_ID = '00000000-0000-4000-8000-0000000000c1'
export const CALLER = '+861083550341'

/** The signed-in agent, as the session endpoint reports them. */
export function identityFixture(overrides: Partial<Identity> = {}): Identity {
  return {
    userId: AGENT_ID,
    username: 'alice',
    displayName: 'Alice Chen',
    role: 'AGENT',
    locale: 'en',
    ...overrides,
  }
}

/** The credentials the platform mints for one agent's phone. */
export function sipSessionFixture(overrides: Partial<SipSession> = {}): SipSession {
  return {
    sipDomain: 'aicc.local',
    wssUrl: 'ws://127.0.0.1:7443',
    account: '1001',
    a1Hash: '5f4dcc3b5aa765d61d8327deb882cf99',
    expiresAt: new Date(Date.now() + 8 * 3_600_000).toISOString(),
    ...overrides,
  }
}

/** What the extension reports when everything is where it should be. */
export function extensionStateFixture(overrides: Partial<ExtensionState> = {}): ExtensionState {
  return {
    registration: 'REGISTERED',
    account: '1001',
    sipDomain: 'aicc.local',
    credentialSource: 'PROVISIONED',
    microphone: 'GRANTED',
    error: null,
    registrationFailure: null,
    sipStatus: null,
    ...overrides,
  }
}

export function presenceFixture(overrides: Partial<Presence> = {}): Presence {
  return {
    agentId: AGENT_ID,
    state: 'READY',
    availability: 'READY',
    extensionNumber: '1001',
    sipDomain: 'aicc.local',
    isDeviceRegistered: true,
    deviceAccount: '1001',
    enteredAt: new Date().toISOString(),
    ...overrides,
  }
}

/** A caller queued in support-zh, waiting since `agoSec` ago. */
export function waitingFixture(overrides: Partial<WaitingCall> = {}): WaitingCall {
  return {
    callId: '00000000-0000-4000-8000-0000000000w1',
    callType: 'INBOUND',
    fromNumber: '+8613700990011',
    queueId: '00000000-0000-4000-8000-0000000000q1',
    queueName: 'support-zh',
    queueDisplayName: 'Billing',
    slaThresholdSec: 20,
    joinedAt: new Date(Date.now() - 12_000).toISOString(),
    ...overrides,
  }
}

/** The queues implied by a set of waiting callers, in first-seen order. */
function queuesBehind(waiting: WaitingCall[]): StaffedQueue[] {
  const seen = new Map<string, StaffedQueue>()
  for (const call of waiting) {
    if (seen.has(call.queueId)) continue
    seen.set(call.queueId, {
      queueId: call.queueId,
      name: call.queueName,
      displayName: call.queueDisplayName,
      slaThresholdSec: call.slaThresholdSec,
    })
  }
  return [...seen.values()]
}

/** The vocabulary an installation ships with. */
export function dispositionsFixture(): Disposition[] {
  return [
    { code: 'RESOLVED', label: 'Resolved' },
    { code: 'FOLLOW_UP_REQUIRED', label: 'Follow-up Required' },
    { code: 'NO_ANSWER', label: 'No Answer' },
    { code: 'OTHER', label: 'Other' },
  ]
}

/**
 * The record the platform opened when the call ended: a default disposition,
 * no note, nobody's confirmation.
 */
export function openWrapUpFixture(overrides: Partial<CurrentWrapUp> = {}): CurrentWrapUp {
  return {
    callId: CALL_ID,
    dispositionCode: 'RESOLVED',
    dispositionLabel: 'Resolved',
    note: '',
    isConfirmed: false,
    createdAt: new Date().toISOString(),
    ...overrides,
  }
}

/** One agent's day, as the Today card receives it. */
export function todayFixture(overrides: Partial<AgentToday> = {}): AgentToday {
  return {
    callsHandled: 23,
    talkSec: 5980,
    wrapUpSec: 966,
    signedInSec: 8900,
    avgHandleSec: 276,
    avgWrapUpSec: 42,
    occupancyPct: 78,
    wrapUpsOpened: 23,
    wrapUpsConfirmed: 21,
    confirmedPct: 91,
    ...overrides,
  }
}

/** One finished call as the agent's own list receives it. */
export function cdrFixture(overrides: Partial<CDR> = {}): CDR {
  const startedAt = new Date(Date.now() - 600_000)
  return {
    callId: '00000000-0000-4000-8000-0000000000d1',
    startedAt: startedAt.toISOString(),
    endedAt: new Date(startedAt.getTime() + 300_000).toISOString(),
    callType: 'INBOUND',
    fromNumber: CALLER,
    toNumber: '95001',
    ringSec: 3,
    botSec: 40,
    queueWaitSec: 12,
    talkSec: 245,
    billSec: 300,
    totalSec: 300,
    status: 'ANSWERED',
    isContained: false,
    hasRecording: false,
    recordingState: 'NONE',
    legs: [{ kind: 'QUEUE', label: 'support-zh', durationSec: 12 }],
    ...overrides,
  }
}

export function contactFixture(overrides: Partial<Contact> = {}): Contact {
  const at = new Date().toISOString()
  return {
    id: '00000000-0000-4000-8000-0000000000e1',
    phoneNumber: CALLER,
    name: 'Zhang Wei',
    company: 'NovaNet',
    email: '',
    tags: ['VIP'],
    notes: 'Prefers callbacks after 16:00.',
    createdAt: at,
    updatedAt: at,
    ...overrides,
  }
}

/** A two-leg inbound call with the agent's own leg in the given state. */
export function callFixture(state: CallSnapshot['parties'][number]['state']): CallSnapshot {
  const at = new Date().toISOString()
  const answered = state === 'TALKING' || state === 'HELD'
  return {
    callId: CALL_ID,
    callType: 'INBOUND',
    state: 'RUNNING',
    language: 'zh',
    createdAt: at,
    userData: { ticketId: 'ORD-10391' },
    queue: { name: 'support-zh', joinedAt: at },
    parties: [
      {
        partyId: '00000000-0000-4000-8000-0000000000p1',
        channelId: 'caller',
        role: 'ORIGINATOR',
        state,
        number: CALLER,
        createdAt: at,
        answeredAt: answered ? at : undefined,
      },
      {
        partyId: '00000000-0000-4000-8000-0000000000p2',
        channelId: 'agent',
        role: 'TARGET',
        state,
        number: '1001',
        otherNumber: CALLER,
        agentId: AGENT_ID,
        createdAt: at,
        answeredAt: answered ? at : undefined,
      },
    ],
  }
}

/**
 * Installs a fetch stub over the real `request()` path and records everything
 * that goes through it. Unknown paths resolve to an empty list, so a component
 * that grows a new query does not fail with a network error.
 */
export function installBackend(initial: Partial<Backend> = {}): Backend {
  // `??` would read null as absent, and null is a test saying nobody is
  // signed in — the difference between the fixture and a 401.
  const session = initial.session === undefined ? identityFixture() : initial.session
  const backend: Backend = {
    requests: [],
    get commands() {
      return backend.requests.filter((r) => r.method !== 'GET')
    },
    session,
    sipSession: initial.sipSession === undefined ? sipSessionFixture() : initial.sipSession,
    // Null here is an account with no agent identity, not "use the default".
    presence:
      initial.presence !== undefined
        ? initial.presence
        : !session || session.role === 'AGENT'
          ? presenceFixture()
          : null,
    calls: initial.calls ?? [],
    waiting: initial.waiting ?? [],
    staffedQueues: initial.staffedQueues ?? queuesBehind(initial.waiting ?? []),
    dispositions: initial.dispositions ?? [],
    today: initial.today ?? todayFixture(),
    currentWrapUp: initial.currentWrapUp ?? null,
    contacts: initial.contacts ?? [],
    myCDRs: initial.myCDRs ?? [],
    recordings: initial.recordings ?? [],
    transcript: initial.transcript ?? [],
    transcriptState: initial.transcriptState,
    slowSnapshotMs: initial.slowSnapshotMs,
    isExtensionInstalled: initial.isExtensionInstalled,
    handle: initial.handle,
  } as Backend

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init: RequestInit = {}) => {
      const url = String(input)
      // The install probe is not an API request and is not recorded as one.
      if (url.startsWith('chrome-extension://')) {
        if (!backend.isExtensionInstalled) throw new TypeError('Failed to fetch')
        return new Response(null)
      }
      const path = url.startsWith(BASE) ? url.slice(BASE.length) : url
      const method = init.method ?? 'GET'
      const recorded = {
        method,
        path,
        body: typeof init.body === 'string' ? JSON.parse(init.body) : undefined,
      }
      backend.requests.push(recorded)

      // A promise is waited for, so a test can hold a request open.
      const handled = await backend.handle?.(recorded)
      if (handled !== undefined) return handled instanceof Response ? handled : json(handled)

      if (path.includes('/transcript')) {
        if (backend.slowSnapshotMs) {
          await new Promise((resolve) => setTimeout(resolve, backend.slowSnapshotMs))
        }
        return json({ items: backend.transcript ?? [], nextSinceSeq: 0, isLive: true,
          state: backend.transcriptState ?? 'LIVE' })
      }
      if (path === '/auth/me') {
        return backend.session ? json({ user: backend.session }) : refusal(401, 'SESSION_EXPIRED')
      }
      if (path === '/auth/logout') return new Response(null, { status: 204 })
      // No agent identity: everything an agent does is refused, the phone's
      // session first among them.
      if (path.startsWith('/agent/') && backend.presence === null) {
        return refusal(403, 'AGENT_REQUIRED')
      }
      if (path === '/agent/sip-session') {
        // A refusal here is the one that matters: no extension is bound to
        // this account, so there is nothing for a phone to register as.
        return backend.sipSession
          ? json(backend.sipSession)
          : new Response(
              JSON.stringify({ error: { code: 'CONFLICT', message: 'no extension bound' } }),
              { status: 409, headers: { 'content-type': 'application/json' } },
            )
      }
      if (path === '/agent/presence') return json(backend.presence)
      // Nobody monitors a call unless the test says so (`handle`).
      if (path === '/agent/monitoring') return new Response(null, { status: 204 })
      if (path === '/agent/wrap-up' && method === 'GET') {
        // 204 is how the server says there is nothing to confirm.
        return backend.currentWrapUp
          ? json(backend.currentWrapUp)
          : new Response(null, { status: 204 })
      }
      if (path === '/agent/wrap-up' && method === 'POST') {
        // Confirming applies what was sent and marks the record looked at,
        // which is what the next read returns — the screen has no other
        // source for it.
        const body = (typeof init.body === 'string' ? JSON.parse(init.body) : {}) as {
          callId?: string
          dispositionCode?: string
          note?: string
        }
        // The call is the server's, and the one named is only compared with it.
        const lastCallID = backend.currentWrapUp?.callId ?? backend.presence!.wrapUpCallId
        if (!lastCallID) return refusal(409, 'AGENT_NOT_IN_WRAP_UP')
        if (body.callId && body.callId !== lastCallID) return refusal(409, 'WRAP_UP_CALL_MISMATCH')
        if (backend.currentWrapUp) {
          backend.currentWrapUp = {
            ...backend.currentWrapUp,
            dispositionCode: body.dispositionCode || backend.currentWrapUp.dispositionCode,
            dispositionLabel:
              (backend.dispositions.find((d) => d.code === body.dispositionCode) ?? {}).label ??
              backend.currentWrapUp.dispositionLabel,
            note: body.note ?? backend.currentWrapUp.note,
            isConfirmed: true,
          }
        }
        // Confirming ends after-call work, and leaves an agent who has moved on
        // where they are, exactly as the server does.
        if (backend.presence!.reason === 'AFTER_CALL_WORK') {
          backend.presence = {
            ...backend.presence!,
            state: 'READY',
            availability: 'READY',
            reason: undefined,
            wrapUpCallId: undefined,
          }
        }
        return json(backend.presence)
      }
      if (/^\/calls\/[^/]+\/recordings$/.test(path)) {
        return json({ items: backend.recordings })
      }
      if (path === '/calls/mine') return json({ items: backend.calls })
      if (path === '/calls/waiting') {
        return json({ items: backend.waiting, queues: backend.staffedQueues })
      }
      if (path.startsWith('/cdrs/mine')) {
        return json({ items: backend.myCDRs, total: backend.myCDRs.length })
      }
      if (path === '/dispositions') return json({ items: backend.dispositions })
      if (path === '/reports/me') return json(backend.today)
      if (path.startsWith('/contacts')) {
        const number = new URLSearchParams(path.split('?')[1] ?? '').get('phoneNumber')
        const items = number
          ? backend.contacts.filter((c) => c.phoneNumber === number)
          : backend.contacts
        return json({ items, total: items.length })
      }
      if (path === '/calls') return json({ callId: CALL_ID })
      if (path.startsWith('/agent/')) return json(backend.presence)
      return json({ items: [] })
    }),
  )

  return backend
}

/** A message the page sent towards the extension. */
interface PageMessage {
  source: string
  protocolVersion: number
  type: string
  [key: string]: unknown
}

export interface FakeExtension {
  /** What the page posted of one type, in order, credentials included. */
  messagesOfType: (type: string) => PageMessage[]
  /** Reports a new state, the way a registration changing would. */
  report: (state: Partial<ExtensionState>) => void
  /** Writes the content script's marker, which is what a late install does. */
  mark: () => void
  /** Stops answering but leaves the marker: a content script whose worker is gone. */
  silence: () => void
  uninstall: () => void
}

/** One message from the extension's content script, envelope and all. */
function fromExtension(data: Record<string, unknown>) {
  window.dispatchEvent(
    new MessageEvent('message', {
      data: { source: 'web-sip-phone', protocolVersion: 1, ...data },
      origin: window.location.origin,
      source: window,
    }),
  )
}

/**
 * A stand-in for the web-sip-phone extension.
 *
 * It speaks the same protocol the real content script does — same window,
 * same origin, same envelope — because that is the whole contract between
 * them. A test that wants an uninstalled browser simply does not install one.
 */
export function installFakeExtension(
  options: {
    /** The `chrome.runtime.id` it announces, if it announces one. */
    extensionId?: string
    /** null answers hello but reports no state, which is a phone still starting. */
    state?: Partial<ExtensionState> | null
    /** Off leaves an extension that is present but never answers. */
    answersHello?: boolean
  } = {},
): FakeExtension {
  const received: PageMessage[] = []
  let current: ExtensionState | null =
    options.state === null ? null : extensionStateFixture(options.state ?? {})

  const onMessage = (event: MessageEvent) => {
    const data = event.data as PageMessage | null
    if (!data || data.source !== 'aicc') return
    received.push(data)
    if (data.type !== 'hello' || options.answersHello === false) return
    fromExtension({
      type: 'hello',
      nonce: data.nonce,
      extensionVersion: '1.4.0',
      ...(options.extensionId ? { extensionId: options.extensionId } : {}),
    })
    if (current) fromExtension({ type: 'state', ...current })
  }
  window.addEventListener('message', onMessage)

  return {
    messagesOfType: (type) => received.filter((m) => m.type === type),
    report: (next) => {
      current = { ...extensionStateFixture(current ?? {}), ...next }
      fromExtension({ type: 'state', ...current })
    },
    mark: () => {
      document.documentElement.dataset.webSipPhone = '1'
    },
    silence: () => {
      window.removeEventListener('message', onMessage)
    },
    uninstall: () => {
      window.removeEventListener('message', onMessage)
      delete document.documentElement.dataset.webSipPhone
    },
  }
}

const nextTask = () => new Promise((resolve) => setTimeout(resolve, 0))

/**
 * Unmounts what is rendered and lets the phone it held hear the last of it
 * now. The bridge deprovisions one task after its page unmounts (so a
 * StrictMode remount can cancel it), and jsdom delivers the message one task
 * after that: without this, a test's goodbye lands in the next test's count.
 */
export async function unmountAndSettlePhone() {
  cleanup()
  await nextTask()
  await nextTask()
}

/** The listener registry the app shell would provide, exposed so a test can
 * push an event the way the EventSource does. */
type EventStreamListeners = NonNullable<
  ComponentProps<typeof EventStreamProvider>['value']
>['listeners']

const testListeners = new Map<string, ((event: unknown) => void)[]>()

export function emitEvent(type: string, event: unknown) {
  for (const listener of testListeners.get(type) ?? []) listener(event)
}

/**
 * Renders a page component under a memory router.
 *
 * The cockpit links to `/agent/callbacks`, and a `Link` needs a router that
 * knows the target, so the test tree registers it as a stub.
 */
export function renderPage(Component: () => ReactElement | null) {
  const root = createRootRoute({ component: Outlet })
  const tree = root.addChildren([
    createRoute({ getParentRoute: () => root, path: '/agent', component: Component }),
    createRoute({ getParentRoute: () => root, path: '/agent/callbacks', component: () => null }),
  ])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({ initialEntries: ['/agent'] }),
  })
  testListeners.clear()
  return renderWithProviders(
    <EventStreamProvider
      value={{
        status: 'connected',
        listeners: testListeners as unknown as EventStreamListeners,
      }}
    >
      <RouterProvider router={router as unknown as Parameters<typeof RouterProvider>[0]['router']} />
    </EventStreamProvider>,
  )
}

export function renderWithProviders(
  ui: ReactElement,
  options: {
    /**
     * The client to provide, for a test whose router context must share it
     * (a route's `beforeLoad` writes the cache the page then reads).
     */
    queryClient?: QueryClient
  } = {},
): RenderResult & {
  user: ReturnType<typeof userEvent.setup>
  /**
   * Refetches every query, which is what the event stream does in production
   * when the switch reports a change (`applyToCache`). A test that moves the
   * backend on — a call ending, presence changing — asks for this rather than
   * waiting for a poll that does not exist.
   */
  refetch: () => Promise<void>
} {
  const queryClient =
    options.queryClient ??
    new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
    })
  // Wired as `main.tsx` wires it: a request refused 401 SESSION_EXPIRED ends
  // the session this client holds.
  onSessionExpired(() => endExpiredSession(queryClient))
  const result = render(
    <I18nextProvider i18n={i18n}>
      <QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>
    </I18nextProvider>,
  )
  return {
    ...result,
    user: userEvent.setup(),
    refetch: () => act(async () => void (await queryClient.invalidateQueries())),
  }
}
