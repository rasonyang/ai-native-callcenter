import { screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'

import i18n from '@/lib/i18n'
import type { CDR, RecordingRow, TranscriptLine } from '@/lib/ledger'
import { renderApp } from '@/test/app'
import { asciiRun, chineseRun, digits, longUrl, mixedNote, nestedJson } from '@/test/hostile'
import { expectLayout, LayoutViolation, layoutTest, restoreLanguage, settle, type LayoutContext } from '@/test/layout'

/**
 * One call's page: the journey, the facts, the call's userData (written by
 * flows and integrations, so any JSON), the recording and the transcript. It
 * has no table, so the page-scroll rule is the shared check; a card whose
 * content spills out of it is checked here, since a spill that still fits the
 * page would otherwise go unseen.
 */

const CALL_ID = '0199f3a2-7c41-7d22-9b1e-5a2f4c8d1e07'
const at = '2026-10-20T09:12:00Z'

function cdr(overrides: Partial<CDR> = {}): CDR {
  return {
    callId: CALL_ID,
    startedAt: at,
    endedAt: '2026-10-20T09:17:00Z',
    callType: 'INBOUND',
    fromNumber: '+861083550341',
    toNumber: '95001',
    did: '95001',
    ringSec: 3,
    botSec: 40,
    queueWaitSec: 12,
    talkSec: 245,
    billSec: 300,
    totalSec: 300,
    status: 'ANSWERED',
    hangupCause: 'NORMAL_CLEARING',
    isContained: false,
    hasRecording: true,
    recordingState: 'STORED',
    legs: [
      { kind: 'TRUNK', label: 'carrier', durationSec: 2 },
      { kind: 'BOT', label: 'novanet_support', durationSec: 40 },
      { kind: 'QUEUE', label: 'support-zh', durationSec: 12 },
      { kind: 'AGENT', label: '1001', durationSec: 245 },
    ],
    userData: { ticketId: 'ORD-10391', language: 'zh', botReason: 'TRANSFER' },
    ...overrides,
  }
}

function recording(overrides: Partial<RecordingRow> = {}): RecordingRow {
  return {
    id: '0199f3a2-7c41-7d22-9b1e-00000000aa01',
    callId: CALL_ID,
    backend: 'S3',
    objectKey: 'recordings/2026/10/20/call.wav',
    sizeBytes: 5_242_880,
    durationSec: 300,
    format: 'WAV',
    createdAt: at,
    ...overrides,
  }
}

function line(seq: number, overrides: Partial<TranscriptLine> = {}): TranscriptLine {
  return {
    seq,
    occurredAt: `2026-10-20T09:12:${String(seq * 5).padStart(2, '0')}Z`,
    speaker: seq % 2 ? 'CUSTOMER' : 'BOT',
    kind: 'TEXT',
    content: { text: 'Hello, how can I help?' },
    offsetMs: seq * 5000,
    source: 'MODEL',
    ...overrides,
  }
}

const ordinaryTranscript = (): TranscriptLine[] => [
  line(1, { content: { text: 'Hi, I was charged twice this month.' } }),
  line(2, { content: { text: 'I am sorry to hear that. Let me look at your account.' } }),
  line(3, { kind: 'TOOL_CALL', content: { name: 'lookup_account' } }),
  line(4, { kind: 'TOOL_RESULT', content: { name: 'lookup_account' } }),
  line(5, { speaker: 'HUMAN_AGENT', content: { text: '好的，我马上帮您处理退款。' } }),
]

function render(
  detail: { cdr?: CDR; transcript?: TranscriptLine[]; recordings?: RecordingRow[] } = {},
) {
  const body = {
    cdr: detail.cdr ?? cdr(),
    transcript: detail.transcript ?? ordinaryTranscript(),
    recordings: detail.recordings ?? [recording()],
  }
  return renderApp(`/admin/cdr/${CALL_ID}`, {
    handle: ({ path, method }) => (method === 'GET' && path === `/cdrs/${CALL_ID}` ? body : undefined),
  })
}

/** The page has drawn the call (its id and transcript heading are there). */
async function drawn() {
  // Within the page: the top bar's breadcrumb ends in the id too.
  await within(await screen.findByRole('main')).findByText(CALL_ID)
  await screen.findByText(i18n.t('cdr.transcript'))
}

/**
 * The call id in the page header is whole and on one line, whatever the title
 * beside it holds: never cut, and never squeezed into a column of one
 * character per line (#714).
 */
async function expectIdOnOneLine(ctx: LayoutContext) {
  await settle()
  const main = document.querySelector('main')
  const id = [...(main?.querySelectorAll('code') ?? [])].find((el) => el.textContent === CALL_ID)
  if (!main || !id) throw new Error('the call id is not on the page as an item of its own')
  const tops = new Set<number>()
  const range = document.createRange()
  range.selectNodeContents(id)
  for (const rect of range.getClientRects()) if (rect.width > 0) tops.add(Math.round(rect.top))
  const problems: string[] = []
  if (tops.size !== 1) problems.push(`wraps onto ${tops.size} lines`)
  if (id.scrollWidth > id.clientWidth + 1) {
    problems.push(`is cut: needs ${id.scrollWidth}px, has ${id.clientWidth}px`)
  }
  const box = id.getBoundingClientRect()
  const page = main.getBoundingClientRect()
  if (box.left < page.left - 1 || box.right > page.right + 1) {
    problems.push(`lies at ${Math.round(box.left)}..${Math.round(box.right)}, outside the page ${Math.round(page.left)}..${Math.round(page.right)}`)
  }
  if (problems.length > 0) {
    throw new LayoutViolation(
      `${ctx.screen} @ ${ctx.viewport.width}x${ctx.viewport.height} [${ctx.lang}]: the call id ${problems.join('; ')}`,
    )
  }
}

/** No card on the page has content wider than itself. */
async function expectCardsContain(ctx: LayoutContext) {
  await settle()
  const spills = [...document.querySelectorAll('main .rounded-md.border')]
    .filter((card) => card.scrollWidth > card.clientWidth + 1)
    .map((card) => {
      const heading = card.querySelector('h2')?.textContent
      const right = card.getBoundingClientRect().right
      // The elements that stick out are who to fix; the card is only where it shows.
      const outside = [...card.querySelectorAll('*')]
        .filter((el) => el.getBoundingClientRect().right > right + 1 || el.scrollWidth > el.clientWidth + 1)
        .slice(0, 3)
        .map((el) => `<${el.tagName.toLowerCase()}> "${(el.textContent ?? '').slice(0, 40)}"`)
      return `  [card-contains-content] card "${heading}" is ${card.clientWidth}px wide, its content ${card.scrollWidth}px; overflowing: ${outside.join('; ')}`
    })
  if (spills.length > 0) {
    throw new LayoutViolation(
      `${ctx.screen} @ ${ctx.viewport.width}x${ctx.viewport.height} [${ctx.lang}]\n${spills.join('\n')}`,
    )
  }
}

async function check(ctx: LayoutContext) {
  await expectLayout(ctx)
  await expectCardsContain(ctx)
  await expectIdOnOneLine(ctx)
}


restoreLanguage()

describe('call detail with an ordinary call', () => {
  // The control: a transferred call with a short transcript and a few userData keys.
  layoutTest('cdr/$callId (ordinary data)', async (ctx) => {
    render()
    await drawn()
    await check(ctx)
  })
})

describe('call detail with a call the platform placed', () => {
  // from = did = the line it went out from; to = the customer.
  const outbound = () =>
    cdr({
      callType: 'OUTBOUND',
      fromNumber: '100200',
      toNumber: '13800000000',
      did: '100200',
      legs: [{ kind: 'BOT', label: 'collections', durationSec: 40 }],
    })

  layoutTest('cdr/$callId (AI outbound)', async (ctx) => {
    render({ cdr: outbound() })
    await drawn()
    await check(ctx)
  })

  it('titles the call from the DID to the customer and lists the DID as a fact', async () => {
    render({ cdr: outbound() })
    await drawn()
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('100200 → 13800000000')
    const label = screen.getByText(i18n.t('cdr.did'), { selector: 'dt' })
    expect(label.nextElementSibling).toHaveTextContent('100200')
  })
})

describe('call detail with hostile userData, facts and hangup cause', () => {
  // userData is arbitrary JSON from flows and integrations: a key and a value
  // with no break opportunity, a URL, a value nested 30 deep (shown as one
  // line of JSON), Chinese with no punctuation.
  // One field at a time, so a fixed one turns its own group green. A value
  // nested 30 deep scrolls inside its own box, so that group passes.
  const hostile: Array<[name: string, call: () => CDR]> = [
    ['hangup cause', () => cdr({ hangupCause: asciiRun(6000, 31) })],
    ['userData value', () => cdr({ userData: { token: asciiRun(6000, 2), crmLookup: longUrl(), note: chineseRun(3000) } })],
    ['userData key', () => cdr({ userData: { [asciiRun(300, 1)]: 'x', [chineseRun(100, 5)]: digits(40) } })],
    ['userData nested JSON', () => cdr({ userData: { context: nestedJson(30), summary: mixedNote() } })],
  ]
  for (const [name, call] of hostile) {
    layoutTest(`cdr/$callId facts and userData (${name})`, async (ctx) => {
      render({ cdr: call() })
      await drawn()
      await check(ctx)
    })
  }
})

describe('call detail with hostile leg labels', () => {
  // A leg's label is a queue name, an extension or a dialled number: the
  // dialled number of a DIALING leg is whatever the customer's number was.
  layoutTest('cdr/$callId journey', async (ctx) => {
    render({
      cdr: cdr({
        legs: [
          { kind: 'TRUNK', label: asciiRun(300, 11), durationSec: 2 },
          { kind: 'BOT', label: asciiRun(6000, 12), durationSec: 40 },
          { kind: 'QUEUE', label: chineseRun(3000, 13), durationSec: 12 },
          { kind: 'AGENT', label: digits(40, 14), durationSec: 245 },
          { kind: 'DIALING', label: longUrl(), durationSec: 5 },
        ],
      }),
    })
    await drawn()
    await check(ctx)
  })
})

describe('call detail with 40-digit numbers in the title', () => {
  layoutTest('cdr/$callId title (40-digit numbers)', async (ctx) => {
    render({ cdr: cdr({ fromNumber: digits(40, 21), did: digits(40, 22), toNumber: digits(40, 22) }) })
    await drawn()
    await check(ctx)
  })

  layoutTest('cdr/$callId title (unbreakable numbers)', async (ctx) => {
    render({ cdr: cdr({ fromNumber: asciiRun(6000, 23), toNumber: longUrl(), did: longUrl() }) })
    await drawn()
    await check(ctx)
  })
})

describe('call detail with a hostile transcript', () => {
  // Every kind of line: text a customer or a bot said without a space, a URL
  // the bot read out, a tool whose name is long, mixed zh/en/emoji.
  layoutTest('cdr/$callId transcript', async (ctx) => {
    render({
      transcript: [
        line(1, { content: { text: asciiRun(6000, 41) } }),
        line(2, { content: { text: chineseRun(3000, 42) } }),
        line(3, { content: { text: longUrl() } }),
        line(4, { content: { text: mixedNote() } }),
        line(5, { kind: 'TOOL_CALL', content: { name: asciiRun(300, 43) } }),
        line(6, { kind: 'TOOL_RESULT', content: { name: asciiRun(300, 44) } }),
        line(7, { speaker: 'HUMAN_AGENT', content: { text: digits(40, 45) } }),
      ],
    })
    await drawn()
    await check(ctx)
  })
})

describe('call detail with a hostile recording', () => {
  layoutTest('cdr/$callId recording', async (ctx) => {
    render({
      recordings: [
        // Outside the contract's FS | S3 on purpose: the page must hold even
        // a value no server should send.
        recording({ backend: asciiRun(6000, 51) as RecordingRow['backend'] }),
        recording({
          id: '0199f3a2-7c41-7d22-9b1e-00000000aa02',
          backend: chineseRun(3000, 52) as RecordingRow['backend'],
        }),
      ],
    })
    await drawn()
    await check(ctx)
  })
})
