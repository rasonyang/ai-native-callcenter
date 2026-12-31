import { act, screen, waitFor, within } from '@testing-library/react'
import { describe, expect, vi } from 'vitest'

import type { Monitoring, Presence, RosterEntry } from '@/lib/api'
import i18n from '@/lib/i18n'
import { HELLO_ATTEMPTS, HELLO_TIMEOUT_MS } from '@/lib/phone-bridge'
import { renderApp, waitForRows } from '@/test/app'
import { CALL_ID, identityFixture, presenceFixture } from '@/test/harness'
import {
  LayoutViolation, expectLayout, expectOneLine, layoutTest, restoreLanguage, settle, type LayoutContext,
} from '@/test/layout'

/**
 * Supervise / Agents: the line about the supervisor's own phone, which says
 * what is wrong and draws its button's words at every width, and the buttons of
 * a row, which carry their words from 1280px and never move (#1203).
 */

restoreLanguage()

const wei: RosterEntry = {
  agentId: '00000000-0000-4000-8000-0000000000b7',
  userId: '00000000-0000-4000-8000-0000000000b8',
  username: 'wei',
  displayName: 'Wei Zhang',
  state: 'READY',
  availability: 'ON_CALL',
  extensionNumber: '1007',
  enteredAt: new Date(Date.now() - 95_000).toISOString(),
  isOnCall: true,
  currentCallId: CALL_ID,
  isRegistered: true,
  callcenterName: '1007@default',
  isAutoAnswer: true,
}

/** Signed out of the queues, extension 1001 bound, no registration on the switch. */
const unregistered: Presence = presenceFixture({
  state: 'LOGGED_OUT',
  availability: 'LOGGED_OUT',
  extensionNumber: '1001',
  isDeviceRegistered: false,
  deviceAccount: null,
})

const LONG = 'Bartholomew Featherstonehaugh-Cholmondeley'
const li: RosterEntry = {
  ...wei, agentId: '00000000-0000-4000-8000-0000000000b9', username: 'bartholomew.featherstonehaugh',
  displayName: LONG, extensionNumber: '1008', isRegistered: false,
}
const idle = (row: RosterEntry): RosterEntry =>
  ({ ...row, availability: 'READY', isOnCall: false, currentCallId: undefined })

const registered: Presence = { ...unregistered, isDeviceRegistered: true, deviceAccount: '1001' }

const render = (
  extension: NonNullable<Parameters<typeof renderApp>[2]>['extension'],
  presence: Presence | null = unregistered,
) => {
  const server = { agents: [wei], monitoring: undefined as Monitoring | undefined }
  const app = renderApp(
    '/supervisor/agents',
    {
      presence,
      handle: ({ path }) => {
        if (path === '/agents') return { items: server.agents }
        if (path === '/agent/monitoring') return server.monitoring
        if (path === '/auth/me') return { user: identityFixture({ role: 'SUPERVISOR' }), queueIds: [] }
        return undefined
      },
    },
    { role: 'SUPERVISOR', extension },
  )
  return { ...app, server }
}

const fail = (ctx: LayoutContext, problems: string[]) => {
  if (problems.length > 0) {
    throw new LayoutViolation(`${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: ${problems.join('; ')}`)
  }
}

/** Drawn whole: neither read out only, nor cut, nor outside the window. */
function notDrawn(el: Element, name: string): string[] {
  const rect = el.getBoundingClientRect()
  return rect.width > 2 && el.scrollWidth <= el.clientWidth + 1 && rect.left >= 0 && rect.right <= window.innerWidth
    ? []
    : [`"${name}" lies at ${Math.round(rect.left)}..${Math.round(rect.right)}, needs ${el.scrollWidth}px`]
}

/** The line's button shows its words, beside the text and not over it. */
async function expectLineReadable(ctx: LayoutContext, title: string, action: string) {
  await expectLayout(ctx)
  const line = document.querySelector('[data-phone-line]')!
  const text = within(line as HTMLElement).getByText(title, { exact: false, selector: 'p' })
  const button = within(line as HTMLElement).getByText(action)
  const problems = [...notDrawn(line, 'the line'), ...notDrawn(text, title), ...notDrawn(button, action)]
  if (text.getBoundingClientRect().right > button.getBoundingClientRect().left) problems.push('the text runs into the button')
  fail(ctx, problems)
}

describe('Supervise / Agents with the supervisor’s phone not ready', () => {
  layoutTest('supervisor agents (phone line, retry)', async (ctx) => {
    render({ state: { account: '1001', registration: 'FAILED' } })
    await waitForRows(1)
    const title = i18n.t('phone.chip.errors.REGISTRATION_FAILED')
    await screen.findByText(title)
    await expectLineReadable(ctx, title, i18n.t('phone.retry'))
  })

  layoutTest('supervisor agents (phone line, set up)', async (ctx) => {
    render({ answersHello: false })
    await waitForRows(1)
    await screen.findByText(i18n.t('phone.chip.setup'))
    await expectLineReadable(ctx, i18n.t('supervisor.monitor.setup'), i18n.t('phone.chip.setup'))
  })

  // The longest text there is, in the line and at the row.
  layoutTest('supervisor agents (contact lost)', async (ctx) => {
    const { extension, user } = render(undefined, registered)
    await waitForRows(1)
    extension!.mark()
    await settle()
    extension!.silence()
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    act(() => void window.dispatchEvent(new Event('focus')))
    act(() => void vi.advanceTimersByTime(HELLO_TIMEOUT_MS * HELLO_ATTEMPTS))
    vi.useRealTimers()
    await screen.findByText(i18n.t('phone.lost.action'))
    await expectLineReadable(ctx, i18n.t('phone.lost.title'), i18n.t('phone.lost.action'))
    const before = places('Wei Zhang')
    await user.click(buttonsOf('Wei Zhang')[0])
    const reason = await screen.findByRole('alert')
    await settle()
    fail(ctx, [
      ...notDrawn(reason, 'the reason'),
      ...notDrawn(within(reason).getByText(i18n.t('phone.lost.action')), 'its button'),
    ])
    expect(places('Wei Zhang')).toEqual(before)
    await expectLayout(ctx)
  })
})

const row = (name: string) => screen.getByText(name, { selector: 'td *' }).closest('tr')!
const buttonsOf = (name: string) =>
  ['LISTEN', 'WHISPER', 'BARGE'].map((mode) =>
    within(row(name)).getByRole('button', { name: i18n.t(`supervisor.monitor.label.${mode}`) }))
const places = (name: string) =>
  buttonsOf(name).map((button) => {
    const { left, top, width, height } = button.getBoundingClientRect()
    return { left, top, width, height }
  })

describe('the buttons of a row', () => {
  layoutTest('supervisor agents (two calls, a long name)', async (ctx) => {
    const { server, refetch } = render(undefined, registered)
    server.agents = [wei, li, {
      ...idle(wei), agentId: 'b1', username: 'amy', displayName: 'Amy', availability: 'DEVICE_UNREACHABLE',
    }]
    await waitForRows(1)
    await refetch()
    await waitForRows(3)
    await expectLayout(ctx)
    // The name and the username are two sizes on one baseline, and truncate. The
    // phone may take two lines, which the row has room for (its height, below).
    expectOneLine(ctx, [0, 2, 3])
    const problems: string[] = []
    for (const name of ['Wei Zhang', LONG]) {
      const labels = [
        ...['LISTEN', 'WHISPER', 'BARGE'].map((mode) => i18n.t(`supervisor.monitor.label.${mode}`)),
        i18n.t('supervisor.forceLogout'),
      ]
      for (const label of labels) {
        const button = within(row(name)).getByRole('button', { name: label })
        if (ctx.viewport.width >= 1280) problems.push(...notDrawn(within(button).getByText(label), label))
        if (button.getBoundingClientRect().height > 32) problems.push(`"${label}" is taller than 32px`)
        if (!button.title) problems.push(`"${label}" has no tooltip`)
      }
    }
    // An ordinary name reads whole; the long one keeps its floor and its title.
    problems.push(...notDrawn(screen.getByText('Wei Zhang'), 'Wei Zhang'))
    const heights = [...document.querySelectorAll('tbody tr')].map((tr) => tr.getBoundingClientRect().height)
    // With the buttons or without: a call that begins moves no row.
    if (new Set(heights).size > 1) problems.push(`the rows are ${heights.join(', ')}px high`)
    fail(ctx, problems)
  })

  layoutTest('supervisor agents (nothing moves)', async (ctx) => {
    const { server, refetch } = render(undefined, registered)
    server.agents = [wei, idle(li)]
    await waitForRows(1)
    await refetch()
    await waitForRows(2)
    await settle()
    const before = places('Wei Zhang')
    const moved: string[] = []
    const check = async (when: string) => {
      await settle()
      if (JSON.stringify(places('Wei Zhang')) !== JSON.stringify(before)) {
        moved.push(`${when}: ${JSON.stringify(places('Wei Zhang'))}, before ${JSON.stringify(before)}`)
      }
    }
    for (const mode of ['LISTEN', 'WHISPER', 'BARGE'] as const) {
      for (const state of ['CONNECTING', 'UP', 'FAILED'] as const) {
        server.monitoring = {
          callId: CALL_ID, agentId: wei.agentId, agentExtensionNumber: '1007', mode, state,
          enteredAt: new Date().toISOString(), isModeChange: false, isInterrupted: false,
        }
        // One state after the other is the test.
        // oxlint-disable-next-line no-await-in-loop
        await refetch()
        // oxlint-disable-next-line no-await-in-loop
        await waitFor(() =>
          expect(buttonsOf('Wei Zhang').map((button) => button.getAttribute('aria-pressed')))
            .toEqual(['LISTEN', 'WHISPER', 'BARGE'].map((it) => String(it === mode && state !== 'FAILED'))))
        // oxlint-disable-next-line no-await-in-loop
        await check(`${mode} ${state}`)
        // The colour fades in and out.
        // oxlint-disable-next-line no-await-in-loop
        await waitFor(() =>
          expect(buttonsOf('Wei Zhang').filter(
            (button) => getComputedStyle(button).color !== getComputedStyle(document.body).color))
            .toHaveLength(state === 'FAILED' ? 0 : 1))
      }
    }
    server.monitoring = undefined
    server.agents = [{ ...wei, state: 'LOGGED_OUT' }, idle(li)]
    await refetch()
    await waitFor(() =>
      expect(within(row('Wei Zhang')).queryByRole('button', { name: i18n.t('supervisor.forceLogout') })).toBeNull())
    await check('signed out during the call')
    server.agents = [wei, li]
    await refetch()
    await waitFor(() => expect(buttonsOf(LONG)).toHaveLength(3))
    await check('a second call')

    // The hint: the rows stay where they are when the last call ends.
    const tops = () => [...document.querySelectorAll('tr, [data-roster-footer]')]
      .map((el) => el.getBoundingClientRect()).map(({ top, height }) => ({ top, height }))
    const withCalls = tops()
    server.agents = [idle(wei), idle(li)]
    await refetch()
    await screen.findByText(i18n.t('supervisor.monitor.nobodyOnCall'))
    await settle()
    if (JSON.stringify(tops()) !== JSON.stringify(withCalls)) moved.push(`the hint moves a row: ${JSON.stringify(tops())}, before ${JSON.stringify(withCalls)}`)
    await expectLayout(ctx)
    fail(ctx, moved)
  })
})

describe('Supervise / Agents with no queue', () => {
  layoutTest('supervisor agents (no queue)', async (ctx) => {
    const { server, refetch } = render(undefined, registered)
    server.agents = [{ ...idle(wei), agentId: registered.agentId }]
    await waitForRows(1)
    await refetch()
    const hint = await screen.findByText(i18n.t('supervisor.noQueueAssigned'))
    await expectLayout(ctx)
    fail(ctx, notDrawn(hint, 'the hint'))
  })
})
