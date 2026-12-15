import { screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'

import i18n from '@/lib/i18n'
import type { CDR, RecordingRow, TranscriptLine } from '@/lib/ledger'
import { renderApp } from '@/test/app'
import { cdrFixture, identityFixture } from '@/test/harness'
import { asciiRun, chineseRun, digits, words } from '@/test/hostile'
import { LayoutViolation, expectLayout, layoutTest, restoreLanguage, settle, type LayoutContext } from '@/test/layout'

/**
 * The agent's call detail: the same page a supervisor opens, inside the
 * cockpit shell with the softphone bar beside the breadcrumb. It has to hold
 * hostile numbers and names, a 2 KB business-data value and a 400-line
 * transcript whose rows wrap, with the breadcrumb and recording controls still
 * reachable at the 1024 px floor.
 */

const CALL_ID = '0199f3a2-7c41-7d22-9b1e-5a2f4c8d1e07'
const at = '2026-10-20T09:12:00Z'

function cdr(overrides: Partial<CDR> = {}): CDR {
  return cdrFixture({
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
    legs: [
      { kind: 'TRUNK', label: 'carrier', durationSec: 2 },
      { kind: 'BOT', label: 'novanet_support', durationSec: 40 },
      { kind: 'QUEUE', label: 'support-zh', durationSec: 12 },
      { kind: 'AGENT', label: '1001', durationSec: 245 },
    ],
    userData: { ticketId: 'ORD-10391' },
    ...overrides,
  })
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
    occurredAt: new Date(Date.parse(at) + seq * 1000).toISOString(),
    speaker: seq % 2 ? 'CUSTOMER' : 'BOT',
    kind: 'TEXT',
    content: { text: `#${seq} ${words(320, seq)}` },
    offsetMs: seq * 1000,
    source: 'MODEL',
    ...overrides,
  }
}

/** A tiny valid WAV, so the recording player draws its controls instead of failing to decode. */
function wav(): Response {
  const samples = 4000
  const buffer = new ArrayBuffer(44 + samples * 2)
  const view = new DataView(buffer)
  const text = (offset: number, value: string) => {
    for (let i = 0; i < value.length; i++) view.setUint8(offset + i, value.charCodeAt(i))
  }
  text(0, 'RIFF'); view.setUint32(4, 36 + samples * 2, true); text(8, 'WAVE'); text(12, 'fmt ')
  view.setUint32(16, 16, true); view.setUint16(20, 1, true); view.setUint16(22, 2, true)
  view.setUint32(24, 8000, true); view.setUint32(28, 16000, true); view.setUint16(32, 2, true)
  view.setUint16(34, 16, true); text(36, 'data'); view.setUint32(40, samples * 2, true)
  for (let i = 0; i < samples; i++) view.setInt16(44 + i * 2, Math.round(Math.sin(i / 8) * 8000), true)
  return new Response(buffer, { status: 200, headers: { 'content-type': 'audio/wav' } })
}

function render(
  detail: { cdr?: CDR; transcript?: TranscriptLine[]; recordings?: RecordingRow[] } = {},
  displayName = 'Alice Chen',
) {
  const body = {
    cdr: detail.cdr ?? cdr(),
    transcript: detail.transcript ?? [line(1, { content: { text: 'Hello, how can I help?' } })],
    recordings: detail.recordings ?? [recording()],
  }
  return renderApp(
    `/agent/calls/${CALL_ID}`,
    {
      session: identityFixture({ role: 'AGENT', displayName }),
      handle: ({ path, method }) => {
        if (method === 'GET' && path === `/cdrs/${CALL_ID}`) return body
        if (path.endsWith('/audio')) return wav()
        return undefined
      },
    },
    { role: 'AGENT' },
  )
}

async function drawn() {
  await within(await screen.findByRole('main')).findByText(CALL_ID)
  await screen.findByText(i18n.t('cdr.transcript'))
  await screen.findByRole('slider', { name: i18n.t('player.seek') })
}

/** No card on the page has content wider than itself. */
async function expectCardsContain(ctx: LayoutContext) {
  await settle()
  const spills = [...document.querySelectorAll('main .rounded-md.border')]
    .filter((card) => card.scrollWidth > card.clientWidth + 1)
    .map((card) => {
      const heading = card.querySelector('h2')?.textContent
      const right = card.getBoundingClientRect().right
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

function expectInBox(ctx: LayoutContext, what: string, rect: DOMRect, box: DOMRect) {
  if (rect.width <= 0 || rect.height <= 0) {
    throw new LayoutViolation(`${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: ${what} has no visible box`)
  }
  if (
    rect.left < box.left - 1 || rect.right > box.right + 1 ||
    rect.top < box.top - 1 || rect.bottom > box.bottom + 1
  ) {
    throw new LayoutViolation(
      `${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: ${what} lies at `
      + `${Math.round(rect.left)}..${Math.round(rect.right)} x ${Math.round(rect.top)}..${Math.round(rect.bottom)}, `
      + `outside ${Math.round(box.left)}..${Math.round(box.right)} x ${Math.round(box.top)}..${Math.round(box.bottom)}`,
    )
  }
}

/** Both links of the breadcrumb are whole, visible and inside the top bar. */
async function expectBreadcrumbReachable(ctx: LayoutContext) {
  await settle()
  const header = document.querySelector('header')
  if (!header) throw new LayoutViolation(`${ctx.screen}: no top bar`)
  const headerBox = header.getBoundingClientRect()
  const links = [...header.querySelectorAll('a')]
  for (const [label, href] of [['Workspace', '/agent'], ['My Calls', '/agent/calls']] as const) {
    const link = links.find((a) => a.getAttribute('href') === href)
    if (!link) {
      throw new LayoutViolation(`${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: the breadcrumb has no "${label}" link`)
    }
    expectInBox(ctx, `breadcrumb link "${label}"`, link.getBoundingClientRect(), headerBox)
  }
}

/** The recording player's controls are visible and inside their card and the page. */
async function expectRecordingControlsReachable(ctx: LayoutContext) {
  await settle()
  const main = document.querySelector('main')
  if (!main) throw new LayoutViolation(`${ctx.screen}: no page`)
  const mainBox = main.getBoundingClientRect()
  const seek = screen.getByRole('slider', { name: i18n.t('player.seek') })
  const card = seek.closest('.rounded-md.border')
  if (!card) throw new LayoutViolation(`${ctx.screen}: the recording player has no card`)
  const cardBox = card.getBoundingClientRect()
  expectInBox(ctx, 'recording seek control', seek.getBoundingClientRect(), cardBox)
  for (const name of [i18n.t('player.back10'), i18n.t('player.play'), i18n.t('player.forward10')]) {
    const button = screen.getByRole('button', { name })
    expectInBox(ctx, `recording "${name}" button`, button.getBoundingClientRect(), cardBox)
    expectInBox(ctx, `recording "${name}" button in page`, button.getBoundingClientRect(), mainBox)
  }
}

async function check(ctx: LayoutContext) {
  await expectLayout(ctx)
  await expectCardsContain(ctx)
  await expectBreadcrumbReachable(ctx)
  await expectRecordingControlsReachable(ctx)
}

restoreLanguage()

describe('agent call detail with ordinary data', () => {
  layoutTest('agent/calls/$callId (ordinary data)', async (ctx) => {
    render()
    await drawn()
    await check(ctx)
  })
})

describe('agent call detail with hostile values', () => {
  layoutTest('agent/calls/$callId (64-char number, zh name, 2 KB user data, 400-line transcript)', async (ctx) => {
    render({
      cdr: cdr({
        fromNumber: digits(64, 71),
        toNumber: '95001',
        did: '95001',
        legs: [
          { kind: 'BOT', label: chineseRun(120, 72), durationSec: 40 },
          { kind: 'QUEUE', label: 'support-zh', durationSec: 12 },
          { kind: 'AGENT', label: '1001', durationSec: 245 },
        ],
        userData: {
          displayName: chineseRun(120, 73),
          description: asciiRun(2048, 74),
        },
      }),
      transcript: Array.from({ length: 400 }, (_, i) => line(i + 1)),
      recordings: [recording()],
    }, chineseRun(120, 75))
    await drawn()
    await check(ctx)
  }, { timeoutMs: 60_000 })
})

describe('agent call detail states', () => {
  it('shows both empty states for a call with no recording and no transcript', async () => {
    render({
      cdr: cdr({
        callType: 'OUTBOUND',
        fromNumber: '1001',
        toNumber: '13800000000',
        status: 'NO_ANSWER',
        hasRecording: false,
        legs: [{ kind: 'DIALING', label: '13800000000', durationSec: 0 }],
        userData: undefined,
      }),
      transcript: [],
      recordings: [],
    })
    await screen.findByText(i18n.t('cdr.noRecording'))
    expect(screen.getByText(i18n.t('cdr.noTranscript'))).toBeInTheDocument()
  })

  it('shows the 403 state without any call data', async () => {
    renderApp(
      `/agent/calls/${CALL_ID}`,
      {
        handle: ({ path, method }) =>
          method === 'GET' && path === `/cdrs/${CALL_ID}`
            ? new Response(JSON.stringify({ error: { code: 'FORBIDDEN', message: 'not one of your calls' } }), {
              status: 403, headers: { 'content-type': 'application/json' },
            })
            : undefined,
      },
      { role: 'AGENT' },
    )
    expect(await screen.findByText(i18n.t('cdr.notYours'))).toBeInTheDocument()
    expect(screen.queryByText(i18n.t('cdr.journey'))).not.toBeInTheDocument()
  })
})
