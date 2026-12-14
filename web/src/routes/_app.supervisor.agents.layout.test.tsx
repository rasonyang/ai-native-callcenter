import { screen, within } from '@testing-library/react'
import { describe } from 'vitest'

import type { Presence, RosterEntry } from '@/lib/api'
import i18n from '@/lib/i18n'
import { renderApp, waitForRows } from '@/test/app'
import { CALL_ID, presenceFixture } from '@/test/harness'
import {
  LayoutViolation, expectLayout, layoutTest, restoreLanguage, type LayoutContext,
} from '@/test/layout'

/**
 * Supervise / Agents for a supervisor whose phone is bound but not
 * registered: the line that says so, and the softphone bar's phone chip after
 * it. The chip keeps its bar manners (below xl only its dot and icons show,
 * named by their titles), so what is held here is that it stays on screen and
 * named at every viewport, and that from 1280px it says its words.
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

const render = (extension: NonNullable<Parameters<typeof renderApp>[2]>['extension']) =>
  renderApp(
    '/supervisor/agents',
    { presence: unregistered, handle: ({ path }) => (path === '/agents' ? { items: [wei] } : undefined) },
    { role: 'SUPERVISOR', extension },
  )

/**
 * Every control in the line is on screen and named; from 1280px each of the
 * chip's words (`labels`) is drawn, not only read out.
 */
async function expectChipReadable(ctx: LayoutContext, labels: string[]) {
  await expectLayout(ctx)
  const line = screen.getByText(i18n.t('supervisor.monitor.phoneUnregistered')).parentElement!
  const problems: string[] = []
  for (const control of line.querySelectorAll('button, a[href]')) {
    const rect = control.getBoundingClientRect()
    const name = (control.getAttribute('aria-label') ?? control.getAttribute('title') ?? '').trim()
    if (!name) problems.push(`a control has no accessible name: ${control.outerHTML.slice(0, 120)}`)
    if (rect.width === 0 || rect.right > window.innerWidth || rect.left < 0) {
      problems.push(`"${name}" lies at ${Math.round(rect.left)}..${Math.round(rect.right)} of ${window.innerWidth}px`)
    }
  }
  if (ctx.viewport.width >= 1280) {
    for (const label of labels) {
      const width = within(line).getByText(label).getBoundingClientRect().width
      if (width <= 1) problems.push(`"${label}" is not drawn (${width}px wide)`)
    }
  }
  if (problems.length > 0) {
    throw new LayoutViolation(`${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: ${problems.join('; ')}`)
  }
}

describe('Supervise / Agents with the supervisor’s phone not registered', () => {
  // Their own account, refused by the switch: the chip's widest form, a
  // label and a Retry button.
  layoutTest('supervisor agents (phone chip, retry)', async (ctx) => {
    render({ state: { account: '1001', registration: 'FAILED' } })
    await waitForRows(1)
    await screen.findByText(i18n.t('phone.chip.errors.REGISTRATION_FAILED'))
    await expectChipReadable(ctx, [i18n.t('phone.chip.errors.REGISTRATION_FAILED'), i18n.t('phone.retry')])
  })

  // No extension on this page: the chip is the way into the setup card.
  layoutTest('supervisor agents (phone chip, set up)', async (ctx) => {
    render({ answersHello: false })
    await waitForRows(1)
    await screen.findByText(i18n.t('phone.chip.setup'))
    await expectChipReadable(ctx, [i18n.t('phone.chip.setup')])
  })
})
