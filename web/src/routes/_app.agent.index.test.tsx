import { onlineManager, useQueryClient } from '@tanstack/react-query'
import { act, screen, waitFor, within } from '@testing-library/react'
import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactElement } from 'react'

import { SoftphoneBar } from '@/components/softphone-bar'
import { CALLS_KEY, PRESENCE_KEY } from '@/lib/agent'
import { Route } from '@/routes/_app.agent.index'
import {
  CALL_ID,
  CALLER,
  callFixture,
  cdrFixture,
  contactFixture,
  dispositionsFixture,
  openWrapUpFixture,
  todayFixture,
  installBackend,
  presenceFixture,
  refusal,
  renderPage,
  emitEvent,
  waitingFixture,
  AGENT_ID,
  type Backend,
} from '@/test/harness'
import { renderApp } from '@/test/app'
import {
  notAllowed,
  pendingWrite,
  recordTexts,
  removeClipboard,
  selectedText,
  stubClipboard,
  stubExecCommand,
} from '@/test/clipboard'

/**
 * The agent cockpit page.
 */

const Cockpit = Route.options.component as () => ReactElement

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  onlineManager.setOnline(true)
})

let testQueryClient: ReturnType<typeof useQueryClient> | undefined

function CockpitWithProbe() {
  testQueryClient = useQueryClient()
  return <Cockpit />
}

async function renderCockpit(backend: Partial<Backend> = {}, Page: () => ReactElement = CockpitWithProbe) {
  const api = installBackend(backend)
  testQueryClient = undefined
  const view = renderPage(Page)
  return { api, queryClient: () => testQueryClient!, ...view }
}

// UUIDv7, the shape the switch's calls get.
const NEXT_CALL_ID = '019a0b7c-3e21-7d4f-8a9b-2c3d4e5f6a7b'
const THIRD_CALL_ID = '019a0b7d-0f10-7a2b-9c3d-4e5f6a7b8c9d'

/** One persisted transcript row as the snapshot serves it. */
const transcriptRow = (
  seq: number,
  text: string,
  extra: Record<string, unknown> = {},
) => ({
  seq,
  occurredAt: new Date().toISOString(),
  speaker: 'CUSTOMER',
  kind: 'TEXT',
  content: { text },
  offsetMs: seq * 1000,
  source: 'ASR',
  utteranceId: `u-${seq}`,
  ...extra,
})

const onCall = { calls: [callFixture('TALKING')], presence: presenceFixture({ availability: 'ON_CALL' }) }

function mutedCall() {
  const call = callFixture('TALKING')
  call.parties[1].isMuted = true
  return call
}

describe('control grid', () => {
  // The product does not want conferencing, so the grid offers nothing the
  // agent cannot use.
  it('shows the five controls, every one of them enabled', async () => {
    await renderCockpit(onCall)
    const grid = await screen.findByRole('group', { name: /call controls/i })
    for (const name of [/^mute$/i, /^hold$/i, /^transfer$/i, /^keypad$/i, /hang up/i]) {
      expect(within(grid).getByRole('button', { name })).toBeEnabled()
    }
    expect(within(grid).getAllByRole('button')).toHaveLength(5)
  })

  it.each([
    ['mutes the agent', onCall.calls[0], /^mute$/i, 'mute'],
    ['unmutes once the switch reports the leg muted', mutedCall(), /^unmute$/i, 'unmute'],
    ['holds', onCall.calls[0], /^hold$/i, 'hold'],
    ['resumes a held call', callFixture('HELD'), /resume/i, 'retrieve'],
    ['hangs up', onCall.calls[0], /hang up/i, 'hangup'],
  ])('%s', async (_case, call, button, action) => {
    const { api, user } = await renderCockpit({ calls: [call] })
    const grid = await screen.findByRole('group', { name: /call controls/i })
    await user.click(within(grid).getByRole('button', { name: button }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: `/calls/${CALL_ID}/${action}` }),
      ),
    )
  })

  // One extension calling another is two people on a line, not a call being
  // handled: nowhere to pass it to and no queue to put it back into. The
  // server refuses these, so the keys must not offer them.
  it('darkens hold and transfer on a call between two extensions', async () => {
    const internal = callFixture('TALKING')
    internal.callType = 'INTERNAL'
    await renderCockpit({ calls: [internal] })
    const grid = await screen.findByRole('group', { name: /call controls/i })

    expect(within(grid).getByRole('button', { name: /^hold$/i })).toBeDisabled()
    expect(within(grid).getByRole('button', { name: /^transfer$/i })).toBeDisabled()
    // Muting yourself and hanging up still make sense on any call.
    expect(within(grid).getByRole('button', { name: /^mute$/i })).toBeEnabled()
  })

  it('sends a tone the moment a key is pressed', async () => {
    const { api, user } = await renderCockpit(onCall)
    const grid = await screen.findByRole('group', { name: /call controls/i })
    await user.click(within(grid).getByRole('button', { name: /keypad/i }))
    const pad = await screen.findByRole('dialog')
    await user.click(within(pad).getByRole('button', { name: '3' }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: `/calls/${CALL_ID}/dtmf`,
          body: { digits: '3' },
        }),
      ),
    )
    // One request per key: batching them would defeat an IVR that listens for
    // one digit at a time.
    await user.click(within(pad).getByRole('button', { name: '#' }))
    await waitFor(() =>
      expect(api.commands.filter((c) => c.path.endsWith('/dtmf'))).toEqual([
        expect.objectContaining({ body: { digits: '3' } }),
        expect.objectContaining({ body: { digits: '#' } }),
      ]),
    )
  })

  it('transfers', async () => {
    const { api, user } = await renderCockpit(onCall)
    const grid = await screen.findByRole('group', { name: /call controls/i })
    await user.click(within(grid).getByRole('button', { name: /^transfer$/i }))
    const pop = await screen.findByRole('dialog')
    await user.type(within(pop).getByLabelText(/extension/i), '3002')
    await user.click(within(pop).getByRole('button', { name: /^transfer$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: `/calls/${CALL_ID}/transfer`,
          body: { destination: '3002' },
        }),
      ),
    )
  })
})

/** A call ringing the agent, on a leg of its own: every offer is a new leg. */
function offer(callId: string, partyId: string) {
  const call = callFixture('RINGING')
  call.callId = callId
  call.parties[1].partyId = partyId
  return call
}

/** The answer requests the page has sent, in order. */
const answers = (api: Backend) =>
  api.commands.filter((r) => r.path.endsWith('/answer')).map((r) => r.path)

const answerButton = () => screen.getByRole('button', { name: /accept|answering/i })

/** What the server answers a control the switch did not carry out. */
const REFUSALS = [
  [500, 'INTERNAL', 'Something went wrong.'],
  [503, 'SWITCH_DOWN', 'The telephony switch is unreachable.'],
  [409, 'CONFLICT', 'That change conflicts with the current state.'],
] as const

/** Refuses one control of every call and lets everything else through. */
const refusing = (action: string, status = 503, code = 'SWITCH_DOWN'): Backend['handle'] =>
  (r) => (r.method === 'POST' && r.path.endsWith(`/${action}`) ? refusal(status, code) : undefined)

/** The call after this one: another caller, on a leg of its own. */
const NEXT_CALLER = '+861083550999'
function nextCall() {
  const call = callFixture('TALKING')
  call.callId = NEXT_CALL_ID
  call.parties[0].number = NEXT_CALLER
  call.parties[1].otherNumber = NEXT_CALLER
  call.parties[1].partyId = 'leg-next'
  return call
}

/** What the server answers a transfer it did not carry out. */
const TRANSFER_REFUSALS = [
  [409, 'TRANSFER_IN_PROGRESS', 'A transfer of this caller is already on its way. Wait for it to complete.'],
  [500, 'INTERNAL', 'Something went wrong.'],
  [503, 'SWITCH_DOWN', 'The telephony switch is unreachable.'],
] as const

/** An answer has no 409. */
const ANSWER_REFUSALS = [
  [500, 'INTERNAL', 'Something went wrong.'],
  [503, 'SWITCH_DOWN', 'The telephony switch is unreachable.'],
] as const

/** Opens the transfer control found in `scope`, types a destination and submits. */
async function transferTo(
  user: ReturnType<typeof renderPage>['user'],
  destination: string,
  scope: HTMLElement = document.body,
) {
  await user.click(await within(scope).findByRole('button', { name: /^transfer$/i }))
  const form = await screen.findByRole('dialog')
  await user.type(within(form).getByLabelText(/extension/i), destination)
  await user.click(within(form).getByRole('button', { name: /^transfer$/i }))
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
}

// A refusal the page kept to itself read as a dead button (#1201).
describe('a refused call control', () => {
  const CONTROLS = [
    ['mute', callFixture('TALKING'), /^mute$/i, /^unmute$/i],
    ['unmute', mutedCall(), /^unmute$/i, /^mute$/i],
    ['hold', callFixture('TALKING'), /^hold$/i, /^resume$/i],
    ['retrieve', callFixture('HELD'), /^resume$/i, /^hold$/i],
    ['hangup', callFixture('TALKING'), /^hang up$/i, undefined],
  ] as const

  const cases = CONTROLS.flatMap(([action, call, button, opposite]) =>
    REFUSALS.map(([status, code, text]) => ({ action, call, button, opposite, status, code, text })),
  )

  it.each(cases)(
    '$action answered $status $code says so until the next press succeeds',
    async ({ action, call, button, opposite, status, code, text }) => {
      const { api, user, refetch } = await renderCockpit({
        calls: [call],
        handle: refusing(action, status, code),
      })
      await user.click(await screen.findByRole('button', { name: button }))
      expect(await screen.findByRole('alert')).toHaveTextContent(text)

      // The switch still reports what it did before, and so does the button.
      await refetch()
      expect(screen.getByRole('alert')).toHaveTextContent(text)
      expect(screen.getByRole('button', { name: button })).toBeEnabled()
      if (opposite) expect(screen.queryByRole('button', { name: opposite })).toBeNull()

      api.handle = undefined
      await user.click(screen.getByRole('button', { name: button }))
      await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
      expect(api.commands.filter((r) => r.path === `/calls/${CALL_ID}/${action}`)).toHaveLength(2)
    },
  )

  it('is forgotten once another control succeeds', async () => {
    const { api, user } = await renderCockpit({
      calls: [callFixture('TALKING')],
      handle: refusing('mute'),
    })
    await user.click(await screen.findByRole('button', { name: /^mute$/i }))
    await screen.findByRole('alert')
    await user.click(screen.getByRole('button', { name: /^hold$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(expect.objectContaining({ path: `/calls/${CALL_ID}/hold` })),
    )
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
  })

  it.each(CONTROLS)('%s does not carry over to the next call', async (action, call, button) => {
    const { api, user, refetch } = await renderCockpit({ calls: [call], handle: refusing(action) })
    await user.click(await screen.findByRole('button', { name: button }))
    await screen.findByRole('alert')
    api.calls = [nextCall()]
    await refetch()
    expect((await screen.findAllByText(NEXT_CALLER)).length).toBeGreaterThan(0)
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('does not carry over when the same call is offered again', async () => {
    const { api, user, refetch } = await renderCockpit({
      calls: [offer(CALL_ID, 'leg-1')],
      handle: refusing('hangup'),
    })
    await user.click(await screen.findByRole('button', { name: /^decline$/i }))
    await screen.findByRole('alert')
    api.calls = [offer(CALL_ID, 'leg-2')]
    await refetch()
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
  })

  it('is not shown on the next call when its answer comes late', async () => {
    let answerMute!: (response: Response) => void
    const { api, user, refetch } = await renderCockpit({
      calls: [callFixture('TALKING')],
      handle: (r) =>
        r.path === `/calls/${CALL_ID}/mute`
          ? new Promise<Response>((resolve) => { answerMute = resolve })
          : refusing('hold', 409, 'CONFLICT')!(r),
    })
    await user.click(await screen.findByRole('button', { name: /^mute$/i }))
    await waitFor(() => expect(answerMute).toBeDefined())
    api.calls = [nextCall()]
    await refetch()
    await screen.findAllByText(NEXT_CALLER)
    const reads = api.requests.length
    answerMute(refusal(503, 'SWITCH_DOWN'))
    // The late answer has been taken once the calls are read again after it.
    await waitFor(() => expect(api.requests.length).toBeGreaterThan(reads))
    expect(screen.queryByRole('alert')).toBeNull()

    // A refusal of the next call's own control is still said.
    await user.click(screen.getByRole('button', { name: /^hold$/i }))
    expect(await screen.findByRole('alert')).toHaveTextContent(/conflicts with the current state/i)
  })

  it('is said where the button was pressed, and cleared by a press that succeeds on the other', async () => {
    const { api, user } = await renderCockpit(
      { calls: [callFixture('TALKING')], handle: refusing('mute') },
      function Shell() {
        return (
          <>
            <SoftphoneBar />
            <Cockpit />
          </>
        )
      },
    )
    const grid = await screen.findByRole('group', { name: /call controls/i })
    const bar = document.querySelector<HTMLElement>('[data-softphone-bar]')!
    await user.click(within(bar).getByRole('button', { name: /^mute$/i }))
    await waitFor(() => expect(within(bar).getByRole('alert')).toBeInTheDocument())
    expect(screen.getAllByRole('alert')).toHaveLength(1)

    await user.click(within(grid).getByRole('button', { name: /^mute$/i }))
    await waitFor(() => expect(within(bar).queryByRole('alert')).toBeNull())
    expect(await screen.findByRole('alert')).toBeInTheDocument()

    api.handle = undefined
    await user.click(within(bar).getByRole('button', { name: /^mute$/i }))
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
  })

  it.each(TRANSFER_REFUSALS)(
    'transfer answered %s %s says so until the next press succeeds',
    async (status, code, text) => {
      const { api, user, refetch } = await renderCockpit({
        calls: [callFixture('TALKING')],
        handle: refusing('transfer', status, code),
      })
      await transferTo(user, '3001')
      expect(await screen.findByRole('alert')).toHaveTextContent(text)
      await refetch()
      expect(screen.getByRole('alert')).toHaveTextContent(text)

      api.handle = undefined
      await transferTo(user, '3002')
      await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
      expect(
        api.commands.filter((r) => r.path === `/calls/${CALL_ID}/transfer`).map((r) => r.body),
      ).toEqual([{ destination: '3001' }, { destination: '3002' }])
    },
  )

  it('transfer does not carry over to the next call', async () => {
    const { api, user, refetch } = await renderCockpit({
      calls: [callFixture('TALKING')],
      handle: refusing('transfer'),
    })
    await transferTo(user, '3001')
    await screen.findByRole('alert')
    api.calls = [nextCall()]
    await refetch()
    expect((await screen.findAllByText(NEXT_CALLER)).length).toBeGreaterThan(0)
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it.each(ANSWER_REFUSALS)(
    'answer answered %s %s says so until the next press succeeds',
    async (status, code, text) => {
      const { api, user, refetch } = await renderCockpit({
        calls: [offer(CALL_ID, 'leg-1')],
        handle: refusing('answer', status, code),
      })
      await user.click(await screen.findByRole('button', { name: /^accept$/i }))
      expect(await screen.findByRole('alert')).toHaveTextContent(text)
      await refetch()
      expect(screen.getByRole('alert')).toHaveTextContent(text)
      expect(answerButton()).toBeEnabled()

      api.handle = undefined
      await user.click(answerButton())
      await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
      await waitFor(() => expect(answers(api)).toHaveLength(2))
    },
  )

  it.each([
    ['the next call', NEXT_CALL_ID],
    ['the same call offered again', CALL_ID],
  ])('answer does not carry over to %s', async (_case, callId) => {
    const { api, user, refetch } = await renderCockpit({
      calls: [offer(CALL_ID, 'leg-1')],
      handle: refusing('answer'),
    })
    await user.click(await screen.findByRole('button', { name: /^accept$/i }))
    await screen.findByRole('alert')
    api.calls = [offer(callId, 'leg-2')]
    await refetch()
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
    expect(answerButton()).toBeEnabled()
  })

  it('is said on the card when the agent comes back to it', async () => {
    let answerMute: ((response: Response) => void) | undefined
    const { backend: api, user } = renderApp(
      '/agent',
      {
        calls: [callFixture('TALKING')],
        handle: (r) =>
          r.path === `/calls/${CALL_ID}/mute`
            ? new Promise<Response>((resolve) => { answerMute = resolve })
            : undefined,
      },
      { role: 'AGENT' },
    )
    const card = () => screen.findByRole('group', { name: /call controls/i })
    await user.click(within(await card()).getByRole('button', { name: /^mute$/i }))
    await waitFor(() => expect(answerMute).toBeDefined())

    await user.click(screen.getByRole('link', { name: 'Contacts' }))
    await waitFor(() => expect(screen.queryByRole('group', { name: /call controls/i })).toBeNull())
    const callReads = () => api.requests.filter((r) => r.method === 'GET' && r.path === '/calls/mine').length
    const reads = callReads()
    answerMute!(refusal(503, 'SWITCH_DOWN'))
    // The answer has been taken once the calls are read again after it.
    await waitFor(() => expect(callReads()).toBeGreaterThan(reads))
    // The bar was not pressed.
    expect(screen.queryByRole('alert')).toBeNull()

    await user.click(screen.getByRole('link', { name: 'Dashboard' }))
    await card()
    expect(screen.getByRole('alert')).toHaveTextContent('The telephony switch is unreachable.')
    const bar = document.querySelector<HTMLElement>('[data-softphone-bar]')!
    expect(within(bar).queryByRole('alert')).toBeNull()
  })

  it('says a refused transfer on the bar or on the card, whichever sent it', async () => {
    const { user } = await renderCockpit(
      { calls: [callFixture('TALKING')], handle: refusing('transfer') },
      function Shell() {
        return (
          <>
            <SoftphoneBar />
            <Cockpit />
          </>
        )
      },
    )
    const grid = await screen.findByRole('group', { name: /call controls/i })
    const bar = document.querySelector<HTMLElement>('[data-softphone-bar]')!
    await transferTo(user, '3001', grid)
    await screen.findByRole('alert')
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    expect(within(bar).queryByRole('alert')).toBeNull()

    // The bar's transfer opens a menu, not a dialog.
    await user.click(within(bar).getByRole('button', { name: /^transfer$/i }))
    const menu = await screen.findByRole('menu')
    await user.type(within(menu).getByLabelText(/extension/i), '3002')
    await user.click(within(menu).getByRole('button', { name: /^transfer$/i }))
    expect(await within(bar).findByRole('alert')).toBeInTheDocument()
    expect(screen.getAllByRole('alert')).toHaveLength(1)
  })
})

describe('ringing', () => {
  it('declines', async () => {
    const { api, user } = await renderCockpit({ calls: [callFixture('RINGING')] })
    await user.click(await screen.findByRole('button', { name: /decline/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: `/calls/${CALL_ID}/hangup` }),
      ),
    )
  })

  /**
   * The rule of the button: it is dark from the press until the offer it
   * answered is over, and only for that offer. The page is never reloaded.
   */
  describe('one offer after another', () => {
    /** Offers the first call and presses the button on it. */
    async function answerFirstOffer(handle?: Backend['handle']) {
      const view = await renderCockpit({ calls: [offer(CALL_ID, 'leg-1')], handle })
      await view.user.click(await screen.findByRole('button', { name: /accept|answering/i }))
      await waitFor(() => expect(answers(view.api)).toEqual([`/calls/${CALL_ID}/answer`]))
      return view
    }

    it('stays disabled while the phone has not picked up the call it answered', async () => {
      const { refetch } = await answerFirstOffer()
      await refetch()
      expect(answerButton()).toBeDisabled()
    })

    it.each([
      ['the next call after a moment with none', NEXT_CALL_ID, true],
      ['the next call in the same refetch', NEXT_CALL_ID, false],
      ['the same call after it rang out', CALL_ID, true],
      ['the same call, offered again in the same refetch', CALL_ID, false],
    ])('answers %s', async (_case, callId, hasGap) => {
      const { api, user, refetch } = await answerFirstOffer()
      if (hasGap) {
        api.calls = []
        await refetch()
        await waitFor(() => expect(screen.queryByRole('button', { name: /accept|answering/i })).toBeNull())
      }
      api.calls = [offer(callId, 'leg-2')]
      await refetch()
      await waitFor(() => expect(answerButton()).toBeEnabled(), { timeout: 1_000 })
      await user.click(answerButton())
      await waitFor(() =>
        expect(answers(api)).toEqual([`/calls/${CALL_ID}/answer`, `/calls/${callId}/answer`]),
      )
    })

    it('is enabled again when the request fails', async () => {
      await answerFirstOffer((r) =>
        r.path.endsWith('/answer') ? refusal(502, 'SWITCH_UNAVAILABLE') : undefined,
      )
      await waitFor(() => expect(answerButton()).toBeEnabled(), { timeout: 1_000 })
    })

    it('is disabled while the request of the second call runs, not that of the first', async () => {
      const { api, user, refetch } = await answerFirstOffer((r) =>
        r.path.endsWith('/answer') ? new Promise(() => {}) : undefined,
      )
      expect(answerButton()).toBeDisabled()
      api.calls = [offer(NEXT_CALL_ID, 'leg-2')]
      await refetch()
      await waitFor(() => expect(answerButton()).toBeEnabled(), { timeout: 1_000 })
      await user.click(answerButton())
      await waitFor(() => expect(answers(api)).toHaveLength(2))
      expect(answerButton()).toBeDisabled()
    })
  })

  // A call the agent placed is not a call to answer: their own leg is DIALING
  // while the other side rings, and offering Accept there asked them to pick
  // up their own outgoing call (seen live).
  it('offers no answer on a call the agent placed', async () => {
    await renderCockpit({ calls: [placedCall()] })
    expect(await screen.findByText(/calling out/i)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /accept/i })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /hang up/i })).toBeInTheDocument()
  })

  // Until the far end is raised the call has one leg — the agent's — and the
  // number being called is on it. Reading only the other party showed the
  // agent "Unknown number" for a number they had just typed (seen live).
  it('names the number being called before the far end exists', async () => {
    await renderCockpit({ calls: [placedCall()] })
    // Both the call panel and the customer panel name it, and neither falls
    // back to "unknown".
    expect(await screen.findAllByText('1007')).toHaveLength(2)
    expect(screen.queryByText(/unknown number/i)).not.toBeInTheDocument()
  })
})

/** A call the agent placed, still dialling: only their own leg exists. */
function placedCall() {
  const call = callFixture('DIALING')
  return {
    ...call,
    callType: 'INTERNAL' as const,
    parties: [
      {
        ...call.parties[1],
        role: 'ORIGINATOR' as const,
        number: '1008',
        otherNumber: '1007',
        agentId: AGENT_ID,
      },
    ],
  }
}

/**
 * An internal call between two agents. Both parties carry an agentId.
 * Who "I" am has to come from the session.
 */
const OTHER_AGENT_ID = '00000000-0000-4000-8000-0000000000a2'

function agentToAgentCall() {
  const call = callFixture('RINGING')
  const at = new Date().toISOString()
  return {
    ...call,
    callType: 'INTERNAL' as const,
    queue: undefined,
    parties: [
      // The one who dialled, deliberately first in the list.
      {
        partyId: '00000000-0000-4000-8000-0000000000pa',
        channelId: 'placer',
        role: 'ORIGINATOR' as const,
        state: 'DIALING' as const,
        number: '1002',
        otherNumber: '1008',
        agentId: OTHER_AGENT_ID,
        createdAt: at,
      },
      // The one being rung — the owner of the screen under test.
      {
        partyId: '00000000-0000-4000-8000-0000000000pb',
        channelId: 'callee',
        role: 'TARGET' as const,
        state: 'RINGING' as const,
        number: '1008',
        otherNumber: '1002',
        agentId: AGENT_ID,
        createdAt: at,
      },
    ],
  }
}

describe('an internal call seen from each side', () => {
  it('shows the agent being rung their own leg, not the placer\'s', async () => {
    await renderCockpit({
      calls: [agentToAgentCall()],
      presence: presenceFixture({ agentId: AGENT_ID, availability: 'ON_CALL' }),
    })
    expect(await screen.findByText(/incoming call/i)).toBeVisible()
    expect(screen.getByText(/^ringing$/i)).toBeVisible()
    expect(screen.queryByText(/^dialling$/i)).not.toBeInTheDocument()
    expect(screen.queryByText(/calling out/i)).not.toBeInTheDocument()
  })

  it('lets the one being rung accept, and answers their own call', async () => {
    const { api, user } = await renderCockpit({
      calls: [agentToAgentCall()],
      presence: presenceFixture({ agentId: AGENT_ID, availability: 'ON_CALL' }),
    })
    await user.click(await screen.findByRole('button', { name: /accept/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({ method: 'POST', path: `/calls/${CALL_ID}/answer` }),
      ),
    )
  })

  it('shows the placer that they are calling out, with nothing to answer', async () => {
    await renderCockpit({
      calls: [agentToAgentCall()],
      presence: presenceFixture({ agentId: OTHER_AGENT_ID, availability: 'ON_CALL' }),
    })
    expect(await screen.findByText(/calling out/i)).toBeVisible()
    expect(screen.getByText(/^dialling$/i)).toBeVisible()
    expect(screen.queryByRole('button', { name: /accept/i })).not.toBeInTheDocument()
  })
})

describe('dial out', () => {
  it('dials a typed number', async () => {
    const { api, user } = await renderCockpit()
    const input = await screen.findByPlaceholderText(/customer number/i)
    await user.type(input, '95011')
    await user.click(screen.getByRole('button', { name: /^dial$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/calls',
          body: { kind: 'AGENT_OUTBOUND', to: '95011' },
        }),
      ),
    )
  })

  it('composes a number on the keypad', async () => {
    const { user } = await renderCockpit()
    await user.click(await screen.findByRole('button', { name: /keypad/i }))
    const pad = await screen.findByRole('dialog')
    await user.click(within(pad).getByRole('button', { name: '4' }))
    await user.click(within(pad).getByRole('button', { name: '2' }))
    expect(screen.getByPlaceholderText(/customer number/i)).toHaveValue('42')
  })
})

describe('the rest of the cockpit', () => {
  it('shows the caller, the queue and the business data', async () => {
    await renderCockpit(onCall)
    expect(await screen.findAllByText(CALLER)).not.toHaveLength(0)
    expect(screen.getAllByText('support-zh').length).toBeGreaterThan(0)
    expect(screen.getByText('ORD-10391')).toBeInTheDocument()
  })

  it('shows the agent their own day', async () => {
    await renderCockpit({
      today: todayFixture({ callsHandled: 23, avgHandleSec: 276, avgWrapUpSec: 42, occupancyPct: 78 }),
    })
    expect(await screen.findByText('Today')).toBeInTheDocument()
    expect(await screen.findByText('23')).toBeInTheDocument()
    // Durations read as a supervisor's report would write them, unpadded.
    expect(screen.getByText('4:36')).toBeInTheDocument()
    expect(screen.getByText('91%')).toBeInTheDocument()
    expect(screen.getByText('21/23')).toBeInTheDocument()
    expect(screen.getByText('0:42')).toBeInTheDocument()
    expect(screen.getByText('78%')).toBeInTheDocument()
  })
})

const draftEvent = (callId: string, extra: Record<string, unknown> = {}) => ({
  type: 'AGENT_WRAP_UP_DRAFTED',
  callId,
  payload: {
    callId,
    dispositionCode: 'FOLLOW_UP_REQUIRED',
    note: 'Customer asked for a callback on Friday.',
    generatedAt: new Date().toISOString(),
    ...extra,
  },
})

// The record can arrive before the call list does; the card is only for
// the new call once the hang-up control is on screen.
const settledOnNewCall = () => screen.findByRole('button', { name: /hang up/i })

function expectBlankSheet() {
  expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('')
  expect(screen.getByLabelText(/^disposition$/i)).not.toHaveValue('NO_ANSWER')
  expect(screen.getByLabelText(/^disposition$/i)).not.toHaveValue('FOLLOW_UP_REQUIRED')
  expect(screen.queryByText('AI draft')).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: /use ai draft/i })).not.toBeInTheDocument()
}

/** An agent in after-call work for the call they just finished. */
function inWrapUp(overrides: Partial<ReturnType<typeof presenceFixture>> = {}) {
  return presenceFixture({
    state: 'NOT_READY',
    availability: 'WRAP_UP',
    reason: 'AFTER_CALL_WORK',
    wrapUpCallId: CALL_ID,
    ...overrides,
  })
}

/**
 * After-call work is where a call becomes reportable. The form files against
 * the call the *server* says it was for — the request names the sheet's call
 * only so that a filing of another one is refused — and it stays available after the agent has moved on, because an agent still
 * typing has not forfeited what they typed.
 */
describe('after-call work', () => {
  it('files the disposition and the note, naming the call of the sheet', async () => {
    const { api, user } = await renderCockpit({
      presence: inWrapUp(),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture(),
    })

    await user.selectOptions(await screen.findByLabelText(/^disposition$/i), 'FOLLOW_UP_REQUIRED')
    await user.type(screen.getByLabelText(/wrap-up note/i), 'calling them back tomorrow')
    await user.click(screen.getByRole('button', { name: /^done$/i }))

    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/agent/wrap-up',
          body: { callId: CALL_ID, dispositionCode: 'FOLLOW_UP_REQUIRED', note: 'calling them back tomorrow' },
        }),
      ),
    )
  })

  // The four the platform offers, in its order, with nothing invented here.
  it('offers the vocabulary the server serves', async () => {
    await renderCockpit({
      presence: inWrapUp(),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture(),
    })

    const codes = await screen.findByLabelText(/^disposition$/i)
    const labels = within(codes)
      .getAllByRole('option')
      .map((option) => option.textContent)
    // No empty first option: the record already carries a disposition, and
    // offering one would invite the agent to unset it.
    expect(labels).toEqual(['Resolved', 'Follow-up Required', 'No Answer', 'Other'])
  })

  // The record is opened for the agent with the ordinary outcome already
  // chosen, so the common call is one press. Nothing is required of them.
  it('arrives already filled in and takes one press', async () => {
    const { api, user } = await renderCockpit({
      presence: inWrapUp(),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture(),
    })

    expect(await screen.findByLabelText(/^disposition$/i)).toHaveValue('RESOLVED')
    const done = screen.getByRole('button', { name: /^done$/i })
    expect(done).toBeEnabled()

    await user.click(done)
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/agent/wrap-up',
          body: { callId: CALL_ID, dispositionCode: 'RESOLVED', note: '' },
        }),
      ),
    )
  })

  // The record is the server's, so a reopened cockpit finds the work waiting
  // with whatever was already written on it.
  it('restores the open record after a reload', async () => {
    await renderCockpit({
      presence: inWrapUp(),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture({
        dispositionCode: 'NO_ANSWER',
        dispositionLabel: 'No Answer',
        note: 'typed before the page was refreshed',
      }),
    })

    expect(await screen.findByLabelText(/^disposition$/i)).toHaveValue('NO_ANSWER')
    expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('typed before the page was refreshed')
  })

  describe('AI draft', () => {
    const OTHER_CALL_ID = '019a0b7e-1111-7a2b-9c3d-4e5f6a7b8c9d'
    const drafted = {
      draftDispositionCode: 'FOLLOW_UP_REQUIRED',
      draftNote: 'Customer asked for a callback on Friday.',
      draftGeneratedAt: new Date().toISOString(),
    }
    const base = { presence: inWrapUp(), dispositions: dispositionsFixture() }

    it('prefills from the record on load and marks it as AI-written', async () => {
      await renderCockpit({ ...base, currentWrapUp: openWrapUpFixture(drafted) })

      expect(await screen.findByLabelText(/^disposition$/i)).toHaveValue('FOLLOW_UP_REQUIRED')
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('Customer asked for a callback on Friday.')
      expect(screen.getByText('AI draft')).toBeInTheDocument()
    })

    it('prefills when the draft arrives on the stream', async () => {
      await renderCockpit({ ...base, currentWrapUp: openWrapUpFixture() })
      await screen.findByLabelText(/^disposition$/i)

      act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID)))

      await waitFor(() => expect(screen.getByLabelText(/^disposition$/i)).toHaveValue('FOLLOW_UP_REQUIRED'))
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('Customer asked for a callback on Friday.')
      expect(screen.getByText('AI draft')).toBeInTheDocument()
    })

    it('does not overwrite what the agent typed, and offers the draft instead', async () => {
      const { user } = await renderCockpit({ ...base, currentWrapUp: openWrapUpFixture() })
      const note = await screen.findByLabelText(/wrap-up note/i)
      await user.type(note, 'my own words')

      act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID)))

      await screen.findByRole('button', { name: /use ai draft/i })
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('my own words')
      // The untouched disposition does take the draft.
      expect(screen.getByLabelText(/^disposition$/i)).toHaveValue('FOLLOW_UP_REQUIRED')

      await user.click(screen.getByRole('button', { name: /use ai draft/i }))
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('Customer asked for a callback on Friday.')
      expect(screen.queryByRole('button', { name: /use ai draft/i })).not.toBeInTheDocument()
    })

    it('drops the AI mark once the agent edits the note', async () => {
      const { user } = await renderCockpit({ ...base, currentWrapUp: openWrapUpFixture({ ...drafted, draftDispositionCode: undefined }) })
      const note = await screen.findByLabelText(/wrap-up note/i)
      await screen.findByText('AI draft')

      await user.type(note, ' Also emailed.')

      expect(screen.queryByText('AI draft')).not.toBeInTheDocument()
      expect(screen.getByRole('button', { name: /use ai draft/i })).toBeInTheDocument()
    })

    it('ignores a draft for a different call', async () => {
      await renderCockpit({ ...base, currentWrapUp: openWrapUpFixture() })
      await screen.findByLabelText(/^disposition$/i)

      act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(OTHER_CALL_ID)))

      expect(screen.getByLabelText(/^disposition$/i)).toHaveValue('RESOLVED')
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('')
      expect(screen.queryByText('AI draft')).not.toBeInTheDocument()
    })

    it('keeps the disposition when the draft suggests none', async () => {
      await renderCockpit({
        ...base,
        currentWrapUp: openWrapUpFixture({ ...drafted, draftDispositionCode: undefined }),
      })

      expect(await screen.findByLabelText(/wrap-up note/i)).toHaveValue('Customer asked for a callback on Friday.')
      expect(screen.getByLabelText(/^disposition$/i)).toHaveValue('RESOLVED')
    })

    it('keeps the disposition when a stream draft suggests none', async () => {
      await renderCockpit({ ...base, currentWrapUp: openWrapUpFixture() })
      await screen.findByLabelText(/^disposition$/i)

      act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID, { dispositionCode: undefined })))

      await waitFor(() =>
        expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('Customer asked for a callback on Friday.'),
      )
      expect(screen.getByLabelText(/^disposition$/i)).toHaveValue('RESOLVED')
    })
  })

  // The server answers with the agent's most recent record, which during the
  // next call is the previous call's. The new sheet starts blank.
  describe('a new call after a wrapped-up one', () => {
    const NEW_CALL_ID = '019a0b7e-2222-7a2b-9c3d-4e5f6a7b8c9d'
    const newCall = { ...callFixture('TALKING'), callId: NEW_CALL_ID }
    const previous = {
      dispositionCode: 'NO_ANSWER',
      dispositionLabel: 'No Answer',
      note: 'previous customer note',
      draftDispositionCode: 'FOLLOW_UP_REQUIRED',
      draftNote: 'Customer asked for a callback on Friday.',
      draftGeneratedAt: new Date().toISOString(),
    }
    const onNewCall = { calls: [newCall], presence: presenceFixture({ availability: 'ON_CALL' }), dispositions: dispositionsFixture() }

    it('does not show a previous record that was never confirmed', async () => {
      await renderCockpit({ ...onNewCall, currentWrapUp: openWrapUpFixture(previous) })
      await screen.findByLabelText(/wrap-up note/i)
      await settledOnNewCall()
      expectBlankSheet()
    })

    it('ignores a streamed draft for the previous call', async () => {
      await renderCockpit({ ...onNewCall, currentWrapUp: openWrapUpFixture({ ...previous, isConfirmed: true }) })
      await screen.findByLabelText(/wrap-up note/i)
      await settledOnNewCall()

      act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID)))

      expectBlankSheet()
    })
  })

  // Presence, the record and the answer to a filing are separate requests, so
  // the page can hold one call's record while presence names the next (#1093).
  describe('the record and the filing of another call', () => {
    const aiDraft = {
      draftDispositionCode: 'FOLLOW_UP_REQUIRED',
      draftNote: 'Customer asked for a callback on Friday.',
      draftGeneratedAt: new Date().toISOString(),
    }
    const previous = openWrapUpFixture({
      dispositionCode: 'NO_ANSWER',
      dispositionLabel: 'No Answer',
      note: 'previous customer note',
      isConfirmed: true,
    })
    const own = openWrapUpFixture({
      callId: NEXT_CALL_ID,
      dispositionCode: 'OTHER',
      dispositionLabel: 'Other',
      note: 'saved about the new customer',
    })
    const nextCall = { ...callFixture('TALKING'), callId: NEXT_CALL_ID }
    const onNextCall = presenceFixture({ availability: 'ON_CALL' })
    const afterNextCall = inWrapUp({ wrapUpCallId: NEXT_CALL_ID })
    const dispositions = dispositionsFixture()

    const noteField = () => screen.getByLabelText(/wrap-up note/i)
    const dispositionField = () => screen.getByLabelText(/^disposition$/i)
    const pressDone = (user: { click: (element: Element) => Promise<void> }) =>
      user.click(screen.getByRole('button', { name: /^done$/i }))
    const filings = (api: Backend) =>
      api.commands.filter((r) => r.path === '/agent/wrap-up').map((r) => r.body)
    /** Presses Done and gives back what the one filing carried. */
    const fileWith = async (user: Parameters<typeof pressDone>[0], api: Backend) => {
      await pressDone(user)
      await waitFor(() => expect(filings(api)).toHaveLength(1))
      return filings(api)[0]
    }

    describe.each([
      ['a confirmed one', previous, false],
      ['an unconfirmed one', { ...previous, isConfirmed: false }, false],
      ['a confirmed one with an AI draft', { ...previous, ...aiDraft }, false],
      ['an unconfirmed one with an AI draft', { ...previous, ...aiDraft, isConfirmed: false }, false],
      ['one whose AI draft came on the stream', previous, true],
    ])('while the page still holds the previous record, %s', (_, record, isStreamed) => {
      const endNextCall = async () => {
        const view = await renderCockpit({
          calls: [nextCall], presence: onNextCall, currentWrapUp: record, dispositions,
        })
        await settledOnNewCall()
        if (isStreamed) act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID)))
        view.api.calls = []
        view.api.presence = afterNextCall
        await view.refetch()
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        return view
      }

      it('is blank until the record of its own call arrives', async () => {
        const { api, user, refetch } = await endNextCall()
        expectBlankSheet()

        api.currentWrapUp = own
        await refetch()
        await waitFor(() => expect(noteField()).toHaveValue('saved about the new customer'))
        expect(dispositionField()).toHaveValue('OTHER')
        expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID, dispositionCode: 'OTHER', note: 'saved about the new customer' })
      })

      it('files none of it', async () => {
        const { api, user } = await endNextCall()
        expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID })
      })
    })

    // Done stays open to an agent whose record is slow or lost. What they did
    // not touch is left out: sent empty, it would wipe the note on the record.
    describe.each([
      ['answers 204', () => new Response(null, { status: 204 })],
      ['fails', () => refusal(500, 'STORAGE_DOWN')],
      ['never answers', () => new Promise(() => {})],
    ])('while the request for the record %s', (_, answer) => {
      const reload = async () => {
        const view = await renderCockpit({
          presence: afterNextCall,
          currentWrapUp: own,
          dispositions,
          handle: ({ method, path }) =>
            method === 'GET' && path === '/agent/wrap-up' ? answer() : undefined,
        })
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        return view
      }

      it('files nothing the agent did not enter', async () => {
        const { api, user } = await reload()
        expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID })
      })

      it('files a typed note alone', async () => {
        const { api, user } = await reload()
        await user.type(noteField(), 'typed early')
        expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID, note: 'typed early' })
      })

      it('files a chosen disposition alone', async () => {
        const { api, user } = await reload()
        await user.selectOptions(dispositionField(), 'NO_ANSWER')
        expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID, dispositionCode: 'NO_ANSWER' })
      })
    })

    it('takes the record that arrives late, around what was typed', async () => {
      const { api, user, refetch } = await renderCockpit({ presence: afterNextCall, dispositions })
      await waitFor(() => expect(dispositionField()).toBeEnabled())
      await user.type(noteField(), 'typed early')

      api.currentWrapUp = own
      await refetch()
      await waitFor(() => expect(dispositionField()).toHaveValue('OTHER'))
      expect(noteField()).toHaveValue('typed early')
      expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID, dispositionCode: 'OTHER', note: 'typed early' })
    })

    it('files an emptied note empty', async () => {
      const { api, user } = await renderCockpit({
        presence: afterNextCall, currentWrapUp: own, dispositions,
      })
      await waitFor(() => expect(noteField()).toHaveValue('saved about the new customer'))
      await user.clear(noteField())
      expect(await fileWith(user, api)).toEqual({ callId: NEXT_CALL_ID, dispositionCode: 'OTHER', note: '' })
    })

    // A direct call from a customer reached the agent before they filed the last
    // one. It has ended, and presence still names the one before it.
    it('closes the sheet once Done is accepted when the platform opened no record for the call in between', async () => {
      const { api, user, refetch } = await renderCockpit({
        calls: [nextCall],
        presence: inWrapUp({ availability: 'ON_CALL' }),
        currentWrapUp: openWrapUpFixture(),
        dispositions,
      })
      await settledOnNewCall()
      api.calls = []
      api.presence = inWrapUp()
      await refetch()
      await waitFor(() => expect(dispositionField()).toBeEnabled())
      await user.type(noteField(), 'about the first customer')

      await fileWith(user, api)
      await refetch()
      await waitFor(() => expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull(), { timeout: 2_000 })
      expect(screen.getByText('about the first customer')).toBeInTheDocument()
    })

    // The next call has ended too, and the platform files only the last one
    // (#1121). The page has not heard: its reads are late.
    it('says the previous call was not filed when the server refuses it, and files the next', async () => {
      const notFiled = /previous call's note was not filed/i
      let hearOfNextCall: (value?: unknown) => void = () => {}
      const held = new Promise((resolve) => { hearOfNextCall = resolve })
      let isLate = false
      const { api, user, refetch, queryClient } = await renderCockpit({
        presence: inWrapUp(),
        currentWrapUp: openWrapUpFixture(),
        dispositions,
        handle: ({ method, path }) =>
          isLate && method === 'GET' && ['/agent/presence', '/agent/wrap-up'].includes(path) ? held : undefined,
      })
      await waitFor(() => expect(dispositionField()).toHaveValue('RESOLVED'))
      await user.type(noteField(), 'about the first customer')
      api.calls = [nextCall]
      await refetch()
      await settledOnNewCall()

      isLate = true
      api.calls = []
      api.presence = afterNextCall
      api.currentWrapUp = openWrapUpFixture({ callId: NEXT_CALL_ID })
      await act(() => queryClient().invalidateQueries({ queryKey: CALLS_KEY }))
      await waitFor(() => expect(dispositionField()).toBeEnabled())

      expect(await fileWith(user, api)).toEqual({
        callId: CALL_ID, dispositionCode: 'RESOLVED', note: 'about the first customer',
      })
      expect(await screen.findByText(notFiled)).toBeInTheDocument()
      expect(noteField()).toHaveValue('about the first customer')
      expect(api.currentWrapUp).toMatchObject({ callId: NEXT_CALL_ID, note: '', isConfirmed: false })

      hearOfNextCall()
      await waitFor(() => expect(noteField()).toHaveValue(''))
      expectBlankSheet()
      expect(screen.getByText(notFiled)).toBeInTheDocument()

      await waitFor(() => expect(dispositionField()).toHaveValue('RESOLVED'))
      await pressDone(user)
      await waitFor(() => expect(filings(api)).toHaveLength(2))
      expect(filings(api)[1]).toEqual({ callId: NEXT_CALL_ID, dispositionCode: 'RESOLVED', note: '' })
      await waitFor(() => expect(screen.queryByText(/another call has ended since/i)).toBeNull())
      expect(screen.getByText("The previous call's note was not filed.")).toBeInTheDocument()
      expect(screen.getByText('about the first customer', { selector: 'p' })).toBeInTheDocument()
    })

    it('shows what was filed, and takes no second filing, before the record is read again', async () => {
      let isReadHeld = false
      const { api, user } = await renderCockpit({
        presence: inWrapUp(),
        currentWrapUp: openWrapUpFixture(),
        dispositions,
        handle: ({ method, path }) =>
          isReadHeld && method === 'GET' && path === '/agent/wrap-up' ? new Promise(() => {}) : undefined,
      })
      await waitFor(() => expect(dispositionField()).toHaveValue('RESOLVED'))
      await user.selectOptions(dispositionField(), 'NO_ANSWER')
      await user.type(noteField(), 'about the first customer')

      isReadHeld = true
      await pressDone(user)

      expect(await screen.findByText('about the first customer', { selector: 'p' })).toBeInTheDocument()
      expect(screen.getByText('No Answer')).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /^done$/i })).toBeNull()
      expect(filings(api)).toHaveLength(1)
    })

    describe('with the answer to Done held back', () => {
      /** Writes up the first call and presses Done; `answer` is the server's. */
      const fileSlowly = async (Page?: () => ReactElement) => {
        let answer: (value: unknown) => void = () => {}
        const held = new Promise((resolve) => { answer = resolve })
        const view = await renderCockpit({
          presence: inWrapUp(),
          currentWrapUp: openWrapUpFixture(),
          dispositions,
          handle: ({ method }) => (method === 'POST' ? held : undefined),
        }, Page)
        const { api, user, refetch } = view
        await waitFor(() => expect(dispositionField()).toHaveValue('RESOLVED'))
        await user.selectOptions(dispositionField(), 'NO_ANSWER')
        await user.type(noteField(), 'about the first customer')
        await pressDone(user)
        await waitFor(() => expect(filings(api)).toHaveLength(1))

        return {
          ...view,
          connectNextCall: async () => {
            api.calls = [nextCall]
            api.presence = onNextCall
            await refetch()
            await settledOnNewCall()
          },
          endNextCall: async () => {
            api.calls = []
            api.presence = afterNextCall
            api.currentWrapUp = openWrapUpFixture({ callId: NEXT_CALL_ID })
            await refetch()
            await waitFor(() => expect(dispositionField()).toBeEnabled())
          },
          /** The server's answer, and the page's reads that follow it. */
          answerWith: async (value: unknown) => {
            api.handle = undefined
            await act(async () => {
              answer(value)
              await new Promise((resolve) => setTimeout(resolve, 20))
            })
          },
        }
      }
      // Presence as it was when the filing was taken: before the next call.
      const filed = presenceFixture({ availability: 'READY' })

      const fileNextCall = async ({ api, user }: Pick<Awaited<ReturnType<typeof fileSlowly>>, 'api' | 'user'>) => {
        await waitFor(() => expect(screen.getByRole('button', { name: /^done$/i })).toBeEnabled())
        await pressDone(user)
        await waitFor(() => expect(filings(api)).toHaveLength(2))
        expect(filings(api)[1]).toEqual({ callId: NEXT_CALL_ID, dispositionCode: 'RESOLVED', note: 'about the new customer' })
      }

      it('keeps the note typed on the next call, and files it there', async () => {
        const view = await fileSlowly()
        await view.connectNextCall()
        await view.user.type(noteField(), 'about the new customer')

        await view.answerWith(filed)
        expect(noteField()).toHaveValue('about the new customer')

        await view.endNextCall()
        expect(noteField()).toHaveValue('about the new customer')
        await fileNextCall(view)
      })

      it('keeps the note through the gap after the next call', async () => {
        const view = await fileSlowly()
        await view.connectNextCall()
        await view.user.type(noteField(), 'about the new customer')
        await view.answerWith(filed)

        view.api.calls = []
        view.api.presence = filed
        await view.refetch()
        await screen.findByRole('button', { name: /^dial$/i })
        expect(noteField()).toHaveValue('about the new customer')
        // The record still open is the first call's, not this sheet's.
        expect(screen.getByRole('button', { name: /^done$/i })).toBeDisabled()
      })

      it('leaves the next call fileable when the answer comes after its end', async () => {
        const view = await fileSlowly()
        await view.connectNextCall()
        await view.user.type(noteField(), 'about the new customer')
        await view.endNextCall()

        await view.answerWith(filed)
        expect(noteField()).toHaveValue('about the new customer')
        await fileNextCall(view)
      })

      it('keeps what was typed when the filing is refused', async () => {
        const view = await fileSlowly()
        await view.answerWith(refusal(503, 'STORAGE_DOWN'))

        await waitFor(() => expect(screen.getByRole('button', { name: /^done$/i })).toBeEnabled())
        expect(noteField()).toHaveValue('about the first customer')
        expect(dispositionField()).toHaveValue('NO_ANSWER')
      })

      // Typed now, it would go with the draft the answer removes (#1122).
      it('takes no typing until the answer, and gives the sheet back when the filing is refused', async () => {
        const view = await fileSlowly()
        act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID)))
        await view.user.type(noteField(), ', call back Friday')
        expect(noteField()).toHaveValue('about the first customer')
        expect(dispositionField()).toBeDisabled()
        expect(screen.getByRole('button', { name: /use ai draft/i })).toBeDisabled()

        await view.answerWith(refusal(503, 'STORAGE_DOWN'))
        expect(await screen.findByText('The database is unreachable.')).toBeInTheDocument()
        expect(noteField()).toHaveValue('about the first customer')
        expect(dispositionField()).toBeEnabled()
        expect(screen.getByRole('button', { name: /use ai draft/i })).toBeEnabled()
        await view.user.type(noteField(), ', call back Friday')
        await pressDone(view.user)
        await waitFor(() => expect(filings(view.api)).toHaveLength(2))
        expect(filings(view.api)[1]).toEqual({
          callId: CALL_ID, dispositionCode: 'NO_ANSWER', note: 'about the first customer, call back Friday',
        })
      })

      it.each([
        ['', openWrapUpFixture(), { dispositionCode: 'RESOLVED', note: '' }],
        [' with the record', null, {}],
      ])('does not show an AI draft that arrives meanwhile%s as filed', async (_, record, sent) => {
        let answer: (value: unknown) => void = () => {}
        const held = new Promise((resolve) => { answer = resolve })
        const { api, user, refetch } = await renderCockpit({
          presence: inWrapUp(),
          currentWrapUp: record,
          dispositions,
          handle: ({ method }) => (method === 'POST' ? held : undefined),
        })
        await waitFor(() => expect(dispositionField()).toHaveValue(record ? 'RESOLVED' : ''))
        expect(await fileWith(user, api)).toEqual({ callId: CALL_ID, ...sent })

        act(() => emitEvent('AGENT_WRAP_UP_DRAFTED', draftEvent(CALL_ID)))
        api.currentWrapUp = openWrapUpFixture(aiDraft)
        await refetch()
        await waitFor(() => expect(dispositionField()).toHaveValue('RESOLVED'))
        expect(noteField()).toHaveValue('')

        await act(async () => answer(refusal(503, 'STORAGE_DOWN')))
        await waitFor(() => expect(noteField()).toHaveValue('Customer asked for a callback on Friday.'))
      })

      it('shows the error of a refused filing on the sheet of its own call only', async () => {
        const view = await fileSlowly()
        await view.connectNextCall()
        await view.answerWith(refusal(503, 'STORAGE_DOWN'))

        expect(await screen.findByText(/previous call's note was not filed/i)).toBeInTheDocument()
        expect(screen.queryByText('The database is unreachable.')).toBeNull()
        await view.user.type(noteField(), 'about the new customer')
        expect(noteField()).toHaveValue('about the new customer')

        // The next call opened no record, and presence still names the first.
        view.api.calls = []
        view.api.presence = inWrapUp()
        await view.refetch()
        await waitFor(() => expect(noteField()).toHaveValue('about the first customer'))
        expect(screen.getByText('The database is unreachable.')).toBeInTheDocument()
        await pressDone(view.user)
        await waitFor(() => expect(filings(view.api)).toHaveLength(2))
        expect(filings(view.api)[1]).toEqual({
          callId: CALL_ID, dispositionCode: 'NO_ANSWER', note: 'about the first customer',
        })
      })

      // The server files only the last call, so the first can no longer be filed;
      // its text can still be read and copied.
      it('shows the note of a refused filing again once the next call is filed', async () => {
        const view = await fileSlowly()
        await view.connectNextCall()
        await view.answerWith(refusal(503, 'STORAGE_DOWN'))
        await view.endNextCall()
        await waitFor(() => expect(screen.getByRole('button', { name: /^done$/i })).toBeEnabled())
        await pressDone(view.user)

        expect(await screen.findByText('about the first customer', { selector: 'p' })).toBeInTheDocument()
        expect(screen.getByText("The previous call's note was not filed.")).toBeInTheDocument()
      })

      describe('and an error for an answer, though the filing is on the record', () => {
        const recorded = openWrapUpFixture({
          dispositionCode: 'NO_ANSWER', dispositionLabel: 'No Answer', note: 'about the first customer', isConfirmed: true,
        })
        const saysNotFiled = () => screen.queryByText(/note was not filed/i)

        it.each([
          ['before', true],
          ['after', false],
        ])('shows what was filed when the record is read %s the answer', async (_, isReadFirst) => {
          const view = await fileSlowly()
          view.api.presence = filed
          view.api.currentWrapUp = recorded
          if (isReadFirst) await view.refetch()
          await view.answerWith(refusal(503, 'STORAGE_DOWN'))
          if (!isReadFirst) await view.refetch()

          await waitFor(() => expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull())
          await waitFor(() => expect(saysNotFiled()).toBeNull())
          expect(screen.getByText('No Answer')).toBeInTheDocument()
          expect(screen.getByText('about the first customer', { selector: 'p' })).toBeInTheDocument()
          expect(screen.queryByRole('button', { name: /^dismiss$/i })).toBeNull()
        })

        it.each([
          ['during', false],
          ['after', true],
        ])('does not say otherwise on the next call when the answer comes %s it', async (_, isAnswerLate) => {
          const view = await fileSlowly()
          view.api.currentWrapUp = recorded
          await view.connectNextCall()
          if (!isAnswerLate) {
            await view.answerWith(refusal(503, 'STORAGE_DOWN'))
            await waitFor(() => expect(saysNotFiled()).toBeNull())
          }
          await view.endNextCall()
          if (isAnswerLate) await view.answerWith(refusal(503, 'STORAGE_DOWN'))
          await waitFor(() => expect(screen.getByRole('button', { name: /^done$/i })).toBeEnabled())
          expect(saysNotFiled()).toBeNull()

          await pressDone(view.user)
          await waitFor(() => expect(filings(view.api)).toHaveLength(2))
          await waitFor(() => expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull())
          expect(saysNotFiled()).toBeNull()
        })

        // No event says so: ending the after-call work is what failed.
        it('reads the record again on the error itself', async () => {
          const view = await fileSlowly()
          view.api.currentWrapUp = recorded
          await view.answerWith(refusal(503, 'STORAGE_DOWN'))
          expect(await screen.findByText('The database is unreachable.')).toBeInTheDocument()
          // Presence still names the call, so it can be corrected and filed again.
          await view.user.selectOptions(dispositionField(), 'RESOLVED')
          expect(dispositionField()).toHaveValue('RESOLVED')

          view.api.calls = [nextCall]
          view.api.presence = onNextCall
          await act(() => Promise.all([CALLS_KEY, PRESENCE_KEY].map((queryKey) =>
            view.queryClient().invalidateQueries({ queryKey }))))
          await settledOnNewCall()
          await waitFor(() => expect(saysNotFiled()).toBeNull())
        })

        it('keeps what was filed on the sheet, not the AI draft, when the call is named again', async () => {
          const view = await fileSlowly()
          view.api.currentWrapUp = { ...recorded, ...aiDraft }
          await view.connectNextCall()
          await view.answerWith(refusal(503, 'STORAGE_DOWN'))
          await waitFor(() => expect(saysNotFiled()).toBeNull())
          view.api.calls = []
          view.api.presence = inWrapUp()
          await view.refetch()
          await waitFor(() => expect(dispositionField()).toHaveValue('NO_ANSWER'))
          expect(noteField()).toHaveValue('about the first customer')
        })

        it('still shows a note that is not the one on the record', async () => {
          const view = await fileSlowly()
          view.api.presence = filed
          view.api.currentWrapUp = { ...recorded, note: 'filed in another tab' }
          await view.refetch()
          await waitFor(() => expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull())
          expect(saysNotFiled()).toBeNull()

          await view.answerWith(refusal(503, 'STORAGE_DOWN'))
          expect(await screen.findByRole('button', { name: /^dismiss$/i })).toBeInTheDocument()
          expect(saysNotFiled()).toBeInTheDocument()
          expect(screen.getByText('about the first customer', { selector: 'p' })).toBeInTheDocument()
        })
      })

      it('says nothing of a refused filing on the next sheet once its note is dismissed', async () => {
        const view = await fileSlowly()
        view.api.presence = filed
        view.api.currentWrapUp = null
        await view.answerWith(refusal(503, 'STORAGE_DOWN'))
        await view.refetch()
        await view.user.click(await screen.findByRole('button', { name: /^dismiss$/i }))
        await view.connectNextCall()
        expect(screen.queryByText(/note was not filed/i)).toBeNull()
      })

      it('says on the next sheet that a filing with nothing typed was refused', async () => {
        const { api, user, refetch } = await renderCockpit({
          presence: inWrapUp(), currentWrapUp: openWrapUpFixture(), dispositions,
          handle: ({ method }) => (method === 'POST' ? refusal(503, 'STORAGE_DOWN') : undefined),
        })
        await waitFor(() => expect(dispositionField()).toHaveValue('RESOLVED'))
        await fileWith(user, api)
        expect(await screen.findByText('The database is unreachable.')).toBeInTheDocument()
        api.calls = [nextCall]
        api.presence = onNextCall
        await refetch()
        await settledOnNewCall()
        expect(screen.getByText("The previous call's note was not filed.")).toBeInTheDocument()
      })

      it('does not call a note unfiled while its filing is being answered', async () => {
        const view = await fileSlowly()
        view.api.presence = filed
        view.api.currentWrapUp = openWrapUpFixture({ note: 'about the first customer', isConfirmed: true })
        await view.refetch()
        await waitFor(() => expect(noteField).toThrow())
        expect(screen.queryByText(/note was not filed/i)).toBeNull()
        await view.answerWith(filed)
        expect(screen.queryByText(/note was not filed/i)).toBeNull()
      })

      it.each([
        ['is read again', false],
        ['cannot be read', true],
      ])('leaves the next call\u2019s after-call work on the softphone bar when presence %s', async (_, isReadRefused) => {
        const view = await fileSlowly(function Shell() {
          const [isCockpit, setIsCockpit] = useState(true)
          return (
            <>
              <SoftphoneBar />
              <button onClick={() => setIsCockpit(false)}>Another page</button>
              {isCockpit && <Cockpit />}
            </>
          )
        })
        const bar = () => within(document.querySelector<HTMLElement>('[data-softphone-bar]')!)
        await view.user.click(screen.getByRole('button', { name: 'Another page' }))
        expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull()
        view.api.presence = onNextCall
        await view.refetch()
        await waitFor(() => expect(bar().getByText('On call')).toBeInTheDocument())
        view.api.presence = afterNextCall
        await view.refetch()
        await waitFor(() => expect(bar().getByText('Wrap-up')).toBeInTheDocument())

        // The server's state is untouched by the old answer.
        const { fetch } = window
        if (isReadRefused) {
          vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) =>
            String(input).endsWith('/agent/presence')
              ? Promise.resolve(refusal(503, 'STORAGE_DOWN'))
              : fetch(input, init))
        }
        await view.answerWith(filed)
        await waitFor(() => expect(bar().getByText('Wrap-up')).toBeInTheDocument())
        expect(bar().queryByText('Ready')).toBeNull()
      })
    })

    // Beginning after-call work can fail on the server, and nothing retries it
    // or says so (#1122).
    describe('when no after-call work begins for the call', () => {
      const ready = presenceFixture({ availability: 'READY' })
      const notice = () => screen.queryByText(/your note was not filed/i)
      const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))

      /** The next call, a note typed on it, and its end; presence is `after`. */
      const endCall = async (note: string, backend: Partial<Backend> = {}, after = ready) => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        const view = await renderCockpit({ calls: [nextCall], presence: onNextCall, dispositions, ...backend })
        await settledOnNewCall()
        if (note) await view.user.type(noteField(), note)
        view.api.calls = []
        view.api.presence = after
        await view.refetch()
        await screen.findByRole('button', { name: /^dial$/i })
        return view
      }

      it('closes a sheet with nothing typed', async () => {
        const { refetch } = await endCall('')
        await pass(2_000)
        await refetch()
        expect(screen.getByRole('button', { name: /^done$/i })).toBeDisabled()

        for (let i = 0; i < 6; i++) {
          await pass(5_000)
          await refetch()
        }
        expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull()
        expect(screen.queryByRole('button', { name: /^done$/i })).toBeNull()
        expect(notice()).toBeNull()
        expect(screen.getByText(/wrap-up starts when a call ends/i)).toBeInTheDocument()
      })

      it('says the note was not filed, and shows it until it is dismissed', async () => {
        const { user, api, refetch } = await endCall('promised a refund')
        await pass(2_000)
        await refetch()
        expect(noteField()).toHaveValue('promised a refund')
        expect(notice()).toBeNull()

        for (let i = 0; i < 6; i++) {
          await pass(5_000)
          await refetch()
        }
        expect(notice()).toBeInTheDocument()
        expect(screen.getByText('promised a refund', { selector: 'p' })).toBeInTheDocument()
        expect(screen.queryByRole('button', { name: /^done$/i })).toBeNull()

        api.calls = [{ ...nextCall, callId: THIRD_CALL_ID }]
        await refetch()
        await settledOnNewCall()
        expect(notice()).toBeNull()
        expect(noteField()).toHaveValue('')
        api.calls = []
        api.presence = inWrapUp({ wrapUpCallId: THIRD_CALL_ID })
        api.currentWrapUp = openWrapUpFixture({ callId: THIRD_CALL_ID })
        await refetch()
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        await pressDone(user)

        // The caller card is about the call just filed, so this is the one before.
        expect(await screen.findByText("The previous call's note was not filed.")).toBeInTheDocument()
        expect(notice()).toBeNull()
        await user.click(screen.getByRole('button', { name: /^dismiss$/i }))
        expect(screen.queryByText('promised a refund')).toBeNull()
        expect(filings(api)).toHaveLength(1)
      })

      it('has the sheet again when the server names the call after all', async () => {
        const { api, refetch } = await endCall('promised a refund')
        await pass(30_000)
        expect(notice()).toBeInTheDocument()

        api.presence = ready
        api.currentWrapUp = own
        await refetch()
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        expect(noteField()).toHaveValue('promised a refund')
        expect(notice()).toBeNull()
      })

      it('finds after-call work whose event was lost, without a break in the sheet', async () => {
        const { api } = await endCall('promised a refund')
        const field = noteField()
        // Presence answers last, and outside `act`, as in a browser: a sheet
        // taken down between its answer and the render loses the cursor.
        let answer: (value: unknown) => void = () => {}
        const held = new Promise((resolve) => { answer = resolve })
        api.handle = ({ path }) => (path === '/agent/presence' ? held : undefined)
        await pass(30_000)
        await waitFor(() => {
          answer(afterNextCall)
          expect(dispositionField()).toBeEnabled()
        })
        expect(noteField()).toBe(field)
        expect(field).toHaveValue('promised a refund')
      })

      it('does not take a failed read for an answer', async () => {
        const { api } = await endCall('promised a refund')
        api.handle = ({ path }) => (path === '/agent/presence' ? refusal(503, 'STORAGE_DOWN') : undefined)
        await pass(30_000)
        expect(noteField()).toHaveValue('promised a refund')
        expect(notice()).toBeNull()

        api.handle = undefined
        await pass(30_000)
        expect(notice()).toBeInTheDocument()
      })

      it('shows the note after the next call when that one connects within the wait', async () => {
        const { api, user, refetch } = await endCall('promised a refund')
        await pass(3_000)
        api.calls = [{ ...nextCall, callId: THIRD_CALL_ID }]
        await refetch()
        await settledOnNewCall()
        expect(noteField()).toHaveValue('')
        api.calls = []
        api.presence = inWrapUp({ wrapUpCallId: THIRD_CALL_ID })
        api.currentWrapUp = openWrapUpFixture({ callId: THIRD_CALL_ID })
        await refetch()
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        await pressDone(user)

        expect(await screen.findByText("The previous call's note was not filed.")).toBeInTheDocument()
        expect(screen.getByText('promised a refund', { selector: 'p' })).toBeInTheDocument()
      })

      it('keeps a note typed while the filing of the call before it is being answered', async () => {
        const { api, user, refetch } = await endCall('', { currentWrapUp: openWrapUpFixture() }, inWrapUp())
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        let answer: (value: unknown) => void = () => {}
        const held = new Promise((resolve) => { answer = resolve })
        api.handle = ({ method }) => (method === 'POST' ? held : undefined)
        await fileWith(user, api)
        api.presence = ready
        api.currentWrapUp = openWrapUpFixture({ isConfirmed: true })
        await refetch()
        await waitFor(() => expect(dispositionField()).toBeDisabled())
        await user.type(noteField(), 'promised a refund')

        await act(async () => answer(ready))
        await pass(1_000)
        expect(noteField()).toHaveValue('promised a refund')
        await pass(30_000)
        expect(notice()).toBeInTheDocument()
      })

      // The server trims a note before it records it.
      it('closes the sheet at once when the record has the note, though the answer to Done was an error', async () => {
        const opened = { ...own, note: '' }
        const { api, user, refetch } = await endCall('promised a refund ', { currentWrapUp: opened }, afterNextCall)
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        let answer: (value: unknown) => void = () => {}
        const held = new Promise((resolve) => { answer = resolve })
        api.handle = ({ method }) => (method === 'POST' ? held : undefined)
        await fileWith(user, api)

        api.presence = ready
        api.currentWrapUp = { ...opened, note: 'promised a refund', isConfirmed: true }
        await refetch()
        await pass(1_000)
        expect(noteField()).toHaveValue('promised a refund ')
        expect(noteField()).toHaveAttribute('readonly')

        await act(async () => answer(refusal(503, 'STORAGE_DOWN')))
        await pass(1_000)
        expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull()
        expect(screen.queryByText(/note was not filed/i)).toBeNull()
        expect(screen.getByText('promised a refund', { selector: 'p' })).toBeInTheDocument()
      })

      it('does not take a read that never ran for an answer', async () => {
        const { api } = await endCall('promised a refund')
        act(() => onlineManager.setOnline(false))
        const asked = api.requests.length
        await pass(30_000)
        expect(api.requests).toHaveLength(asked)
        expect(noteField()).toHaveValue('promised a refund')
        expect(notice()).toBeNull()

        act(() => onlineManager.setOnline(true))
        await pass(30_000)
        expect(notice()).toBeInTheDocument()
      })

      it('keeps the note when the call before it is filed first', async () => {
        const { api, user } = await endCall(
          'promised a refund', { currentWrapUp: openWrapUpFixture() }, inWrapUp(),
        )
        await waitFor(() => expect(dispositionField()).toBeEnabled())
        await user.type(noteField(), 'about the first customer')
        expect(await fileWith(user, api)).toMatchObject({ callId: CALL_ID, note: 'about the first customer' })
        await waitFor(() => expect(noteField()).toHaveValue('promised a refund'))

        await pass(30_000)
        expect(notice()).toBeInTheDocument()
        expect(screen.getByText('promised a refund', { selector: 'p' })).toBeInTheDocument()
      })
    })
  })

  // The timer counts up from when the call ended, because nothing is going to
  // take the decision off the agent — there is no deadline to count down to.
  it('counts the time in after-call work upwards', async () => {
    await renderCockpit({
      presence: inWrapUp({ enteredAt: new Date(Date.now() - 42_000).toISOString() }),
      dispositions: dispositionsFixture(),
    })
    expect(await screen.findByText('00:42')).toBeInTheDocument()
  })

  it('still accepts a filing after the agent has moved on', async () => {
    // Something took them out of after-call work — their own choice, a
    // supervisor — while they were still typing. Presence names no call then;
    // the unconfirmed record does, and it stays theirs to file until the next
    // call is wrapped.
    const { api, user } = await renderCockpit({
      presence: presenceFixture({ state: 'NOT_READY', availability: 'NOT_READY', reason: 'BREAK' }),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture(),
    })

    await user.selectOptions(await screen.findByLabelText(/^disposition$/i), 'RESOLVED')
    await user.click(screen.getByRole('button', { name: /^done$/i }))

    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/agent/wrap-up',
          body: { callId: CALL_ID, dispositionCode: 'RESOLVED', note: '' },
        }),
      ),
    )
  })

  // The block is guidance, and it lives on the server's answer rather than on
  // a screen's memory: reloading the page is not a way past it.
  it('holds the agent out of the next call until the record is confirmed', async () => {
    const { user } = await renderCockpit({
      presence: presenceFixture({ availability: 'READY' }),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture(),
    })

    // Dialling out would start another conversation with this one unwritten.
    const number = await screen.findByPlaceholderText(/customer number/i)
    expect(number).toBeDisabled()
    expect(screen.getAllByText(/finish the wrap-up first/i).length).toBeGreaterThan(0)

    await user.click(screen.getByRole('button', { name: /^done$/i }))
    await waitFor(() =>
      expect(screen.getByPlaceholderText(/customer number/i)).toBeEnabled(),
    )
    expect(screen.queryByText(/finish the wrap-up first/i)).toBeNull()
  })

  it('offers nothing to file when no call has been handled', async () => {
    await renderCockpit({ presence: presenceFixture({ availability: 'READY' }) })
    expect(await screen.findByText(/wrap-up starts when a call ends/i)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /^done$/i })).toBeNull()
  })

  // The note is written while the agent is still talking — that is when they
  // know what to write — and it is the same note when the call ends, because
  // it is about the same conversation.
  it('takes the note during the call and keeps it when the call ends', async () => {
    const { api, user, refetch } = await renderCockpit({
      ...onCall,
      dispositions: dispositionsFixture(),
    })

    const note = await screen.findByLabelText(/wrap-up note/i)
    await user.type(note, 'promised to email the invoice')
    // The outcome belongs to a finished call, so it is not offered yet.
    expect(screen.getByLabelText(/^disposition$/i)).toBeDisabled()
    expect(screen.getByRole('button', { name: /^done$/i })).toBeDisabled()

    // The caller hangs up. The two facts do not land together on a live
    // system: for about a second the call is gone and presence has not yet
    // said "after-call work", and the note must survive that gap.
    api.calls = []
    await refetch()
    expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('promised to email the invoice')

    api.presence = inWrapUp()
    await refetch()

    await waitFor(() => expect(screen.getByLabelText(/^disposition$/i)).toBeEnabled())
    expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('promised to email the invoice')

    await user.selectOptions(screen.getByLabelText(/^disposition$/i), 'RESOLVED')
    await user.click(screen.getByRole('button', { name: /^done$/i }))
    await waitFor(() =>
      expect(api.commands).toContainEqual(
        expect.objectContaining({
          method: 'POST',
          path: '/agent/wrap-up',
          body: { callId: CALL_ID, dispositionCode: 'RESOLVED', note: 'promised to email the invoice' },
        }),
      ),
    )
  })

  // A call gets no record when nobody beyond the agent's own phone answered it,
  // or when it was a colleague's (#1059). Its sheet goes when it does, and the
  // card is as it was before the call.
  describe('a call that gets no record', () => {
    const at = new Date().toISOString()
    /** A call the agent placed: their phone has answered by itself. */
    const placed = (callType: 'OUTBOUND' | 'INTERNAL', isAnswered: boolean) => ({
      ...callFixture(isAnswered ? 'TALKING' : 'DIALING'),
      callId: NEXT_CALL_ID,
      callType,
      queue: undefined,
      parties: [
        { ...callFixture('DIALING').parties[1], role: 'ORIGINATOR' as const, answeredAt: at },
        { ...callFixture('RINGING').parties[0], role: 'TARGET' as const, answeredAt: isAnswered ? at : undefined },
      ],
    })
    /** A customer the switch answered, ringing the agent's phone. */
    const queued = {
      ...callFixture('RINGING'),
      callId: NEXT_CALL_ID,
      parties: [callFixture('TALKING').parties[0], callFixture('RINGING').parties[1]],
    }
    const previous = { dispositionCode: 'OTHER', dispositionLabel: 'Other', note: 'previous customer note' }
    const ready = presenceFixture({ availability: 'READY' })
    const onBreak = presenceFixture({ state: 'NOT_READY', availability: 'NOT_READY', reason: 'BREAK' })

    /** The dialler takes the call's place once the page has seen it go. */
    const callIsGone = () => screen.findByRole('button', { name: /^dial$/i })

    /** Everything the card shows but its clock. */
    const shown = () => {
      const card = screen.getByRole('heading', { name: 'After-call work' }).closest('section')!
      const field = (label: RegExp) => within(card).queryByLabelText<HTMLSelectElement>(label)
      return {
        text: card.textContent?.replace(/\d+:\d\d/, ''),
        note: field(/wrap-up note/i)?.value,
        disposition: field(/^disposition$/i)?.value,
        canFile: field(/^disposition$/i)?.disabled === false,
      }
    }

    const calls = [
      ['a call nobody answered', placed('OUTBOUND', false)],
      ['a colleague who did not answer', placed('INTERNAL', false)],
      ['a colleague who answered', placed('INTERNAL', true)],
      ['a queue call the agent did not answer', queued],
    ] as const
    const before = [
      ['no earlier record', { presence: ready }, /wrap-up starts when a call ends/i],
      ['a confirmed one', { presence: ready, currentWrapUp: openWrapUpFixture({ ...previous, isConfirmed: true }) }, 'previous customer note'],
      ['an unconfirmed one', { presence: inWrapUp(), currentWrapUp: openWrapUpFixture(previous) }, 'previous customer note'],
      ['an unconfirmed one, on break', { presence: onBreak, currentWrapUp: openWrapUpFixture(previous) }, 'previous customer note'],
    ] as const

    describe.each(before)('with %s', (_, backend, settled) => {
      it.each(calls)('shows what it showed before %s', async (_name, call) => {
        const { api, user, refetch } = await renderCockpit({ ...backend, dispositions: dispositionsFixture() })
        await screen.findByText(settled)
        const wasShown = shown()

        api.calls = [call]
        await refetch()
        await screen.findByRole('button', { name: /hang up|decline/i })
        await user.type(screen.getByLabelText(/wrap-up note/i), 'typed during the call')

        api.calls = []
        await refetch()

        await callIsGone()
        await waitFor(() => expect(shown()).toEqual(wasShown), { timeout: 2_000 })
      })
    })

    // A colleague's call reaches an agent who is writing up the last customer.
    it('gives back what was typed on the record before', async () => {
      const { api, user, refetch } = await renderCockpit({
        presence: inWrapUp(),
        currentWrapUp: openWrapUpFixture(previous),
        dispositions: dispositionsFixture(),
      })
      await user.type(await screen.findByLabelText(/wrap-up note/i), ', half written')

      api.calls = [placed('INTERNAL', true)]
      await refetch()
      await settledOnNewCall()
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('')
      await user.type(screen.getByLabelText(/wrap-up note/i), 'typed during the call')

      api.calls = []
      await refetch()
      await callIsGone()
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('previous customer note, half written')
      await user.click(screen.getByRole('button', { name: /^done$/i }))

      await waitFor(() => expect(api.commands).toHaveLength(1))
      expect(api.commands[0]).toMatchObject({
        path: '/agent/wrap-up',
        body: { callId: CALL_ID, dispositionCode: 'OTHER', note: 'previous customer note, half written' },
      })
    })

    // The page's last look at a call can be older than its answer, and the
    // platform can learn of an answer after the agent has left.
    it.each([
      ['an answered call', placed('OUTBOUND', true)],
      ['a call the page never saw answered', placed('OUTBOUND', false)],
    ])('has the note again once after-call work begins for %s', async (_, call) => {
      const { api, user, refetch } = await renderCockpit({
        calls: [call],
        presence: presenceFixture({ availability: 'ON_CALL' }),
        currentWrapUp: openWrapUpFixture({ ...previous, isConfirmed: true }),
        dispositions: dispositionsFixture(),
      })
      await settledOnNewCall()
      await user.type(screen.getByLabelText(/wrap-up note/i), 'promised a callback')

      api.calls = []
      api.presence = ready
      await refetch()
      await callIsGone()
      if (call.parties[1].answeredAt) {
        expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('promised a callback')
      }

      api.presence = inWrapUp({ wrapUpCallId: NEXT_CALL_ID })
      api.currentWrapUp = openWrapUpFixture({ callId: NEXT_CALL_ID })
      await refetch()
      await waitFor(() => expect(screen.getByLabelText(/^disposition$/i)).toBeEnabled())
      expect(screen.getByLabelText(/wrap-up note/i)).toHaveValue('promised a callback')

      await user.click(screen.getByRole('button', { name: /^done$/i }))
      await waitFor(() => expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull(), { timeout: 2_000 })
      expect(screen.getByText('promised a callback')).toBeInTheDocument()
    })
  })

  // An agent can be on a new call while the last one is still unfiled: a
  // direct call reaches them in after-call work. Filing then would put this
  // conversation's note on the previous conversation.
  it('will not file the previous call while a new one is in progress', async () => {
    await renderCockpit({
      calls: [callFixture('TALKING')],
      presence: presenceFixture({
        availability: 'ON_CALL',
        wrapUpCallId: '00000000-0000-4000-8000-0000000000c9',
      }),
      dispositions: dispositionsFixture(),
    })

    // The snapshots do not land together: presence knows about the unfiled
    // call before /calls/mine reports the live one.
    await waitFor(() => expect(screen.getByLabelText(/^disposition$/i)).toBeDisabled())
    expect(screen.getByRole('button', { name: /^done$/i })).toBeDisabled()
  })

  // Once confirmed, the record itself says so, and the card reads it back.
  it('shows what was confirmed as soon as the record says so', async () => {
    const { user } = await renderCockpit({
      presence: inWrapUp(),
      dispositions: dispositionsFixture(),
      currentWrapUp: openWrapUpFixture(),
      myCDRs: [],
    })

    await user.selectOptions(await screen.findByLabelText(/^disposition$/i), 'NO_ANSWER')
    await user.type(screen.getByLabelText(/wrap-up note/i), 'nobody there')
    await user.click(screen.getByRole('button', { name: /^done$/i }))

    expect(await screen.findByText('No Answer')).toBeInTheDocument()
    expect(screen.getByText('nobody there')).toBeInTheDocument()
    expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull()
  })

  // Finished work is a record, not a form: what was filed is shown back and
  // the next call gives the agent a fresh sheet.
  it('shows the last filing read-only once the work is done', async () => {
    await renderCockpit({
      presence: presenceFixture({ availability: 'READY' }),
      myCDRs: [
        cdrFixture({
          wrapUp: {
            agentId: '00000000-0000-4000-8000-0000000000a1',
            dispositionCode: 'FOLLOW_UP_REQUIRED',
            dispositionLabel: 'Follow-up Required',
            note: 'calling them back tomorrow',
            isConfirmed: true,
            createdAt: new Date().toISOString(),
          },
        }),
      ],
    })

    expect(await screen.findByText('Follow-up Required')).toBeInTheDocument()
    expect(screen.getByText('calling them back tomorrow')).toBeInTheDocument()
    expect(screen.queryByLabelText(/wrap-up note/i)).toBeNull()
    expect(screen.queryByRole('button', { name: /^done$/i })).toBeNull()
  })
})

/**
 * My queue: the line this agent is working. The platform decides which queues
 * those are — the request carries none — and the wait turns red against the
 * queue's own promise rather than a number invented in the browser.
 */
describe('my queue', () => {
  // The queues are the rows, not the callers. An agent staffing a quiet line
  // and an agent staffing none at all both have nobody waiting; listing only
  // the waiting callers showed them the same empty card, and the second only
  // found out they were on no queue when a call never arrived.
  it('lists the queues it works, with how many are waiting in each', async () => {
    await renderCockpit({
      waiting: [
        waitingFixture({ fromNumber: '+8613700990011', queueDisplayName: 'Billing' }),
        waitingFixture({
          callId: '00000000-0000-4000-8000-0000000000w2',
          fromNumber: '+14085550166',
          queueId: '00000000-0000-4000-8000-0000000000q2',
          queueName: 'support-en',
          queueDisplayName: 'Support EN',
          joinedAt: new Date(Date.now() - 47_000).toISOString(),
        }),
      ],
    })

    const list = await screen.findByRole('list', { name: /my queue/i })
    const rows = within(list).getAllByRole('listitem')
    expect(rows).toHaveLength(2)
    expect(rows[0]).toHaveTextContent('Billing')
    expect(rows[0]).toHaveTextContent('1')
    expect(rows[1]).toHaveTextContent('Support EN')
    expect(screen.getByText('2 waiting')).toBeInTheDocument()
  })

  it('shows a queue nobody is waiting in as zero, not as an absence', async () => {
    await renderCockpit({
      waiting: [],
      staffedQueues: [
        {
          queueId: '00000000-0000-4000-8000-0000000000q1',
          name: 'support-zh',
          displayName: 'Billing',
          slaThresholdSec: 20,
        },
      ],
    })

    const list = await screen.findByRole('list', { name: /my queue/i })
    const row = within(list).getByRole('listitem')
    expect(row).toHaveTextContent('Billing')
    expect(row).toHaveTextContent('0')
    expect(screen.getByText('0 waiting')).toBeInTheDocument()
  })

  it('marks a wait past the queue\u2019s own target', async () => {
    await renderCockpit({
      waiting: [
        waitingFixture({
          slaThresholdSec: 20,
          joinedAt: new Date(Date.now() - 137_000).toISOString(),
        }),
      ],
    })
    const list = await screen.findByRole('list', { name: /my queue/i })
    const wait = within(list).getByText('02:17')
    expect(wait).toHaveStyle({ color: 'var(--state-breach)' })
  })

  it('says so when the agent is on no queue at all', async () => {
    await renderCockpit({ waiting: [], staffedQueues: [] })
    expect(await screen.findByText(/not on any queue/i)).toBeInTheDocument()
  })
})

/**
 * The caller card names the person where the book knows them. The lookup is by
 * exact number: greeting a customer by somebody else's name is worse than
 * greeting an unknown number.
 */
describe('the call id on the caller card', () => {
  // Shown short and copied whole. An agent pasting an id into a ticket that
  // silently lost sixteen characters would be quoting a call nobody can find.
  // The clipboard is set explicitly in every case: `userEvent` installs one of
  // its own, which made this suite run as if the page were always in a secure
  // context. Over plain HTTP, the default deployment, there is none (#290).
  it('shows it shortened, copies the whole uuid, and says so once the write settles', async () => {
    const { user } = await renderCockpit(onCall)
    const pending = pendingWrite()
    const writeText = stubClipboard(pending.write)
    const button = await screen.findByRole('button', { name: /copy the call id/i })

    expect(button).toHaveTextContent('00000000-0000…00c1')
    expect(button).not.toHaveTextContent(CALL_ID)
    // The whole value is on the element the pointer is already over.
    expect(button).toHaveAttribute('title', CALL_ID)

    await user.click(button)
    expect(writeText).toHaveBeenCalledWith(CALL_ID)
    expect(button).not.toHaveTextContent(/copied/i)

    pending.settle()
    await waitFor(() => expect(button).toHaveTextContent(/call id copied/i))
  })

  it('copies the whole uuid over plain HTTP', async () => {
    const { user } = await renderCockpit(onCall)
    removeClipboard()
    const commands = stubExecCommand(true)
    const button = await screen.findByRole('button', { name: /copy the call id/i })

    await user.click(button)

    expect(commands).toEqual([expect.objectContaining({ command: 'copy', selected: CALL_ID })])
    await waitFor(() => expect(button).toHaveTextContent(/call id copied/i))
  })

  it.each([
    ['the copy command is refused', () => (removeClipboard(), stubExecCommand(false))],
    ['the browser refuses the write', () => stubClipboard(() => Promise.reject(notAllowed()))],
  ])('says it did not copy when %s, and selects the whole uuid', async (_, clipboard) => {
    const { user } = await renderCockpit(onCall)
    clipboard()
    const button = await screen.findByRole('button', { name: /copy the call id/i })
    const texts = recordTexts(button)

    await user.click(button)

    await waitFor(() =>
      expect(button).toHaveTextContent('Call ID not copied: press Ctrl+C (⌘C)'),
    )
    // The whole id, not the shortened rendering, is what Ctrl/Cmd+C takes.
    expect(screen.getByText(CALL_ID)).toBeInTheDocument()
    expect(selectedText()).toBe(CALL_ID)
    texts.stop()
    expect(texts.seen.some((text) => /call id copied/i.test(text))).toBe(false)
  })

  it('takes "copied" back after two seconds, and a new call clears either outcome', async () => {
    const { api, user, refetch } = await renderCockpit(onCall)
    stubClipboard(async () => {})
    const button = await screen.findByRole('button', { name: /copy the call id/i })

    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      await user.click(button)
      await waitFor(() => expect(button).toHaveTextContent(/call id copied/i))
      act(() => vi.advanceTimersByTime(1_900))
      expect(button).toHaveTextContent(/call id copied/i)
      act(() => vi.advanceTimersByTime(200))
      expect(button).not.toHaveTextContent(/copied/i)

      // A refusal stays while the agent reaches for the keys: it carries the
      // selected id, and taking it away would take the selection with it.
      removeClipboard()
      stubExecCommand(false)
      await user.click(button)
      await waitFor(() => expect(button).toHaveTextContent(/not copied/i))
      act(() => vi.advanceTimersByTime(5_000))
      expect(button).toHaveTextContent(/not copied/i)
      expect(screen.getByText(CALL_ID)).toBeInTheDocument()
    } finally {
      vi.useRealTimers()
    }

    // The next call is a new id: nothing said about the last one carries over.
    api.calls = [{ ...callFixture('TALKING'), callId: NEXT_CALL_ID }]
    await refetch()
    const next = await screen.findByRole('button', { name: /copy the call id/i })
    await waitFor(() => expect(next).toHaveAttribute('title', NEXT_CALL_ID))
    expect(next).not.toHaveTextContent(/copied/i)
    expect(screen.queryByText(CALL_ID)).toBeNull()

    stubClipboard(async () => {})
    await user.click(next)
    await waitFor(() => expect(next).toHaveTextContent(/call id copied/i))
    api.calls = [{ ...callFixture('TALKING'), callId: THIRD_CALL_ID }]
    await refetch()
    await waitFor(() => expect(next).toHaveAttribute('title', THIRD_CALL_ID))
    expect(next).not.toHaveTextContent(/copied/i)
  })

  it('says nothing about a new call when the last call\'s copy settles late', async () => {
    const { api, user, refetch } = await renderCockpit(onCall)
    const pending = pendingWrite()
    stubClipboard(pending.write)
    const button = await screen.findByRole('button', { name: /copy the call id/i })

    await user.click(button)
    api.calls = [{ ...callFixture('TALKING'), callId: NEXT_CALL_ID }]
    await refetch()
    await waitFor(() => expect(button).toHaveAttribute('title', NEXT_CALL_ID))
    await act(async () => {
      pending.settle()
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    expect(button).not.toHaveTextContent(/copied/i)
  })

  // Wrap-up is when the id gets quoted into a ticket, and by then the caller
  // has gone: a card that dropped it at the hangup would drop it exactly when
  // the agent reaches for it.
  it('keeps the id through wrap-up, after the caller has hung up', async () => {
    await renderCockpit({
      calls: [],
      contacts: [],
      myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: '+8613700990011' })],
    })

    const button = await screen.findByRole('button', { name: /copy the call id/i })
    expect(button).toHaveAttribute('title', CALL_ID)
  })

  // An outbound call abandoned while it is still dialling has no other party,
  // so the only number there is rides the agent's own leg. The cockpit has to
  // remember the call all the same: the agent is about to write up the call
  // they just made, and falling back to the ledger's newest row would name the
  // customer before them — the wrong number and the wrong id.
  it('keeps the id of an outbound call abandoned before it was answered', async () => {
    const DIALED = '1007'
    const abandoned = { ...placedCall(), callId: NEXT_CALL_ID }
    const { api, refetch } = await renderCockpit({
      calls: [abandoned],
      contacts: [],
      myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: '+8613700990011' })],
    })
    // While it is dialling the card names the number being called.
    expect(await screen.findAllByText(DIALED)).not.toHaveLength(0)

    // The agent gives up before the far end answers: no live call, and the
    // ledger has no row for it either.
    api.calls = []
    await refetch()

    const button = await screen.findByRole('button', { name: /copy the call id/i })
    expect(button).toHaveAttribute('title', NEXT_CALL_ID)
    expect(screen.getByText(DIALED)).toBeInTheDocument()
    expect(screen.queryByText('+8613700990011')).toBeNull()
  })

  // On a call between two extensions the ledger's from/to are the call's own
  // sides, not the agent's: when the agent placed the call fromNumber is their
  // own extension and the dialled one is toNumber. Once the CDR lands, the
  // card must keep naming the dialled extension rather than flipping to the
  // agent's own number.
  it('keeps naming the dialled extension after an internal call\'s CDR lands', async () => {
    const DIALED = '1007'
    const { api, refetch } = await renderCockpit({
      calls: [{ ...placedCall(), callId: NEXT_CALL_ID }],
      contacts: [],
      presence: presenceFixture({
        agentId: AGENT_ID, extensionNumber: '1008', deviceAccount: '1008',
      }),
      myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: '+8613700990011' })],
    })
    expect(await screen.findAllByText(DIALED)).not.toHaveLength(0)

    api.calls = []
    api.myCDRs = [
      cdrFixture({
        callId: NEXT_CALL_ID,
        callType: 'INTERNAL',
        fromNumber: '1008',
        toNumber: DIALED,
      }),
    ]
    await refetch()

    const button = await screen.findByRole('button', { name: /copy the call id/i })
    expect(button).toHaveAttribute('title', NEXT_CALL_ID)
    expect(screen.getByText(DIALED)).toBeInTheDocument()
    expect(document.querySelector('[data-caller-card]')).not.toHaveTextContent('1008')
    expect(screen.queryByText('+8613700990011')).toBeNull()
  })

  // The other direction: the agent answered an internal call, so the caller's
  // extension is fromNumber and the agent's own extension is toNumber. The
  // card names the other end, the same extension it named while ringing.
  it('names the calling extension after an internal call the agent answered ends', async () => {
    const CALLER_EXT = '1002'
    const incoming = { ...agentToAgentCall(), callId: NEXT_CALL_ID }
    const { api, refetch } = await renderCockpit({
      calls: [incoming],
      contacts: [],
      presence: presenceFixture({
        agentId: AGENT_ID, availability: 'ON_CALL',
        extensionNumber: '1008', deviceAccount: '1008',
      }),
      myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: '+8613700990011' })],
    })
    expect(await screen.findAllByText(CALLER_EXT)).not.toHaveLength(0)

    api.calls = []
    api.myCDRs = [
      cdrFixture({
        callId: NEXT_CALL_ID,
        callType: 'INTERNAL',
        fromNumber: CALLER_EXT,
        toNumber: '1008',
      }),
    ]
    await refetch()

    const button = await screen.findByRole('button', { name: /copy the call id/i })
    expect(button).toHaveAttribute('title', NEXT_CALL_ID)
    expect(screen.getByText(CALLER_EXT)).toBeInTheDocument()
    expect(document.querySelector('[data-caller-card]')).not.toHaveTextContent('1008')
    expect(screen.queryByText('+8613700990011')).toBeNull()
  })

  // A call from a number the network withheld has no number on either leg, so
  // the id is all the card can name. It still has to name it: the card is
  // where the agent reads the id to quote into the ticket for the call they
  // have just finished.
  it('keeps the id of a call that never had a number', async () => {
    const withheld = callFixture('TALKING')
    withheld.parties[0].number = undefined
    withheld.parties[1].otherNumber = undefined
    const { api, refetch } = await renderCockpit({
      calls: [{ ...withheld, callId: NEXT_CALL_ID }],
      contacts: [],
      myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: '+8613700990011' })],
    })
    await screen.findByRole('group', { name: /call controls/i })

    // The caller hangs up. The ledger's newest row is still the call before.
    api.calls = []
    await refetch()

    const button = await screen.findByRole('button', { name: /copy the call id/i })
    expect(button).toHaveAttribute('title', NEXT_CALL_ID)
    expect(screen.queryByText(/no caller identified yet/i)).toBeNull()
    expect(screen.queryByText('+8613700990011')).toBeNull()
  })

  it('says nothing when there is no call to name', async () => {
    await renderCockpit({ calls: [], contacts: [], myCDRs: [] })
    expect(await screen.findByText(/no caller identified yet/i)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /copy the call id/i })).toBeNull()
  })
})

describe('the caller card', () => {
  // The customer stays on the card after they hang up: the agent is still
  // working that call, and a card that emptied itself at the hangup would take
  // the person away mid-sentence.
  it('keeps the caller after the call ends, with when they were last spoken to', async () => {
    const contact = contactFixture({
      phoneNumber: '+8613700990011',
      lastCallAt: new Date('2026-07-30T09:12:00Z').toISOString(),
    })
    await renderCockpit({
      calls: [],
      contacts: [contact],
      myCDRs: [cdrFixture({ fromNumber: '+8613700990011' })],
    })

    expect(await screen.findByText('Zhang Wei')).toBeInTheDocument()
    expect(screen.getByText(/last contact/i)).toBeInTheDocument()
    expect(screen.getByText(/jul 30, 2026/i)).toBeInTheDocument()
  })

  it('shows the contact behind the number', async () => {
    await renderCockpit({ ...onCall, contacts: [contactFixture()] })

    expect(await screen.findByText('Zhang Wei')).toBeInTheDocument()
    expect(screen.getByText(/novanet/i)).toBeInTheDocument()
    expect(screen.getByText('VIP')).toBeInTheDocument()
    expect(screen.getByText(/prefers callbacks after 16:00/i)).toBeInTheDocument()
  })

  it('falls back to the number for a caller nobody has recorded', async () => {
    await renderCockpit({ ...onCall, contacts: [contactFixture({ phoneNumber: '+10000000000' })] })

    expect(await screen.findAllByText(CALLER)).not.toHaveLength(0)
    expect(screen.queryByText('Zhang Wei')).toBeNull()
  })
})

/**
 * The live transcript, from the cockpit rather than from the panel in
 * isolation.
 *
 * live-transcript.test.tsx renders LiveTranscript with a call id handed to it.
 * That proves the panel works; it cannot prove the cockpit gives it the right
 * call id, or that the app shell's event stream reaches it.
 */
describe('live transcript', () => {
  it('renders a line that arrives on the event stream', async () => {
    await renderCockpit(onCall)
    // Wait until the cockpit actually has the call, not merely the panel
    // title: the panel renders before /calls/mine resolves.
    await screen.findByRole('group', { name: /call controls/i })

    emitEvent('CALL_TRANSCRIPT', {
      type: 'CALL_TRANSCRIPT',
      callId: CALL_ID,
      payload: {
        utteranceId: 'u-9', speaker: 'CUSTOMER', kind: 'TEXT', isFinal: true,
        seq: 9, text: 'my account number is 4471', source: 'ASR',
      },
    })

    expect(await screen.findByText(/my account number is 4471/i)).toBeInTheDocument()
  })

  it('asks for no transcript when there is no call', async () => {
    const { api } = await renderCockpit({ calls: [] })

    await screen.findByText('Live transcript')
    expect(api.requests.filter((r) => r.path.includes('/transcript'))).toHaveLength(0)
  })

  it('keeps the state the stream reported when a staler snapshot arrives', async () => {
    // The snapshot is a past answer: it is requested when the call id appears
    // and lands a round trip later. On a live call the server published
    // CONNECTING at tap attach and LIVE 199ms after; the snapshot was taken
    // inside that window and, on arrival, overwrote LIVE. The panel then sat
    // on "Connecting…" for the whole call with the transcript running fine
    // underneath it — which is exactly what the agent reported seeing.
    await renderCockpit({ ...onCall, transcriptState: 'CONNECTING', slowSnapshotMs: 150 })
    await screen.findByRole('group', { name: /call controls/i })

    emitEvent('CALL_TRANSCRIPTION_STATE', {
      type: 'CALL_TRANSCRIPTION_STATE',
      callId: CALL_ID,
      payload: { state: 'LIVE' },
    })
    expect(await screen.findByText(/transcribing…/i)).toBeInTheDocument()

    // The stale snapshot lands after the event and must not move it back.
    await new Promise((resolve) => setTimeout(resolve, 300))
    expect(screen.getByText(/transcribing…/i)).toBeInTheDocument()
    expect(screen.queryByText(/connecting…/i)).not.toBeInTheDocument()
  })
})


/**
 * #482: after a reload, or on signing in again, the transcript panel shows the
 * same last call as the caller and wrap-up cards. The call it asks for is the
 * one the ledger names, even though the agent is on no live call.
 */
describe('the transcript of the last call', () => {
  const LAST_CALL_ID = NEXT_CALL_ID
  const LIVE_CALL_ID = THIRD_CALL_ID
  const TRANSFERRED_AGENT_ID = '00000000-0000-4000-8000-0000000000b7'

  const oldCDR = () => {
    const started = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000)
    return cdrFixture({
      callId: LAST_CALL_ID,
      fromNumber: CALLER,
      startedAt: started.toISOString(),
      endedAt: new Date(started.getTime() + 300_000).toISOString(),
    })
  }

  it('shows the last call from the ledger with Call ended after a reload', async () => {
    const { api } = await renderCockpit({
      calls: [],
      myCDRs: [oldCDR()],
      transcriptState: 'ENDED',
      transcript: [transcriptRow(1, 'the customer asked for a callback')],
    })

    expect(await screen.findByText('the customer asked for a callback')).toBeInTheDocument()
    expect(screen.getByText('Call ended')).toBeInTheDocument()
    expect(api.requests.some((r) => r.path.startsWith(`/calls/${LAST_CALL_ID}/transcript`))).toBe(true)
  })

  it('switches to a live call when it arrives', async () => {
    const { api, refetch } = await renderCockpit({
      calls: [],
      myCDRs: [oldCDR()],
      transcriptState: 'ENDED',
      transcript: [transcriptRow(1, 'the previous call')],
    })
    expect(await screen.findByText('the previous call')).toBeInTheDocument()

    api.calls = [{ ...callFixture('TALKING'), callId: LIVE_CALL_ID }]
    api.transcript = [transcriptRow(1, 'the live call')]
    api.transcriptState = 'LIVE'
    await refetch()

    expect(await screen.findByText('the live call')).toBeInTheDocument()
    expect(screen.queryByText('the previous call')).toBeNull()
    expect(api.requests.some((r) => r.path.startsWith(`/calls/${LIVE_CALL_ID}/transcript`))).toBe(true)
  })

  it('keeps the ended call before and after the ledger catches up', async () => {
    const { api, refetch } = await renderCockpit({
      calls: [{ ...callFixture('TALKING'), callId: LIVE_CALL_ID }],
      myCDRs: [oldCDR()],
      transcriptState: 'LIVE',
      transcript: [transcriptRow(1, 'said on the call that just ended')],
    })
    await screen.findByRole('group', { name: /call controls/i })
    expect(await screen.findByText('said on the call that just ended')).toBeInTheDocument()

    // The call ends: the roster drops it while the ledger still names the
    // previous call. The remembered id keeps the panel on the call just ended.
    api.calls = []
    act(() => {
      emitEvent('CALL_CDR', {
        type: 'CALL_CDR',
        callId: LIVE_CALL_ID,
        payload: { callId: LIVE_CALL_ID, endedAt: new Date().toISOString() },
      })
    })
    await refetch()
    expect(await screen.findByText('Call ended')).toBeInTheDocument()
    expect(screen.getByText('said on the call that just ended')).toBeInTheDocument()
    expect(api.requests.filter((r) => r.path.startsWith(`/calls/${CALL_ID}/transcript`))).toHaveLength(0)

    // Then the ledger catches up to the same call: nothing changes.
    api.myCDRs = [cdrFixture({ callId: LIVE_CALL_ID, fromNumber: CALLER })]
    await refetch()
    expect(screen.getByText('said on the call that just ended')).toBeInTheDocument()
    expect(screen.getByText('Call ended')).toBeInTheDocument()
  })

  it('stops following when the call leaves the roster while the server still reports LIVE', async () => {
    const { api, refetch } = await renderCockpit({
      calls: [{ ...callFixture('TALKING'), callId: LIVE_CALL_ID }],
      myCDRs: [oldCDR()],
      transcriptState: 'LIVE',
      transcript: [transcriptRow(1, 'said on my own leg')],
    })
    await screen.findByRole('group', { name: /call controls/i })
    expect(await screen.findByText('said on my own leg')).toBeInTheDocument()
    expect(await screen.findByText('Transcribing…')).toBeInTheDocument()

    // A transfer releases this agent's leg while the call stays live for the
    // colleague. The call leaves /calls/mine, but the server still reports
    // the transcript LIVE.
    api.calls = []
    await refetch()
    expect(await screen.findByText('Call ended')).toBeInTheDocument()
    expect(screen.queryByText('Transcribing…')).toBeNull()
    expect(screen.getByText('said on my own leg')).toBeInTheDocument()

    act(() => {
      emitEvent('CALL_TRANSCRIPT', {
        type: 'CALL_TRANSCRIPT',
        callId: LIVE_CALL_ID,
        payload: {
          utteranceId: 'u-colleague',
          speaker: 'CUSTOMER',
          kind: 'TEXT',
          isFinal: true,
          seq: 2,
          text: 'the colleague hears this',
          source: 'ASR',
        },
      })
    })
    expect(screen.queryByText('the colleague hears this')).toBeNull()
    expect(screen.getByText('Call ended')).toBeInTheDocument()
    expect(screen.getByText('said on my own leg')).toBeInTheDocument()
    expect(api.requests.some((r) => r.path.startsWith(`/calls/${LIVE_CALL_ID}/transcript`))).toBe(true)
  })

  it.each(['TALKING', 'RINGING'] as const)(
    'resumes following the same call when it returns to the agent (%s)',
    async (state) => {
      const call = { ...callFixture(state), callId: LIVE_CALL_ID }
      const { api, queryClient } = await renderCockpit({
        calls: [call],
        myCDRs: [oldCDR()],
        transcriptState: 'LIVE',
        transcript: [transcriptRow(1, 'before I left the call')],
      })
      if (state === 'RINGING') {
        await screen.findByRole('button', { name: /accept/i })
      } else {
        await screen.findByRole('group', { name: /call controls/i })
      }
      expect(await screen.findByText('before I left the call')).toBeInTheDocument()

      // The call leaves this agent's roster while the caller is still going.
      // Only the roster query refreshes, as a PARTY_* event does in production.
      api.calls = []
      await act(async () => {
        await queryClient().invalidateQueries({ queryKey: CALLS_KEY })
      })
      expect(await screen.findByText('Call ended')).toBeInTheDocument()
      expect(screen.getByText('before I left the call')).toBeInTheDocument()

      // The same call is delivered back (a transfer returned or a missed
      // delivery was offered again), with lines said while the panel let go.
      api.transcript = [
        transcriptRow(1, 'before I left the call'),
        transcriptRow(2, 'said while I was away'),
      ]
      api.calls = [call]
      await act(async () => {
        await queryClient().invalidateQueries({ queryKey: CALLS_KEY })
      })

      expect(await screen.findByText('said while I was away')).toBeInTheDocument()
      expect(screen.getByText('before I left the call')).toBeInTheDocument()
      expect(screen.queryByText('Call ended')).toBeNull()
      expect(await screen.findByText('Transcribing…')).toBeInTheDocument()

      act(() => {
        emitEvent('CALL_TRANSCRIPT', {
          type: 'CALL_TRANSCRIPT',
          callId: LIVE_CALL_ID,
          payload: {
            utteranceId: 'u-returned',
            speaker: 'CUSTOMER',
            kind: 'TEXT',
            isFinal: true,
            seq: 3,
            text: 'said after it came back',
            source: 'ASR',
          },
        })
      })
      expect(await screen.findByText('said after it came back')).toBeInTheDocument()
    },
  )

  it('does not append what a snapshot refetch shows after the call left the roster', async () => {
    const { api, refetch } = await renderCockpit({
      calls: [{ ...callFixture('TALKING'), callId: LIVE_CALL_ID }],
      myCDRs: [oldCDR()],
      transcriptState: 'LIVE',
      transcript: [transcriptRow(1, 'said on my own leg')],
    })
    await screen.findByRole('group', { name: /call controls/i })
    expect(await screen.findByText('said on my own leg')).toBeInTheDocument()

    api.calls = []
    await refetch()
    expect(await screen.findByText('Call ended')).toBeInTheDocument()

    // A refetch (the shell invalidates every query on a stream reconnect)
    // carries the colleague's side of the transferred call. It must not be
    // appended to the panel that stopped following.
    const before = api.requests.filter((r) =>
      r.path.startsWith(`/calls/${LIVE_CALL_ID}/transcript`)).length
    api.transcript = [
      transcriptRow(1, 'said on my own leg'),
      transcriptRow(2, 'said by the colleague during a refetch'),
    ]
    await refetch()
    await waitFor(() =>
      expect(
        api.requests.filter((r) => r.path.startsWith(`/calls/${LIVE_CALL_ID}/transcript`)).length,
      ).toBeGreaterThan(before))
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20))
    })

    expect(screen.queryByText('said by the colleague during a refetch')).toBeNull()
    expect(screen.getByText('said on my own leg')).toBeInTheDocument()
    expect(screen.getByText('Call ended')).toBeInTheDocument()
  })

  it('shows the transcript when the first snapshot failed during the call and one succeeds after hang-up', async () => {
    let failSnapshot = true
    const { api, queryClient, refetch } = await renderCockpit({
      calls: [{ ...callFixture('TALKING'), callId: LIVE_CALL_ID }],
      myCDRs: [oldCDR()],
      transcriptState: 'ENDED',
      transcript: [transcriptRow(1, 'recovered after hang-up')],
      handle: (request) =>
        failSnapshot && request.path.includes('/transcript')
          ? new Response('nope', { status: 500 })
          : undefined,
    })
    expect(
      await screen.findByText('Transcript unavailable.', {}, { timeout: 5000 }),
    ).toBeInTheDocument()

    // The call ends while the snapshot request is still failing.
    api.calls = []
    await act(async () => {
      await queryClient().invalidateQueries({ queryKey: CALLS_KEY })
    })
    expect(await screen.findByText('Call ended')).toBeInTheDocument()

    // A later refetch succeeds with the ended call's snapshot.
    failSnapshot = false
    await refetch()

    expect(screen.getByText('Call ended')).toBeInTheDocument()
    expect(await screen.findByText('recovered after hang-up')).toBeInTheDocument()
    expect(screen.queryByText('Nothing said yet.')).toBeNull()
    expect(screen.queryByText('Transcript unavailable.')).toBeNull()
  })

  it('does not show a first snapshot with colleague lines when a transferred call still reports LIVE', async () => {
    let failSnapshot = true
    const { api, queryClient, refetch } = await renderCockpit({
      calls: [{ ...callFixture('TALKING'), callId: LIVE_CALL_ID }],
      myCDRs: [oldCDR()],
      transcriptState: 'LIVE',
      transcript: [
        transcriptRow(1, 'said on my own leg'),
        transcriptRow(2, 'said by the colleague after the transfer'),
      ],
      handle: (request) =>
        failSnapshot && request.path.includes('/transcript')
          ? new Response('nope', { status: 500 })
          : undefined,
    })
    await screen.findByRole('group', { name: /call controls/i })
    expect(
      await screen.findByText('Transcript unavailable.', {}, { timeout: 5000 }),
    ).toBeInTheDocument()

    // The call is transferred while the transcript request is still failing;
    // only the roster query refreshes.
    api.calls = []
    await act(async () => {
      await queryClient().invalidateQueries({ queryKey: CALLS_KEY })
    })
    expect(await screen.findByText('Call ended')).toBeInTheDocument()

    // A refetch succeeds, but the server still reports the call LIVE for the
    // colleague. The first snapshot must not fill the stopped panel with the
    // colleague's conversation.
    const before = api.requests.filter((r) =>
      r.path.startsWith(`/calls/${LIVE_CALL_ID}/transcript`)).length
    failSnapshot = false
    await refetch()
    await waitFor(() =>
      expect(
        api.requests.filter((r) => r.path.startsWith(`/calls/${LIVE_CALL_ID}/transcript`)).length,
      ).toBeGreaterThan(before))
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20))
    })

    expect(screen.getByText('Call ended')).toBeInTheDocument()
    expect(screen.queryByText('said by the colleague after the transfer')).toBeNull()
    expect(screen.queryByText('said on my own leg')).toBeNull()
  })

  it('asks for no transcript while signed out', async () => {
    const { api } = await renderCockpit({
      presence: presenceFixture({ state: 'LOGGED_OUT', availability: 'LOGGED_OUT' }),
      calls: [],
      myCDRs: [oldCDR()],
    })
    await screen.findByText('Live transcript')
    await waitFor(() =>
      expect(api.requests.some((r) => r.path.startsWith('/cdrs/mine'))).toBe(true))
    expect(api.requests.filter((r) => r.path.includes('/transcript'))).toHaveLength(0)
  })

  it('shows the empty state, not an error, for a finished call with no transcript', async () => {
    await renderCockpit({
      calls: [],
      myCDRs: [oldCDR()],
      transcript: [],
      transcriptState: 'ENDED',
    })

    expect(await screen.findByText('Call ended')).toBeInTheDocument()
    expect(await screen.findByText('Nothing said yet.')).toBeInTheDocument()
    expect(screen.queryByText('Transcript unavailable.')).toBeNull()
  })

  it('labels a colleague’s lines on a transferred call by name', async () => {
    const rosterEntry = {
      agentId: TRANSFERRED_AGENT_ID,
      userId: '00000000-0000-4000-8000-0000000000b8',
      username: 'tomas',
      displayName: 'Tomas',
      state: 'READY',
      availability: 'READY',
      enteredAt: new Date().toISOString(),
      isOnCall: false,
      isRegistered: true,
      callcenterName: '1010@default',
      isAutoAnswer: true,
    }
    await renderCockpit({
      calls: [],
      myCDRs: [oldCDR()],
      transcriptState: 'ENDED',
      transcript: [
        transcriptRow(1, 'I will pass you to my colleague', {
          speaker: 'HUMAN_AGENT',
          agentId: TRANSFERRED_AGENT_ID,
        }),
      ],
      handle: (request) => request.path === '/agents' ? { items: [rosterEntry] } : undefined,
    })

    expect(await screen.findByText('Tomas')).toBeInTheDocument()
    expect(screen.getByText('I will pass you to my colleague')).toBeInTheDocument()
  })

  it('shows Transcript unavailable when the request fails, with the other cards intact', async () => {
    await renderCockpit({
      calls: [],
      myCDRs: [oldCDR()],
      transcriptState: 'ENDED',
      handle: (request) =>
        request.path.includes('/transcript') ? new Response('nope', { status: 500 }) : undefined,
    })

    expect(
      await screen.findByText('Transcript unavailable.', {}, { timeout: 5000 }),
    ).toBeInTheDocument()
    expect(await screen.findByText(CALLER)).toBeInTheDocument()
  })
})
