import { describe } from 'vitest'

import type { AuditEntry } from '@/lib/ledger'
import { renderApp, waitForRows } from '@/test/app'
import { asciiRun, chineseRun, digits, longUrl, mixedNote, nestedJson } from '@/test/hostile'
import { expectLayout, expectNumbersRead, layoutTest, restoreLanguage } from '@/test/layout'

/**
 * The audit trail. The contract bounds none of its text fields: the actor's
 * name, the stored "METHOD /route" action, the target kind and the address
 * come from whoever made the request, and the detail is a stored request body
 * (the cell truncates it, so it is hostile only in what the row's neighbours
 * make of it).
 */

const id = (n: number) => `0199f3a2-7c41-7d22-9b1e-${String(n).padStart(12, '0')}`
const at = '2026-10-20T09:12:00Z'

function entry(n: number, overrides: Partial<AuditEntry> = {}): AuditEntry {
  return {
    auditId: n,
    occurredAt: at,
    actorId: id(100 + n),
    actorUsername: 'admin',
    action: 'PUT /api/v1/queues/{queueId}',
    targetKind: 'queue',
    targetId: id(200 + n),
    detail: { request: '{"displayName":"Billing","slaThresholdSec":20}' },
    ip: '192.168.31.55',
    ...overrides,
  }
}

function render(rows: AuditEntry[], total = rows.length) {
  return renderApp('/admin/audit', {
    handle: ({ path, method }) =>
      method === 'GET' && path.startsWith('/audit-logs') ? { items: rows, total } : undefined,
  })
}


restoreLanguage()

describe('audit trail with ordinary entries', () => {
  // The control: typical routes, a short request body, an IPv4 address, an
  // account whose name was deleted (its id shows instead), a no-target row, and
  // number-keyed targets that must read in full at the 1280px design width (#828).
  layoutTest('audit (ordinary data)', async (ctx) => {
    render([
      entry(1),
      entry(2, { actorUsername: undefined, action: 'POST /api/v1/users', targetKind: 'user', detail: { request: '{"username":"wei"}' } }),
      entry(3, { action: 'DELETE /api/v1/queues/{queueId}', detail: {} }),
      entry(4, { action: 'POST /api/v1/auth/logout', targetKind: '', targetId: '', detail: {} }),
      entry(5, {
        action: 'POST /api/v1/dnc-numbers',
        targetKind: 'dncNumber',
        targetId: '+8613800138000',
        detail: { request: '{"number":"138-0013-8000","reason":"Customer opt-out"}' },
      }),
      entry(6, {
        action: 'POST /api/v1/test-numbers',
        targetKind: 'testNumber',
        targetId: '+862161234567',
        detail: { request: '{"number":"021-6123-4567","note":"QA line"}' },
      }),
    ], 130)
    await waitForRows(6)
    await expectLayout(ctx)
    if (ctx.viewport.width >= 1280) {
      expectNumbersRead(ctx, 3, { maxLength: 27 })
    }
  })
})

describe('audit trail with the longest real values', () => {
  // The longest templated route the API has, an IPv6 address, an e-mail as the
  // account name and a number-keyed target: nothing hostile, only the widest
  // honest rows. At 1024px the card still fits without scrolling; at 1280px
  // the number target reads in full.
  layoutTest('audit (longest ordinary values)', async (ctx) => {
    render([
      entry(1, {
        actorUsername: 'zhang.wei@example.com',
        action: 'POST /api/v1/campaigns/{campaignId}/contacts',
        targetKind: 'campaign',
        ip: '2001:0db8:85a3:0000:0000:8a2e:0370:7334',
      }),
      entry(2, {
        action: 'DELETE /api/v1/dnc-numbers/{number}',
        targetKind: 'dncNumber',
        targetId: '+8613800138000',
        detail: {},
      }),
    ])
    await waitForRows(2)
    await expectLayout(ctx)
    if (ctx.viewport.width >= 1280) {
      expectNumbersRead(ctx, 3, { maxLength: 27 })
    }
  })
})

describe('audit trail with a long request body', () => {
  // A stored request is shown on one line and cut by the cell (CellText), so
  // the cell is contained and gives way when the table has no room for it,
  // leaving a number-keyed target readable in full at 1280px (#828).
  layoutTest('audit (long request body)', async (ctx) => {
    render([
      entry(1, {
        detail: {
          request: JSON.stringify({ contacts: Array.from({ length: 40 }, (_, i) => ({ number: `1380000${i}` })) }),
        },
      }),
      entry(2, {
        action: 'DELETE /api/v1/dnc-numbers/{number}',
        targetKind: 'dncNumber',
        targetId: '+8613800138000',
        detail: {},
      }),
      entry(3, {
        action: 'POST /api/v1/test-numbers',
        targetKind: 'testNumber',
        targetId: '+8613800138000',
        detail: { request: '{"number":"138-0013-8000"}' },
      }),
    ])
    await waitForRows(3)
    await expectLayout(ctx)
    if (ctx.viewport.width >= 1280) {
      expectNumbersRead(ctx, 3, { maxLength: 27 })
    }
  })
})

/**
 * One column at a time: the other cells keep ordinary values, so a column that
 * is fixed turns its own group green and no known issue hides another column.
 */
const columns: Array<[name: string, put: (value: string) => Partial<AuditEntry>]> = [
  ['actor', (v) => ({ actorUsername: v })],
  ['action', (v) => ({ action: `POST /${v}` })],
  ['target kind', (v) => ({ targetKind: v })],
  ['address', (v) => ({ ip: v })],
  ['request', (v) => ({ detail: { request: v } })],
]

describe('audit trail with unbreakable text in one column', () => {
  for (const [name, put] of columns) {
    layoutTest(`audit (unbreakable ${name})`, async (ctx) => {
      render([
        entry(1, put(asciiRun(6000, 1))),
        entry(2, put(chineseRun(3000))),
        entry(3, put(longUrl())),
        entry(4),
      ])
      await waitForRows(4)
      await expectLayout(ctx)
    })
  }

  layoutTest('audit (nested JSON request)', async (ctx) => {
    render([entry(1, { detail: { request: JSON.stringify(nestedJson(30)) } }), entry(2, { detail: nestedJson(30) as never })])
    await waitForRows(2)
    await expectLayout(ctx)
  })

  layoutTest('audit (mixed Chinese, English and emoji actor)', async (ctx) => {
    render([entry(1, { actorUsername: mixedNote() }), entry(2)])
    await waitForRows(2)
    await expectLayout(ctx)
  })
})

describe('audit trail with 40-digit values in one column', () => {
  for (const [name, put] of columns) {
    layoutTest(`audit (40-digit ${name})`, async (ctx) => {
      render([entry(1, put(digits(40, 1))), entry(2)])
      await waitForRows(2)
      await expectLayout(ctx)
    })
  }
})
