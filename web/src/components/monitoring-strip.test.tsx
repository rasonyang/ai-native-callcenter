import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { Monitoring, RosterEntry } from '@/lib/api'
import i18n from '@/lib/i18n'
import { renderApp } from '@/test/app'
import {
  AGENT_ID, CALL_ID, presenceFixture, refusal, unmountAndSettlePhone, type Backend,
} from '@/test/harness'

/**
 * What a supervisor monitors, on the page (#1189, #912), in the real route
 * tree: read over REST when the page loads, moved by the event stream, and left
 * by one request.
 */

const WEI_ID = '00000000-0000-4000-8000-0000000000b7'
const PATH = '/agent/monitoring'

/** An event stream the test speaks through. */
class Stream {
  static open: Stream | undefined
  private listeners = new Map<string, ((event: MessageEvent) => void)[]>()
  readyState = 1
  constructor() {
    Stream.open = this
  }
  addEventListener(type: string, listener: (event: MessageEvent) => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener])
  }
  close() {}
  emit(type: string, data: unknown) {
    const event = new MessageEvent(type, { data: JSON.stringify(data) })
    for (const listener of this.listeners.get(type) ?? []) listener(event)
  }
}

const wei = {
  agentId: WEI_ID, userId: WEI_ID, username: 'zhangwei', displayName: 'Zhang Wei',
  state: 'READY', availability: 'ON_CALL', extensionNumber: '1007',
  enteredAt: new Date(Date.now() - 95_000).toISOString(), isOnCall: true, currentCallId: CALL_ID,
  isRegistered: true, callcenterName: 'agent-zhangwei', isAutoAnswer: true,
} satisfies RosterEntry

/** One finished call's page, whose breadcrumb ends in the call's id. */
const RECORD = {
  cdr: {
    callId: CALL_ID, startedAt: '2026-10-20T09:12:00Z', endedAt: '2026-10-20T09:17:00Z',
    callType: 'INBOUND', fromNumber: '13800000001', toNumber: '95001', did: '95001', ringSec: 3,
    botSec: 0, queueWaitSec: 12, talkSec: 245, billSec: 260, totalSec: 260, status: 'ANSWERED',
    hangupCause: 'NORMAL_CLEARING', isContained: false, hasRecording: false, recordingState: 'NONE',
    legs: [], userData: {},
  },
  transcript: [],
  recordings: [],
}

function monitoring(overrides: Partial<Monitoring> = {}): Monitoring {
  return {
    callId: CALL_ID, agentId: WEI_ID, agentExtensionNumber: '1007', mode: 'BARGE', state: 'UP',
    enteredAt: new Date(Date.now() - 42_000).toISOString(), isModeChange: false, isInterrupted: false,
    ...overrides,
  }
}

/** Opens a page as a supervisor who monitors `shown`, as the server holds it. */
async function open(
  shown: Monitoring | null,
  path = '/supervisor/agents',
  options: { role?: 'SUPERVISOR' | 'ADMIN'; leave?: () => unknown } = {},
) {
  const server: { shown: Monitoring | null | Promise<Monitoring> } = { shown }
  const handle: Backend['handle'] = ({ method, path: asked }) => {
    if (asked === '/agents') return { items: [wei] }
    if (asked === `/cdrs/${CALL_ID}`) return RECORD
    if (asked !== PATH) return undefined
    if (method === 'DELETE') return options.leave?.() ?? new Response(null, { status: 204 })
    return server.shown ?? undefined
  }
  const app = renderApp(
    path,
    { presence: presenceFixture({ state: 'LOGGED_OUT', availability: 'LOGGED_OUT' }), handle },
    { role: options.role ?? 'SUPERVISOR' },
  )
  vi.stubGlobal('EventSource', Stream)
  await waitFor(() =>
    expect(app.backend.requests.filter((r) => r.path === PATH).length).toBeGreaterThan(0),
  )
  if (shown) await waitFor(() => expect(strip()).not.toBeNull())
  return { ...app, server }
}

const strip = () => document.querySelector<HTMLElement>('[data-monitoring-strip]')

/** The strip's words, in the order they are read. */
const words = () => [...strip()!.children].map((el) => el.textContent).filter(Boolean)

/** The server says what `agentId` monitors now. */
async function told(state: Monitoring | null, agentId = AGENT_ID) {
  await act(async () => {
    Stream.open!.emit('AGENT_MONITORING_CHANGED', {
      seq: 1, type: 'AGENT_MONITORING_CHANGED', at: new Date().toISOString(), agentId,
      // As on the wire: an empty payload is left out.
      ...(state ? { payload: { monitoring: state } } : {}),
    })
    // The query cache tells its readers on the next task.
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

beforeEach(() => {
  Stream.open = undefined
})

afterEach(async () => {
  await unmountAndSettlePhone()
  await act(async () => void (await i18n.changeLanguage('en')))
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

/** Every row of the maintainer's table (decision 8), and the leg that ended. */
const ROWS: [string, Partial<Monitoring>, string[], string[]][] = [
  ['connecting', { state: 'CONNECTING' },
    ['Connecting your phone', 'Zhang Wei', 'Cancel'],
    ['正在接通你的话机', 'Zhang Wei', '取消']],
  ['LISTEN', { mode: 'LISTEN' },
    ['Listening', 'Zhang Wei', 'TIME', 'Nobody hears you', 'Stop listening'],
    ['监听中', 'Zhang Wei', 'TIME', '没有人能听到你', '停止监听']],
  ['WHISPER', { mode: 'WHISPER' },
    ['Whispering', 'Zhang Wei', 'TIME', 'Only the agent hears you', 'Stop whispering'],
    ['耳语中', 'Zhang Wei', 'TIME', '只有Zhang Wei能听到你，客户听不到', '停止耳语']],
  ['BARGE', { mode: 'BARGE' },
    ['In the call', 'Zhang Wei', 'TIME', 'The agent and the customer hear you', 'Stop barging'],
    ['强插中', 'Zhang Wei', 'TIME', 'Zhang Wei和客户都能听到你', '停止强插']],
  ['changing to LISTEN', { mode: 'LISTEN', state: 'CONNECTING', isModeChange: true },
    ['Changing to Listen', 'Zhang Wei', 'Stop listening'], ['正在切换到监听', 'Zhang Wei', '停止监听']],
  ['changing to WHISPER', { mode: 'WHISPER', state: 'CONNECTING', isModeChange: true },
    ['Changing to Whisper', 'Zhang Wei', 'Stop whispering'], ['正在切换到耳语', 'Zhang Wei', '停止耳语']],
  ['changing to BARGE', { mode: 'BARGE', state: 'CONNECTING', isModeChange: true },
    ['Changing to Barge', 'Zhang Wei', 'Stop barging'], ['正在切换到强插', 'Zhang Wei', '停止强插']],
  ['LISTEN, no answer', { mode: 'LISTEN', state: 'FAILED', cause: 'NO_ANSWER' },
    ['Listening did not start', 'Zhang Wei', 'Your phone did not answer', 'Dismiss'],
    ['监听没有开始', 'Zhang Wei', '你的话机没有接听', '知道了']],
  ['WHISPER, busy', { mode: 'WHISPER', state: 'FAILED', isModeChange: true, cause: 'USER_BUSY' },
    ['Whispering did not start', 'Zhang Wei', 'Your phone is busy', 'Dismiss'],
    ['耳语没有开始', 'Zhang Wei', '你的话机正忙', '知道了']],
  ['BARGE, rejected', { mode: 'BARGE', state: 'FAILED', cause: 'CALL_REJECTED' },
    ['Barging did not start', 'Zhang Wei', 'Your phone rejected the call', 'Dismiss'],
    ['强插没有开始', 'Zhang Wei', '你的话机拒绝了呼叫', '知道了']],
  ['LISTEN, not registered', { mode: 'LISTEN', state: 'FAILED', cause: 'USER_NOT_REGISTERED' },
    ['Listening did not start', 'Zhang Wei', 'Your phone is not registered', 'Dismiss'],
    ['监听没有开始', 'Zhang Wei', '你的话机未注册', '知道了']],
  ['LISTEN, not sent', { mode: 'LISTEN', state: 'FAILED', cause: 'NOT_SENT' },
    ['Listening did not start', 'Zhang Wei', 'The phone system did not respond', 'Dismiss'],
    ['监听没有开始', 'Zhang Wei', '电话系统没有响应', '知道了']],
  ['LISTEN, a cause without words', { mode: 'LISTEN', state: 'FAILED', cause: 'DESTINATION_OUT_OF_ORDER' },
    ['Listening did not start', 'Zhang Wei', 'Your phone could not be reached', 'Dismiss'],
    ['监听没有开始', 'Zhang Wei', '无法接通你的话机', '知道了']],
  ['LISTEN, ended alone', { mode: 'LISTEN', state: 'FAILED', isInterrupted: true, cause: 'NORMAL_CLEARING' },
    ['Listening stopped', 'Zhang Wei', 'Your phone left the call', 'Dismiss'],
    ['监听已中断', 'Zhang Wei', '你的话机已离开通话', '知道了']],
  ['WHISPER, ended alone', { mode: 'WHISPER', state: 'FAILED', isInterrupted: true, cause: 'CHANNEL_VANISHED' },
    ['Whispering stopped', 'Zhang Wei', 'Your phone left the call', 'Dismiss'],
    ['耳语已中断', 'Zhang Wei', '你的话机已离开通话', '知道了']],
  ['BARGE, ended alone', { mode: 'BARGE', state: 'FAILED', isInterrupted: true, cause: 'NORMAL_CLEARING' },
    ['Barging stopped', 'Zhang Wei', 'Your phone left the call', 'Dismiss'],
    ['强插已中断', 'Zhang Wei', '你的话机已离开通话', '知道了']],
]

describe('what a supervisor monitors', () => {
  it.each(ROWS)('says it in both languages: %s', async (_name, state, en, zh) => {
    await open(monitoring(state))
    const read = () => words().map((word) => (/^\d\d:\d\d$/.test(word!) ? 'TIME' : word))
    await waitFor(() => expect(read()).toEqual(en))
    await act(async () => void (await i18n.changeLanguage('zh')))
    expect(read()).toEqual(zh)
  })

  // Every page is a page opened anew here, which is also a reload.
  it.each(['/supervisor', '/supervisor/queues', '/supervisor/agents', '/admin/cdr', `/admin/cdr/${CALL_ID}`])(
    'is on %s after a reload, without an event', async (path) => {
      await open(monitoring(), path)
      await waitFor(() => expect(words()[0]).toBe('In the call'))
      expect(words()[2]).toMatch(/^00:4\d$/)
    })

  // A lost event is found by reading again. An originate that the switch did not
  // confirm may have come up; any other failure is the last word.
  it.each([
    ['UP', undefined, true], ['CONNECTING', undefined, true],
    ['FAILED', 'NOT_SENT', true], ['FAILED', 'NO_ANSWER', false],
  ] as const)('%s %s is read again: %s', async (state, cause, isRead) => {
    const interval = vi.spyOn(globalThis, 'setInterval')
    const { backend } = await open(monitoring({ state, cause }))
    const reads = () => backend.requests.filter((r) => r.path === PATH).length
    const before = reads()
    await act(async () => {
      for (const [poll, ms] of interval.mock.calls) if (ms === 30_000) (poll as () => void)()
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    expect(reads() > before).toBe(isRead)
  })

  it('is not there while nothing is monitored', async () => {
    await open(null)
    await screen.findByText('Zhang Wei')
    expect(strip()).toBeNull()
  })

  it('follows its events, and stays on the next page', async () => {
    const { backend, router } = await open(null)
    await waitFor(() => expect(Stream.open).toBeDefined())
    const reads = () => backend.requests.filter((r) => ['/agents', '/agent/presence'].includes(r.path)).length
    await screen.findByText('Zhang Wei')
    await told(monitoring({ state: 'CONNECTING' }))
    await waitFor(() => expect(words()[0]).toBe('Connecting your phone'))
    const before = reads()
    await told(monitoring())
    expect(words()[0]).toBe('In the call')
    await act(async () => void (await router.navigate({ to: '/supervisor/queues' })))
    expect(words()[0]).toBe('In the call')
    await told(null)
    expect(strip()).toBeNull()
    expect(reads()).toBe(before)
  })

  it('an administrator’s stream carries everybody’s, and only their own is shown', async () => {
    const { server } = await open(null, '/admin/cdr', { role: 'ADMIN' })
    await waitFor(() => expect(Stream.open).toBeDefined())
    await told(monitoring(), '00000000-0000-4000-8000-0000000000d1')
    expect(strip()).toBeNull()
    server.shown = monitoring()
    await told(monitoring())
    expect(words()[0]).toBe('In the call')
    await told(null, '00000000-0000-4000-8000-0000000000d1')
    expect(words()[0]).toBe('In the call')
  })

  it('an agent’s page does not ask', async () => {
    const { backend } = renderApp('/agent/contacts', {}, { role: 'AGENT' })
    await waitFor(() => expect(document.querySelector('[data-softphone-bar]')).not.toBeNull())
    expect(backend.requests.filter((r) => r.path === PATH)).toEqual([])
  })
})

describe('leaving', () => {
  it('asks the server, and goes when the server says so', async () => {
    const { backend, server } = await open(monitoring())
    server.shown = null
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Stop barging' }))
    await waitFor(() => expect(strip()).toBeNull())
    expect(backend.commands.filter((r) => r.path === PATH).map((r) => r.method)).toEqual(['DELETE'])
  })

  it('a refusal is said, and the strip stays: the leg is still up', async () => {
    let isRefused = true
    const { server } = await open(monitoring(), '/supervisor/agents', {
      leave: () => (isRefused ? refusal(503, 'SWITCH_DOWN') : undefined),
    })
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Stop barging' }))
    const alert = await within(strip()!).findByRole('alert')
    expect(alert.textContent).toBe(`Could not stop. ${i18n.t('errors.SWITCH_DOWN')}`)
    expect(words()[0]).toBe('In the call')
    isRefused = false
    server.shown = null
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Stop barging' }))
    await waitFor(() => expect(strip()).toBeNull())
  })

  it.each([
    ['another mode', () => told(monitoring({ mode: 'WHISPER', state: 'CONNECTING', isModeChange: true }))],
    ['the leg’s own end', () => told(monitoring({ state: 'FAILED', isInterrupted: true, cause: 'NORMAL_CLEARING' }))],
    ['Escape', () => userEvent.keyboard('{Escape}')],
  ])('a refusal goes with %s', async (_name, then) => {
    await open(monitoring(), '/supervisor/agents', { leave: () => refusal(503, 'SWITCH_DOWN') })
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Stop barging' }))
    await within(strip()!).findByRole('alert')
    await then()
    await waitFor(() => expect(within(strip()!).queryByRole('alert')).toBeNull())
  })

  // 202: the switch did not confirm. The leg may be up, so it is still shown.
  it('an unconfirmed leave keeps the strip until the leg has ended', async () => {
    const { backend } = await open(monitoring(), '/supervisor/agents', {
      leave: () => new Response(null, { status: 202 }),
    })
    const reads = () => backend.requests.filter((r) => r.path === PATH && r.method === 'GET').length
    const before = reads()
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Stop barging' }))
    await waitFor(() => expect(reads()).toBeGreaterThan(before))
    expect(words()[0]).toBe('In the call')
    await told(null)
    expect(strip()).toBeNull()
  })

  it('a read older than the event does not bring it back', async () => {
    let answer: (state: Monitoring) => void = () => {}
    const { server } = await open(monitoring())
    await waitFor(() => expect(Stream.open).toBeDefined())
    server.shown = new Promise<Monitoring>((resolve) => (answer = resolve))
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Stop barging' }))
    await told(null)
    expect(strip()).toBeNull()
    await act(async () => {
      answer(monitoring())
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    expect(strip()).toBeNull()
  })

  it('a failure is dismissed on the page alone, and the next one is shown', async () => {
    const { backend } = await open(monitoring({ state: 'FAILED', cause: 'NO_ANSWER' }))
    await userEvent.click(within(strip()!).getByRole('button', { name: 'Dismiss' }))
    expect(strip()).toBeNull()
    expect(backend.commands.filter((r) => r.path === PATH)).toEqual([])
    await waitFor(() => expect(Stream.open).toBeDefined())
    await told(monitoring({ state: 'FAILED', cause: 'USER_BUSY', enteredAt: new Date().toISOString() }))
    expect(words()[0]).toBe('Barging did not start')
  })
})
