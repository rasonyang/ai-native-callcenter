import { screen } from '@testing-library/react'
import { describe } from 'vitest'

import type { Callback } from '@/lib/ledger'
import { renderApp, waitForRows } from '@/test/app'
import { asciiRun, chineseRun, digits, longUrl, mixedNote } from '@/test/hostile'
import { expectLayout, expectNumbersRead, expectOneLine, layoutTest, restoreLanguage } from '@/test/layout'

/**
 * The team's callback queue. The message and the number are the caller's
 * words, unbounded by the contract; the claimant's name is a display name; the
 * last attempt is a sentence. A pager sits under the table (120 rows).
 */

const id = (n: number) => `0199f3a2-7c41-7d22-9b1e-${String(n).padStart(12, '0')}`
const at = '2026-10-20T09:12:00Z'
const AGENT = id(900)
const GONE = id(901)
const NAME = 'Mina Chen-Whitfield'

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

function oneOfEach(overrides: Partial<Callback> = {}): Callback[] {
  return [
    callback(1, { ...overrides }),
    callback(2, { status: 'CLAIMED', handledBy: AGENT, handledByName: NAME, lastAttemptAt: at, lastAttemptStatus: 'NO_ANSWER', ...overrides }),
    callback(3, { status: 'CLAIMED', handledBy: GONE, ...overrides }),
    callback(4, { status: 'DONE', handledBy: AGENT, handledByName: NAME, lastAttemptAt: at, lastAttemptStatus: 'ANSWERED', ...overrides }),
    callback(5, { status: 'DISMISSED', handledBy: AGENT, handledByName: NAME, ...overrides }),
  ]
}

function render(rows: Callback[], role: 'ADMIN' | 'SUPERVISOR' = 'ADMIN') {
  return renderApp('/admin/callbacks', {
    handle: ({ path, method }) => {
      if (method !== 'GET') return undefined
      return path.startsWith('/callbacks') ? { items: rows, total: 120 } : undefined
    },
  }, { role })
}

async function loaded(count: number) {
  await waitForRows(count)
  await screen.findAllByText('Mina Chen-Whitfield')
}

/** The time and the status read as one line each; the message column takes the squeeze. */
async function expectCompactRows(ctx: Parameters<typeof expectOneLine>[0]) {
  await expectLayout(ctx)
  expectOneLine(ctx, [0, 3])
}

restoreLanguage()

describe('team callbacks with ordinary requests', () => {
  layoutTest('admin/callbacks (ordinary data)', async (ctx) => {
    render(oneOfEach())
    await loaded(5)
    await expectCompactRows(ctx)
    expectNumbersRead(ctx, 1)
  })

  layoutTest('admin/callbacks (supervisor)', async (ctx) => {
    render(oneOfEach(), 'SUPERVISOR')
    await loaded(5)
    await expectLayout(ctx)
  })
})

describe('team callbacks filed for a lead', () => {
  layoutTest('admin/callbacks (lead intents)', async (ctx) => {
    const rows = oneOfEach({ leadIntent: 'MEDIUM' })
    rows[0] = { ...rows[0], leadIntent: 'HIGH', message: chineseRun(2000, 7) }
    rows[3] = { ...rows[3], message: '' }
    render(rows)
    await loaded(5)
    await expectCompactRows(ctx)
    expectNumbersRead(ctx, 1)
  })
})

describe('team callbacks with caller names', () => {
  layoutTest('admin/callbacks (caller names)', async (ctx) => {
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

describe('team callbacks with hostile messages', () => {
  layoutTest('admin/callbacks (two requests in one message)', async (ctx) => {
    const message = 'Broadband quote for the office on the third floor, please call back\nSend an engineer: the router is broken'
    render([callback(1, { message })])
    await waitForRows(1)
    const cell = await screen.findByText(/router is broken/)
    // innerText is what is laid out: a line break that collapses reads as a space.
    if (cell.innerText !== message) throw new Error(`the message reads ${JSON.stringify(cell.innerText)}`)
    if (cell.scrollWidth > cell.clientWidth) throw new Error('the message is cut off')
    await expectLayout(ctx)
  })

  layoutTest('admin/callbacks (2,000-character zh message)', async (ctx) => {
    render(oneOfEach({ message: chineseRun(2000, 7) }))
    await loaded(5)
    await expectCompactRows(ctx)
  })

  layoutTest('admin/callbacks (long messages)', async (ctx) => {
    render([
      callback(1, { message: asciiRun(6000, 1) }),
      callback(2, { message: chineseRun(3000, 2), status: 'CLAIMED', handledBy: AGENT, handledByName: NAME }),
      callback(3, { message: longUrl() }),
      callback(4, { message: mixedNote().repeat(20), status: 'CLAIMED', handledBy: AGENT, handledByName: NAME }),
    ])
    await loaded(4)
    await expectLayout(ctx)
  })
})

describe('team callbacks with hostile numbers', () => {
  layoutTest('admin/callbacks (40-digit numbers)', async (ctx) => {
    render(oneOfEach({ phoneNumber: digits(40, 1) }))
    await loaded(5)
    await expectCompactRows(ctx)
  })

  layoutTest('admin/callbacks (2,000-character zh message and a 40-digit number)', async (ctx) => {
    // Ordinary numbers beside one hostile one: the ordinary ones read in full.
    const rows = oneOfEach({ message: chineseRun(2000, 7), phoneNumber: '+8618688886660' })
    rows[2] = { ...rows[2], phoneNumber: digits(40, 1) }
    render(rows)
    await loaded(5)
    await expectCompactRows(ctx)
    expectNumbersRead(ctx, 1)
  })

  layoutTest('admin/callbacks (unbreakable numbers)', async (ctx) => {
    render([
      callback(1, { phoneNumber: asciiRun(6000, 4), status: 'CLAIMED', handledBy: AGENT, handledByName: NAME }),
      callback(2, { phoneNumber: chineseRun(3000, 5), status: 'CLAIMED', handledBy: AGENT, handledByName: NAME }),
      callback(3, { phoneNumber: longUrl(), status: 'CLAIMED', handledBy: AGENT, handledByName: NAME }),
    ])
    await loaded(3)
    await expectLayout(ctx)
  })
})
