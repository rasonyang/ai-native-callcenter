import { fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { cdrFixture, type Backend } from '@/test/harness'
import { renderApp } from '@/test/app'

/**
 * My Calls. The agent is the session, never a parameter: there is no way to
 * ask this page for somebody else's calls, and the wrap-up on each row is the
 * agent's own filing rather than a colleague's.
 */

beforeEach(() => {
  // The router restores the scroll position on every navigation; jsdom has none.
  vi.stubGlobal('scrollTo', () => {})
})

afterEach(() => {
  vi.unstubAllGlobals()
})

async function renderMyCalls(backend: Partial<Backend> = {}) {
  const rendered = renderApp('/agent/calls', backend, { role: 'AGENT' })
  return { api: rendered.backend, ...rendered }
}

it('asks for the caller’s own calls and names no agent', async () => {
  const { api } = await renderMyCalls({ myCDRs: [cdrFixture()] })

  await waitFor(() => expect(api.requests.some((r) => r.path.startsWith('/cdrs/mine'))).toBe(true))
  for (const request of api.requests) {
    expect(request.path).not.toMatch(/agentId/)
  }
  // Never the supervisor's ledger listing, which this account may not read.
  expect(api.requests.some((r) => r.path.startsWith('/cdrs?'))).toBe(false)
})

it('shows what the agent filed about each call', async () => {
  await renderMyCalls({
    myCDRs: [
      cdrFixture({
        wrapUp: {
          agentId: '00000000-0000-4000-8000-0000000000a1',
          dispositionCode: 'RESOLVED',
          dispositionLabel: 'Resolved',
          note: 'replaced the router',
          isConfirmed: true,
          createdAt: new Date().toISOString(),
        },
      }),
    ],
  })

  expect(await screen.findByText('Resolved')).toBeInTheDocument()
  expect(screen.getByText('replaced the router')).toBeInTheDocument()
  expect(screen.getByText('support-zh')).toBeInTheDocument()
})

// The recording covers the whole call (bot, queue and agent), so the row shows
// the whole call's length beside the agent's own share of it.
it('shows the agent’s talk time and the whole call’s length', async () => {
  await renderMyCalls({ myCDRs: [cdrFixture({ talkSec: 9, totalSec: 69 })] })

  expect(await screen.findByText('00:09')).toBeInTheDocument()
  expect(screen.getByText('01:09')).toBeInTheDocument()
  expect(screen.getByText('Agent talk')).toBeInTheDocument()
  expect(screen.getByText('Total')).toBeInTheDocument()
})

it('says plainly when a call was never wrapped up', async () => {
  await renderMyCalls({ myCDRs: [cdrFixture()] })
  expect(await screen.findByText(/not filed/i)).toBeInTheDocument()
})

// On the agent's own list the interesting number is always the customer's,
// whichever side of the call placed it.
it('shows the customer, not the agent, on an outbound call', async () => {
  await renderMyCalls({
    myCDRs: [cdrFixture({ callType: 'OUTBOUND', fromNumber: '95001', toNumber: '+8613912340001' })],
  })

  expect(await screen.findByText('+8613912340001')).toBeInTheDocument()
})

it('sends the status filter the agent chose', async () => {
  const { api, user } = await renderMyCalls({ myCDRs: [cdrFixture()] })

  await user.selectOptions(await screen.findByLabelText(/status/i), 'NO_ANSWER')
  await waitFor(() =>
    expect(api.requests.some((r) => r.path.includes('status=NO_ANSWER'))).toBe(true),
  )
})

describe('recordings', () => {
  it('offers no listen control on a call that was not recorded', async () => {
    await renderMyCalls({ myCDRs: [cdrFixture({ hasRecording: false })] })
    await screen.findByText(/not filed/i)
    expect(screen.queryByLabelText(/listen to the recording/i)).not.toBeInTheDocument()
  })

  it('fetches the call’s own recording on first listen and plays it inline', async () => {
    // jsdom has no object URLs; the player only needs the name to exist.
    vi.stubGlobal('URL', Object.assign(URL, {
      createObjectURL: () => 'blob:recording',
      revokeObjectURL: () => {},
    }))

    const { api, user } = await renderMyCalls({
      myCDRs: [cdrFixture({ hasRecording: true })],
      recordings: [{
        id: '00000000-0000-4000-8000-0000000000f1',
        callId: '00000000-0000-4000-8000-0000000000d1',
        backend: 'S3',
        bucket: 'aicc-recordings',
        objectKey: '2026/08/20/call.wav',
        sizeBytes: 320044,
        durationSec: 10,
        format: 'WAV',
        createdAt: new Date().toISOString(),
      }],
    })

    await user.click(await screen.findByLabelText(/listen to the recording/i))

    // The lookup names the call; the audio is then fetched by recording id.
    await waitFor(() =>
      expect(api.requests.some((r) =>
        r.path === '/calls/00000000-0000-4000-8000-0000000000d1/recordings')).toBe(true),
    )
    expect(await screen.findByLabelText(/seek within the recording/i)).toBeInTheDocument()
  })
})

// The filter matches either end, so a customer's number finds the call whichever
// way it went (an AI outbound call is stored from the DID to the customer).
it('filters by number, not by caller number', async () => {
  const { api } = await renderMyCalls({ myCDRs: [cdrFixture()] })
  await screen.findByText(/not filed/i)

  fireEvent.change(screen.getByPlaceholderText('Number…'), { target: { value: '13800000000' } })

  await waitFor(() =>
    expect(api.requests.some((r) => r.path.startsWith('/cdrs/mine') && r.path.includes('number=13800000000'))).toBe(true),
  )
  expect(api.requests.some((r) => r.path.includes('fromNumber='))).toBe(false)
})
