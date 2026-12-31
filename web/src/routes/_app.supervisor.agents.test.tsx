import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { Monitoring, MonitorMode, Presence, RosterEntry } from '@/lib/api'
import i18n from '@/lib/i18n'
import { FIRST_HELLO_TIMEOUT_MS, HELLO_ATTEMPTS, HELLO_TIMEOUT_MS, optionsUrl } from '@/lib/phone-bridge'
import { SESSION_POLL_MS } from '@/lib/session'
import { renderApp, waitForRows } from '@/test/app'
import {
  AGENT_ID, CALL_ID, identityFixture, presenceFixture, refusal, unmountAndSettlePhone, type Backend,
} from '@/test/harness'

/**
 * One press on Listen, Whisper or Barge starts that mode (#1189), in the real
 * route tree: what leaves the page for each press, and where a refusal shows.
 * And what a press does while the supervisor's own phone is not ready (#1203).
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
async function open(
  shown: Monitoring | null = null,
  {
    presence, extension, queueIds = [], ...backend
  }: Omit<Partial<Backend>, 'presence'> & {
    /** Over the registered phone's; null is an account with no agent identity. */
    presence?: Partial<Presence> | null
    extension?: NonNullable<Parameters<typeof renderApp>[2]>['extension']
    queueIds?: string[]
  } = {},
) {
  const server = {
    queueIds,
    agents: [agent(WEI_ID, 'Wei', CALL_ID), agent(LI_ID, 'Li', LI_CALL_ID)],
    /** What GET /agent/monitoring answers. */
    shown: shown as Monitoring | null | Promise<Monitoring>,
    /** What a monitor request answers; as the server does, a 202 begins a state. */
    monitor: undefined as undefined | (() => unknown),
  }
  const handle: Backend['handle'] = ({ method, path, body }) => {
    if (path === '/agents') return { items: server.agents }
    if (path === '/auth/me') {
      return { user: identityFixture({ role: 'SUPERVISOR' }), queueIds: server.queueIds }
    }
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
    {
      presence: presence === null
        ? null
        : presenceFixture({
            state: 'LOGGED_OUT', availability: 'LOGGED_OUT', isDeviceRegistered: true, ...presence,
          }),
      handle: (request) => backend.handle?.(request) ?? handle(request),
      isExtensionInstalled: backend.isExtensionInstalled,
    },
    { role: 'SUPERVISOR', extension },
  )
  vi.stubGlobal('EventSource', Stream)
  await waitForRows(2)
  if (shown) await waitFor(() => expect(button('Wei', shown.mode)).toHaveAttribute('aria-pressed', 'true'))
  const sent = () =>
    app.backend.commands
      .filter((r) => r.path.endsWith('/monitor'))
      .map((r) => ({ call: r.path.split('/')[2], ...(r.body as object) }))
  return { ...app, server, sent }
}

const row = (name: string) => screen.getByText(name, { selector: 'td *' }).closest('tr')!
const button = (name: string, mode: MonitorMode) =>
  within(row(name)).getByRole('button', { name: i18n.t(`supervisor.monitor.label.${mode}`) })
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
  vi.useRealTimers()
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

  it('of a second press shows, at the row of that press', async () => {
    const { user } = await refused()
    await user.click(button('Li', 'BARGE'))
    await settle()
    expect(row('Li')).toContainElement(reason())
    await user.click(button('Li', 'BARGE'))
    await settle()
    expect(row('Li')).toContainElement(reason())
    expect(screen.getAllByRole('alert')).toHaveLength(1)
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

/** The words of the setup card and of what a row or the line says. */
const card = () => screen.queryByRole('dialog', { name: i18n.t('phone.onboarding.title') })
const line = () => document.querySelector<HTMLElement>('[data-phone-line]')
const stepsDone = () =>
  within(card()!).getAllByRole('listitem')
    .map((step) => within(step).queryByText(i18n.t('phone.onboarding.done')) !== null)

type App = Awaited<ReturnType<typeof open>>
const minted = ({ backend }: App) =>
  backend.requests.filter((r) => r.method === 'POST' && r.path === '/agent/sip-session').length

/** The page has asked the extension, and an unmarked page has its verdict. */
async function phoneSettled() {
  await act(() => new Promise<void>((resolve) => setTimeout(resolve, FIRST_HELLO_TIMEOUT_MS + 300)))
  // What the page does about the verdict (a phone session it asks for by itself)
  // begins only when the wait above is over.
  await act(() => new Promise<void>((resolve) => setTimeout(resolve, 100)))
}

/** The extension stays on the page and stops answering. */
async function loseContact({ extension }: App) {
  extension!.mark()
  extension!.silence()
  // An answer still on its way would count as contact.
  await phoneSettled()
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  act(() => void window.dispatchEvent(new Event('focus')))
  act(() => void vi.advanceTimersByTime(HELLO_TIMEOUT_MS * HELLO_ATTEMPTS))
  vi.useRealTimers()
}

const UNREGISTERED = { isDeviceRegistered: false, deviceAccount: null }
const MANUAL = { provisionStatus: 'OVERRIDDEN', credentialSource: 'MANUAL' } as const

interface PhoneCase {
  name: string
  with: NonNullable<Parameters<typeof open>[1]>
  after?: (app: App) => Promise<void>
}

describe('a phone that is not set up in this browser', () => {
  const NONE = [false, false, false]
  it.each<PhoneCase & { done: boolean[] }>([
    { name: 'no extension', with: { presence: UNREGISTERED, extension: { answersHello: false } }, done: NONE },
    {
      name: 'no extension, and the switch has a registration from elsewhere',
      with: { extension: { answersHello: false } }, done: NONE,
    },
    {
      name: 'an extension that is not allowed on this site',
      with: { presence: UNREGISTERED, extension: { answersHello: false }, isExtensionInstalled: true },
      done: [true, false, false],
    },
    {
      name: 'the microphone denied',
      with: { extension: { state: { microphone: 'DENIED' } } }, done: [true, true, false],
    },
    {
      name: 'the microphone never asked for, not registered yet',
      with: { presence: UNREGISTERED, extension: { state: { microphone: 'UNKNOWN', registration: 'REGISTERING' } } },
      done: [true, true, false],
    },
    {
      name: 'the microphone denied, and a manual override at their own extension',
      with: { extension: { state: { ...MANUAL, microphone: 'DENIED' } } }, done: [true, true, false],
    },
  ])('$name: the line and every mode open the setup card, and send nothing', async ({ with: setup, done }) => {
    const { user, sent } = await open(null, setup)
    await phoneSettled()
    expect(card()).toBeNull()
    expect(reason()).toBeNull()
    expect(line()).toHaveTextContent(i18n.t('supervisor.monitor.setup'))

    const ways = [
      within(line()!).getByRole('button', { name: i18n.t('phone.chip.setup') }),
      ...MODES.map((mode) => button('Wei', mode)),
    ]
    for (const way of ways) {
      // One after the other: the card of the last has to be gone.
      // oxlint-disable-next-line no-await-in-loop
      await user.click(way)
      expect(card()).not.toBeNull()
      // oxlint-disable-next-line no-await-in-loop
      await waitFor(() => expect(stepsDone()).toEqual(done))
      expect(reason()).toBeNull()
      // oxlint-disable-next-line no-await-in-loop
      await user.keyboard('{Escape}')
      expect(card()).toBeNull()
      // oxlint-disable-next-line no-await-in-loop
      await waitFor(() => expect(way).toHaveFocus())
    }
    expect(sent()).toEqual([])
  })
})

describe('a phone that is set up and not ready', () => {
  const chip = (key: string) => i18n.t(`phone.chip.${key}`)
  const lost = () => `${i18n.t('phone.lost.title')}${i18n.t('phone.lost.text')}`
  it.each<PhoneCase & { says: () => string; action?: string }>([
    { name: 'contact lost', with: {}, after: loseContact, says: lost, action: 'phone.lost.action' },
    {
      name: 'registration failed',
      with: { presence: UNREGISTERED, extension: { state: { registration: 'FAILED' } } },
      says: () => chip('errors.REGISTRATION_FAILED'), action: 'phone.retry',
    },
    {
      name: 'another error of the phone',
      with: { presence: UNREGISTERED, extension: { state: { registration: 'FAILED', error: 'WSS_LOST' } } },
      says: () => chip('errors.WSS_LOST'), action: 'phone.retry',
    },
    {
      name: 'another account',
      with: { extension: { state: { account: '1002' } } },
      says: () => chip('wrongAccount'), action: 'phone.reprovision',
    },
    {
      name: 'registered in another browser',
      with: { extension: { state: { registration: 'UNREGISTERED' } } },
      says: () => chip('displaced'), action: 'phone.reprovision',
    },
    {
      name: 'a manual override at another extension',
      with: { extension: { state: { ...MANUAL, account: '1002' } } },
      says: () => chip('overridden'), action: 'phone.openOptions',
    },
    {
      name: 'a manual override at their own extension that is not registered',
      with: { presence: UNREGISTERED, extension: { state: { ...MANUAL, registration: 'UNREGISTERED' } } },
      says: () => chip('overridden'), action: 'phone.openOptions',
    },
    {
      name: 'connecting',
      with: { presence: UNREGISTERED, extension: { state: { registration: 'REGISTERING' } } },
      says: () => chip('connecting'),
    },
    {
      name: 'connecting while the switch has a registration',
      with: { extension: { state: { registration: 'REGISTERING' } } },
      says: () => chip('connecting'),
    },
    {
      name: 'an account the server mints no session for',
      with: {
        presence: UNREGISTERED, extension: { state: { credentialSource: 'NONE', account: null, registration: 'UNREGISTERED' } },
        handle: ({ path }) => (path === '/agent/sip-session' ? refusal(409, 'CONFLICT') : undefined),
      },
      says: () => i18n.t('phone.noExtension'),
    },
  ])('$name: the line and the row of the press say it, and nothing is sent', async (
    { with: setup, after, says, action },
  ) => {
    const app = await open(null, setup)
    const { user, sent } = app
    await phoneSettled()
    await after?.(app)
    expect(reason()).toBeNull()
    expect(card()).toBeNull()
    await waitFor(() => expect(line()?.querySelector('p')?.textContent).toBe(says()))

    /** The one action, the same at both places. The reload is only looked at. */
    const offers = async (place: HTMLElement) => {
      if (!action) {
        expect(within(place).queryAllByRole('button')).toEqual([])
        expect(within(place).queryAllByRole('link')).toEqual([])
      } else if (action === 'phone.openOptions') {
        expect(within(place).getByRole('link', { name: i18n.t(action) }))
          .toHaveAttribute('href', optionsUrl('account', null))
      } else {
        const fix = within(place).getByRole('button', { name: i18n.t(action) })
        if (action === 'phone.lost.action') return
        const before = minted(app)
        await user.click(fix)
        await waitFor(() => expect(minted(app)).toBe(before + 1))
      }
    }
    await offers(line()!)
    for (const mode of MODES) {
      // oxlint-disable-next-line no-await-in-loop
      await user.click(button('Wei', mode))
      expect(card()).toBeNull()
      expect(screen.getAllByRole('alert')).toHaveLength(1)
      expect(row('Wei')).toContainElement(reason())
      expect(reason()!.querySelector('p')!.textContent).toBe(says())
      // oxlint-disable-next-line no-await-in-loop
      await offers(reason()!)
      // oxlint-disable-next-line no-await-in-loop
      await user.keyboard('{Escape}')
      expect(reason()).toBeNull()
    }
    expect(sent()).toEqual([])
  })

  const FAILED: PhoneCase['with'] = { presence: UNREGISTERED, extension: { state: { registration: 'FAILED' } } }

  it('is said at one row, and goes with a press elsewhere', async () => {
    const { user } = await open(null, FAILED)
    await phoneSettled()
    await user.click(button('Wei', 'LISTEN'))
    await user.click(button('Li', 'BARGE'))
    await settle()
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    await user.click(button('Li', 'LISTEN'))
    await settle()
    expect(row('Li')).toContainElement(reason())
    await user.click(screen.getByText('Wei', { selector: 'td *' }))
    expect(reason()).toBeNull()
  })

  it('takes the place of a refusal, also at another row', async () => {
    const { user, server, extension } = await open()
    await phoneSettled()
    server.monitor = () => refusal(409, 'CONFLICT')
    await user.click(button('Wei', 'LISTEN'))
    await waitFor(() => expect(reason()).not.toBeNull())
    act(() => extension!.report({ registration: 'UNREGISTERED' }))
    // By keyboard: a pointer closes the refusal before the press.
    button('Li', 'LISTEN').focus()
    await user.keyboard('{Enter}')
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    expect(row('Li')).toContainElement(reason())
    expect(reason()).toHaveTextContent(i18n.t('phone.chip.displaced'))
  })

  it('is reached, acted on and closed with the keyboard', async () => {
    const app = await open(null, FAILED)
    const { user } = app
    await phoneSettled()
    button('Wei', 'WHISPER').focus()
    await user.keyboard('{Enter}')
    expect(button('Wei', 'WHISPER')).toHaveFocus()
    await user.tab()
    await user.tab()
    const retry = within(reason()!).getByRole('button', { name: i18n.t('phone.retry') })
    expect(retry).toHaveFocus()
    const before = minted(app)
    await user.keyboard('{Enter}')
    await waitFor(() => expect(minted(app)).toBe(before + 1))
    await user.keyboard('{Escape}')
    expect(reason()).toBeNull()
    await waitFor(() => expect(button('Wei', 'WHISPER')).toHaveFocus())
  })

  it('leaves the strip and its Stop working', async () => {
    const app = await open(monitoring())
    await phoneSettled()
    await loseContact(app)
    expect(pressed('Wei')).toEqual(['LISTEN'])
    app.server.shown = null
    await app.user.click(screen.getByRole('button', { name: i18n.t('monitoring.stop.LISTEN') }))
    await settle()
    await waitFor(() => expect(pressed('Wei')).toEqual([]))
    expect(app.backend.commands.at(-1)).toMatchObject({ method: 'DELETE', path: '/agent/monitoring' })
  })
})

describe('a phone that is ready, or not known yet', () => {
  it.each<PhoneCase>([
    { name: 'in order', with: {} },
    { name: 'a manual override registered at their own extension', with: { extension: { state: MANUAL } } },
    { name: 'an extension that has not reported since the page loaded', with: { extension: { state: null } } },
    {
      name: 'presence that does not answer',
      with: { handle: ({ path }) => (path === '/agent/presence' ? new Promise(() => {}) : undefined) },
    },
    {
      name: 'presence that failed to load',
      with: { handle: ({ path }) => (path === '/agent/presence' ? refusal(500, 'INTERNAL') : undefined) },
    },
  ])('$name: no line, and every mode starts', async ({ with: setup }) => {
    const { user, sent } = await open(null, setup)
    await phoneSettled()
    expect(line()).toBeNull()
    for (const mode of MODES) {
      // oxlint-disable-next-line no-await-in-loop
      await user.click(button('Wei', mode))
      // oxlint-disable-next-line no-await-in-loop
      await waitFor(() => expect(sent().at(-1)).toEqual({ call: CALL_ID, mode, agentId: WEI_ID }))
      // oxlint-disable-next-line no-await-in-loop
      await settle()
    }
    expect(sent()).toHaveLength(3)
    expect(reason()).toBeNull()
    expect(card()).toBeNull()
  })

  // A content script that is there and has said nothing yet: up to six seconds.
  it('an extension still being asked: no line, and a press starts', async () => {
    const { user, sent, extension } = await open(null, { extension: { answersHello: false } })
    extension!.mark()
    await phoneSettled()
    expect(line()).toBeNull()
    await user.click(button('Wei', 'BARGE'))
    await waitFor(() => expect(sent()).toHaveLength(1))
  })

  it.each([
    ['no agent identity', null],
    ['an identity with no extension', { ...UNREGISTERED, extensionNumber: undefined }],
  ])('%s: the buttons stay disabled, and an administrator is named', async (_, presence) => {
    const { sent } = await open(null, { presence })
    await waitFor(() => expect(screen.getByText(i18n.t('supervisor.monitor.noPhone'))).toBeVisible())
    await phoneSettled()
    expect(line()).toBeNull()
    for (const mode of MODES) {
      expect(button('Wei', mode)).toBeDisabled()
      fireEvent.click(button('Wei', mode))
    }
    expect(sent()).toEqual([])
    expect(card()).toBeNull()
  })
})

describe('when the phone becomes ready, nothing starts by itself', () => {
  it('with the setup card open: it goes, the focus is back, and the next press starts', async () => {
    const { user, sent, extension } = await open(null, { extension: { state: { microphone: 'UNKNOWN' } } })
    await phoneSettled()
    await user.click(button('Wei', 'WHISPER'))
    expect(card()).not.toBeNull()
    act(() => extension!.report({ microphone: 'GRANTED' }))
    await waitFor(() => expect(card()).toBeNull())
    expect(line()).toBeNull()
    await waitFor(() => expect(button('Wei', 'WHISPER')).toHaveFocus())
    await settle()
    expect(sent()).toEqual([])
    await user.click(button('Wei', 'WHISPER'))
    await waitFor(() => expect(sent()).toEqual([{ call: CALL_ID, mode: 'WHISPER', agentId: WEI_ID }]))
  })

  it('with the reason showing: it goes, and does not come back when the phone fails again', async () => {
    const { user, sent, extension } = await open(null, { extension: { state: { registration: 'UNREGISTERED' } } })
    await phoneSettled()
    await user.click(button('Wei', 'LISTEN'))
    // What the row says follows the phone.
    act(() => extension!.report({ registration: 'REGISTERING' }))
    expect(reason()).toHaveTextContent(i18n.t('phone.chip.connecting'))
    act(() => extension!.report({ registration: 'REGISTERED' }))
    await waitFor(() => expect(reason()).toBeNull())
    act(() => extension!.report({ registration: 'UNREGISTERED' }))
    await settle()
    expect(line()).not.toBeNull()
    expect(reason()).toBeNull()
    act(() => extension!.report({ registration: 'REGISTERED' }))
    await settle()
    expect(sent()).toEqual([])
    await user.click(button('Wei', 'LISTEN'))
    await waitFor(() => expect(sent()).toHaveLength(1))
  })
})

describe('the buttons of a row', () => {
  const hears = { LISTEN: 'nobody hears you', WHISPER: 'only the agent', BARGE: 'the customer' }
  it('are named by their words and described by who hears the supervisor', async () => {
    await open()
    for (const mode of MODES) {
      expect(button('Wei', mode)).toHaveAccessibleName(i18n.t(`supervisor.monitor.label.${mode}`))
      expect(button('Wei', mode)).toHaveAccessibleDescription(expect.stringContaining(hears[mode]))
    }
  })

  it('are reached with Tab in their order, Force sign-out last', async () => {
    const { user } = await open()
    button('Wei', 'LISTEN').focus()
    await user.tab()
    expect(button('Wei', 'WHISPER')).toHaveFocus()
    await user.tab()
    expect(button('Wei', 'BARGE')).toHaveFocus()
    await user.tab()
    expect(within(row('Wei')).getByRole('button', { name: i18n.t('supervisor.forceLogout') })).toHaveFocus()
  })

  it('Force sign-out asks before it signs anybody out', async () => {
    const { user, backend } = await open()
    await user.click(within(row('Wei')).getByRole('button', { name: i18n.t('supervisor.forceLogout') }))
    expect(backend.commands.filter((r) => r.path.startsWith('/agents/'))).toEqual([])
    const box = await screen.findByRole('dialog')
    await user.click(within(box).getByRole('button', { name: i18n.t('supervisor.forceLogout') }))
    await waitFor(() => expect(backend.commands.filter((r) => r.path.startsWith('/agents/'))).toHaveLength(1))
  })
})

describe('when there is nothing to press', () => {
  const nobody = () => screen.queryByText(i18n.t('supervisor.monitor.nobodyOnCall'))
  const noQueue = () => screen.queryByText(i18n.t('supervisor.noQueueAssigned'))
  const idle = (it: RosterEntry): RosterEntry =>
    ({ ...it, availability: 'READY', isOnCall: false, currentCallId: undefined })
  const QUEUE = ['00000000-0000-4000-8000-0000000000d1']

  /** Moves the page to another list, the way an event has it read again. */
  async function list(app: App, agents: RosterEntry[]) {
    app.server.agents = agents
    await emit('AGENT_READY')
  }

  it('says so while nobody is on a call, and not while somebody is', async () => {
    const app = await open()
    const [wei, li] = app.server.agents
    expect(nobody()).toBeNull()
    await list(app, [idle(wei), idle(li)])
    await waitFor(() => expect(nobody()).toBeVisible())
    await list(app, [wei, idle(li)])
    await waitFor(() => expect(nobody()).toBeNull())
    await list(app, [idle(wei), idle(li)])
    await waitFor(() => expect(nobody()).toBeVisible())
    expect(noQueue()).toBeNull()
  })

  it('is about the list and not the filtered rows', async () => {
    const app = await open()
    await list(app, [app.server.agents[0], idle(app.server.agents[1])])
    await app.user.type(screen.getByPlaceholderText(i18n.t('supervisor.searchAgents')), 'li')
    expect(screen.queryByText('Wei', { selector: 'td *' })).toBeNull()
    expect(nobody()).toBeNull()
  })

  it('names the missing queue to a supervisor who is alone in the list, until somebody else is in it', async () => {
    const app = await open()
    const own = idle(agent(AGENT_ID, 'Me', CALL_ID))
    const other = idle(app.server.agents[0])
    await list(app, [own])
    await waitFor(() => expect(noQueue()).toBeVisible())
    expect(nobody()).toBeNull()
    await list(app, [own, other])
    await waitFor(() => expect(noQueue()).toBeNull())
    expect(nobody()).toBeVisible()
  })

  it('names it instead of "no agents" to one with no agent identity', async () => {
    const app = await open(null, { presence: null })
    await list(app, [])
    await waitFor(() => expect(noQueue()).toBeVisible())
    expect(screen.queryByText(i18n.t('supervisor.noAgents'))).toBeNull()
  })

  it('does not name it in a queue with nobody else, and notices a queue assigned meanwhile', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'setTimeout', 'clearTimeout'], shouldAdvanceTime: true })
    const app = await open()
    await list(app, [idle(agent(AGENT_ID, 'Me', CALL_ID))])
    await waitFor(() => expect(noQueue()).toBeVisible())
    app.server.queueIds = QUEUE
    await act(() => vi.advanceTimersByTimeAsync(SESSION_POLL_MS))
    await waitFor(() => expect(noQueue()).toBeNull())
    expect(nobody()).toBeVisible()
  })
})
