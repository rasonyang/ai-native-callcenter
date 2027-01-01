import { screen } from '@testing-library/react'
import { describe } from 'vitest'

import type { Callback } from '@/lib/ledger'
import i18n from '@/lib/i18n'
import { renderApp, waitForRows } from '@/test/app'
import { AGENT_ID } from '@/test/harness'
import { asciiRun, chineseRun, digits, longUrl, mixedNote, words } from '@/test/hostile'
import { expectLayout, expectNumbersRead, expectOneLine, layoutTest, restoreLanguage } from '@/test/layout'

/**
 * The callbacks queue. A callback is made by the bot from what the caller
 * said, so its message and the number it recorded are the caller's words: the
 * contract bounds neither. The row's actions (claim, call back, done, dismiss,
 * release) must stay on screen whatever those hold.
 */

const id = (n: number) => `0199f3a2-7c41-7d22-9b1e-${String(n).padStart(12, '0')}`
const OTHER_AGENT = '0199f3a2-7c41-7d22-9b1e-0000000000ff'
const at = '2026-10-20T09:12:00Z'

function callback(n: number, overrides: Partial<Callback> = {}): Callback {
  return {
    id: id(n),
    callId: id(100 + n),
    phoneNumber: '+8613800000000',
    message: 'Please call me back about the October invoice.',
    status: 'OPEN',
    createdAt: at,
    ...overrides,
  }
}

/** One of each state a row can be in, so every action set is drawn. */
function oneOfEach(overrides: Partial<Callback> = {}): Callback[] {
  return [
    callback(1, { ...overrides }),
    callback(2, { status: 'CLAIMED', handledBy: AGENT_ID, handledAt: at, lastAttemptAt: at, lastAttemptStatus: 'NO_ANSWER', ...overrides }),
    callback(3, { status: 'CLAIMED', handledBy: OTHER_AGENT, handledAt: at, ...overrides }),
    callback(4, { status: 'DONE', handledBy: AGENT_ID, lastAttemptAt: at, lastAttemptStatus: 'ANSWERED', ...overrides }),
    callback(5, { status: 'DISMISSED', handledBy: AGENT_ID, ...overrides }),
  ]
}

function render(rows: Callback[]) {
  return renderApp('/agent/callbacks', {
    handle: ({ path, method }) => (method === 'GET' && path.startsWith('/callbacks') ? { items: rows, total: 120 } : undefined),
  }, { role: 'AGENT' })
}

/** Rows are drawn, and the signed-in agent's own claimed row shows its buttons. */
async function loaded(count: number) {
  await waitForRows(count)
  await screen.findAllByRole('button', { name: i18n.t('callbacks.markDone') })
}

/** The time and the status read as one line each; the message column takes the squeeze. */
async function expectCompactRows(ctx: Parameters<typeof expectOneLine>[0]) {
  await expectLayout(ctx)
  expectOneLine(ctx, [0, 3])
}

restoreLanguage()

describe('callbacks with ordinary requests', () => {
  layoutTest('agent/callbacks (ordinary data)', async (ctx) => {
    render(oneOfEach())
    await loaded(5)
    await expectCompactRows(ctx)
    expectNumbersRead(ctx, 1)
  })

  layoutTest('agent/callbacks (2,000-character zh message and a 40-digit number)', async (ctx) => {
    // Ordinary numbers beside one hostile one: the ordinary ones read in full.
    const rows = oneOfEach({ message: chineseRun(2000, 7), phoneNumber: '+8618688886660' })
    rows[2] = { ...rows[2], phoneNumber: digits(40, 1) }
    render(rows)
    await loaded(5)
    await expectCompactRows(ctx)
    expectNumbersRead(ctx, 1)
  })
})

describe('callbacks filed for a lead', () => {
  layoutTest('agent/callbacks (lead intents)', async (ctx) => {
    const rows = oneOfEach({ leadIntent: 'MEDIUM' })
    rows[0] = { ...rows[0], leadIntent: 'HIGH', message: chineseRun(2000, 7) }
    rows[3] = { ...rows[3], message: '' }
    render(rows)
    await loaded(5)
    await expectCompactRows(ctx)
    expectNumbersRead(ctx, 1)
  })
})

describe('callbacks with caller names', () => {
  layoutTest('agent/callbacks (caller names)', async (ctx) => {
    const longName = chineseRun(80, 8)
    render([
      callback(1, { phoneNumber: '+8613800000001', callerName: '张伟' }),
      callback(2, { phoneNumber: '+8613800000002', callerName: longName }),
      callback(3, { phoneNumber: '+8613800000003' }),
    ])
    await waitForRows(3)
    await screen.findByText('张伟')
    await expectLayout(ctx)
    const nameSpan = screen.getByText(longName)
    if (nameSpan.getAttribute('title') !== longName) {
      throw new Error(`the long caller name lost its full title: ${nameSpan.getAttribute('title')}`)
    }
    if (nameSpan.scrollWidth <= nameSpan.clientWidth) {
      throw new Error('the 80-character caller name was not truncated by its cell')
    }
  })
})

describe('callbacks with hostile messages', () => {
  layoutTest('agent/callbacks (two requests in one message)', async (ctx) => {
    const message = 'Broadband quote for the office on the third floor, please call back\nSend an engineer: the router is broken'
    render([callback(1, { message })])
    await waitForRows(1)
    const cell = await screen.findByText(/router is broken/)
    // innerText is what is laid out: a line break that collapses reads as a space.
    if (cell.innerText !== message) throw new Error(`the message reads ${JSON.stringify(cell.innerText)}`)
    if (cell.scrollWidth > cell.clientWidth) throw new Error('the message is cut off')
    await expectLayout(ctx)
  })

  // The message wraps inside its cell (max-w-md).
  layoutTest('agent/callbacks (long messages)', async (ctx) => {
    render([
      callback(1, { message: asciiRun(6000, 1) }),
      callback(2, { message: chineseRun(3000, 2), status: 'CLAIMED', handledBy: AGENT_ID }),
      callback(3, { message: longUrl() }),
      callback(4, { message: mixedNote().repeat(20), status: 'CLAIMED', handledBy: AGENT_ID }),
      callback(5, { message: words(6000, 3), status: 'CLAIMED', handledBy: AGENT_ID }),
    ])
    await loaded(5)
    await expectLayout(ctx)
  })
})

describe('callbacks with hostile numbers', () => {
  layoutTest('agent/callbacks (40-digit numbers)', async (ctx) => {
    render(oneOfEach({ phoneNumber: digits(40, 1) }))
    await loaded(5)
    await expectLayout(ctx)
  })

  layoutTest('agent/callbacks (unbreakable numbers)', async (ctx) => {
    render([
      callback(1, { phoneNumber: asciiRun(6000, 4) }),
      callback(2, { phoneNumber: chineseRun(3000, 5), status: 'CLAIMED', handledBy: AGENT_ID }),
      callback(3, { phoneNumber: longUrl(), status: 'CLAIMED', handledBy: AGENT_ID }),
    ])
    await loaded(3)
    await expectLayout(ctx)
  })
})
