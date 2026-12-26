import { act, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi, type MockInstance } from 'vitest'

import { SoftphoneBar } from '@/components/softphone-bar'
import { usePresence } from '@/lib/agent'
import {
  HELLO_ATTEMPTS, HELLO_TIMEOUT_MS, PhoneBridgeProvider, usePhoneBridgeValue,
} from '@/lib/phone-bridge'
import { useLogout, useSession } from '@/lib/session'
import type { ExtensionState } from '@/lib/phone-bridge'
import {
  AGENT_ID,
  CALL_ID,
  CALLER,
  callFixture,
  installBackend,
  identityFixture,
  installFakeExtension,
  presenceFixture,
  refusal,
  renderWithProviders,
  type Backend,
  type FakeExtension,
} from '@/test/harness'

/**
 * The topbar softphone. Every assertion below is about the request that leaves
 * the browser, because that is the contract the switch sees — a control that
 * renders but no longer calls its endpoint must fail here.
 */

/** When a spied call happened, relative to every other spied call. */
function orderOf(spy: MockInstance, matches: (call: unknown[]) => boolean): number | null {
  const index = spy.mock.calls.findLastIndex((call) => matches(call as unknown[]))
  return index === -1 ? null : spy.mock.invocationCallOrder[index]
}

let extension: FakeExtension | undefined

afterEach(() => {
  extension?.uninstall()
  extension = undefined
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  delete document.documentElement.dataset.webSipPhone
})

/** The bar as it is mounted in the app shell: below the phone bridge. */
function Bar() {
  const { data: presence } = usePresence(true)
  const phone = usePhoneBridgeValue(true, presence?.extensionNumber)
  return (
    <PhoneBridgeProvider value={phone}>
      <SoftphoneBar />
    </PhoneBridgeProvider>
  )
}

/**
 * Renders the bar into the ordinary world: an agent whose phone extension is
 * installed, provisioned and registered at their own extension. A test about
 * a phone that is not there passes `extension: false` or a state of its own.
 */
async function renderBar(
  backend: Partial<Backend> & {
    extension?: false | Partial<ExtensionState>
    /** The id the extension announces, when the test is about a link. */
    extensionId?: string
    /**
     * Let the run of hellos go unanswered to its last attempt before the
     * bar is read. Until then the page does not know, and the chip says
     * "connecting", not "set up" (issue #187).
     */
    isSettled?: boolean
  } = {},
) {
  const { extension: phone, extensionId, isSettled, ...rest } = backend
  const api = installBackend(rest)
  if (isSettled) vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  if (phone !== false) {
    extension = installFakeExtension({ state: phone ?? {}, extensionId })
  }
  const view = renderWithProviders(<Bar />)
  await screen.findByRole('button', { name: /ready|break|login|on call|sign in/i })
  if (isSettled) {
    act(() => {
      vi.advanceTimersByTime(HELLO_TIMEOUT_MS * HELLO_ATTEMPTS)
    })
  }
  return { api, ...view }
}

/** Opens the presence menu and picks one item. */
async function pickPresence(
  user: ReturnType<typeof renderWithProviders>['user'],
  itemName: RegExp,
) {
  const trigger = screen.getAllByRole('button')[0]
  await user.click(trigger)
  await user.click(await screen.findByRole('menuitem', { name: itemName }))
}

describe('presence', () => {
  it('signs in when signed out', async () => {
    const { api, user } = await renderBar({
      presence: presenceFixture({ state: 'LOGGED_OUT', availability: 'LOGGED_OUT' }),
    })
    await user.click(screen.getByRole('button', { name: /sign in/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: '/agent/login', body: undefined }),
      ),
    )
  })

  it('goes ready from the menu', async () => {
    const { api, user } = await renderBar({
      presence: presenceFixture({ state: 'NOT_READY', availability: 'NOT_READY', reason: 'BREAK' }),
    })
    await pickPresence(user, /go ready/i)
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: '/agent/ready' }),
      ),
    )
  })

  it('goes not-ready with the chosen reason', async () => {
    const { api, user } = await renderBar()
    await pickPresence(user, /^break$/i)
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/agent/not-ready',
          body: { reason: 'BREAK' },
        }),
      ),
    )
  })

  it('signs out from the menu', async () => {
    const { api, user } = await renderBar()
    await pickPresence(user, /sign out/i)
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: '/agent/logout' }),
      ),
    )
  })

  it('puts the state colour on the dot, not on the label', async () => {
    await renderBar()
    const trigger = screen.getAllByRole('button')[0]
    const dot = trigger.querySelector('span[style*="background-color"]')
    expect(dot).not.toBeNull()
    // No descendant may paint the label text with a state colour.
    expect(trigger.querySelector('span[style*="color:"]:not([style*="background-color"])')).toBeNull()
  })
})

function mutedCall() {
  const call = callFixture('TALKING')
  call.parties[1].isMuted = true
  return call
}

const SECOND_CALL_ID = '00000000-0000-4000-8000-0000000000c2'

/** A call ringing the agent, on a leg of its own: every offer is a new leg. */
function offer(callId: string, partyId: string) {
  const call = callFixture('RINGING')
  call.callId = callId
  call.parties[1].partyId = partyId
  return call
}

/** The answer requests the page has sent, in order. */
const answers = (api: Backend) =>
  api.commands.filter((r) => r.path.endsWith('/answer')).map((r) => r.path)

const answerButton = () => screen.getByRole('button', { name: /^answer$/i })

describe('call controls', () => {
  it.each([
    ['answers a ringing call', callFixture('RINGING'), /^answer$/i, 'answer'],
    ['holds an established call', callFixture('TALKING'), /^hold$/i, 'hold'],
    ['retrieves a held call', callFixture('HELD'), /resume/i, 'retrieve'],
    ['hangs up', callFixture('TALKING'), /hang up/i, 'hangup'],
    ['mutes the agent', callFixture('TALKING'), /^mute$/i, 'mute'],
    ['unmutes once the switch reports the leg muted', mutedCall(), /^unmute$/i, 'unmute'],
  ])('%s', async (_case, call, button, action) => {
    const { api, user } = await renderBar({ calls: [call] })
    await user.click(await screen.findByRole('button', { name: button }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: `/calls/${CALL_ID}/${action}` }),
      ),
    )
  })

  it('transfers to a typed destination', async () => {
    const { api, user } = await renderBar({ calls: [callFixture('TALKING')] })
    await user.click(await screen.findByRole('button', { name: /^transfer$/i }))
    const menu = await screen.findByRole('menu')
    await user.type(within(menu).getByLabelText(/extension/i), '3001')
    await user.click(within(menu).getByRole('button', { name: /^transfer$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: `/calls/${CALL_ID}/transfer`,
          body: { destination: '3001' },
        }),
      ),
    )
  })

  it('shows the caller and the direction', async () => {
    await renderBar({ calls: [callFixture('TALKING')] })
    expect(await screen.findByText(CALLER)).toBeInTheDocument()
  })

  // No word for the absence of a call, not even "Idle" (issue #396).
  it('leaves the call field empty with no call', async () => {
    await renderBar()
    expect(document.querySelector('[data-softphone-bar] [data-call-field]')).toBeEmptyDOMElement()
  })

  it('cannot mute or hang up with no call', async () => {
    await renderBar()
    expect(await screen.findByRole('button', { name: /^mute$/i })).toBeDisabled()
    expect(screen.getByRole('button', { name: /hang up/i })).toBeDisabled()
  })

  /**
   * The rule of the button: it is dark from the press until the offer it
   * answered is over, and only for that offer. The page is never reloaded.
   */
  describe('one offer after another', () => {
    /** Offers the first call and presses the button on it. */
    async function answerFirstOffer(handle?: Backend['handle']) {
      const view = await renderBar({ calls: [offer(CALL_ID, 'leg-1')], handle })
      await view.user.click(await screen.findByRole('button', { name: /^answer$/i }))
      await waitFor(() => expect(answers(view.api)).toEqual([`/calls/${CALL_ID}/answer`]))
      return view
    }

    it('stays disabled while the phone has not picked up the call it answered', async () => {
      const { refetch } = await answerFirstOffer()
      await refetch()
      expect(answerButton()).toBeDisabled()
    })

    it.each([
      ['the next call after a moment with none', SECOND_CALL_ID, true],
      ['the next call in the same refetch', SECOND_CALL_ID, false],
      ['the same call after it rang out', CALL_ID, true],
      ['the same call, offered again in the same refetch', CALL_ID, false],
    ])('answers %s', async (_case, callId, hasGap) => {
      const { api, user, refetch } = await answerFirstOffer()
      if (hasGap) {
        api.calls = []
        await refetch()
        await waitFor(() => expect(screen.queryByRole('button', { name: /^answer$/i })).toBeNull())
      }
      api.calls = [offer(callId, 'leg-2')]
      await refetch()
      await waitFor(() => expect(answerButton()).toBeEnabled(), { timeout: 1_000 })
      await user.click(answerButton())
      await waitFor(() =>
        expect(answers(api)).toEqual([`/calls/${CALL_ID}/answer`, `/calls/${callId}/answer`]),
      )
    })

    it('is enabled again when the request fails', async () => {
      await answerFirstOffer((r) =>
        r.path.endsWith('/answer') ? refusal(502, 'SWITCH_UNAVAILABLE') : undefined,
      )
      await waitFor(() => expect(answerButton()).toBeEnabled(), { timeout: 1_000 })
    })

    it('is disabled while the request of the second call runs, not that of the first', async () => {
      const { api, user, refetch } = await answerFirstOffer((r) =>
        r.path.endsWith('/answer') ? new Promise(() => {}) : undefined,
      )
      expect(answerButton()).toBeDisabled()
      api.calls = [offer(SECOND_CALL_ID, 'leg-2')]
      await refetch()
      await waitFor(() => expect(answerButton()).toBeEnabled(), { timeout: 1_000 })
      await user.click(answerButton())
      await waitFor(() => expect(answers(api)).toHaveLength(2))
      expect(answerButton()).toBeDisabled()
    })
  })
})

/**
 * A call this agent placed themselves, and an internal call where the other
 * party is an agent too. The bar used to read the first party carrying an
 * agentId as "me", and to treat DIALING as ringing — together that put an
 * Answer button on the screen of whoever had just dialled, and showed the
 * person being rung their caller's leg instead of their own.
 */
const OTHER_AGENT_ID = '00000000-0000-4000-8000-0000000000a2'

function placedByThisAgent() {
  const call = callFixture('DIALING')
  return {
    ...call,
    callType: 'INTERNAL' as const,
    parties: [{ ...call.parties[1], role: 'ORIGINATOR' as const, number: '1008', otherNumber: '1002' }],
  }
}

function rungByAnotherAgent() {
  const call = callFixture('RINGING')
  const at = new Date().toISOString()
  return {
    ...call,
    callType: 'INTERNAL' as const,
    parties: [
      // The placer first, which is what made the naive lookup pick them.
      { partyId: 'pa', channelId: 'placer', role: 'ORIGINATOR' as const, state: 'DIALING' as const,
        number: '1002', otherNumber: '1008', agentId: OTHER_AGENT_ID, createdAt: at },
      { partyId: 'pb', channelId: 'callee', role: 'TARGET' as const, state: 'RINGING' as const,
        number: '1008', otherNumber: '1002', agentId: AGENT_ID, createdAt: at },
    ],
  }
}

describe('who the bar thinks it belongs to', () => {
  it('offers nothing to answer on a call this agent placed', async () => {
    await renderBar({ calls: [placedByThisAgent()], presence: presenceFixture({ availability: 'ON_CALL' }) })
    await screen.findByText(/1002/)
    expect(screen.queryByRole('button', { name: /^answer$/i })).not.toBeInTheDocument()
  })

  it('answers on behalf of the agent being rung, not the one dialling', async () => {
    const { api, user } = await renderBar({
      calls: [rungByAnotherAgent()],
      presence: presenceFixture({ availability: 'ON_CALL' }),
    })
    await user.click(await screen.findByRole('button', { name: /^answer$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: `/calls/${CALL_ID}/answer` }),
      ),
    )
  })
})

describe('dialler', () => {
  it('composes a number on the keypad and dials it', async () => {
    const { api, user } = await renderBar()
    await user.click(await screen.findByRole('button', { name: /keypad/i }))
    const pad = await screen.findByRole('dialog')
    const press = (digit: string) =>
      user.click(within(pad).getByRole('button', { name: digit }))
    await press('9')
    await press('5')
    await press('0')
    await press('1')
    await press('1')
    expect(within(pad).getByLabelText(/customer number/i)).toHaveValue('95011')
    await user.click(within(pad).getByRole('button', { name: /^dial$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/calls',
          body: { kind: 'AGENT_OUTBOUND', to: '95011' },
        }),
      ),
    )
  })

  it('sends tones instead of dialling while a call is up', async () => {
    const { api, user } = await renderBar({ calls: [callFixture('TALKING')] })
    await user.click(await screen.findByRole('button', { name: /keypad/i }))
    const pad = await screen.findByRole('dialog')
    await user.click(within(pad).getByRole('button', { name: '5' }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: `/calls/${CALL_ID}/dtmf`,
          body: { digits: '5' },
        }),
      ),
    )
    // No second call may be placed from inside a live one.
    expect(within(pad).queryByRole('button', { name: /^dial$/i })).toBeNull()
    expect(api.commands.some((c) => c.method === 'POST' && c.path === '/calls')).toBe(false)
  })

  // On a call the agent placed, the number they dialled is on their own leg;
  // reading only "the other party" left the bar saying Unknown number for a
  // call whose panels named it correctly (seen live).
  it('names the number on a call the agent placed', async () => {
    const call = callFixture('TALKING')
    await renderBar({
      calls: [
        {
          ...call,
          callType: 'INTERNAL',
          parties: [
            {
              ...call.parties[1],
              role: 'ORIGINATOR',
              number: '1008',
              otherNumber: '1007',
              agentId: AGENT_ID,
            },
          ],
        },
      ],
    })
    expect(await screen.findByText('1007')).toBeInTheDocument()
    expect(screen.queryByText(/unknown number/i)).toBeNull()
  })
})

/**
 * The phone the bar reports on.
 *
 * An agent types no credentials anywhere: signing in mints a SIP session and
 * hands it to the extension, signing out takes it back, and the chip says
 * whether the two ever met. The switch's own answer is what gates READY —
 * a queue cannot offer a call to a phone that is not registered.
 */
describe('the phone', () => {
  // A phone that reloaded with its credentials earns no new session: minting
  // would flush the registration it already has. phone-bridge.test.tsx pins
  // the minting rules; this is the bar's reading of the result.
  it('names the extension it is registered at, and provisions nothing', async () => {
    const { api } = await renderBar()
    const chip = await screen.findByTitle('Phone ready · 1001')
    expect(chip).toHaveTextContent('Phone ready · 1001')
    expect(api.commands.some((r) => r.path === '/agent/sip-session')).toBe(false)
  })

  // Not knowing is not a diagnosis: before the first hello is answered or
  // has run out, the chip waits instead of sending the agent to set up.
  it('says connecting, not set up, while the first hellos are unanswered', async () => {
    await renderBar({ extension: false })
    expect(await screen.findByText(/connecting/i)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /set up phone/i })).toBeNull()
  })

  it('offers setup instead when no extension answers', async () => {
    await renderBar({ extension: false, isSettled: true })
    expect(await screen.findByRole('button', { name: /set up phone/i })).toBeInTheDocument()
  })

  // A browser that once ran the extension, with nothing marking this page
  // now, has nothing to reload into: "Set up phone" from the first paint,
  // never "lost contact" (issue #75).
  it('offers setup, never lost contact, when nothing has marked the page', async () => {
    window.localStorage.setItem('aicc.phone.extensionSeen', '1')
    await renderBar({ extension: false, isSettled: true })
    expect(await screen.findByRole('button', { name: /set up phone/i })).toBeInTheDocument()
    expect(screen.queryByText(/lost contact/i)).toBeNull()
    window.localStorage.removeItem('aicc.phone.extensionSeen')
  })

  // The chip's reading (phone.test.ts) is what gates READY in the menu.
  it.each([
    ['a phone with no registration on the switch', { isDeviceRegistered: false, deviceAccount: null },
      { registration: 'UNREGISTERED' as const, credentialSource: 'NONE' as const, account: null }, false],
    ['a registered phone', {}, {}, true],
    ['an overridden phone at the agent’s own extension', {},
      { credentialSource: 'MANUAL' as const, provisionStatus: 'OVERRIDDEN' as const }, true],
    ['an override onto another extension', {},
      { credentialSource: 'MANUAL' as const, account: '1002', provisionStatus: 'OVERRIDDEN' as const },
      false],
  ])('with %s, go ready is enabled: %s', async (_case, presence, phone, isAllowed) => {
    const { user } = await renderBar({
      presence: presenceFixture({
        state: 'NOT_READY', availability: 'NOT_READY', reason: 'BREAK', ...presence,
      }),
      extension: phone,
    })
    await user.click(
      screen.getAllByRole('button').find((b) => b.getAttribute('aria-haspopup') === 'menu')!,
    )
    const goReady = await screen.findByRole('menuitem', { name: /go ready/i })
    if (isAllowed) expect(goReady).not.toHaveAttribute('data-disabled')
    else expect(goReady).toHaveAttribute('data-disabled')
  })

  /**
   * Somebody saved a manual account in the extension's Options while a
   * provisioned session was held. The phone works; it is just not using what
   * this page gave it, and the way back is that same Options page.
   */
  it('says when the extension is running on a manual override', async () => {
    await renderBar({
      extensionId: 'ponmlkjihgfedcbaponmlkjihgfedcba',
      extension: {
        credentialSource: 'MANUAL',
        account: '1001',
        registration: 'REGISTERED',
        provisionStatus: 'OVERRIDDEN',
      },
    })
    expect(await screen.findByText(/manual override/i)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /extension options/i })).toHaveAttribute(
      'href',
      'chrome-extension://ponmlkjihgfedcbaponmlkjihgfedcba/options.html#account',
    )
    // Replacing the credential is exactly what must not be offered here.
    expect(screen.queryByRole('button', { name: /re-provision|retry/i })).toBeNull()
  })

  // The platform takes an agent out of the queue when their phone goes away,
  // and the reason reads like every other reason it sets.
  it('names the reason when a lost phone is what made them not-ready', async () => {
    installBackend({
      presence: presenceFixture({
        state: 'NOT_READY',
        availability: 'NOT_READY',
        reason: 'DEVICE_LOST',
        isDeviceRegistered: false,
        deviceAccount: null,
      }),
    })
    extension = installFakeExtension({
      state: { registration: 'UNREGISTERED', account: null, credentialSource: 'NONE' },
    })
    renderWithProviders(<Bar />)
    expect(await screen.findByRole('button', { name: /phone lost/i })).toBeInTheDocument()
  })

  it('says so when the account has no extension bound to it', async () => {
    await renderBar({
      sipSession: null,
      presence: presenceFixture({ isDeviceRegistered: false, deviceAccount: null }),
      extension: { credentialSource: 'NONE', account: null, registration: 'UNREGISTERED' },
    })
    expect(await screen.findByText(/no extension is bound/i)).toBeInTheDocument()
  })
})

// The shell's own wiring: only the page of an account with an agent identity
// (presence answers for it) talks to a phone, and the context is provided to
// everybody below either way.
function SignOutProbe() {
  const { data: user } = useSession()
  const { data: presence } = usePresence(Boolean(user))
  const phone = usePhoneBridgeValue(Boolean(presence), presence?.extensionNumber, presence?.sipDomain)
  return (
    <PhoneBridgeProvider value={phone}>
      <LogoutButton />
    </PhoneBridgeProvider>
  )
}

function LogoutButton() {
  const { data: user } = useSession()
  const logout = useLogout()
  return (
    <button type="button" disabled={!user} onClick={() => logout.mutate()}>
      sign out
    </button>
  )
}


/**
 * Signing out of the web session signs the phone out with it: the extension is
 * told to drop the credentials, and the session ends.
 *
 * Revoking the SIP session is the server's half, done after the agent has been
 * signed out of presence. The browser did it itself once, and flushing the
 * registration while the agent was still READY put a DEVICE_LOST in the record
 * of every clean sign-out.
 */
describe('signing out of everything', () => {
  // Revoking the registration is the server's, after it has signed the agent
  // out; a DELETE from here reported a phone lost by an agent still READY.
  it('deprovisions the phone after the web session ends, and revokes nothing itself', async () => {
    const api = installBackend()
    extension = installFakeExtension()
    const postMessage = vi.spyOn(window, 'postMessage')
    const { user } = renderWithProviders(<SignOutProbe />)
    await waitFor(() => expect(screen.getByRole('button')).toBeEnabled())

    await user.click(screen.getByRole('button'))
    await waitFor(() => {
      expect(api.requests).toContainEqual(
        expect.objectContaining({ method: 'POST', path: '/auth/logout' }),
      )
      const logoutAt = orderOf(globalThis.fetch as unknown as MockInstance, (call) =>
        String(call[0]).endsWith('/auth/logout'),
      )
      const deprovisionAt = orderOf(postMessage, (call) =>
        (call[0] as { type?: string }).type === 'deprovision',
      )
      expect(logoutAt).not.toBeNull()
      expect(deprovisionAt).not.toBeNull()
      expect(logoutAt!).toBeLessThan(deprovisionAt!)
    })
    expect(api.requests.some((r) => r.method === 'DELETE')).toBe(false)
  })

  it('signs out an account that has no phone at all', async () => {
    const api = installBackend({ session: identityFixture({ role: 'SUPERVISOR' }) })
    const { user } = renderWithProviders(<SignOutProbe />)
    await waitFor(() => expect(screen.getByRole('button')).toBeEnabled())
    await user.click(screen.getByRole('button'))
    await waitFor(() =>
      expect(api.requests).toContainEqual(
        expect.objectContaining({ method: 'POST', path: '/auth/logout' }),
      ),
    )
    expect(api.requests.some((r) => r.path === '/agent/sip-session')).toBe(false)
  })
})
