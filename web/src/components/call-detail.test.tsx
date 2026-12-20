import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { I18nextProvider } from 'react-i18next'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { CallDetail } from '@/components/call-detail'
import i18n from '@/lib/i18n'

const CALL_ID = '019b0000-0000-7000-8000-000000000001'

function renderDetail() {
  const cdr = {
    callId: CALL_ID,
    startedAt: '2026-05-01T09:00:00Z',
    endedAt: '2026-05-01T09:01:00Z',
    callType: 'INBOUND',
    fromNumber: '+15550001',
    toNumber: '+15550002',
    ringSec: 0,
    botSec: 60,
    queueWaitSec: 0,
    talkSec: 0,
    billSec: 60,
    totalSec: 60,
    status: 'ANSWERED',
    isContained: true,
    hasRecording: false,
    legs: [],
  }
  const transcript = [{
    seq: 1,
    occurredAt: '2026-05-01T09:00:10Z',
    speaker: 'CUSTOMER',
    kind: 'TEXT',
    content: { text: 'the words said first', isTranscribedLate: true },
    offsetMs: 10000,
    source: 'MODEL',
    utteranceId: 'u-1',
  }]

  vi.stubGlobal('fetch', vi.fn(async () => new Response(
    JSON.stringify({ cdr, transcript, recordings: [] }),
    { status: 200, headers: { 'content-type': 'application/json' } },
  )))

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <I18nextProvider i18n={i18n}>
        <CallDetail callId={CALL_ID} />
      </I18nextProvider>
    </QueryClientProvider>,
  )
}

afterEach(() => vi.unstubAllGlobals())

describe('CallDetail', () => {
  it('marks a transcript line transcribed late', async () => {
    renderDetail()

    const words = await screen.findByText('the words said first')
    expect(words.closest('li')).toHaveTextContent('transcribed late')
  })
})
