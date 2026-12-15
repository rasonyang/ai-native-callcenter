import { act, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { Presence, RosterEntry } from '@/lib/api'
import { FIRST_HELLO_TIMEOUT_MS } from '@/lib/phone-bridge'
import { renderApp, waitForRows } from '@/test/app'
import {
  CALL_ID, installFakeExtension, presenceFixture, unmountAndSettlePhone, type Backend,
  type FakeExtension,
} from '@/test/harness'

/**
 * Who gets a phone (#203).
 *
 * The phone goes with an agent identity, never with a role: whoever presence
 * answers for gets the bridge (a hello to the extension, a SIP session minted
 * when the phone holds none), the setup card and the dot on the avatar; an
 * account presence refuses gets none of it, and its page says nothing to an
 * extension even when one is installed. Signing in to the queues stays the
 * agent cockpit's business: a supervisor's phone is registered, never signed
 * in, so they can listen in from it.
 *
 * Every case runs the real route tree and counts what leaves the page: the
 * messages posted towards the extension and the requests sent to the server.
 */

/** An extension this file installed itself, for an account renderApp gives none. */
let ownExtension: FakeExtension | undefined

afterEach(async () => {
  await unmountAndSettlePhone()
  ownExtension?.uninstall()
  ownExtension = undefined
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

/** The agent on a call whom the supervisor may listen to. */
const WEI_ID = '00000000-0000-4000-8000-0000000000b7'

function onCallAgent(overrides: Partial<RosterEntry> = {}): RosterEntry {
  return {
    agentId: WEI_ID,
    userId: '00000000-0000-4000-8000-0000000000b8',
    username: 'wei',
    displayName: 'Wei Zhang',
    state: 'READY',
    availability: 'ON_CALL',
    extensionNumber: '1007',
    enteredAt: new Date(Date.now() - 95_000).toISOString(),
    isOnCall: true,
    currentCallId: CALL_ID,
    isRegistered: true,
    callcenterName: '1007@default',
    isAutoAnswer: true,
    ...overrides,
  }
}

/** The roster, with Wei on a call. */
const roster = (): Partial<Backend> => ({
  handle: (request) => (request.path === '/agents' ? { items: [onCallAgent()] } : undefined),
})

/**
 * A supervisor with an agent identity, the way presence answers for one the
 * shell never signs in: signed out of the queues, the extension bound to them
 * (1001, which is what tells the page whose phone it holds), and the
 * registration the switch holds for it.
 */
function supervisorPresence(overrides: Partial<Presence> = {}): Presence {
  return presenceFixture({
    state: 'LOGGED_OUT',
    availability: 'LOGGED_OUT',
    extensionNumber: '1001',
    isDeviceRegistered: false,
    deviceAccount: null,
    ...overrides,
  })
}

/** An extension whose phone holds no credentials, which is what makes a page mint. */
const EMPTY_PHONE = {
  state: { credentialSource: 'NONE', account: null, registration: 'UNREGISTERED' },
} as const

const LISTEN = 'Monitor — listen silently'
const MONITOR_BUTTONS = [LISTEN, 'Whisper — heard by the agent only', 'Barge — join the call']
const NO_PHONE =
  'No phone is bound to your account, so you cannot listen, whisper or barge. An administrator can assign one.'
const UNREGISTERED = 'Your phone is not registered, so you cannot listen, whisper or barge until it is.'
/** The phone chip's words, the softphone bar's own. */
const CHIP_SETUP = 'Set up phone'
const CHIP_CONNECTING = 'Connecting…'
const CHIP_FAILED = 'Phone could not register'
const CHIP_READY = 'Phone ready'
const CHIP_NO_EXTENSION = 'No extension is bound to your account'

/** What the page posted towards the extension, of one type. */
function posted(spy: ReturnType<typeof vi.spyOn>, type: string) {
  return spy.mock.calls
    .map((call) => call[0] as { source?: string; type?: string })
    .filter((message) => message?.source === 'aicc' && message.type === type)
}

function requested(backend: Backend, method: string, path: string) {
  return backend.requests.filter((r) => r.method === method && r.path === path)
}

/**
 * Waits until presence has been asked and answered, and the page has had the
 * time to act on the answer. A page that was going to say hello says it in
 * the render after the answer lands; this is for the cases that must not.
 */
async function presenceSettled(backend: Backend) {
  await waitFor(() => expect(requested(backend, 'GET', '/agent/presence')).not.toHaveLength(0))
  await act(() => new Promise((resolve) => setTimeout(resolve, 300)))
}

/** The dot on the avatar, if there is one. */
function avatarDot() {
  return document.querySelector('[title="Phone registered"], [title="Phone unreachable"]')
}

/** Tabs through the dialog's focus order until `target` holds focus. */
function tabTo(
  user: { keyboard: (keys: string) => Promise<void> },
  target: HTMLElement,
  remainingTabs = 12,
): Promise<void> {
  if (document.activeElement === target || remainingTabs === 0) return Promise.resolve()
  return user.keyboard('{Tab}').then(() => tabTo(user, target, remainingTabs - 1))
}

describe('who has a phone', () => {
  it('an agent: the bridge, the softphone bar and the dot', async () => {
    const postMessage = vi.spyOn(window, 'postMessage')
    const { extension } = renderApp('/agent', {}, { role: 'AGENT' })

    await waitFor(() => expect(extension!.messagesOfType('hello')).not.toHaveLength(0))
    await waitFor(() => expect(document.querySelector('[data-softphone-bar]')).not.toBeNull())
    await waitFor(() => expect(avatarDot()).toHaveAttribute('title', 'Phone registered'))
    expect(posted(postMessage, 'deprovision')).toHaveLength(0)
  })

  it('a supervisor with an identity and a bound extension: registered, never signed in', async () => {
    const postMessage = vi.spyOn(window, 'postMessage')
    const { backend, extension } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence() },
      { role: 'SUPERVISOR', extension: EMPTY_PHONE },
    )

    // The page says hello, and the phone saying it holds nothing is what mints.
    await waitFor(() => expect(extension!.messagesOfType('hello')).not.toHaveLength(0))
    await waitFor(() => expect(requested(backend, 'POST', '/agent/sip-session')).toHaveLength(1))
    await waitFor(() => expect(extension!.messagesOfType('provision')).toHaveLength(1))
    await waitForRows(1)

    // Nothing signs them in to the queues, and nothing offers to.
    expect(backend.requests.filter((r) => r.path === '/agent/login' || r.path === '/agent/ready')).toEqual([])
    expect(document.querySelector('[data-softphone-bar]')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Sign in' })).not.toBeInTheDocument()
    expect(screen.queryByText('Go ready')).not.toBeInTheDocument()
    // Signed out, the dot is the registration the switch holds for them.
    expect(avatarDot()).toHaveAttribute('title', 'Phone unreachable')
    expect(posted(postMessage, 'deprovision')).toHaveLength(0)
  })

  // The extension still holds a provisioned account from whoever used this
  // browser before. Nobody signs in to say whose phone it is now; presence
  // names the supervisor's bound extension, and that is what decides it.
  it('a supervisor whose phone holds somebody else’s account: re-provisioned, still signed out', async () => {
    const { backend, extension } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence() },
      { role: 'SUPERVISOR', extension: { state: { credentialSource: 'PROVISIONED', account: '1002' } } },
    )

    await waitFor(() => expect(requested(backend, 'POST', '/agent/sip-session')).toHaveLength(1))
    await waitFor(() => expect(extension!.messagesOfType('provision')).toHaveLength(1))
    expect(backend.requests.filter((r) => r.path === '/agent/login' || r.path === '/agent/ready')).toEqual([])
  })

  it('a supervisor whose phone holds their own account: nothing is minted', async () => {
    const { backend, extension } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence() },
      { role: 'SUPERVISOR', extension: { state: { credentialSource: 'PROVISIONED', account: '1001' } } },
    )

    await waitFor(() => expect(extension!.messagesOfType('hello')).not.toHaveLength(0))
    await presenceSettled(backend)
    expect(requested(backend, 'POST', '/agent/sip-session')).toEqual([])
    expect(extension!.messagesOfType('provision')).toEqual([])
  })

  it('a supervisor with no identity: no phone, and Supervise / Agents says why', async () => {
    ownExtension = installFakeExtension()
    const { backend } = renderApp('/supervisor/agents', roster(), { role: 'SUPERVISOR' })

    await waitForRows(1)
    await presenceSettled(backend)
    // An extension is installed and answering, and is told nothing.
    expect(ownExtension.messagesOfType('hello')).toEqual([])
    expect(requested(backend, 'POST', '/agent/sip-session')).toEqual([])
    expect(screen.getByText(NO_PHONE)).toBeVisible()
    for (const name of MONITOR_BUTTONS) expect(screen.getByRole('button', { name })).toBeDisabled()
    expect(screen.getByRole('button', { name: LISTEN }).parentElement).toHaveAttribute('title', NO_PHONE)
    expect(avatarDot()).toBeNull()
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('an administrator: nothing phone-related at all', async () => {
    ownExtension = installFakeExtension()
    const { backend } = renderApp('/admin', {}, { role: 'ADMIN' })

    await waitFor(() => expect(document.querySelector('aside')).not.toBeNull())
    await presenceSettled(backend)
    expect(ownExtension.messagesOfType('hello')).toEqual([])
    expect(requested(backend, 'POST', '/agent/sip-session')).toEqual([])
    expect(avatarDot()).toBeNull()
    expect(document.querySelector('[data-softphone-bar]')).toBeNull()
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })
})

describe('Supervise / Agents and the supervisor’s own phone', () => {
  it('says the phone is not registered, and disables Listen, Whisper and Barge', async () => {
    renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence({ isDeviceRegistered: false }) },
      { role: 'SUPERVISOR' },
    )

    expect(await screen.findByText(UNREGISTERED)).toBeVisible()
    await waitForRows(1)
    // Said once on the page; the buttons carry it on hover.
    expect(screen.getAllByText(UNREGISTERED)).toHaveLength(1)
    for (const name of MONITOR_BUTTONS) expect(screen.getByRole('button', { name })).toBeDisabled()
    expect(screen.getByRole('button', { name: LISTEN }).parentElement).toHaveAttribute('title', UNREGISTERED)
  })

  // Presence says it, with no help from the phone: an identity with no
  // extension bound has nothing for the supervisor to fix, so no chip follows
  // the line. (The phone here holds nothing, so the page does ask for a
  // session and is refused; a chip, had one been drawn, would say so.)
  it('says no phone is bound when presence names no extension, and no chip follows', async () => {
    const { backend } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence({ extensionNumber: undefined }), sipSession: null },
      { role: 'SUPERVISOR', extension: EMPTY_PHONE },
    )

    await waitFor(() => expect(requested(backend, 'POST', '/agent/sip-session')).toHaveLength(1))
    await presenceSettled(backend)
    expect(screen.getByText(NO_PHONE)).toBeVisible()
    expect(screen.queryByText(UNREGISTERED)).not.toBeInTheDocument()
    expect(screen.queryByText(CHIP_NO_EXTENSION)).not.toBeInTheDocument()
    expect(screen.queryByText(CHIP_CONNECTING)).not.toBeInTheDocument()
    for (const name of MONITOR_BUTTONS) expect(screen.getByRole('button', { name })).toBeDisabled()
  })

  // The phone holds the supervisor's own account and could not register it.
  // The credential is the right one, so nothing mints by itself; the chip
  // offers what an agent's would, Retry, and Retry mints once and provisions.
  it('follows the line with the chip: their own account failed to register, and Retry provisions it', async () => {
    const { backend, extension, user } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence() },
      { role: 'SUPERVISOR', extension: { state: { account: '1001', registration: 'FAILED' } } },
    )

    expect(await screen.findByText(UNREGISTERED)).toBeVisible()
    expect(await screen.findByText(CHIP_FAILED)).toBeInTheDocument()
    await presenceSettled(backend)
    expect(requested(backend, 'POST', '/agent/sip-session')).toEqual([])

    await user.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(extension!.messagesOfType('provision')).toHaveLength(1))
    expect(requested(backend, 'POST', '/agent/sip-session')).toHaveLength(1)
  })

  // Their own account, not failed, just not registered yet: the chip says it
  // is connecting and, as on an agent's bar, has nothing to press.
  it('follows the line with the chip: their own account still unregistered, nothing to press', async () => {
    const { backend, extension } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence() },
      { role: 'SUPERVISOR', extension: { state: { account: '1001', registration: 'UNREGISTERED' } } },
    )

    expect(await screen.findByText(UNREGISTERED)).toBeVisible()
    await waitFor(() => expect(extension!.messagesOfType('hello')).not.toHaveLength(0))
    await presenceSettled(backend)
    expect(screen.getByText(CHIP_CONNECTING)).toBeInTheDocument()
    for (const name of [CHIP_SETUP, 'Retry', 'Re-provision']) {
      expect(screen.queryByRole('button', { name })).not.toBeInTheDocument()
    }
    expect(requested(backend, 'POST', '/agent/sip-session')).toEqual([])
  })

  it('offers the three modes on a registered phone, and Start rings it', async () => {
    const { backend, user } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence({ isDeviceRegistered: true, deviceAccount: '1001' }) },
      { role: 'SUPERVISOR' },
    )

    await waitForRows(1)
    await presenceSettled(backend)
    expect(screen.queryByText(UNREGISTERED)).not.toBeInTheDocument()
    expect(screen.queryByText(NO_PHONE)).not.toBeInTheDocument()
    for (const name of MONITOR_BUTTONS) expect(screen.getByRole('button', { name })).toBeEnabled()
    // Nothing to fix, so no chip either.
    expect(screen.queryByText(CHIP_READY)).not.toBeInTheDocument()
    expect(avatarDot()).toHaveAttribute('title', 'Phone registered')

    await user.click(screen.getByRole('button', { name: LISTEN }))
    const popover = await screen.findByRole('dialog')
    await user.click(within(popover).getByRole('button', { name: 'Start' }))

    await waitFor(() =>
      expect(requested(backend, 'POST', `/calls/${CALL_ID}/monitor`)).toEqual([
        expect.objectContaining({ body: { mode: 'LISTEN', agentId: WEI_ID } }),
      ]),
    )
  })

  it('does not flash a warning while the supervisor’s presence is still loading', async () => {
    renderApp(
      '/supervisor/agents',
      {
        presence: supervisorPresence(),
        handle: (request) => {
          if (request.path === '/agents') return { items: [onCallAgent()] }
          // Presence never answers.
          if (request.path === '/agent/presence') return new Promise(() => {})
          return undefined
        },
      },
      { role: 'SUPERVISOR' },
    )

    await waitForRows(1)
    expect(screen.queryByText(UNREGISTERED)).not.toBeInTheDocument()
    expect(screen.queryByText(NO_PHONE)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: LISTEN }).parentElement).not.toHaveAttribute('title')
  })
})

/**
 * The setup card blocks the agent cockpit only. A supervisor's phone is for
 * listening in and nothing else, so an extension they have not installed
 * never covers the wallboard, the queues or the ledger: they open the card
 * when they want it, from Supervise / Agents, and put it away when they like.
 */
describe('the setup card', () => {
  /** A phone the page cannot find: nothing answers, nothing marked the page. */
  const NO_EXTENSION = { answersHello: false } as const
  /** The page's verdict on an unmarked, silent page is in by then. */
  const VERDICT_MS = FIRST_HELLO_TIMEOUT_MS + 300

  /** Waits until the page has asked the phone and heard nothing long enough to say it is absent. */
  async function absenceSettled(extension: FakeExtension | undefined) {
    await waitFor(() => expect(extension!.messagesOfType('hello')).not.toHaveLength(0))
    await act(() => new Promise((resolve) => setTimeout(resolve, VERDICT_MS)))
  }

  it.each(['/supervisor', '/supervisor/agents'])(
    'does not cover %s for a supervisor whose extension is absent',
    async (path) => {
      const { extension } = renderApp(
        path,
        { ...roster(), presence: supervisorPresence() },
        { role: 'SUPERVISOR', extension: NO_EXTENSION },
      )

      await absenceSettled(extension)
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
      expect(document.querySelector('aside')).not.toBeNull()
    },
  )

  it('opens from the phone chip on Supervise / Agents, and is dismissed with every step undone', async () => {
    const { extension, user } = renderApp(
      '/supervisor/agents',
      { ...roster(), presence: supervisorPresence() },
      { role: 'SUPERVISOR', extension: NO_EXTENSION },
    )
    await absenceSettled(extension)
    expect(screen.getByText(UNREGISTERED)).toBeVisible()

    // No extension found: the chip after the line is the way into setting it up.
    await user.click(screen.getByRole('button', { name: CHIP_SETUP }))
    const card = await screen.findByRole('dialog', { name: 'Set up your phone' })
    // All three undone, the page having settled on "absent" (an unsettled
    // reading would show the site step as still being checked).
    expect(within(card).getAllByText('Not done yet')).toHaveLength(3)

    await user.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())

    // And again from outside it: a click on the overlay around the card.
    await user.click(screen.getByRole('button', { name: CHIP_SETUP }))
    const reopened = await screen.findByRole('dialog', { name: 'Set up your phone' })
    await user.click(reopened.previousElementSibling!)
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  })

  it('no action is offered for a phone nobody bound: that is an administrator’s', async () => {
    renderApp('/supervisor/agents', roster(), { role: 'SUPERVISOR' })
    expect(await screen.findByText(NO_PHONE)).toBeVisible()
    expect(screen.queryByRole('button', { name: CHIP_SETUP })).not.toBeInTheDocument()
    expect(screen.queryByText(CHIP_CONNECTING)).not.toBeInTheDocument()
  })

  // The cockpit keeps its card as it was: the same reading blocks an agent.
  it('still blocks an agent whose extension is absent, and Escape does not close it', async () => {
    const { extension, user } = renderApp('/agent', {}, { role: 'AGENT', extension: NO_EXTENSION })
    await absenceSettled(extension)

    const card = await screen.findByRole('dialog', { name: 'Set up your phone' })
    await user.keyboard('{Escape}')
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)))
    expect(card).toBeInTheDocument()
    expect(screen.getByRole('dialog', { name: 'Set up your phone' })).toBeVisible()
  })

  it('signs out an agent whose extension is absent, with the pointer', async () => {
    const { backend, extension, user, router } = renderApp(
      '/agent', {}, { role: 'AGENT', extension: NO_EXTENSION },
    )
    await absenceSettled(extension)

    const card = await screen.findByRole('dialog', { name: 'Set up your phone' })
    await user.click(within(card).getByRole('button', { name: 'Sign out' }))
    await waitFor(() => expect(router.state.location.pathname).toBe('/login'))
    expect(requested(backend, 'POST', '/auth/logout')).toHaveLength(1)
  })

  it('signs out an agent whose extension is absent, with the keyboard', async () => {
    const { backend, extension, user, router } = renderApp(
      '/agent', {}, { role: 'AGENT', extension: NO_EXTENSION },
    )
    await absenceSettled(extension)

    const card = await screen.findByRole('dialog', { name: 'Set up your phone' })
    const signOut = within(card).getByRole('button', { name: 'Sign out' })
    await tabTo(user, signOut)
    expect(signOut).toHaveFocus()
    await user.keyboard('{Enter}')
    await waitFor(() => expect(router.state.location.pathname).toBe('/login'))
    expect(requested(backend, 'POST', '/auth/logout')).toHaveLength(1)
  })

  it.each(['ADMIN', 'SUPERVISOR'] as const)(
    'keeps %s with a bound phone and no extension unblocked, with the user menu reachable',
    async (role) => {
      const { extension, user } = renderApp(
        role === 'ADMIN' ? '/admin' : '/supervisor',
        { presence: supervisorPresence() },
        { role, extension: NO_EXTENSION },
      )
      await absenceSettled(extension)

      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
      const menuButton = document.querySelector<HTMLButtonElement>(
        'header button[aria-haspopup="menu"]',
      )
      expect(menuButton).not.toBeNull()
      await user.click(menuButton!)
      expect(await screen.findByRole('menuitem', { name: 'Sign out' })).toBeVisible()
    },
  )
})

describe('the user menu sign out', () => {
  it('shows the error, keeps the session, and can be retried when sign out fails', async () => {
    let isFailing = true
    const { backend, user, router } = renderApp(
      '/agent',
      {
        handle: (request) =>
          isFailing && request.path === '/auth/logout'
            ? new Response(null, { status: 503 })
            : undefined,
      },
      { role: 'AGENT' },
    )

    const avatar = await screen.findByRole('button', { name: 'AC' })
    await user.click(avatar)
    await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Could not sign out. Try again.',
    )
    expect(router.state.location.pathname).toBe('/agent')
    expect(requested(backend, 'POST', '/auth/logout')).toHaveLength(1)

    isFailing = false
    await user.click(screen.getByRole('button', { name: 'AC' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }))
    await waitFor(() => expect(router.state.location.pathname).toBe('/login'))
    expect(requested(backend, 'POST', '/auth/logout')).toHaveLength(2)
  })
})
