import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { Monitoring, MonitorMode, RosterEntry } from '@/lib/api'
import i18n from '@/lib/i18n'
import { renderApp, waitForRows } from '@/test/app'
import {
  AGENT_ID, CALL_ID, presenceFixture, refusal, unmountAndSettlePhone, type Backend,
} from '@/test/harness'

/**
 * One press on Listen, Whisper or Barge starts that mode (#1189), in the real
 * route tree: what leaves the page for each press, and where a refusal shows.
 */

const WEI_ID = '00000000-0000-4000-8000-0000000000b7'
const LI_ID = '00000000-0000-4000-8000-0000000000b9'
const LI_CALL_ID = '00000000-0000-4000-8000-0000000000c2'
const MODES: MonitorMode[] = ['LISTEN', 'WHISPER', 'BARGE']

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

const agent = (agentId: string, displayName: string, callId: string): RosterEntry => ({
  agentId, userId: agentId, username: displayName.toLowerCase(), displayName,
  state: 'READY', availability: 'ON_CALL', extensionNumber: '1007',
  enteredAt: new Date(Date.now() - 95_000).toISOString(), isOnCall: true, currentCallId: callId,
  isRegistered: true, callcenterName: displayName, isAutoAnswer: true,
})

const monitoring = (overrides: Partial<Monitoring> = {}): Monitoring => ({
  callId: CALL_ID, agentId: WEI_ID, agentExtensionNumber: '1007', mode: 'LISTEN', state: 'UP',
  enteredAt: new Date().toISOString(), isModeChange: false, isInterrupted: false, ...overrides,
})

/** The page of a supervisor with a registered phone, two agents on a call each. */
async function open(shown: Monitoring | null = null) {
  const server = {
    agents: [agent(WEI_ID, 'Wei', CALL_ID), agent(LI_ID, 'Li', LI_CALL_ID)],
    /** What GET /agent/monitoring answers. */
    shown: shown as Monitoring | null | Promise<Monitoring>,
    /** What a monitor request answers; as the server does, a 202 begins a state. */
    monitor: undefined as undefined | (() => unknown),
  }
  const handle: Backend['handle'] = ({ method, path, body }) => {
    if (path === '/agents') return { items: server.agents }
    if (path === '/agent/monitoring' && method === 'GET') return server.shown ?? undefined
    const callId = /^\/calls\/([^/]+)\/monitor$/.exec(path)?.[1]
    if (!callId) return undefined
    const answer = server.monitor?.()
    if (answer) return answer
    server.shown = monitoring({ callId, ...(body as object), state: 'CONNECTING' })
    return new Response(null, { status: 202 })
  }
  const app = renderApp(
    '/supervisor/agents',
    { presence: presenceFixture({ state: 'LOGGED_OUT', availability: 'LOGGED_OUT', isDeviceRegistered: true }), handle },
    { role: 'SUPERVISOR' },
  )
  vi.stubGlobal('EventSource', Stream)
  await waitForRows(2)
  await waitFor(() => expect(button('Wei', 'LISTEN')).toBeEnabled())
  if (shown) await waitFor(() => expect(button('Wei', shown.mode)).toHaveAttribute('aria-pressed', 'true'))
  const sent = () =>
    app.backend.commands
      .filter((r) => r.path.endsWith('/monitor'))
      .map((r) => ({ call: r.path.split('/')[2], ...(r.body as object) }))
  return { ...app, server, sent }
}

const row = (name: string) => screen.getByText(name, { selector: 'td *' }).closest('tr')!
const button = (name: string, mode: MonitorMode) =>
  within(row(name)).getByRole('button', { name: i18n.t(`supervisor.monitor.${mode}`) })
const pressed = (name: string) =>
  MODES.filter((mode) => button(name, mode).getAttribute('aria-pressed') === 'true')
/** The reason a request was refused for, and nothing else: no Start, no Cancel. */
const reason = () => screen.queryByRole('alert')

/** Lets every request, and the readers of its answer, finish. */
const settle = () => act(() => new Promise<void>((resolve) => setTimeout(resolve, 20)))

async function emit(type: string, data: object = {}) {
  await waitFor(() => expect(Stream.open).toBeDefined())
  act(() => Stream.open!.emit(type, { seq: 1, type, at: new Date().toISOString(), ...data }))
  await settle()
}

afterEach(async () => {
  await unmountAndSettlePhone()
  Stream.open = undefined
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('one press starts a mode', () => {
  it.each(MODES)('%s: one request, and nothing opens', async (mode) => {
    const { user, sent } = await open()
    await user.click(button('Wei', mode))
    await waitFor(() => expect(pressed('Wei')).toEqual([mode]))
    expect(sent()).toEqual([{ call: CALL_ID, mode, agentId: WEI_ID }])
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(reason()).toBeNull()
    expect(pressed('Li')).toEqual([])
  })

  it.each(MODES.flatMap((mode) => [[mode, '{Enter}'], [mode, ' ']] as const))(
    '%s starts from the keyboard with "%s"', async (mode, key) => {
      const { user, sent } = await open()
      button('Wei', mode).focus()
      await user.keyboard(key)
      await waitFor(() => expect(pressed('Wei')).toEqual([mode]))
      expect(sent()).toEqual([{ call: CALL_ID, mode, agentId: WEI_ID }])
    })

  // The 202 is back within the span of a double click. The state it began has
  // been neither sent nor read yet.
  it('a second and a third click send nothing, with the 202 back and no event yet', async () => {
    const { user, server, sent } = await open()
    let read: (state: Monitoring) => void = () => {}
    server.monitor = () => {
      server.shown = new Promise<Monitoring>((resolve) => (read = resolve))
      return new Response(null, { status: 202 })
    }
    await user.click(button('Wei', 'LISTEN'))
    await settle()
    expect(pressed('Wei')).toEqual([])
    await user.click(button('Wei', 'LISTEN'))
    await user.click(button('Wei', 'LISTEN'))
    await settle()
    expect(sent()).toHaveLength(1)
    read(monitoring({ state: 'CONNECTING' }))
    await waitFor(() => expect(pressed('Wei')).toEqual(['LISTEN']))
    await user.click(button('Wei', 'LISTEN'))
    await settle()
    expect(sent()).toHaveLength(1)
  })

  // A busy page hands both clicks over at once, before it has drawn anything
  // about the first.
  it('two clicks with nothing drawn between them send one', async () => {
    const { sent } = await open()
    const listen = button('Wei', 'LISTEN')
    act(() => {
      fireEvent.click(listen)
      fireEvent.click(listen)
    })
    await waitFor(() => expect(pressed('Wei')).toEqual(['LISTEN']))
    await settle()
    expect(sent()).toHaveLength(1)
  })

  it.each(['CONNECTING', 'UP'] as const)(
    'on the mode that is %s sends nothing, on another mode one', async (state) => {
      const { user, sent } = await open(monitoring({ state }))
      await user.click(button('Wei', 'LISTEN'))
      await settle()
      expect(sent()).toEqual([])
      await user.click(button('Wei', 'WHISPER'))
      await waitFor(() => expect(pressed('Wei')).toEqual(['WHISPER']))
      expect(sent()).toEqual([{ call: CALL_ID, mode: 'WHISPER', agentId: WEI_ID }])
    })

  it('the same mode on another agent’s call starts there', async () => {
    const { user, sent } = await open(monitoring())
    await user.click(button('Li', 'LISTEN'))
    await waitFor(() => expect(pressed('Li')).toEqual(['LISTEN']))
    expect(pressed('Wei')).toEqual([])
    expect(sent()).toEqual([{ call: LI_CALL_ID, mode: 'LISTEN', agentId: LI_ID }])
  })

  it('the same mode starts again after a failure', async () => {
    const { user, sent } = await open(monitoring())
    await emit('AGENT_MONITORING_CHANGED', {
      agentId: AGENT_ID, payload: { monitoring: monitoring({ state: 'FAILED', cause: 'NO_ANSWER' }) },
    })
    expect(pressed('Wei')).toEqual([])
    await user.click(button('Wei', 'LISTEN'))
    await waitFor(() => expect(pressed('Wei')).toEqual(['LISTEN']))
    expect(sent()).toHaveLength(1)
  })

  // Barge pressed by mistake and corrected at once: whichever reached the
  // server last would hold, so the second waits for the first.
  it('a press during a request goes out after it', async () => {
    const { user, server, sent } = await open()
    let accept: (response: Response) => void = () => {}
    server.monitor = () => new Promise<Response>((resolve) => (accept = resolve))
    await user.click(button('Wei', 'BARGE'))
    await user.dblClick(button('Wei', 'LISTEN'))
    await settle()
    expect(sent().map((r) => 'mode' in r && r.mode)).toEqual(['BARGE'])
    server.monitor = undefined
    accept(new Response(null, { status: 202 }))
    await waitFor(() => expect(pressed('Wei')).toEqual(['LISTEN']))
    expect(sent().map((r) => 'mode' in r && r.mode)).toEqual(['BARGE', 'LISTEN'])
  })
})

describe('Stop', () => {
  // The switch is slow: Whisper's request is out and Barge's waits for it.
  it('takes back a press that still waits, and the next press counts', async () => {
    const { user, server, sent, backend } = await open(monitoring())
    let accept: (response: Response) => void = () => {}
    server.monitor = () => new Promise<Response>((resolve) => (accept = resolve))
    await user.click(button('Wei', 'WHISPER'))
    await user.click(button('Wei', 'BARGE'))
    server.shown = null
    await user.click(screen.getByRole('button', { name: i18n.t('monitoring.stop.LISTEN') }))
    await settle()
    expect(backend.commands.at(-1)).toMatchObject({ method: 'DELETE', path: '/agent/monitoring' })
    server.monitor = undefined
    accept(new Response(null, { status: 202 }))
    await settle()
    expect(sent().map((r) => 'mode' in r && r.mode)).toEqual(['WHISPER'])
    expect(pressed('Wei')).toEqual([])
    expect(reason()).toBeNull()

    await user.click(button('Wei', 'BARGE'))
    await waitFor(() => expect(pressed('Wei')).toEqual(['BARGE']))
  })

  it('a press after it is sent, also of a mode it took back', async () => {
    const { user, server, sent } = await open(monitoring())
    let accept: (response: Response) => void = () => {}
    server.monitor = () => new Promise<Response>((resolve) => (accept = resolve))
    await user.click(button('Wei', 'WHISPER'))
    server.shown = null
    await user.click(screen.getByRole('button', { name: i18n.t('monitoring.stop.LISTEN') }))
    await settle()
    await user.click(button('Wei', 'WHISPER'))
    server.monitor = undefined
    accept(new Response(null, { status: 202 }))
    await waitFor(() => expect(pressed('Wei')).toEqual(['WHISPER']))
    expect(sent().map((r) => 'mode' in r && r.mode)).toEqual(['WHISPER', 'WHISPER'])
  })
})

describe('a refused request', () => {
  /** Presses Listen at Wei's row and has it refused. */
  async function refused(status = 409, code = 'CONFLICT', shown: Monitoring | null = null) {
    const app = await open(shown)
    app.server.monitor = () => refusal(status, code)
    await app.user.click(button('Wei', shown ? 'WHISPER' : 'LISTEN'))
    await waitFor(() => expect(reason()).not.toBeNull())
    return app
  }

  it.each([[409, 'CONFLICT'], [403, 'INSUFFICIENT_SCOPE'], [503, 'SWITCH_DOWN']])(
    '%i %s says why, survives a refresh of the roster, and goes with the next press', async (status, code) => {
      const { user, server, backend, sent } = await refused(status, code)
      expect(reason()!.textContent).toBe(i18n.t(`errors.${code}`, { defaultValue: code.toLowerCase() }))
      expect(within(reason()!).queryAllByRole('button')).toEqual([])
      const reads = () => backend.requests.filter((r) => r.path === '/agents').length
      const before = reads()
      server.agents = [server.agents[1], { ...server.agents[0], displayName: 'Wei Zhang' }]
      await emit('AGENT_READY')
      await waitFor(() => expect(row('Wei Zhang')).toBeInTheDocument())
      expect(reads()).toBeGreaterThan(before)
      expect(reason()).not.toBeNull()

      server.monitor = undefined
      await user.click(button('Wei Zhang', 'LISTEN'))
      await waitFor(() => expect(pressed('Wei Zhang')).toEqual(['LISTEN']))
      expect(reason()).toBeNull()
      expect(sent()).toHaveLength(2)
    })

  it('goes with Escape, and with a press elsewhere', async () => {
    const { user } = await refused()
    await user.keyboard('{Escape}')
    await waitFor(() => expect(reason()).toBeNull())
    await user.click(button('Wei', 'LISTEN'))
    await waitFor(() => expect(reason()).not.toBeNull())
    await user.click(screen.getByText('Li', { selector: 'td *' }))
    await waitFor(() => expect(reason()).toBeNull())
  })

  it('leaves the focus on the button, and goes with a press of the running mode', async () => {
    const { user, sent } = await refused(409, 'CONFLICT', monitoring())
    expect(button('Wei', 'WHISPER')).toHaveFocus()
    expect(pressed('Wei')).toEqual(['LISTEN'])
    // By keyboard: a pointer closes it before the press.
    button('Wei', 'LISTEN').focus()
    expect(reason()).not.toBeNull()
    await user.keyboard('{Enter}')
    await waitFor(() => expect(reason()).toBeNull())
    expect(sent()).toHaveLength(1)
  })

  it('is at no other row, and a press there takes it away', async () => {
    const { user, server } = await refused()
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    server.monitor = undefined
    await user.click(button('Li', 'BARGE'))
    await waitFor(() => expect(pressed('Li')).toEqual(['BARGE']))
    expect(reason()).toBeNull()
  })

  it('goes with the buttons when the agent’s call ends, and is not at their next call', async () => {
    const { server } = await refused()
    server.agents = [{ ...server.agents[0], currentCallId: LI_CALL_ID }, server.agents[1]]
    await emit('AGENT_READY')
    await waitFor(() => expect(reason()).toBeNull())
    server.agents = [{ ...server.agents[0], isOnCall: false, currentCallId: undefined }, server.agents[1]]
    await emit('AGENT_READY')
    await waitFor(() => expect(within(row('Wei')).getAllByRole('button')).toHaveLength(1))
    expect(reason()).toBeNull()
  })
})
