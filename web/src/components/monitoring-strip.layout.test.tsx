import { screen, waitFor } from '@testing-library/react'
import { describe } from 'vitest'

import type { Monitoring } from '@/lib/api'
import { renderApp } from '@/test/app'
import { CALL_ID, presenceFixture } from '@/test/harness'
import {
  LayoutViolation, expectLayout, layoutTest, restoreLanguage, type LayoutContext,
} from '@/test/layout'

/**
 * The strip that says what a supervisor monitors, beside the breadcrumb. The
 * sentence about who hears them gives way first; the mode, the agent and the
 * button are on screen at every viewport, with a name of any length.
 */

restoreLanguage()

const WEI_ID = '00000000-0000-4000-8000-0000000000b7'
const LONG_NAME = 'Alexandria Montgomery-Featherstonehaugh 欧阳娜娜'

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

function render(path: string, displayName: string, state: Partial<Monitoring>) {
  const monitoring: Monitoring = {
    callId: CALL_ID, agentId: WEI_ID, agentExtensionNumber: '1007', mode: 'WHISPER', state: 'UP',
    enteredAt: new Date(Date.now() - 3_700_000).toISOString(), isModeChange: false, isInterrupted: false,
    ...state,
  }
  renderApp(
    path,
    {
      presence: presenceFixture({ state: 'LOGGED_OUT', availability: 'LOGGED_OUT' }),
      handle: ({ path: asked }) =>
        asked === '/agents'
          ? { items: [{ ...presenceFixture(), agentId: WEI_ID, userId: WEI_ID, username: 'w', displayName, isOnCall: false, isRegistered: true, callcenterName: 'w', isAutoAnswer: true }] }
          : asked === '/agent/monitoring'
            ? monitoring
            : asked === `/cdrs/${CALL_ID}`
              ? RECORD
              : undefined,
    },
    { role: 'SUPERVISOR' },
  )
}

async function expectStripReadable(ctx: LayoutContext, displayName: string) {
  await waitFor(() => screen.getByText(displayName, { selector: '[data-monitoring-strip] span' }))
  await expectLayout(ctx)
  const strip = document.querySelector('[data-monitoring-strip]')!
  const outer = strip.getBoundingClientRect()
  const crumb = strip.previousElementSibling!.getBoundingClientRect()
  const after = strip.nextElementSibling!.getBoundingClientRect()
  const problems: string[] = []
  if (outer.left < crumb.right || outer.right > after.left) problems.push('the strip overlaps its neighbours')
  if (after.right > window.innerWidth) problems.push('the user menu is off screen')
  const [, title, name] = strip.children
  const button = strip.querySelector('button')!
  for (const [what, el] of Object.entries({ mode: title, button })) {
    if (el.scrollWidth > el.clientWidth + 1 && el !== title) problems.push(`the ${what} is cut`)
    const rect = el.getBoundingClientRect()
    if (rect.width < 20 || rect.left < outer.left || rect.right > outer.right) {
      problems.push(`the ${what} lies at ${rect.left}..${rect.right}, the strip at ${outer.left}..${outer.right}`)
    }
  }
  if (name.getBoundingClientRect().width < 40) problems.push(`the name is ${name.clientWidth}px wide`)
  for (const el of strip.children) {
    if (el.getBoundingClientRect().height > outer.height) problems.push(`"${el.textContent}" is taller than the strip`)
  }
  if (problems.length > 0) {
    throw new LayoutViolation(`${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: ${problems.join('; ')}`)
  }
}

/** The whole text of an element is drawn on its one line. */
function expectWhole(ctx: LayoutContext, el: Element) {
  if (el.scrollHeight > el.clientHeight + 1 || el.scrollWidth > el.clientWidth + 1) {
    throw new LayoutViolation(`${ctx.screen} @ ${ctx.viewport.width} [${ctx.lang}]: "${el.textContent}" is cut`)
  }
}

describe('what a supervisor monitors, in the top bar', () => {
  layoutTest('monitoring strip (an ordinary name)', async (ctx) => {
    render('/supervisor/agents', 'Zhang Wei', { enteredAt: new Date(Date.now() - 31_000).toISOString() })
    await expectStripReadable(ctx, 'Zhang Wei')
    const [, , name, , hears] = document.querySelector('[data-monitoring-strip]')!.children
    expectWhole(ctx, name)
    // Where a screen is designed, the sentence reads in full too.
    if (ctx.viewport.width >= 1280) expectWhole(ctx, hears)
  })

  layoutTest('monitoring strip (a long name)', async (ctx) => {
    render('/supervisor/agents', LONG_NAME, { mode: 'BARGE' })
    await expectStripReadable(ctx, LONG_NAME)
  })

  layoutTest('monitoring strip (a long name on a call record)', async (ctx) => {
    render(`/admin/cdr/${CALL_ID}`, LONG_NAME, {})
    await screen.findByText(CALL_ID, { selector: 'header span' })
    await expectStripReadable(ctx, LONG_NAME)
  })

  layoutTest('monitoring strip (changing mode)', async (ctx) => {
    render('/supervisor/agents', LONG_NAME, { state: 'CONNECTING', isModeChange: true })
    await expectStripReadable(ctx, LONG_NAME)
  })

  layoutTest('monitoring strip (did not start)', async (ctx) => {
    render('/supervisor/agents', LONG_NAME, { state: 'FAILED', cause: 'NOT_SENT' })
    await expectStripReadable(ctx, LONG_NAME)
    if (ctx.viewport.width >= 1280) {
      expectWhole(ctx, document.querySelector('[data-monitoring-strip]')!.children[3])
    }
  })
})
