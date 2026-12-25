import { cleanup, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import i18n from '@/lib/i18n'
import type { CDR, RecordingRow, TranscriptLine } from '@/lib/ledger'
import { renderApp, waitForRows } from '@/test/app'
import { cdrFixture, refusal, type Backend } from '@/test/harness'

/**
 * The agent's call detail: the same page a supervisor opens, reached from a
 * My Calls row or by its URL. The server decides whether the call was theirs;
 * the page renders the answer it gets and never falls back to the list's copy
 * of a call it was refused.
 */

const CALL_ID = '00000000-0000-4000-8000-0000000000d1'
const RECORDING_ID = '00000000-0000-4000-8000-0000000000f1'

const startedAt = '2026-11-10T14:32:07Z'

function call(overrides: Partial<CDR> = {}): CDR {
  return cdrFixture({
    callId: CALL_ID,
    startedAt,
    endedAt: '2026-11-10T14:38:03Z',
    callType: 'INBOUND',
    fromNumber: '+8613912340001',
    toNumber: '95001',
    did: '95001',
    ringSec: 10,
    botSec: 26,
    queueWaitSec: 32,
    talkSec: 266,
    billSec: 344,
    totalSec: 356,
    status: 'ANSWERED',
    hangupCause: 'NORMAL_CLEARING',
    hasRecording: true,
    legs: [
      { kind: 'BOT', label: 'novanet_support', durationSec: 26 },
      { kind: 'QUEUE', label: 'support-zh', durationSec: 32 },
      { kind: 'AGENT', label: '1001', durationSec: 266 },
    ],
    userData: { accountId: 'ACC-2204', callbackReason: 'technician visit' },
    ...overrides,
  })
}

function recording(overrides: Partial<RecordingRow> = {}): RecordingRow {
  return {
    id: RECORDING_ID,
    callId: CALL_ID,
    backend: 'S3',
    objectKey: 'recordings/2026/11/10/call.wav',
    sizeBytes: 5_242_880,
    durationSec: 356,
    format: 'WAV',
    createdAt: startedAt,
    ...overrides,
  }
}

function transcriptLine(seq: number, overrides: Partial<TranscriptLine> = {}): TranscriptLine {
  return {
    seq,
    occurredAt: `2026-11-10T14:32:${String(seq * 5).padStart(2, '0')}Z`,
    speaker: seq % 2 ? 'CUSTOMER' : 'BOT',
    kind: 'TEXT',
    content: { text: seq === 1 ? 'I need help with my order.' : 'Let me look that up.' },
    offsetMs: seq * 5000,
    source: 'MODEL',
    ...overrides,
  }
}

function detail(overrides: {
  cdr?: CDR
  transcript?: TranscriptLine[]
  recordings?: RecordingRow[]
} = {}) {
  return {
    cdr: overrides.cdr ?? call(),
    transcript: overrides.transcript ?? [
      transcriptLine(1),
      transcriptLine(2),
      transcriptLine(3, { kind: 'TOOL_CALL', content: { name: 'lookup_order' } }),
      transcriptLine(4, { kind: 'TOOL_RESULT', content: { name: 'lookup_order' } }),
      transcriptLine(5, { speaker: 'HUMAN_AGENT', content: { text: 'I can help with that.' } }),
    ],
    recordings: overrides.recordings ?? [recording()],
  }
}

function renderDetail(
  body: ReturnType<typeof detail> | (() => Response) = detail(),
  options: { path?: string; backend?: Partial<Backend> } = {},
) {
  const path = options.path ?? `/agent/calls/${CALL_ID}`
  return renderApp(
    path,
    {
      handle: ({ path: requestPath, method }) => {
        if (method !== 'GET' || requestPath !== `/cdrs/${CALL_ID}`) return undefined
        return typeof body === 'function' ? body() : body
      },
      ...options.backend,
    },
    { role: 'AGENT' },
  )
}

beforeEach(() => {
  vi.stubGlobal('scrollTo', () => {})
  vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {})
  vi.stubGlobal('URL', Object.assign(URL, {
    createObjectURL: () => 'blob:recording',
    revokeObjectURL: () => {},
  }))
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('opening a call from My Calls', () => {
  it('links the row to the call page, which requests that call and renders its whole story', async () => {
    const row = call()
    const body = detail({
      transcript: [
        transcriptLine(1, { content: { text: 'Hi, I was charged twice this month.' } }),
        transcriptLine(2, { content: { text: 'Let me check your account.' } }),
        transcriptLine(3, { kind: 'TOOL_CALL', content: { name: 'lookup_account' } }),
        transcriptLine(4, { kind: 'TOOL_RESULT', content: { name: 'lookup_account' } }),
        transcriptLine(5, { speaker: 'HUMAN_AGENT', content: { text: '好的，我马上帮您处理。' } }),
      ],
      recordings: [recording(), recording({ id: '00000000-0000-4000-8000-0000000000f2' })],
    })
    const { backend, user, router } = renderApp(
      '/agent/calls',
      {
        myCDRs: [row],
        handle: ({ path, method }) =>
          method === 'GET' && path === `/cdrs/${CALL_ID}` ? body : undefined,
      },
      { role: 'AGENT' },
    )

    await waitForRows(1)
    const link = within(document.querySelector('tbody') as HTMLElement).getByRole('link')
    expect(link).toHaveAttribute('href', `/agent/calls/${CALL_ID}`)

    await user.click(link)
    await waitFor(() => expect(router.state.location.pathname).toBe(`/agent/calls/${CALL_ID}`))
    expect(await screen.findByRole('heading', { level: 1, name: '+8613912340001 → 95001' })).toBeInTheDocument()
    expect(backend.requests.some((r) => r.method === 'GET' && r.path === `/cdrs/${CALL_ID}`)).toBe(true)

    // Journey, facts, business data, recordings and transcript all render.
    expect(screen.getByText('novanet_support')).toBeInTheDocument()
    expect(screen.getByText('support-zh')).toBeInTheDocument()
    expect(screen.getByText(i18n.t('cdr.did'))).toBeInTheDocument()
    expect(screen.getByText('NORMAL_CLEARING')).toBeInTheDocument()
    expect(screen.getByText('ACC-2204')).toBeInTheDocument()
    expect(screen.getByText('technician visit')).toBeInTheDocument()
    expect(screen.getByText('Hi, I was charged twice this month.')).toBeInTheDocument()
    expect(screen.getByText('好的，我马上帮您处理。')).toBeInTheDocument()
    expect(screen.getByText(i18n.t('cdr.toolCalled', { tool: 'lookup_account' }))).toBeInTheDocument()
    expect(await screen.findAllByLabelText(i18n.t('player.seek'))).toHaveLength(2)
  })

  it('reads a call the bot handed on as the supervisor page does (#1058)', async () => {
    renderDetail(detail({
      cdr: call({ status: 'NO_ANSWER', legs: [{ kind: 'BOT', label: 'novanet_support', durationSec: 26 }] }),
    }))
    expect(await screen.findByText('Transferred, no result yet')).toBeInTheDocument()
    expect(screen.queryByText('NORMAL_CLEARING')).not.toBeInTheDocument()
  })

  it('renders an unheard line and a partly heard line distinctly', async () => {
    renderDetail(detail({
      transcript: [
        transcriptLine(1, {
          speaker: 'BOT',
          content: { text: 'The draft nobody heard.', heard: 'NONE', turn: 7 },
        }),
        transcriptLine(2, {
          speaker: 'BOT',
          content: { text: 'The answer cut partway through.', heard: 'PARTIAL', playedMs: 600, turn: 8 },
        }),
      ],
    }))

    await screen.findByText(i18n.t('cdr.transcript'))
    const none = screen.getByText((_, element) =>
      element?.classList.contains('text-muted-foreground') === true &&
      element.textContent?.includes('The draft nobody heard.') === true)
    expect(none.textContent).toContain(i18n.t('cdr.heard.none'))

    const partialLabel = screen.getByText(i18n.t('cdr.heard.partial', { ms: 600 }))
    expect(partialLabel).toHaveClass('text-muted-foreground')
    expect(partialLabel.parentElement).not.toHaveClass('text-muted-foreground')
    expect(partialLabel.parentElement?.textContent).toBe(
      `The answer cut partway through. ${i18n.t('cdr.heard.partial', { ms: 600 })}`,
    )
  })

  it('reloads the detail by id, not from the list cache', async () => {
    const { backend } = renderDetail()
    expect(await screen.findByRole('heading', { level: 1, name: '+8613912340001 → 95001' })).toBeInTheDocument()
    expect(backend.requests.some((r) => r.method === 'GET' && r.path === `/cdrs/${CALL_ID}`)).toBe(true)
    expect(backend.requests.some((r) => r.path.startsWith('/cdrs/mine'))).toBe(false)
  })
})

describe('refusals and failures', () => {
  it('says a 403 call is not one of the agent’s and shows nothing from the list cache', async () => {
    const row = call({ fromNumber: '+8613900000000', userData: { secretNote: 'list-cache-note' } })
    const { user } = renderApp(
      '/agent/calls',
      {
        myCDRs: [row],
        handle: ({ path, method }) =>
          method === 'GET' && path === `/cdrs/${CALL_ID}` ? refusal(403, 'FORBIDDEN') : undefined,
      },
      { role: 'AGENT' },
    )

    await waitForRows(1)
    expect(screen.getByText('+8613900000000')).toBeInTheDocument()
    await user.click(within(document.querySelector('tbody') as HTMLElement).getByRole('link'))

    expect(await screen.findByText(i18n.t('cdr.notYours'), {}, { timeout: 5000 })).toBeInTheDocument()
    expect(screen.getByText(i18n.t('cdr.notYoursHint'))).toBeInTheDocument()
    expect(screen.queryByText('+8613900000000')).not.toBeInTheDocument()
    expect(screen.queryByText('list-cache-note')).not.toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 1 })).not.toBeInTheDocument()
    expect(screen.queryByText(i18n.t('cdr.transcript'))).not.toBeInTheDocument()
  })

  it('has its own 404 state', async () => {
    renderDetail(() => refusal(404, 'NOT_FOUND'))
    expect(await screen.findByText(i18n.t('cdr.noRecord'))).toBeInTheDocument()
    expect(screen.getByText(i18n.t('cdr.noRecordHint'))).toBeInTheDocument()
    expect(screen.queryByText(i18n.t('cdr.journey'))).not.toBeInTheDocument()
  })

  it('has its own failed-request state', async () => {
    renderDetail(() => refusal(500, 'INTERNAL'))
    expect(await screen.findByText(i18n.t('errors.INTERNAL'), {}, { timeout: 5000 })).toBeInTheDocument()
    expect(screen.queryByText(i18n.t('cdr.journey'))).not.toBeInTheDocument()
  })
})

describe('empty sections', () => {
  it('shows both empty states for an outbound call abandoned while dialling', async () => {
    renderDetail(detail({
      cdr: call({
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
    }))

    expect(await screen.findByText(i18n.t('cdr.noRecording'))).toBeInTheDocument()
    expect(screen.getByText(i18n.t('cdr.noTranscript'))).toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 1, name: '1001 → 13800000000' })).toBeInTheDocument()
  })
})

describe('title and journey name the right sides', () => {
  it.each([
    {
      name: 'an AI outbound call handed to the agent',
      cdr: call({
        callType: 'OUTBOUND',
        fromNumber: '100200',
        toNumber: '13800000000',
        did: '100200',
        legs: [
          { kind: 'BOT', label: 'collections', durationSec: 40 },
          { kind: 'QUEUE', label: 'support-en', durationSec: 12 },
          { kind: 'AGENT', label: '1001', durationSec: 80 },
        ],
      }),
      heading: '100200 → 13800000000',
      journey: ['Bot', 'collections', 'Queue', 'support-en', 'Agent', '1001'],
    },
    {
      name: 'a call whose caller withheld the number',
      cdr: call({
        callType: 'INBOUND',
        fromNumber: '',
        toNumber: '95001',
        did: '95001',
        legs: [
          { kind: 'QUEUE', label: 'support-zh', durationSec: 12 },
          { kind: 'AGENT', label: '1001', durationSec: 245 },
        ],
      }),
      heading: 'Unknown → 95001',
      journey: ['Queue', 'support-zh', 'Agent', '1001'],
    },
    {
      name: 'an internal call the agent placed',
      cdr: call({
        callType: 'INTERNAL',
        fromNumber: '1001',
        toNumber: '1002',
        legs: [
          { kind: 'DIALING', label: '1002', durationSec: 0 },
          { kind: 'AGENT', label: '1002', durationSec: 30 },
        ],
      }),
      heading: '1001 → 1002',
      journey: ['Dialing', '1002', 'Agent', '1002'],
    },
    {
      name: 'an inbound call they answered',
      cdr: call({
        callType: 'INBOUND',
        fromNumber: '+8613700990011',
        toNumber: '95001',
        did: '95001',
        legs: [
          { kind: 'TRUNK', label: 'carrier', durationSec: 2 },
          { kind: 'QUEUE', label: 'support-zh', durationSec: 12 },
          { kind: 'AGENT', label: '1001', durationSec: 245 },
        ],
      }),
      heading: '+8613700990011 → 95001',
      journey: ['Trunk', 'carrier', 'Queue', 'support-zh', 'Agent', '1001'],
    },
  ])('names the sides for $name', async ({ cdr, heading, journey }) => {
    renderDetail(detail({ cdr }))
    expect(await screen.findByRole('heading', { level: 1, name: heading })).toBeInTheDocument()
    const main = screen.getByRole('main')
    for (const text of journey) {
      expect(within(main).getAllByText(text).length).toBeGreaterThan(0)
    }
  })
})
