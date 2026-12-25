import { act, screen } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { CallSnapshot } from '@/lib/api'
import { renderApp } from '@/test/app'
import { AGENT_ID, CALLER, callFixture, presenceFixture } from '@/test/harness'

/**
 * #1068: the call clock counts from when both sides had answered, and the
 * softphone bar and the call card, which are on screen together, show the same.
 * Every time below is in seconds on one fixed clock.
 */

type Party = CallSnapshot['parties'][number]

const START = Date.parse('2026-12-25T09:00:00.000Z')
const at = (sec: number) => new Date(START + sec * 1000).toISOString()

/** The call card's title, by the state of the agent's leg. */
const CARD_TITLE = /^(active call|calling out|incoming call)$/i

const COLLEAGUE_ID = '00000000-0000-4000-8000-0000000000a2'

beforeEach(() => {
  vi.useFakeTimers({
    toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'],
    now: START,
  })
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  delete document.documentElement.dataset.webSipPhone
})

/** The agent's own leg, answered at `answeredSec`. */
const me = (state: Party['state'], answeredSec?: number, overrides: Partial<Party> = {}): Party => ({
  partyId: 'me',
  channelId: 'me',
  role: 'ORIGINATOR',
  state,
  number: '1001',
  otherNumber: CALLER,
  agentId: AGENT_ID,
  createdAt: at(0),
  answeredAt: answeredSec === undefined ? undefined : at(answeredSec),
  ...overrides,
})

/** Somebody else's leg, answered at `answeredSec`. */
const far = (state: Party['state'], answeredSec?: number, overrides: Partial<Party> = {}): Party => ({
  partyId: 'far',
  channelId: 'far',
  role: 'TARGET',
  state,
  number: CALLER,
  createdAt: at(1),
  answeredAt: answeredSec === undefined ? undefined : at(answeredSec),
  ...overrides,
})

const callOf = (callType: CallSnapshot['callType'], ...parties: Party[]): CallSnapshot => ({
  ...callFixture('TALKING'),
  callType,
  createdAt: at(0),
  parties,
})

const realSetTimeout = globalThis.setTimeout

/** Lets requests and renders finish while the fixed clock stands still. */
const settle = () =>
  act(async () => {
    for (let i = 0; i < 20; i++) {
      await vi.advanceTimersByTimeAsync(0)
      await new Promise((resolve) => realSetTimeout(resolve, 0))
    }
  })

/** Loads the agent's page anew at `sec`, with `call` on it. */
async function openPage(sec: number, call?: CallSnapshot) {
  vi.setSystemTime(START + sec * 1000)
  const view = renderApp(
    '/agent',
    { calls: call ? [call] : [], presence: presenceFixture({ availability: 'ON_CALL' }) },
    { role: 'AGENT' },
  )
  await settle()
  let now = sec
  return {
    /** Lets the clock run to `next`; the switch then reports `call`, if given. */
    async moveTo(next: number, changed?: CallSnapshot) {
      act(() => {
        vi.advanceTimersByTime(Math.round((next - now) * 1000))
      })
      now = next
      if (changed) {
        view.backend.calls = [changed]
        await view.refetch()
        await settle()
      }
    },
    close: view.unmount,
  }
}

/** The clock an area shows, alone in its element or after "On hold · ". */
const clockIn = (area: Element | null) =>
  [...(area?.querySelectorAll('*') ?? [])]
    .map((element) => /^(?:On hold · )?(\d\d:\d\d)$/.exec(element.textContent ?? '')?.[1])
    .find(Boolean) ?? 'no clock'

const expectClocks = (expected: string) =>
  expect({
    bar: clockIn(document.querySelector('[data-softphone-bar]')),
    card: clockIn(screen.getByRole('heading', { name: CARD_TITLE }).closest('section')),
  }).toEqual({ bar: expected, card: expected })

describe('a click-to-dial, the agent’s phone answering at 1 s and the callee at 20 s', () => {
  const dialling = callOf('OUTBOUND', me('DIALING', 1), far('RINGING'))
  const talking = callOf('OUTBOUND', me('TALKING', 1), far('TALKING', 20))
  const held = callOf('OUTBOUND', me('HELD', 1), far('TALKING', 20))

  it('has no clock before the callee answers and starts at 00:00', async () => {
    const page = await openPage(2, dialling)
    expectClocks('no clock')
    await page.moveTo(19)
    expectClocks('no clock')
    await page.moveTo(20, talking)
    expectClocks('00:00')
    await page.moveTo(30)
    expectClocks('00:10')
  })

  it('keeps counting through hold, retrieve and a reload', async () => {
    const page = await openPage(20, talking)
    await page.moveTo(25, held)
    expect(screen.getByText(/^On hold · /)).toBeInTheDocument()
    expectClocks('00:05')
    await page.moveTo(40, talking)
    expect(screen.queryByText(/^On hold · /)).not.toBeInTheDocument()
    expectClocks('00:20')
    page.close()
    await openPage(50, talking)
    expectClocks('00:30')
  })
})

it('moves both clocks at the same instant, whenever each came on screen', async () => {
  // The bar is there from 0 s, the card only once the call is, at 10.4 s, and
  // the callee answers at 20.3 s, which the page learns at 20.5 s: four
  // different fractions of a second.
  const page = await openPage(0)
  await page.moveTo(10.4, callOf('OUTBOUND', me('DIALING', 10.4), far('RINGING')))
  await page.moveTo(20.5, callOf('OUTBOUND', me('TALKING', 10.4), far('TALKING', 20.3)))
  expectClocks('00:00')
  for (const [sec, clock] of [[21.2, '00:00'], [21.3, '00:01'], [21.5, '00:01'], [22.2, '00:01'], [22.3, '00:02']] as const) {
    await page.moveTo(sec)
    expectClocks(clock)
  }
})

describe('calls not placed from the page', () => {
  it('starts a hand-dialled call at 00:00, the callee’s answer being 20 ms before the agent’s', async () => {
    const page = await openPage(5, callOf('OUTBOUND', me('DIALING'), far('RINGING')))
    expectClocks('no clock')
    // Either side of a whole second of the page's clock, where counting from
    // the callee's answer would read a second more.
    await page.moveTo(15.5, callOf('OUTBOUND', me('TALKING', 15.01), far('TALKING', 14.99)))
    expectClocks('00:00')
    await page.moveTo(16)
    expectClocks('00:00')
    await page.moveTo(26)
    expectClocks('00:10')
  })

  it('starts a queue call at the agent’s answer, the caller having been answered 60 s before', async () => {
    const caller = far('TALKING', 1, { role: 'ORIGINATOR', createdAt: at(0) })
    const bot = far('RELEASED', 1, { partyId: 'bot', channelId: 'bot', number: '95002', isBotLeg: true })
    const page = await openPage(58, callOf('INBOUND', caller, bot, me('RINGING', undefined, { role: 'TARGET' })))
    expectClocks('no clock')
    await page.moveTo(61, callOf('INBOUND', caller, bot, me('TALKING', 61, { role: 'TARGET' })))
    expectClocks('00:00')
    await page.moveTo(71)
    expectClocks('00:10')
  })
})

describe('extension to extension', () => {
  // Placed from the page, the placer's phone answers by itself at 1 s; dialled
  // on the phone, it is answered with the callee.
  it.each([
    ['placed from the page', 1],
    ['dialled on the phone', 20],
  ])('starts at 00:00 on the placer’s screen, %s', async (_how, placerSec) => {
    const colleague = { number: '1002', agentId: COLLEAGUE_ID }
    const page = await openPage(
      20,
      callOf('INTERNAL', me('TALKING', placerSec), far('TALKING', 20, colleague)),
    )
    expectClocks('00:00')
    await page.moveTo(30)
    expectClocks('00:10')
  })

  it.each([
    ['placed from the page', 1],
    ['dialled on the phone', 20],
  ])('starts at 00:00 on the receiver’s screen, %s', async (_how, placerSec) => {
    const placer = { number: '1002', agentId: COLLEAGUE_ID, role: 'ORIGINATOR' as const }
    const page = await openPage(
      20,
      callOf('INTERNAL', far('TALKING', placerSec, placer), me('TALKING', 20, { role: 'TARGET' })),
    )
    expectClocks('00:00')
    await page.moveTo(30)
    expectClocks('00:10')
  })
})

describe('a call with more than one other party', () => {
  it('does not jump when a colleague takes over from the bot', async () => {
    const bot = { partyId: 'bot', channelId: 'bot', number: '95002', isBotLeg: true }
    const page = await openPage(10, callOf('INTERNAL', me('TALKING', 1), far('TALKING', 10, bot)))
    expectClocks('00:00')
    await page.moveTo(
      130,
      callOf(
        'INTERNAL',
        me('TALKING', 1),
        // Listed first: the order of the legs is not the order of the answers.
        far('TALKING', 129, { number: '1002', agentId: COLLEAGUE_ID }),
        far('RELEASED', 10, bot),
      ),
    )
    expect(screen.getAllByText('1002')).not.toHaveLength(0)
    expectClocks('02:00')
  })

  it('starts at the second one’s answer when the first never answered', async () => {
    const page = await openPage(
      20,
      callOf(
        'OUTBOUND',
        me('TALKING', 1),
        far('RELEASED', undefined, { partyId: 'first', channelId: 'first' }),
        far('TALKING', 20),
      ),
    )
    expectClocks('00:00')
    await page.moveTo(30)
    expectClocks('00:10')
  })

  it('counts from the agent’s own answer when no other answer is known', async () => {
    const page = await openPage(20, callOf('OUTBOUND', me('TALKING', 20), far('TALKING')))
    expectClocks('00:00')
    await page.moveTo(30)
    expectClocks('00:10')
  })
})
