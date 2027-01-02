import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { I18nextProvider } from 'react-i18next'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { LiveTranscript } from '@/components/live-transcript'
import i18n from '@/lib/i18n'
import { mergeLine, statusFor, type Line } from '@/lib/transcript'
import { EventStreamProvider, type StreamStatus } from '@/lib/use-event-stream'
import type { AiccEvent, EventType } from '@/lib/events'

import { AGENT_ID, CALL_ID } from '@/test/harness'

type Listener = (event: AiccEvent) => void

/**
 * Renders the panel with a controllable stream, so the tests can deliver
 * lines in the order the design says must be tolerated rather than the order
 * a happy path would produce.
 */
function renderPanel(options: { items?: unknown[]; failSnapshot?: boolean; state?: string } = {}) {
  const listeners = new Map<EventType | '*', Listener[]>()

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.includes('/transcript')) {
        if (options.failSnapshot) return new Response('nope', { status: 500 })
        return new Response(
          JSON.stringify({
            items: options.items ?? [],
            nextSinceSeq: 0,
            isLive: true,
            state: options.state ?? 'LIVE',
          }),
          { status: 200, headers: { 'content-type': 'application/json' } },
        )
      }
      return new Response(JSON.stringify({ items: [] }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      })
    }),
  )

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const tree = (callId: string | undefined, status: StreamStatus = 'connected') => (
    <QueryClientProvider client={client}>
      <I18nextProvider i18n={i18n}>
        <EventStreamProvider value={{ status, listeners }}>
          <LiveTranscript callId={callId} myAgentId={AGENT_ID} streamStatus={status} />
        </EventStreamProvider>
      </I18nextProvider>
    </QueryClientProvider>
  )
  const view = render(tree(CALL_ID))

  const emit = (payload: Record<string, unknown>, type: EventType = 'CALL_TRANSCRIPT') => {
    const event = { type, callId: CALL_ID, payload } as unknown as AiccEvent
    for (const listener of listeners.get(type) ?? []) listener(event)
  }
  /** What the cockpit passes as the roster changes: a call id, or none. */
  const showCall = (callId: string | undefined) => view.rerender(tree(callId))
  /** The stream's status changes, as the shell passes it on. */
  const showStream = (status: StreamStatus) => view.rerender(tree(CALL_ID, status))
  return { ...view, emit, options, client, showCall, showStream }
}

/** One persisted row, as the snapshot serves it. */
const row = (seq: number, text: string) => ({
  seq,
  occurredAt: new Date().toISOString(),
  speaker: 'CUSTOMER',
  kind: 'TEXT',
  content: { text },
  offsetMs: seq * 1000,
  source: 'ASR',
  utteranceId: `u-${seq}`,
})

const final = (seq: number, text: string, extra: Record<string, unknown> = {}) => ({
  utteranceId: `u-${seq}`,
  speaker: 'CUSTOMER',
  kind: 'TEXT',
  isFinal: true,
  seq,
  text,
  source: 'ASR',
  ...extra,
})

afterEach(() => vi.unstubAllGlobals())

const line = (over: Partial<Line>): Line => ({
  utteranceId: 'u', speaker: 'CUSTOMER', kind: 'TEXT', text: '', isFinal: true, ...over,
})

describe('mergeLine', () => {
  it('orders by seq however the lines arrive', () => {
    let lines: Line[] = []
    for (const seq of [3, 1, 2]) {
      lines = mergeLine(lines, line({ utteranceId: `u-${seq}`, seq, text: String(seq) }))
    }
    expect(lines.map((l) => l.text)).toEqual(['1', '2', '3'])
  })

  it('replaces an utterance in place instead of appending a second copy', () => {
    let lines = mergeLine([], line({ utteranceId: 'u-1', text: 'I need', isFinal: false }))
    lines = mergeLine(lines, line({ utteranceId: 'u-1', text: 'I need help', seq: 1 }))
    expect(lines).toHaveLength(1)
    expect(lines[0].text).toBe('I need help')
    expect(lines[0].isFinal).toBe(true)
  })

  it('keeps a partial after every numbered line, because it has no place yet', () => {
    let lines = mergeLine([], line({ utteranceId: 'u-1', seq: 1, text: 'first' }))
    lines = mergeLine(lines, line({ utteranceId: 'u-p', text: 'still talking', isFinal: false }))
    lines = mergeLine(lines, line({ utteranceId: 'u-2', seq: 2, text: 'second' }))
    expect(lines.map((l) => l.text)).toEqual(['first', 'second', 'still talking'])
  })

  it('does not deduplicate by text: repeated words are legitimate', () => {
    let lines = mergeLine([], line({ utteranceId: 'u-1', seq: 1, text: 'yes' }))
    lines = mergeLine(lines, line({ utteranceId: 'u-2', seq: 2, text: 'yes' }))
    expect(lines).toHaveLength(2)
  })
})

describe('statusFor', () => {
  it('reports ERROR when the stream cannot be heard, whatever the server last said', () => {
    expect(statusFor(true, 'reconnecting', 'LIVE', true)).toBe('ERROR')
    expect(statusFor(true, 'offline', 'LIVE', true)).toBe('ERROR')
  })

  it('reports exactly what the server said, inventing nothing', () => {
    expect(statusFor(true, 'connected', 'IDLE', true)).toBe('IDLE')
    expect(statusFor(true, 'connected', 'CONNECTING', true)).toBe('CONNECTING')
    expect(statusFor(true, 'connected', 'DEGRADED', true)).toBe('DEGRADED')
  })

  it('freezes at ENDED after a call rather than falling back to IDLE', () => {
    expect(statusFor(false, 'connected', 'LIVE', true)).toBe('ENDED')
    expect(statusFor(false, 'connected', 'IDLE', false)).toBe('IDLE')
  })

  it('shows ENDED from the reported state while the call id stays on screen', () => {
    expect(statusFor(true, 'connected', 'ENDED', true)).toBe('ENDED')
    // An ended call has nothing left to be offline for.
    expect(statusFor(true, 'offline', 'ENDED', true)).toBe('ENDED')
  })
})

describe('LiveTranscript', () => {
  it('renders the snapshot, then merges the live tail in seq order', async () => {
    const { emit } = renderPanel({ items: [
      { seq: 1, occurredAt: new Date().toISOString(), speaker: 'BOT', kind: 'TEXT',
        content: { text: 'thanks for calling' }, offsetMs: 0, source: 'MODEL', utteranceId: 'u-1' },
    ] })

    expect(await screen.findByText('thanks for calling')).toBeInTheDocument()
    emit(final(3, 'third'))
    emit(final(2, 'second'))

    await waitFor(() => expect(screen.getByText('third')).toBeInTheDocument())
    const rows = screen.getAllByRole('listitem').map((li) => li.textContent)
    expect(rows[1]).toContain('second')
    expect(rows[2]).toContain('third')
  })

  // A tool line's content holds the tool's name, not text.
  it('names the tool a bot line called, from the snapshot and from the stream', async () => {
    const { emit } = renderPanel({ items: [
      { seq: 1, occurredAt: new Date().toISOString(), speaker: 'BOT', kind: 'TOOL_CALL',
        content: { name: 'transfer_to_agent', args: '{}' }, offsetMs: 0,
        source: 'MODEL', utteranceId: 'u-1' },
    ] })

    expect(await screen.findByText(/requested transfer_to_agent/)).toBeInTheDocument()

    emit(final(2, 'transfer_to_agent', { speaker: 'BOT', kind: 'TOOL_RESULT' }))
    await waitFor(() =>
      expect(screen.getByText(/transfer_to_agent answered/)).toBeInTheDocument())
  })

  it('marks a line transcribed late in the snapshot and on the stream', async () => {
    const { emit } = renderPanel({ items: [
      { seq: 1, occurredAt: new Date().toISOString(), speaker: 'CUSTOMER', kind: 'TEXT',
        content: { text: 'words from the snapshot', isTranscribedLate: true }, offsetMs: 0,
        source: 'ASR', utteranceId: 'u-1' },
    ] })

    expect(await screen.findByText(/transcribed late/)).toBeInTheDocument()

    emit(final(2, 'words from the stream', { isTranscribedLate: true }))
    await waitFor(() => expect(screen.getAllByText(/transcribed late/)).toHaveLength(2))
  })

  it('drops buffered lines the snapshot already carried, and keeps the ones it did not', async () => {
    // A line that arrives before the snapshot resolves and is also in it must
    // appear once; subscribing first is only safe because this holds.
    const { emit } = renderPanel({ items: [
      { seq: 1, occurredAt: new Date().toISOString(), speaker: 'CUSTOMER', kind: 'TEXT',
        content: { text: 'hello' }, offsetMs: 0, source: 'ASR', utteranceId: 'u-1' },
    ] })
    emit(final(1, 'hello', { utteranceId: 'u-1' }))
    emit(final(2, 'after the snapshot'))

    expect(await screen.findByText('after the snapshot')).toBeInTheDocument()
    expect(screen.getAllByText('hello')).toHaveLength(1)
  })

  it('hides a partial from assistive technology and reveals it once final', async () => {
    const { emit } = renderPanel()
    emit({ utteranceId: 'p1', speaker: 'CUSTOMER', kind: 'TEXT', isFinal: false, text: 'guessing' })
    const partial = await screen.findByText('guessing')
    expect(partial.closest('li')).toHaveAttribute('aria-hidden', 'true')

    emit(final(1, 'guessed right', { utteranceId: 'p1' }))
    await waitFor(() => expect(screen.getByText('guessed right')).toBeInTheDocument())
    expect(screen.getByText('guessed right').closest('li')).not.toHaveAttribute('aria-hidden')
  })

  it('labels the agent’s own line You and the bot Bot', async () => {
    const { emit } = renderPanel()
    emit(final(1, 'how can I help', { speaker: 'HUMAN_AGENT', agentId: AGENT_ID }))
    emit(final(2, 'thanks for calling', { speaker: 'BOT' }))

    expect(await screen.findByText('You')).toBeInTheDocument()
    expect(screen.getByText('Bot')).toBeInTheDocument()
    // Customer and You carry no icon; only Bot does.
    expect(screen.getByText('Bot').closest('li')?.querySelector('svg')).toBeTruthy()
    expect(screen.getByText('You').closest('li')?.querySelector('svg')).toBeNull()
  })

  it('keeps the lines already on screen when a refetch fails', async () => {
    const { options, client } = renderPanel({ items: [row(1, 'already on screen')] })
    expect(await screen.findByText('already on screen')).toBeInTheDocument()

    options.failSnapshot = true
    await act(async () => {
      await client.invalidateQueries()
    })

    expect(screen.queryByText('Transcript unavailable.')).toBeNull()
    expect(screen.getByText('already on screen')).toBeInTheDocument()
  })

  it('offers a way back to the tail once the reader scrolls away', async () => {
    const { emit } = renderPanel()
    for (let seq = 1; seq <= 5; seq++) emit(final(seq, `line ${seq}`))
    await screen.findByText('line 5')

    const log = screen.getByRole('log')
    Object.defineProperty(log, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(log, 'clientHeight', { value: 100, configurable: true })
    log.scrollTop = 0
    // A scroll away from the end only counts when the reader made it.
    log.dispatchEvent(new WheelEvent('wheel', { deltaY: -100, bubbles: true }))
    log.dispatchEvent(new Event('scroll'))

    const jump = await screen.findByRole('button', { name: 'Jump to latest' })
    await userEvent.click(jump)
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Jump to latest' })).toBeNull())
  })
})

// Every state the server can publish must actually reach the screen.
//
// A status line that silently shows
// nothing for DEGRADED is worse than none: the agent reads the absence as fine.
describe('every transcription state renders', () => {
  it.each([
    ['IDLE', 'Not transcribing'],
    ['CONNECTING', 'Connecting…'],
    ['LIVE', 'Transcribing…'],
    ['DEGRADED', 'Transcribing one side'],
    ['ERROR', 'Transcription unavailable'],
    ['STOPPED', 'Transcription ended'],
  ])('shows %s as %s', async (state, label) => {
    const { emit } = renderPanel()
    emit({ state }, 'CALL_TRANSCRIPTION_STATE')
    expect(await screen.findByText(label)).toBeInTheDocument()
  })

  // The reason a state carries is a stable code, never display text: the panel
  // renders the state, and the code is for whoever reads the event.
  it('renders the state and not the reason code', async () => {
    const { emit } = renderPanel()
    emit({ state: 'ERROR', reason: 'STREAM_NEVER_CONNECTED' }, 'CALL_TRANSCRIPTION_STATE')
    expect(await screen.findByText('Transcription unavailable')).toBeInTheDocument()
    expect(screen.queryByText(/STREAM_NEVER_CONNECTED/)).toBeNull()
  })
})

// A call ending clears it from the agent's roster, so callId goes to
// undefined — but the agent still wants to read what was just said. Only a
// new call, with a callId of its own, may take the panel away from them.
describe('a call ending', () => {
  const SECOND_CALL_ID = '00000000-0000-4000-8000-0000000000c2'

  it('keeps the transcript on screen until the next call replaces it', async () => {
    const { options, showCall } = renderPanel({ items: [row(1, 'the last thing said')] })
    expect(await screen.findByText('the last thing said')).toBeInTheDocument()

    // The call ends: the cockpit drops it from calls/mine and passes no callId.
    showCall(undefined)
    expect(await screen.findByText('Call ended')).toBeInTheDocument()
    expect(screen.getByText('the last thing said')).toBeInTheDocument()

    // A new call rings in with its own callId — only now does the panel reset.
    options.items = []
    showCall(SECOND_CALL_ID)
    await waitFor(() => expect(screen.queryByText('the last thing said')).toBeNull())
  })

  it.each(['IDLE', 'LIVE', 'STOPPED'])(
    'shows Call ended when the call finishes while its id stays on screen (%s)',
    async (state) => {
      const { emit } = renderPanel({ state, items: [row(1, 'still readable')] })
      expect(await screen.findByText('still readable')).toBeInTheDocument()
      expect(screen.queryByText('Call ended')).not.toBeInTheDocument()

      emit({ endedAt: new Date().toISOString() }, 'CALL_CDR')

      expect(await screen.findByText('Call ended')).toBeInTheDocument()
      expect(screen.getByText('still readable')).toBeInTheDocument()
    },
  )

  it('keeps Call ended when a worker closes and publishes STOPPED after CALL_CDR', async () => {
    const { emit } = renderPanel({ state: 'LIVE', items: [row(1, 'still readable')] })
    expect(await screen.findByText('still readable')).toBeInTheDocument()

    emit({ endedAt: new Date().toISOString() }, 'CALL_CDR')
    expect(await screen.findByText('Call ended')).toBeInTheDocument()

    act(() => emit({ state: 'STOPPED' }, 'CALL_TRANSCRIPTION_STATE'))

    expect(screen.getByText('Call ended')).toBeInTheDocument()
    expect(screen.queryByText('Transcription ended')).toBeNull()
    expect(screen.getByText('still readable')).toBeInTheDocument()
  })
})

// The snapshot may seed and may never overwrite. It is a past answer, and the
// shell refetches every query on each stream reconnect, so a mid-call refetch
// landing on top of streamed lines is the ordinary path rather than an edge
// case.
describe('a refetched snapshot', () => {
  it('merges into what the stream delivered instead of replacing it', async () => {
    const { emit, options, client } = renderPanel({ items: [row(1, 'from the bot phase')] })
    expect(await screen.findByText(/from the bot phase/i)).toBeInTheDocument()

    emit(final(2, 'said live on the stream'))
    expect(await screen.findByText(/said live on the stream/i)).toBeInTheDocument()

    // The stream reconnects, the shell invalidates every query, and the server
    // answers with a page that has since grown a row — and that does not yet
    // carry the streamed line, because it was not persisted when the page was
    // taken. Replacing the store with it would drop the line the agent is
    // reading.
    options.items = [row(1, 'from the bot phase'), row(3, 'persisted later')]
    await act(async () => {
      await client.invalidateQueries()
    })
    expect(await screen.findByText(/persisted later/i)).toBeInTheDocument()

    expect(screen.getByText(/said live on the stream/i)).toBeInTheDocument()
    expect(screen.getByText(/from the bot phase/i)).toBeInTheDocument()
  })

  it('shows Call ended when a refetched snapshot reports ENDED after the stream said LIVE', async () => {
    const { emit, options, client } = renderPanel({ items: [row(1, 'still readable')] })
    expect(await screen.findByText('still readable')).toBeInTheDocument()
    emit({ state: 'LIVE' }, 'CALL_TRANSCRIPTION_STATE')
    expect(await screen.findByText('Transcribing…')).toBeInTheDocument()

    options.state = 'ENDED'
    await act(async () => {
      await client.invalidateQueries()
    })

    expect(await screen.findByText('Call ended')).toBeInTheDocument()
    expect(screen.getByText('still readable')).toBeInTheDocument()
  })

  // A stream opened after a refusal replays nothing (#1263): what the last one
  // said about the state may have changed while nobody was listening.
  it.each([
    ['a state never seen before', 'CONNECTING', 'LIVE', 'DEGRADED', 'Transcribing one side'],
    ['the very snapshot it read first', 'LIVE', 'DEGRADED', 'LIVE', 'Transcribing…'],
  ])('takes the state from the snapshot after the stream was away: %s', async (_label, first, streamed, now, shown) => {
    const { emit, options, client, showStream } = renderPanel({ items: [row(1, 'before')], state: first })
    expect(await screen.findByText('before')).toBeInTheDocument()
    act(() => emit({ state: streamed }, 'CALL_TRANSCRIPTION_STATE'))

    showStream('reconnecting')
    options.state = now
    showStream('connected')
    await act(async () => {
      await client.invalidateQueries()
    })
    expect(await screen.findByText(shown)).toBeInTheDocument()

    // And what the new stream says is newer than any snapshot again.
    act(() => emit({ state: 'STOPPED' }, 'CALL_TRANSCRIPTION_STATE'))
    await act(async () => {
      await client.invalidateQueries()
    })
    expect(screen.getByText('Transcription ended')).toBeInTheDocument()
  })

  it('keeps Call ended when the stream goes away after the call finished', async () => {
    const { emit, options, client, showStream } = renderPanel({ items: [row(1, 'before')] })
    expect(await screen.findByText('before')).toBeInTheDocument()
    act(() => emit({}, 'CALL_CDR'))
    expect(screen.getByText('Call ended')).toBeInTheDocument()

    showStream('reconnecting')
    // The server may still hold the call for a moment after its record is out.
    options.state = 'STOPPED'
    options.items = [row(1, 'before'), row(2, 'its last words')]
    showStream('connected')
    await act(async () => {
      await client.invalidateQueries()
    })
    expect(await screen.findByText('its last words')).toBeInTheDocument()
    expect(screen.getByText('Call ended')).toBeInTheDocument()
  })
})

const LONG_EN =
  'I have been calling about this invoice adjustment for three weeks and every transfer asks me to repeat the order history from the start, so please check the case log.'
const LONG_ZH =
  '我已经连续三个星期联系你们处理这张账单调整了，每次转接都要我把整个订单经过重新说一遍，请你核对一下工单记录。'

/** Synthetic mixed-language transcript rows (seq 1..n). */
function mixedRows(n: number) {
  return Array.from({ length: n }, (_, i) => {
    const seq = i + 1
    let speaker = 'CUSTOMER'
    let kind = 'TEXT'
    let content: Record<string, unknown>
    let source = 'ASR'
    let agentId: string | undefined
    switch (seq % 10) {
      case 0:
        content = { text: `#${seq} 好` }
        break
      case 1:
        content = { text: `#${seq} Okay` }
        break
      case 2:
        content = { text: `#${seq} 我在 home 查了 invoice 状态` }
        break
      case 3:
        content = { text: `#${seq} ${LONG_EN}` }
        break
      case 4:
        content = { text: `#${seq} ${LONG_ZH}` }
        break
      case 5:
        speaker = 'BOT'
        kind = 'TOOL_CALL'
        source = 'MODEL'
        content = { name: `lookup_case_${seq}`, args: '{}' }
        break
      case 6:
        speaker = 'BOT'
        kind = 'TOOL_RESULT'
        source = 'MODEL'
        content = { name: `lookup_case_${seq}`, output: '{}' }
        break
      case 7:
        speaker = 'BOT'
        source = 'MODEL'
        content = { text: `#${seq} Connecting you to an agent now.` }
        break
      case 8:
        speaker = 'HUMAN_AGENT'
        agentId = AGENT_ID
        content = { text: `#${seq} 您好，我来帮您核对。` }
        break
      default:
        speaker = 'HUMAN_AGENT'
        agentId = AGENT_ID
        content = { text: `#${seq} Checking your account now.` }
    }
    return {
      seq,
      occurredAt: new Date(1_700_000_000_000 + seq * 1000).toISOString(),
      speaker,
      kind,
      content,
      offsetMs: seq * 1000,
      source,
      utteranceId: `u-${seq}`,
      agentId,
    }
  })
}

/**
 * Renders the panel against a fetch mock that implements the paginated
 * transcript contract (`isLatestPage`, `beforeSeq`, `sinceSeq`, `limit`).
 */
function renderPagedPanel(options: {
  total: number
  holdSnapshot?: Promise<void>
  failNextBefore?: boolean
}) {
  const all = mixedRows(options.total)
  const listeners = new Map<EventType | '*', Listener[]>()
  const requests: URL[] = []
  let failBefore = options.failNextBefore ?? false
  let holdBefore: Promise<void> | null = null

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://test.local')
      if (!url.pathname.includes('/transcript')) {
        return new Response(JSON.stringify({ items: [] }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        })
      }
      requests.push(url)
      const isLatest = url.searchParams.get('isLatestPage') === 'true'
      const beforeParam = url.searchParams.get('beforeSeq')
      const sinceSeq = Number(url.searchParams.get('sinceSeq') ?? 0)
      const limit = Number(url.searchParams.get('limit') ?? 500)

      if (beforeParam !== null) {
        if (holdBefore) {
          const pending = holdBefore
          holdBefore = null
          await pending
        }
        if (failBefore) {
          failBefore = false
          return new Response('storage down', { status: 500 })
        }
      } else if (options.holdSnapshot) {
        await options.holdSnapshot
      }

      let items: typeof all
      let nextSinceSeq = sinceSeq
      if (isLatest) {
        items = all.slice(-limit)
        nextSinceSeq = items.at(-1)?.seq ?? 0
      } else if (beforeParam !== null) {
        const beforeSeq = Number(beforeParam)
        items = all.filter((r) => r.seq < beforeSeq).slice(-limit)
        nextSinceSeq = items.at(-1)?.seq ?? 0
      } else {
        items = all.filter((r) => r.seq > sinceSeq).slice(0, limit)
        nextSinceSeq = items.at(-1)?.seq ?? sinceSeq
      }
      return new Response(
        JSON.stringify({ items, nextSinceSeq, isLive: true, state: 'LIVE' }),
        { status: 200, headers: { 'content-type': 'application/json' } },
      )
    }),
  )

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const view = render(
    <QueryClientProvider client={client}>
      <I18nextProvider i18n={i18n}>
        <EventStreamProvider value={{ status: 'connected', listeners }}>
          <LiveTranscript callId={CALL_ID} myAgentId={AGENT_ID} streamStatus="connected" />
        </EventStreamProvider>
      </I18nextProvider>
    </QueryClientProvider>,
  )

  const emit = (payload: Record<string, unknown>, type: EventType = 'CALL_TRANSCRIPT') => {
    const event = { type, callId: CALL_ID, payload } as unknown as AiccEvent
    for (const listener of listeners.get(type) ?? []) listener(event)
  }
  const rowsIn = () => view.container.querySelectorAll('ol > li')
  const loadEarlierButton = () =>
    [...view.container.querySelectorAll('button')].find((b) => b.textContent === 'Load earlier') ?? null
  return {
    ...view,
    emit,
    requests,
    rowsIn,
    loadEarlierButton,
    setFailNextBefore: (v: boolean) => { failBefore = v },
    setHoldNextBefore: (p: Promise<void>) => { holdBefore = p },
  }
}

describe('long-call pagination (#472)', () => {
  it('opens on the newest page and merges stream lines that arrived during the read without gap or duplicate', async () => {
    let releaseSnapshot!: () => void
    const holdSnapshot = new Promise<void>((resolve) => {
      releaseSnapshot = resolve
    })
    const { emit, loadEarlierButton } = renderPagedPanel({ total: 1200, holdSnapshot })

    // Deliver a line already in the snapshot (1200), two newer finals (1201, 1202),
    // and an in-flight partial while the snapshot request is still pending.
    emit(final(1200, '#1200 好'))
    emit(final(1201, '#1201 live after snapshot'))
    emit(final(1202, '#1202 second live line'))
    emit({ utteranceId: 'p-live', speaker: 'CUSTOMER', kind: 'TEXT', isFinal: false, text: 'still speaking' })

    await act(async () => {
      releaseSnapshot()
    })

    expect(await screen.findByText('#1202 second live line')).toBeInTheDocument()
    expect(screen.getByText('#1201 live after snapshot')).toBeInTheDocument()
    expect(screen.getAllByText('#1200 好')).toHaveLength(1)
    expect(screen.getByText('#1199 Checking your account now.')).toBeInTheDocument()
    expect(screen.getByText('still speaking')).toBeInTheDocument()
    // Must not have opened on the oldest 500 lines (no gap between 500 and 1200).
    expect(screen.queryByText('#500 好')).toBeNull()
    expect(loadEarlierButton()).not.toBeNull()
  })

  it('Load earlier adds lines three times back to seq 1 and disappears at seq 1', async () => {
    // 1,250 lines with WINDOW=400:
    //   open:    851..1250 (400)
    //   click 1: 451..1250 (800)
    //   click 2:  51..1250 (1,200)
    //   click 3:   1..1250 (1,250) -> button disappears at seq 1
    const { rowsIn, loadEarlierButton } = renderPagedPanel({ total: 1250 })

    expect(await screen.findByText('#1250 好')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(400)
    expect(screen.getByText('#851 Okay')).toBeInTheDocument()
    expect(screen.queryByText('#850 好')).toBeNull()

    await userEvent.click(loadEarlierButton()!)
    expect(await screen.findByText('#451 Okay')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(800)
    expect(loadEarlierButton()).not.toBeNull()

    await userEvent.click(loadEarlierButton()!)
    expect(await screen.findByText('#51 Okay')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(1200)
    expect(loadEarlierButton()).not.toBeNull()

    await userEvent.click(loadEarlierButton()!)
    expect(await screen.findByText('#1 Okay')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(1250)
    expect(loadEarlierButton()).toBeNull()
  })

  it('keeps all held lines and the Load earlier button when a Load earlier request fails', async () => {
    const { rowsIn, loadEarlierButton, setFailNextBefore } = renderPagedPanel({
      total: 1200,
      failNextBefore: true,
    })

    expect(await screen.findByText('#1200 好')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(400)
    expect(screen.getByText('#801 Okay')).toBeInTheDocument()

    await userEvent.click(loadEarlierButton()!)
    // Wait for the failed fetch to settle.
    await waitFor(() => expect(loadEarlierButton()).not.toBeNull())
    expect(rowsIn()).toHaveLength(400)
    expect(screen.getByText('#801 Okay')).toBeInTheDocument()
    expect(screen.getByText('#1200 好')).toBeInTheDocument()

    // Retrying after the failure succeeds and prepends the earlier page.
    setFailNextBefore(false)
    await userEvent.click(loadEarlierButton()!)
    expect(await screen.findByText('#401 Okay')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(800)
  })

  it('does not offer Load earlier when seq 1 is already held', async () => {
    const { loadEarlierButton } = renderPagedPanel({ total: 400 })
    expect(await screen.findByText('#400 好')).toBeInTheDocument()
    expect(screen.getByText('#1 Okay')).toBeInTheDocument()
    expect(loadEarlierButton()).toBeNull()
  })

  it('does not lose a held line when a live final arrives while Load earlier is in flight', async () => {
    const { emit, rowsIn, loadEarlierButton, setHoldNextBefore } = renderPagedPanel({ total: 1200 })
    expect(await screen.findByText('#1200 好')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(400)
    expect(screen.getByText('#801 Okay')).toBeInTheDocument()

    let releaseBefore!: () => void
    setHoldNextBefore(new Promise<void>((resolve) => { releaseBefore = resolve }))

    // jsdom does not scroll, so the panel stays in following mode while Load earlier runs.
    await userEvent.click(loadEarlierButton()!)

    // A live line arrives before the earlier page returns; seq 801 must not be trimmed away.
    await act(async () => {
      emit(final(1201, '#1201 arrived mid-load'))
    })
    expect(screen.getByText('#1201 arrived mid-load')).toBeInTheDocument()

    await act(async () => {
      releaseBefore()
    })
    expect(await screen.findByText('#401 Okay')).toBeInTheDocument()

    // Every seq from 401 through 1201 must be rendered in order, with no gap at 801 and no duplicate.
    const rendered = [...rowsIn()]
    expect(rendered).toHaveLength(801)
    for (let i = 0; i < rendered.length; i++) {
      const seq = 401 + i
      const text = rendered[i].textContent ?? ''
      expect(text, `row ${i} should carry seq ${seq}`).toMatch(
        new RegExp(`(?:#${seq}\\b|lookup_case_${seq}\\b)`),
      )
    }
  })

  it('bounds the live tail again after a held Load earlier request fails without losing lines', async () => {
    const { emit, rowsIn, loadEarlierButton, setHoldNextBefore, setFailNextBefore } =
      renderPagedPanel({ total: 1200 })
    expect(await screen.findByText('#1200 好')).toBeInTheDocument()
    expect(rowsIn()).toHaveLength(400)

    let releaseBefore!: () => void
    setHoldNextBefore(new Promise<void>((resolve) => { releaseBefore = resolve }))
    setFailNextBefore(true)

    await userEvent.click(loadEarlierButton()!)

    await act(async () => {
      emit(final(1201, '#1201 during failed load'))
    })
    expect(screen.getByText('#1201 during failed load')).toBeInTheDocument()
    // While the request is still in flight, seq 801 is kept.
    expect(rowsIn()).toHaveLength(401)
    expect(screen.getByText('#801 Okay')).toBeInTheDocument()

    await act(async () => {
      releaseBefore()
    })
    // After the failure settles, nothing is lost and Load earlier remains offered.
    expect(rowsIn()).toHaveLength(401)
    expect(screen.getByText('#801 Okay')).toBeInTheDocument()
    expect(screen.getByText('#1201 during failed load')).toBeInTheDocument()
    expect(loadEarlierButton()).not.toBeNull()

    // Once settled, a subsequent live line bounds the tail back to WINDOW (400).
    await act(async () => {
      emit(final(1202, '#1202 after failed load'))
    })
    const rendered = [...rowsIn()]
    expect(rendered).toHaveLength(400)
    expect(rendered[0].textContent).toContain('#803 ')
    expect(rendered[399].textContent).toContain('#1202 ')
    expect(loadEarlierButton()).not.toBeNull()
  })
})
