import { act, screen } from '@testing-library/react'
import { afterEach, describe, expect } from 'vitest'

import i18n from '@/lib/i18n'
import { renderApp } from '@/test/app'
import {
  AGENT_ID, CALL_ID, CALLER, callFixture, cdrFixture, contactFixture, openWrapUpFixture,
  presenceFixture,
} from '@/test/harness'
import { asciiRun, digits, mixedNote, words } from '@/test/hostile'
import {
  LayoutViolation, expectLayout, layoutTest, restoreLanguage, settle, type LayoutContext,
} from '@/test/layout'

/**
 * The agent dashboard: three columns from 1280, two below it. The caller card
 * is the narrowest thing on it, so the cases put the longest values the
 * contract allows into it (a 200-character name, ten tags, a long company, a
 * long userData value) and hold the card's parts to the card and to each
 * other: the clock never covers the name row, nothing leaves the card, and
 * every wrap-up control stays in its card and on screen.
 */

restoreLanguage()

const SLOP = 1

const label = (ctx: LayoutContext) =>
  `${ctx.screen} @ ${ctx.viewport.width}x${ctx.viewport.height} [${ctx.lang}]`

const intersects = (a: DOMRect, b: DOMRect) =>
  a.left < b.right - SLOP && b.left < a.right - SLOP && a.top < b.bottom - SLOP && b.top < a.bottom - SLOP

const px = (n: number) => `${Math.round(n)}px`

function named(el: Element) {
  const text = (el.textContent ?? '').replace(/\s+/g, ' ').trim()
  return `<${el.tagName.toLowerCase()}> "${text.length > 40 ? `${text.slice(0, 40)}...` : text}"`
}

/** What the dashboard adds to `expectLayout`: the cards and their parts against each other. */
async function expectCockpit(ctx: LayoutContext) {
  // The page-level checks do not stop the dashboard's own, so one run names
  // every problem.
  const problems: string[] = []
  try {
    await expectLayout(ctx)
  } catch (error) {
    if (!(error instanceof LayoutViolation)) throw error
    problems.push(error.message)
  }
  const main = document.querySelector('main')!
  const mainRect = main.getBoundingClientRect()

  // Every card lies inside the page's content, and no two cards overlap.
  const cards = [...main.querySelectorAll('section')]
  for (const card of cards) {
    const rect = card.getBoundingClientRect()
    if (rect.left < mainRect.left - SLOP || rect.right > mainRect.right + SLOP) {
      problems.push(`card ${named(card)} spans ${px(rect.left)}..${px(rect.right)}, outside the page ${px(mainRect.left)}..${px(mainRect.right)}`)
    }
  }
  for (let i = 0; i < cards.length; i++) {
    for (let j = i + 1; j < cards.length; j++) {
      if (intersects(cards[i].getBoundingClientRect(), cards[j].getBoundingClientRect())) {
        problems.push(`cards ${named(cards[i])} and ${named(cards[j])} overlap`)
      }
    }
  }

  // The caller card.
  const caller = document.querySelector<HTMLElement>('[data-caller-card]')
  if (caller) {
    const cardRect = caller.getBoundingClientRect()
    for (const el of caller.querySelectorAll('*')) {
      const rect = el.getBoundingClientRect()
      if (rect.width === 0 && rect.height === 0) continue
      if (rect.right > cardRect.right + SLOP || rect.left < cardRect.left - SLOP) {
        problems.push(`${named(el)} in the caller card lies at ${px(rect.left)}..${px(rect.right)}, outside the card ${px(cardRect.left)}..${px(cardRect.right)}`)
      }
    }
    if (caller.scrollWidth > caller.clientWidth + SLOP) {
      problems.push(`the caller card scrolls sideways: ${caller.scrollWidth}px of ${caller.clientWidth}px`)
    }
    const clock = caller.querySelector('[data-caller-clock]')
    const nameRow = caller.querySelector('[data-caller-name-row]')
    if (clock && nameRow) {
      const clockRect = clock.getBoundingClientRect()
      for (const part of nameRow.children) {
        if (intersects(clockRect, part.getBoundingClientRect())) {
          problems.push(`the clock ${named(clock)} covers ${named(part)} of the name row`)
        }
      }
    }
    // Text that is cut shows its whole value on hover.
    for (const el of caller.querySelectorAll('.truncate')) {
      if (el.scrollWidth > el.clientWidth + SLOP && !el.getAttribute('title')) {
        problems.push(`${named(el)} is cut and has no title carrying the whole value`)
      }
    }
  }

  // The wrap-up controls lie in their card and in the window.
  const wrapUp = [...main.querySelectorAll('section')].find((s) =>
    s.querySelector('h2')?.textContent === i18n.t('agent.wrapUp'))
  if (wrapUp) {
    const cardRect = wrapUp.getBoundingClientRect()
    for (const control of wrapUp.querySelectorAll('select, textarea, button, [role="combobox"]')) {
      const rect = control.getBoundingClientRect()
      if (rect.width === 0) continue
      if (rect.left < cardRect.left - SLOP || rect.right > cardRect.right + SLOP) {
        problems.push(`wrap-up control ${named(control)} lies at ${px(rect.left)}..${px(rect.right)}, outside its card ${px(cardRect.left)}..${px(cardRect.right)}`)
      }
      if (rect.left < 0 || rect.right > window.innerWidth + SLOP) {
        problems.push(`wrap-up control ${named(control)} lies at ${px(rect.left)}..${px(rect.right)}, outside the window ${window.innerWidth}px`)
      }
    }
  }

  if (problems.length > 0) {
    throw new LayoutViolation(`${label(ctx)}: ${problems.length} dashboard problem(s)\n  ${problems.join('\n  ')}`)
  }
}

const TAGS = ['vip', 'company', 'renewal', 'complaint', 'priority', 'follow-up', 'gold', 'trial', 'partner', 'escalated']

/** The agent mid-call with `number`; the caller's leg and the agent's own carry it. */
function onCall(number: string, userData?: Record<string, unknown>) {
  const call = callFixture('TALKING')
  call.parties[0].number = number
  call.parties[1].otherNumber = number
  if (userData) call.userData = userData
  return { presence: presenceFixture({ state: 'READY', availability: 'ON_CALL' }), calls: [call] }
}

/** The call just ended, its record open and fileable. */
function wrappingUp(number: string) {
  return {
    presence: presenceFixture({ state: 'READY', availability: 'WRAP_UP', wrapUpCallId: CALL_ID }),
    calls: [],
    currentWrapUp: openWrapUpFixture(),
    myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: number })],
  }
}

const render = (backend: Parameters<typeof renderApp>[1]) =>
  renderApp('/agent', backend, { role: 'AGENT' })

const hostileContact = (overrides = {}) => contactFixture({
  name: asciiRun(200, 1),
  company: asciiRun(200, 2),
  tags: TAGS,
  notes: mixedNote(),
  ...overrides,
})

describe('the agent dashboard', () => {
  layoutTest('agent dashboard (idle)', async (ctx) => {
    render({ presence: presenceFixture() })
    await screen.findByText(i18n.t('agent.noContact'))
    await expectCockpit(ctx)
  })

  layoutTest('agent dashboard (a known contact on a call)', async (ctx) => {
    render({
      ...onCall(CALLER, { ticketId: 'ORD-10391', plan: 'Gold', region: 'East' }),
      contacts: [contactFixture({ name: 'Zhang Wei', company: 'NovaNet', tags: ['vip', 'company', 'renewal'] })],
    })
    await screen.findByText('Zhang Wei')
    await expectCockpit(ctx)
  })

  // The page scrolls below xl, so the wrap-up form must not sit under a tall
  // transcript: on an ordinary call its note field and Done button are on the
  // first screen (1024x768 measures the textarea at 659..723 and Done at
  // 731..763 of 768).
  layoutTest('agent dashboard (the wrap-up form is on the first screen during a call)', async (ctx) => {
    render({
      ...onCall(CALLER, { ticketId: 'ORD-10391' }),
      contacts: [contactFixture({ tags: ['vip', 'company'], notes: 'Prefers callbacks after 16:00.' })],
    })
    await screen.findAllByText('Zhang Wei')
    await expectCockpit(ctx)
    const problems: string[] = []
    const done = screen.getByRole('button', { name: i18n.t('agent.done') })
    for (const control of [screen.getByLabelText(i18n.t('agent.wrapUpNote')), done]) {
      const rect = control.getBoundingClientRect()
      if (rect.bottom > window.innerHeight + SLOP) {
        problems.push(`${named(control)} ends at ${px(rect.bottom)}, below the first screen's ${window.innerHeight}px`)
      }
    }
    if (problems.length > 0) throw new LayoutViolation(`${label(ctx)}: ${problems.join('; ')}`)
  })

  layoutTest('agent dashboard (an unknown 14-digit number on a call)', async (ctx) => {
    render({ ...onCall('+8613800138000'), contacts: [] })
    await screen.findAllByText('+8613800138000')
    await expectCockpit(ctx)
  })

  layoutTest('agent dashboard (wrap-up pending, contact known)', async (ctx) => {
    render({
      ...wrappingUp(CALLER),
      contacts: [contactFixture({ tags: ['vip', 'company'], lastCallAt: '2026-10-20T09:12:00Z' })],
    })
    await screen.findByLabelText(i18n.t('agent.wrapUpNote'))
    await screen.findByText('Zhang Wei')
    await expectCockpit(ctx)
  })
})

describe('the agent dashboard with hostile values', () => {
  layoutTest('agent dashboard (hostile contact on a call)', async (ctx) => {
    render({
      ...onCall(CALLER, {
        ticketId: asciiRun(200, 3), [asciiRun(60, 4)]: 'x', note: words(300, 5), account: digits(40, 6),
      }),
      contacts: [hostileContact()],
    })
    await screen.findByText(asciiRun(200, 1))
    await expectCockpit(ctx)
  })

  layoutTest('agent dashboard (breakable 200-character name and company)', async (ctx) => {
    render({
      ...onCall(CALLER),
      contacts: [hostileContact({ name: words(200, 8), company: words(200, 9) })],
    })
    await screen.findByText(words(200, 8))
    await expectCockpit(ctx)
  })

  layoutTest('agent dashboard (a 40-digit number on a call)', async (ctx) => {
    render({ ...onCall(digits(40, 1), { account: digits(40, 2) }), contacts: [] })
    await screen.findAllByText(digits(40, 1))
    await expectCockpit(ctx)
  })

  layoutTest('agent dashboard (hostile contact while wrapping up)', async (ctx) => {
    render({ ...wrappingUp(CALLER), contacts: [hostileContact()] })
    await screen.findByLabelText(i18n.t('agent.wrapUpNote'))
    await screen.findByText(asciiRun(200, 1))
    await expectCockpit(ctx)
  })

  layoutTest('agent dashboard (40-digit number while wrapping up)', async (ctx) => {
    render({ ...wrappingUp(digits(40, 1)), contacts: [] })
    await screen.findByLabelText(i18n.t('agent.wrapUpNote'))
    await expectCockpit(ctx)
  })
})

// ---------------------------------------------------------------------------
// The transcript of the call that just ended, at the real page.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// The transcript of the call that just ended, at the real page.
//
// A reload leaves the caller and wrap-up cards on the ledger's last call, and
// the transcript panel follows them to the same call (issue #482). jsdom can
// prove the panel asked for that call's transcript; only a browser can see
// that the panel opens it at the last line at every cockpit width. The panel
// is fed by the real route here, so the call id comes from the same place the
// other two cards get theirs.
// ---------------------------------------------------------------------------

const EN_LONG =
  'I have been trying to reach someone about the invoice for the last three weeks and every time I call I get transferred to a different department that tells me it is somebody else’s job, so please tell me who actually owns this.'
const ZH_LONG =
  '我已经连续三个星期在联系你们处理这张发票的问题了，每次打电话都被转到不同的部门，每个部门都说不是他们负责的，请你告诉我到底应该找谁来处理这件事情。'

/** The call that rings in after the reload. */
const NEW_CALL_ID = '00000000-0000-4000-8000-0000000000c9'

/**
 * One persisted transcript row, as the snapshot serves it. Text is unique per
 * seq, and the mix is the one a real bilingual call produces: one-word lines,
 * mixed-language lines, long lines that wrap to three or four rows, and the
 * bot's tool lines.
 */
function transcriptRow(seq: number) {
  const k = seq % 10
  let speaker = seq % 2 === 0 ? 'BOT' : 'CUSTOMER'
  let kind = 'TEXT'
  let content: Record<string, unknown>
  switch (k) {
    case 0: content = { text: `#${seq} 哦。` }; break
    case 1: content = { text: `#${seq} Okay.` }; break
    case 2: content = { text: `#${seq} 我在 home 办公，不在 office` }; break
    case 3: content = { text: `#${seq} ${EN_LONG}` }; break
    case 4: content = { text: `#${seq} ${ZH_LONG}` }; break
    case 5: speaker = 'BOT'; kind = 'TOOL_RESULT'; content = { name: `lookupFact${seq}` }; break
    case 6:
      speaker = 'HUMAN_AGENT'
      content = { text: `#${seq} Let me check that for you. ${EN_LONG.slice(0, 90)}` }
      break
    default: content = { text: `#${seq} 好的，请稍等一下 ok` }
  }
  return {
    seq,
    occurredAt: new Date().toISOString(),
    speaker,
    kind,
    content,
    offsetMs: seq * 1000,
    source: 'ASR',
    utteranceId: `u-${seq}`,
    agentId: speaker === 'HUMAN_AGENT' ? AGENT_ID : undefined,
  }
}

const transcriptRows = (from: number, to: number) =>
  Array.from({ length: to - from + 1 }, (_, i) => transcriptRow(from + i))

/** The next call's transcript: distinct text and ids, every line long. */
const nextCallRows = (to: number) =>
  transcriptRows(1, to).map((r) =>
    Object.assign({}, r, {
      utteranceId: `b-${r.seq}`,
      content: { text: `B${r.seq} ${r.seq % 2 === 0 ? ZH_LONG : EN_LONG}` },
    }),
  )

const transcriptScroller = () => screen.getByRole('log')
const transcriptRowsIn = () =>
  [...(document.querySelector('[role="log"]')?.querySelectorAll('li') ?? [])]

const frames = async (n = 3) => {
  for (let i = 0; i < n; i++) {
    // Sequential on purpose: each frame follows the one before it.
    // oxlint-disable-next-line no-await-in-loop
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
  }
}

/** Whether the last row's bottom edge lies inside the scroller; says why not. */
function lastRowProblem(): string | undefined {
  const box = transcriptScroller().getBoundingClientRect()
  const last = transcriptRowsIn().at(-1)
  if (!last) return 'no rows'
  const r = last.getBoundingClientRect()
  if (r.bottom > box.bottom + 1 || r.bottom < box.top) {
    return `last row ends at ${px(r.bottom)}, scroller is ${px(box.top)}..${px(box.bottom)} `
      + `(scrollTop ${Math.round(transcriptScroller().scrollTop)} of ${transcriptScroller().scrollHeight})`
  }
}

async function expectLastRowInView() {
  await frames(2)
  const problem = lastRowProblem()
  if (problem) throw new Error(problem)
}

const jumpButton = () => screen.queryByRole('button', { name: i18n.t('transcript.jumpToLatest') })

/**
 * Resolves with whether the last row was in view at the moment `text` first
 * appeared in the DOM. A MutationObserver callback runs after the commit's
 * layout effects and before the browser paints, so this is the first paint.
 */
const observers: MutationObserver[] = []
afterEach(() => {
  for (const observer of observers.splice(0)) observer.disconnect()
})

function watchFirstAppearance(text: string) {
  return new Promise<string | undefined>((resolve) => {
    const observer = new MutationObserver(() => {
      if (!transcriptRowsIn().some((r) => r.textContent?.includes(text))) return
      observer.disconnect()
      resolve(lastRowProblem())
    })
    observer.observe(document.body, { childList: true, subtree: true })
    observers.push(observer)
  })
}

/** The reload: no live call, the ledger's newest row is the last call. */
function afterReload(overrides: Parameters<typeof render>[0] = {}) {
  return render({
    presence: presenceFixture({ availability: 'READY' }),
    calls: [],
    myCDRs: [cdrFixture({ callId: CALL_ID, fromNumber: CALLER })],
    transcript: transcriptRows(1, 200),
    transcriptState: 'ENDED',
    ...overrides,
  })
}

describe('the transcript of the last call after a reload', () => {
  layoutTest('agent transcript after a reload (200 mixed lines, ended)', async (ctx) => {
    const first = watchFirstAppearance('lookupFact195')
    const app = afterReload()
    await screen.findByText(/#199 /)
    expect(await first, 'on first paint').toBeUndefined()
    await settle()
    await expectLastRowInView()
    expect(jumpButton()).toBeNull()
    expect(transcriptScroller().scrollTop).toBeGreaterThan(0)
    // The panel followed the caller card to the ledger's last call.
    expect(screen.getAllByText(CALLER).length).toBeGreaterThan(0)
    expect(
      app.backend.requests.some((r) => r.path.startsWith(`/calls/${CALL_ID}/transcript`)),
    ).toBe(true)
    await expectCockpit(ctx)
  })

  layoutTest('agent transcript after a reload, then a new call arrives', async (ctx) => {
    const app = afterReload()
    await screen.findByText(/#199 /)
    await settle()
    await expectLastRowInView()

    // A new call rings in and the cockpit switches to it: the old call's
    // transcript gives way to the new call's, opened at its own last line.
    // (That a reader who had scrolled up is taken back to the tail is the
    // panel's own case, in live-transcript.layout.test.tsx.)
    const first = watchFirstAppearance('B119 ')
    app.backend.calls = [{ ...callFixture('TALKING'), callId: NEW_CALL_ID }]
    app.backend.transcript = nextCallRows(120)
    app.backend.transcriptState = 'LIVE'
    await act(async () => {
      await app.refetch()
    })
    await screen.findByText(/B119 /)
    expect(await first, 'on first paint').toBeUndefined()
    await settle()
    await expectLastRowInView()
    expect(jumpButton()).toBeNull()
    expect(screen.queryByText(/#199 /)).toBeNull()
    expect(
      app.backend.requests.some((r) => r.path.startsWith(`/calls/${NEW_CALL_ID}/transcript`)),
    ).toBe(true)
    await expectCockpit(ctx)
  })
})
