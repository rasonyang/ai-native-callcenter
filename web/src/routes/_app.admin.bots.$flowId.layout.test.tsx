import { act, screen, waitFor, within } from '@testing-library/react'
import { cdp, page, userEvent } from '@vitest/browser/context'
import { describe, expect, it } from 'vitest'

import type { FlowDetail, FlowRevisionDetail, FlowSpec } from '@/lib/flows'
import i18n from '@/lib/i18n'
import { renderApp } from '@/test/app'
import {
  asciiRun, chineseRun, digits, longUrl, maxLengthOf, mixedNote, nestedJson, words,
} from '@/test/hostile'
import { expectLayout, layoutTest, restoreLanguage, settle } from '@/test/layout'

/**
 * The bot editor's History, Tools and Persona tabs, fed values that cannot
 * break: a revision's spec once widened the History table to 8158px and pushed
 * "Roll back to this revision" off screen while every jsdom test passed (#363).
 */

const FLOW_ID = '0199f3a2-7c41-7d22-9b1e-5a2f4c8d1e07'
const PUBLISHED = '0199e1c0-1b2a-7f00-8c3d-2e4f6a8b0c11'
const OLDER = '0199d0aa-0b1a-7e00-8c3d-2e4f6a8b0c22'
const at = '2026-10-20T09:12:00Z'


/**
 * Code-like names (phase ids, tools, slots, voices). The loader lets them be
 * long, and they never wrap; a flow without `unbreakable` keeps them to a
 * length a person would type.
 */
function identifiers(unbreakable: boolean) {
  return (length: number, seed: number) => asciiRun(unbreakable ? length : Math.min(length, 10), seed)
}

/**
 * Forty phases. Ids and instructions are as long as an author can make them;
 * `unbreakable` decides whether the text has a place to wrap.
 */
function phases(unbreakable: boolean): NonNullable<FlowSpec['nodes']> {
  const ident = identifiers(unbreakable)
  const nodes: NonNullable<FlowSpec['nodes']> = {}
  for (let i = 0; i < 40; i++) {
    const id = `phase_${String(i).padStart(2, '0')}_${ident(40, 100 + i)}`
    nodes[id] = {
      instruction: {
        en: unbreakable ? asciiRun(300, 200 + i) : words(300, 200 + i),
        zh: chineseRun(150, 300 + i),
      },
      tools: ['lookup_account'],
      transitions: [],
    }
  }
  nodes.goodbye = { instruction: 'Close the call.', isTerminal: true }
  return nodes
}

/**
 * A flow made of hostile values. With `unbreakable` the free text is runs the
 * browser cannot wrap (a token, a URL); without it, the same lengths as prose.
 * Identifiers (tool and phase names, slots) are unbreakable either way: they
 * are code, and the loader allows them to be long.
 */
function hostileSpec(unbreakable: boolean): FlowSpec {
  const prose = (length: number, seed: number) =>
    unbreakable ? asciiRun(length, seed) : words(length, seed)
  const ident = identifiers(unbreakable)
  const paramName = unbreakable ? `postcode_${ident(60, 13)}` : 'postcode'
  return {
    id: 'hostile_flow',
    specVersion: 'v2',
    initialNode: Object.keys(phases(unbreakable))[0],
    global: {
      persona: { en: prose(6000, 1), zh: chineseRun(3000, 2) },
      rules: {
        en: [unbreakable ? longUrl() : words(900, 3), mixedNote(), unbreakable ? digits() : words(40, 4), prose(2000, 7)],
        zh: [chineseRun(1500, 8), mixedNote(), unbreakable ? longUrl() : words(900, 5)],
      },
      voice: ident(120, 9),
      fallbackTarget: ident(200, 10),
      closingTarget: 'goodbye',
      alwaysAllowedTools: Array.from({ length: 12 }, (_, i) => `tool_${i}_${ident(30, i)}`),
    },
    nodes: phases(unbreakable),
    tools: {
      lookup_account: {
        kind: 'http',
        description: { en: prose(6000, 11), zh: chineseRun(3000, 12) },
        parameters: {
          properties: {
            [paramName]: {
              type: 'string',
              description: prose(2000, 14),
              enum: unbreakable ? [digits(), longUrl(), mixedNote()] : ['PENDING', words(300, 6), mixedNote()],
            },
          },
          required: [paramName],
        },
        http: {
          method: 'POST',
          path: unbreakable ? `/${longUrl()}` : '/customers/lookup',
          body: { nested: nestedJson(30) },
          result: unbreakable ? { [ident(30, 15)]: `$.${ident(40, 16)}` } : { balance: '$.balance' },
        },
      },
      [unbreakable ? `tool_${ident(100, 17)}` : 'record_language']: {
        kind: 'slot',
        slot: unbreakable ? ident(60, 18) : 'language',
        description: mixedNote(),
        enum: unbreakable ? [digits(), ident(60, 19)] : ['en', 'zh'],
      },
    },
  }
}

/** The control: a small flow written the way an author would, no hostile value. */
function ordinarySpec(): FlowSpec {
  return {
    id: 'billing_followup',
    specVersion: 'v2',
    initialNode: 'verify',
    global: {
      persona: { en: 'You are the billing assistant.', zh: '你是账单助手。' },
      rules: { en: ['Be brief.'], zh: ['请简短回答。'] },
      closingTarget: 'goodbye',
    },
    nodes: {
      verify: { instruction: 'Confirm the account holder.', tools: ['lookup_account'] },
      goodbye: { instruction: 'Close the call.', isTerminal: true },
    },
    tools: {
      lookup_account: {
        kind: 'http',
        description: { en: 'Looks up the caller account by customer id.', zh: '按客户编号查询账户。' },
        parameters: {
          properties: { customerId: { type: 'string', description: 'The customer id.' } },
          required: ['customerId'],
        },
        http: {
          method: 'GET',
          path: '/customers/{args.customerId}',
          result: { balance: '$.balance' },
        },
      },
    },
  }
}

/**
 * Three revisions. `unbreakableNote` gives the newest one a note at the
 * contract's 200-character limit with no break opportunity, which is a
 * separate screen below: it overflows today, and keeping it out of the others
 * lets them guard what they are about (the opened spec, the other tabs).
 */
function revisions(unbreakableNote: boolean): FlowDetail['revisions'] {
  return [
    {
      revisionId: PUBLISHED,
      note: unbreakableNote
        ? maxLengthOf('FlowPublish', 'note')
        : `${mixedNote()} ${mixedNote()}`.slice(0, 200),
      createdAt: at,
      isPublished: true,
    },
    { revisionId: OLDER, note: mixedNote(), createdAt: '2026-10-10T09:12:00Z', isPublished: false },
    {
      revisionId: '0199c000-0b1a-7e00-8c3d-2e4f6a8b0c33',
      note: chineseRun(200, 20),
      createdAt: '2026-10-01T09:12:00Z',
      isPublished: false,
    },
  ]
}

function renderEditor(
  options: {
    unbreakableNote?: boolean
    unbreakable?: boolean
    spec?: FlowSpec
    ordinary?: boolean
    name?: 'max' | 'max-unbreakable'
  } = {},
) {
  const spec = options.spec ?? (options.ordinary ? ordinarySpec() : hostileSpec(options.unbreakable ?? false))
  const REVISIONS = revisions(options.unbreakableNote ?? false)
  const detail: FlowDetail = {
    flow: {
      flowId: FLOW_ID,
      slug: 'hostile_flow',
      name:
        options.name === 'max-unbreakable'
          ? maxLengthOf('FlowCreate', 'name')
          : options.name === 'max'
            ? words(120, 22)
            : 'NovaNet billing follow-up, October outage credit',
      publishedRevisionId: PUBLISHED,
      publishedAt: at,
      hasUnpublishedChanges: false,
      createdAt: '2026-10-02T03:40:00Z',
      updatedAt: '2026-10-27T08:05:00Z',
    },
    draftSpec: spec as FlowDetail['draftSpec'],
    revisions: REVISIONS,
  }
  return renderApp(`/admin/bots/${FLOW_ID}`, {
    handle: ({ path, method }) => {
      if (method !== 'GET') return undefined
      if (path === `/flows/${FLOW_ID}`) return detail
      const revision = REVISIONS.find((r) => path === `/flows/${FLOW_ID}/revisions/${r.revisionId}`)
      if (revision) return { ...revision, spec } as FlowRevisionDetail
      return undefined
    },
  })
}

async function openTab(user: ReturnType<typeof renderApp>['user'], key: string) {
  await user.click(await screen.findByRole('tab', { name: i18n.t(key) }))
}

restoreLanguage()

describe('bot editor, Designer tab', () => {
  // The spec editor, the phase graph and its control bar side by side: the
  // narrowest viewport leaves the bar about 300px.
  layoutTest('bots/$flowId Designer', async (ctx) => {
    renderEditor({ unbreakable: true })
    await screen.findByRole('region', { name: i18n.t('bots.graph.label') })
    await expectLayout(ctx)
  })
})

describe('bot editor, History tab with a hostile revision open', () => {
  // The spec is the hostile part here (#363): its long lines must scroll
  // inside the revision's own box.
  layoutTest('bots/$flowId History', async (ctx) => {
    const { user } = renderEditor({ unbreakable: true })
    await openTab(user, 'bots.tabs.history')
    // Open two revisions, so two detail rows are drawn at once.
    await user.click((await screen.findAllByRole('button', { name: i18n.t('bots.view') }))[0])
    await user.click((await screen.findAllByRole('button', { name: i18n.t('bots.view') }))[1])
    await screen.findAllByRole('region', { name: /./ })
    await expectLayout(ctx)
  })
})

describe('bot editor, History tab with every revision closed', () => {
  layoutTest('bots/$flowId History (closed)', async (ctx) => {
    const { user } = renderEditor({ unbreakable: true })
    await openTab(user, 'bots.tabs.history')
    await screen.findAllByRole('button', { name: i18n.t('bots.rollBack') })
    await expectLayout(ctx)
  })
})

describe('bot editor, History tab with a 200-character revision note and no spaces', () => {
  // The note cell has no width bound and nothing to break an unbroken run at,
  // so the table outgrows its card and View / Roll back sit off screen.
  layoutTest('bots/$flowId History (unbreakable note)', async (ctx) => {
    const { user } = renderEditor({ unbreakableNote: true })
    await openTab(user, 'bots.tabs.history')
    await screen.findAllByRole('button', { name: i18n.t('bots.rollBack') })
    await expectLayout(ctx)
  })
})

describe('bot editor, Tools tab', () => {
  // The control. If ordinary data does not fit, no hostile result means anything.
  layoutTest('bots/$flowId Tools (ordinary data)', async (ctx) => {
    const { user } = renderEditor({ ordinary: true })
    await openTab(user, 'bots.tabs.tools')
    await within(await screen.findByRole('table')).findByText('lookup_account')
    await expectLayout(ctx)
  })

  layoutTest('bots/$flowId Tools', async (ctx) => {
    const { user } = renderEditor()
    await openTab(user, 'bots.tabs.tools')
    await within(await screen.findByRole('table')).findByText('lookup_account')
    await expectLayout(ctx)
  })

  // A 2,000-character URL as a tool's path, a 6,000-character token in its
  // description: the HTTP call and description cells size the table.
  layoutTest('bots/$flowId Tools (unbreakable values)', async (ctx) => {
    const { user } = renderEditor({ unbreakable: true })
    await openTab(user, 'bots.tabs.tools')
    await within(await screen.findByRole('table')).findByText('lookup_account')
    await expectLayout(ctx)
  })
})

describe('bot editor, Persona and rules tab', () => {
  layoutTest('bots/$flowId Persona', async (ctx) => {
    const { user } = renderEditor()
    await openTab(user, 'bots.tabs.persona')
    await screen.findByText(i18n.t('bots.runtime'))
    await expectLayout(ctx)
  })

  layoutTest('bots/$flowId Persona (unbreakable values)', async (ctx) => {
    const { user } = renderEditor({ unbreakable: true })
    await openTab(user, 'bots.tabs.persona')
    await screen.findByText(i18n.t('bots.runtime'))
    await expectLayout(ctx)
  })
})

describe('bot editor, a flow name at the contract limit', () => {
  // The name is the page title, the breadcrumb's last segment and the label
  // of the actions beside it.
  layoutTest('bots/$flowId header (120-character name)', async (ctx) => {
    const { user } = renderEditor({ name: 'max' })
    await openTab(user, 'bots.tabs.persona')
    await screen.findByText(i18n.t('bots.runtime'))
    await expectLayout(ctx)
  })

  layoutTest('bots/$flowId header (120-character name, no spaces)', async (ctx) => {
    const { user } = renderEditor({ name: 'max-unbreakable' })
    await openTab(user, 'bots.tabs.persona')
    await screen.findByText(i18n.t('bots.runtime'))
    await expectLayout(ctx)
  })
})

// Chrome reports a touchpad pinch as a wheel event with ctrlKey, which is also
// what Ctrl + wheel sends: modifiers bit 2 of Input.dispatchMouseEvent.
const CTRL = 2

it('zooms around the pointer with Ctrl + wheel in the preview and with the plain wheel in the full window', async () => {
  await page.viewport(1024, 768)
  const spec = hostileSpec(false)
  const nodes = Object.entries(spec.nodes!)
  for (let i = 0; i < 7; i++) {
    nodes[i][1].transitions = [{ on: 'NO_INPUT', target: nodes[i + 1][0] }]
  }
  const { user } = renderEditor({ spec })
  const session = cdp() as unknown as { send: (method: string, params: object) => Promise<unknown> }
  const checkWheel = async (graph: HTMLElement, modifiers: number) => {
    await act(async () => {
      graph.scrollIntoView({ block: 'center' })
      await settle()
    })
    const phase = within(graph).getByText(/^phase_00_/).closest('button')!
    const before = phase.getBoundingClientRect()
    const viewport = graph.getBoundingClientRect()
    const x = viewport.left + 180
    const y = viewport.top + 120
    const wheel = (deltaY: number) => act(async () => {
      await session.send('Input.dispatchMouseEvent', { type: 'mouseWheel', x, y, deltaX: 0, deltaY, modifiers })
    })

    const pointer = new Promise<WheelEvent>((resolve) => graph.addEventListener('wheel', resolve, { once: true }))
    await wheel(-120)
    await waitFor(() => expect(phase.getBoundingClientRect().width).toBeGreaterThan(before.width))
    const after = phase.getBoundingClientRect()
    const ratio = after.width / before.width
    const { clientX, clientY, defaultPrevented } = await pointer
    expect(defaultPrevented).toBe(true)
    expect(Math.abs(after.left - (clientX + (before.left - clientX) * ratio))).toBeLessThan(2)
    expect(Math.abs(after.top - (clientY + (before.top - clientY) * ratio))).toBeLessThan(2)
    await wheel(120)
    await waitFor(() => expect(phase.getBoundingClientRect().width).toBeCloseTo(before.width))
  }

  await checkWheel(await screen.findByRole('region', { name: 'Flow preview' }), CTRL)
  await user.click(screen.getByRole('button', { name: 'Full screen' }))
  const dialog = await screen.findByRole('dialog', { name: 'Flow preview' })
  await checkWheel(within(dialog).getByRole('region', { name: 'Flow preview' }), 0)
})

/** A wheel event as the browser makes it; `ctrlKey` is how a pinch arrives. */
function wheelEvent(init: WheelEventInit) {
  return new WheelEvent('wheel', { bubbles: true, cancelable: true, deltaMode: WheelEvent.DOM_DELTA_PIXEL, ...init })
}

it('zooms the graph on a pinch and keeps the browser from zooming the page', async () => {
  await page.viewport(1024, 768)
  renderEditor()
  const graph = await screen.findByRole('region', { name: 'Flow preview' })
  await settle()
  const before = phaseWidth(graph)
  const pinch = wheelEvent({ ctrlKey: true, deltaY: -100, clientX: 200, clientY: 200 })
  await act(async () => {
    graph.dispatchEvent(pinch)
  })
  expect(pinch.defaultPrevented).toBe(true)
  expect(phaseWidth(graph)).toBeGreaterThan(before)
})

it('accumulates a burst of wheel events that arrive before React renders', async () => {
  await page.viewport(1024, 768)
  renderEditor()
  const graph = await screen.findByRole('region', { name: 'Flow preview' })
  await settle()
  const before = phaseWidth(graph)
  // Four notches in one task: every handler runs before the first render.
  await act(async () => {
    for (let i = 0; i < 4; i++) graph.dispatchEvent(wheelEvent({ ctrlKey: true, deltaY: -120, clientX: 200, clientY: 200 }))
  })
  // 120 px of delta is a factor of exp(0.24) a notch.
  const expected = before * Math.exp(4 * 120 * 0.002)
  expect(phaseWidth(graph) / expected).toBeGreaterThan(0.98)
  expect(phaseWidth(graph) / expected).toBeLessThan(1.02)
})

it('leaves a plain wheel to scroll in the preview and zooms with it in the full window', async () => {
  await page.viewport(1024, 768)
  const { user } = renderEditor()
  const name = 'Flow preview'
  const graph = await screen.findByRole('region', { name })
  await settle()
  const before = phaseWidth(graph)
  const plain = wheelEvent({ deltaY: -120, clientX: 200, clientY: 200 })
  await act(async () => {
    graph.dispatchEvent(plain)
  })
  expect(plain.defaultPrevented).toBe(false)
  expect(phaseWidth(graph)).toBeCloseTo(before)

  await user.click(screen.getByRole('button', { name: 'Full screen' }))
  const dialog = await screen.findByRole('dialog', { name })
  const expanded = within(dialog).getByRole('region', { name })
  const expandedBefore = phaseWidth(expanded)
  const zoom = wheelEvent({ deltaY: -120, clientX: 200, clientY: 200 })
  await act(async () => {
    expanded.dispatchEvent(zoom)
  })
  expect(zoom.defaultPrevented).toBe(true)
  expect(phaseWidth(expanded)).toBeGreaterThan(expandedBefore)
})

it('zooms, pans and opens the phase graph in a viewport-filling dialog', async () => {
  await page.viewport(1024, 768)
  const { user } = renderEditor()
  const name = 'Flow preview'
  const viewport = await screen.findByRole('region', { name })
  await settle()
  const phase = () => within(viewport).getByText(/^phase_00_/).getBoundingClientRect().width
  const initialWidth = phase()
  const zoomIn = screen.getByRole('button', { name: 'Zoom in' })
  const open = screen.getByRole('button', { name: 'Full screen' })
  const panel = viewport.parentElement!
  expect(panel).toContainElement(zoomIn)
  expect(panel).toContainElement(open)
  expect(open.textContent).toBe('')
  expect(open).toHaveAttribute('title', 'Full screen')
  // The preview is as tall as the spec editor beside it.
  const editor = panel.parentElement!.firstElementChild!
  expect(panel.getBoundingClientRect().height).toBe(editor.getBoundingClientRect().height)
  expect(zoomIn.getBoundingClientRect().bottom).toBeLessThanOrEqual(viewport.getBoundingClientRect().top)
  await user.click(zoomIn)
  expect(phase()).toBeGreaterThan(initialWidth)
  await user.click(screen.getByRole('button', { name: 'Zoom out' }))
  expect(phase()).toBeCloseTo(initialWidth)

  viewport.scrollIntoView({ block: 'center' })
  const entry = within(viewport).getByRole('button', { name: /^phase_00_/ })
  const entryBox = entry.getBoundingClientRect()
  const x = Math.floor(entryBox.left + entryBox.width / 2)
  const y = Math.floor(entryBox.top + entryBox.height / 2)
  const session = cdp() as unknown as { send: (method: string, params: object) => Promise<unknown> }
  await act(async () => {
    await session.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', buttons: 1, clickCount: 1 })
    await session.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: x - 8, y, button: 'left', buttons: 1 })
    await session.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: x - 100, y, button: 'left', buttons: 1 })
    await session.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: x - 100, y, button: 'left', clickCount: 1 })
  })
  await waitFor(() => expect(viewport.scrollLeft).toBeGreaterThan(0))
  expect(document.querySelector('mark')).toBeNull()
  await user.click(screen.getByRole('button', { name: 'Reset view' }))
  expect(viewport.scrollLeft).toBe(0)

  await user.click(open)
  const dialog = await screen.findByRole('dialog', { name })
  expect(dialog.getBoundingClientRect().width).toBeGreaterThanOrEqual(document.documentElement.clientWidth)
  expect(dialog.getBoundingClientRect().height).toBe(window.innerHeight)
  await user.click(within(dialog).getByRole('button', { name: /^phase_00_/ }))
  await act(async () => {
    await userEvent.keyboard('{Escape}')
  })
  await waitFor(() => expect(dialog).not.toBeInTheDocument())
  expect(open).toHaveFocus()
  expect(document.querySelector('mark')).toHaveTextContent(/^"phase_00_/)
})

it('zooms the graph on a two-finger touch pinch and never zooms the page', async () => {
  await page.viewport(1024, 768)
  const { user } = renderEditor()
  const session = cdp() as unknown as { send: (method: string, params: object) => Promise<unknown> }
  const name = 'Flow preview'
  const pinch = async (graph: HTMLElement, scaleFactor: number) => {
    await act(async () => {
      graph.scrollIntoView({ block: 'center' })
      await settle()
    })
    const bounds = graph.getBoundingClientRect()
    await act(async () => {
      await session.send('Input.synthesizePinchGesture', {
        x: Math.round(bounds.left + bounds.width / 2),
        y: Math.round(bounds.top + bounds.height / 2),
        scaleFactor,
        gestureSourceType: 'touch',
      })
    })
  }
  const check = async (graph: HTMLElement) => {
    const before = phaseWidth(graph)
    await pinch(graph, 1.5)
    await waitFor(() => expect(phaseWidth(graph)).toBeGreaterThan(before * 1.2))
    expect(window.visualViewport!.scale).toBe(1)
    const zoomed = phaseWidth(graph)
    await pinch(graph, 0.6)
    await waitFor(() => expect(phaseWidth(graph)).toBeLessThan(zoomed * 0.8))
    expect(window.visualViewport!.scale).toBe(1)
  }
  const graph = await screen.findByRole('region', { name })
  await settle()
  expect(getComputedStyle(graph).touchAction).toBe('pan-x pan-y')
  await check(graph)
  await user.click(screen.getByRole('button', { name: 'Full screen' }))
  const dialog = await screen.findByRole('dialog', { name })
  await check(within(dialog).getByRole('region', { name }))
})

it('lets a phase id be selected by a double click and still selects the phase on a single click', async () => {
  await page.viewport(1024, 768)
  renderEditor()
  const graph = await screen.findByRole('region', { name: 'Flow preview' })
  await settle()
  const label = within(graph).getByText(/^phase_00_/)
  const id = label.textContent!
  await act(async () => {
    label.scrollIntoView({ block: 'center' })
    await settle()
  })
  const session = cdp() as unknown as { send: (method: string, params: object) => Promise<unknown> }
  const click = async (clickCount: number) => {
    // The test page sits in a scaled iframe: CDP wants top-level coordinates.
    const frame = window.frameElement!.getBoundingClientRect()
    const factor = frame.width / window.innerWidth
    const box = label.getBoundingClientRect()
    const x = Math.round(frame.left + (box.left + Math.min(20, box.width / 2)) * factor)
    const y = Math.round(frame.top + (box.top + box.height / 2) * factor)
    await act(async () => {
      await session.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', buttons: 1, clickCount })
      await session.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount })
    })
  }
  await click(1)
  await click(2)
  expect(window.getSelection()!.toString().trim()).toBe(id)
  await waitFor(() => expect(document.querySelector('mark')).toHaveTextContent(`"${id}`))
})

function phaseWidth(graph: HTMLElement) {
  return within(graph).getByRole('button', { name: /^phase_00_/ }).getBoundingClientRect().width
}

function clampScroll(value: number, max: number) {
  return Math.max(0, Math.min(value, max))
}

it.each(['button', 'Escape'])('fills the fullscreen canvas and brings back the last view via %s', async (exit) => {
  await page.viewport(1024, 768)
  const spec = hostileSpec(false)
  const nodes = Object.entries(spec.nodes!)
  for (let i = 0; i < 7; i++) {
    nodes[i][1].transitions = [{ on: 'NO_INPUT', target: nodes[i + 1][0] }]
  }
  const { user } = renderEditor({ spec })
  const name = 'Flow preview'
  const inline = await screen.findByRole('region', { name })
  const open = screen.getByRole('button', { name: 'Full screen' })
  if (exit === 'button') await user.click(screen.getByRole('button', { name: 'Zoom in' }))
  inline.scrollTo(180, 400)
  const { scrollLeft, scrollTop, clientWidth, clientHeight } = inline
  const width = phaseWidth(inline)
  const zoomText = within(inline.parentElement!).getByText(/^\d+%$/).textContent
  expect(scrollLeft).toBeGreaterThan(0)
  expect(scrollTop).toBeGreaterThan(0)

  await user.click(open)
  let dialog = await screen.findByRole('dialog', { name })
  const close = within(dialog).getByRole('button', { name: 'Exit full screen' })
  let expanded = within(dialog).getByRole('region', { name })
  expect(close.textContent).toBe('')
  expect(close).toHaveAttribute('title', 'Exit full screen')
  expect(close).toHaveFocus()
  expect(within(dialog).getByText(/^\d+%$/)).toHaveTextContent(zoomText!)
  const dialogBounds = dialog.getBoundingClientRect()
  const viewportBounds = expanded.getBoundingClientRect()
  expect(viewportBounds.left).toBe(dialogBounds.left)
  expect(viewportBounds.right).toBe(dialogBounds.right)
  expect(viewportBounds.bottom).toBe(dialogBounds.bottom)
  expect(expanded.clientWidth).toBeGreaterThan(clientWidth)
  expect(phaseWidth(expanded)).toBeCloseTo(width)

  const left = scrollLeft + (clientWidth - expanded.clientWidth) / 2
  const top = scrollTop + (clientHeight - expanded.clientHeight) / 2
  expect(Math.abs(expanded.scrollLeft - clampScroll(left, expanded.scrollWidth - expanded.clientWidth))).toBeLessThan(2)
  expect(Math.abs(expanded.scrollTop - clampScroll(top, expanded.scrollHeight - expanded.clientHeight))).toBeLessThan(2)

  // The larger viewport clamps the camera at its edge. Opening and immediately
  // closing it should still return to the exact position in the embedded view.
  await user.click(close)
  await waitFor(() => expect(dialog).not.toBeInTheDocument())
  const unchanged = await screen.findByRole('region', { name })
  expect(unchanged.scrollLeft).toBe(scrollLeft)
  expect(unchanged.scrollTop).toBe(scrollTop)
  await user.click(open)
  dialog = await screen.findByRole('dialog', { name })
  expanded = await within(dialog).findByRole('region', { name })

  if (exit === 'button') {
    await user.click(within(dialog).getByRole('button', { name: 'Zoom in' }))
    expect(phaseWidth(expanded)).toBeGreaterThan(width)
  }
  const beforeDrag = expanded.scrollLeft
  const bounds = expanded.getBoundingClientRect()
  const x = Math.round(bounds.left + bounds.width / 2)
  const y = Math.round(bounds.top + bounds.height / 2)
  const session = cdp() as unknown as { send: (method: string, params: object) => Promise<unknown> }
  await act(async () => {
    await session.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', buttons: 1, clickCount: 1 })
    await session.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: x - 160, y: y + 60, button: 'left', buttons: 1 })
    await session.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: x - 160, y: y + 60, button: 'left', clickCount: 1 })
  })
  await waitFor(() => expect(expanded.scrollLeft).toBeGreaterThan(beforeDrag + 100))
  const centerX = expanded.scrollLeft + expanded.clientWidth / 2
  const centerY = expanded.scrollTop + expanded.clientHeight / 2
  const expandedWidth = phaseWidth(expanded)

  if (exit === 'button') await user.click(within(dialog).getByRole('button', { name: 'Exit full screen' }))
  else {
    await act(async () => {
      await userEvent.keyboard('{Escape}')
    })
  }
  await waitFor(() => expect(dialog).not.toBeInTheDocument())
  const restored = await screen.findByRole('region', { name })
  expect(phaseWidth(restored)).toBeCloseTo(expandedWidth)
  expect(Math.abs(restored.scrollLeft - clampScroll(centerX - restored.clientWidth / 2, restored.scrollWidth - restored.clientWidth))).toBeLessThan(2)
  expect(Math.abs(restored.scrollTop - clampScroll(centerY - restored.clientHeight / 2, restored.scrollHeight - restored.clientHeight))).toBeLessThan(2)
  expect(open).toHaveFocus()
})

function transitionSpec(): FlowSpec {
  return {
    id: 'billing_followup',
    specVersion: 'v2',
    initialNode: 'greet',
    global: {
      persona: { en: 'You are the billing assistant.', zh: '你是账单助手。' },
      rules: { en: ['Be brief.'], zh: ['请简短回答。'] },
      closingTarget: 'goodbye',
    },
    nodes: {
      greet: { instruction: 'Greet the caller.', transitions: [{ on: 'NO_INPUT', target: 'verify' }] },
      verify: {
        instruction: 'Confirm the account holder.',
        tools: ['lookup_account'],
        transitions: [{
          tool: 'lookup_account',
          condition: { slot: 'result.active', op: 'EQ', value: true },
          target: 'goodbye',
        }],
      },
      goodbye: { instruction: 'Close the call.', isTerminal: true },
    },
    tools: {
      lookup_account: {
        kind: 'http',
        description: { en: 'Looks up the caller account by customer id.', zh: '按客户编号查询账户。' },
        parameters: {
          properties: { customerId: { type: 'string', description: 'The customer id.' } },
          required: ['customerId'],
        },
        http: {
          method: 'GET',
          path: '/customers/{args.customerId}',
          result: { balance: '$.balance' },
        },
      },
    },
  }
}

function layer(element: Element) {
  return Number.parseInt(getComputedStyle(element).zIndex, 10) || 0
}

it('brings only the clicked condition forward directly from the graph', async () => {
  await page.viewport(1024, 768)
  const { user } = renderEditor({ spec: transitionSpec() })
  const graph = screen
  expect(screen.queryByRole('combobox', { name: 'Transition conditions' })).toBeNull()
  const verify = await graph.findByRole('button', { name: /^verify / })
  const incoming = graph.getByRole('button', { name: 'no input' })
  const outgoing = graph.getByRole('button', { name: /^lookup_account · active/ })
  const unrelated = graph.getByRole('button', { name: 'Closing target' })
  expect(outgoing).toHaveTextContent(/^active = true$/)
  const idleLayer = layer(unrelated)

  await user.click(verify)
  expect(verify).toHaveAttribute('aria-pressed', 'true')
  expect(layer(incoming)).toBe(idleLayer)
  expect(layer(outgoing)).toBe(idleLayer)
  expect(getComputedStyle(incoming.firstElementChild!).opacity).toBe('1')
  expect(Number(getComputedStyle(unrelated.firstElementChild!).opacity)).toBeLessThan(0.4)
  expect(getComputedStyle(outgoing.firstElementChild!).opacity).toBe('1')
  const inboundPath = incoming.parentElement!.querySelector('path[marker-end="url(#phase-arrow-incoming)"]')!
  const outboundPath = outgoing.parentElement!.querySelector('path[marker-end="url(#phase-arrow-selected)"]')!
  expect(inboundPath).toBeTruthy()
  expect(outboundPath).toBeTruthy()
  expect(getComputedStyle(inboundPath).stroke).not.toBe(getComputedStyle(outboundPath).stroke)
  await user.click(verify)
  expect(verify).toHaveAttribute('aria-pressed', 'false')
  expect(getComputedStyle(incoming.firstElementChild!).opacity).toBe('1')
  await user.click(verify)

  await user.click(incoming)
  expect(incoming).toHaveAttribute('aria-pressed', 'true')
  expect(layer(incoming)).toBeGreaterThan(idleLayer)
  expect(layer(incoming)).toBeGreaterThan(layer(verify))
  expect(layer(outgoing)).toBe(idleLayer)
  expect(layer(unrelated)).toBe(idleLayer)

  const paths = [...incoming.parentElement!.querySelectorAll<SVGPathElement>('path[marker-end]')]
  expect(paths).toHaveLength(3)
  expect(incoming.parentElement!.querySelector('path[marker-end="url(#phase-arrow-incoming)"]')).toBeNull()
  const pathLayers = paths.map((path) => layer(path.ownerSVGElement!)).toSorted((a, b) => a - b)
  expect(pathLayers[0]).toBe(pathLayers[1])
  expect(pathLayers[2]).toBeGreaterThan(pathLayers[1])
  expect(pathLayers[2]).toBeLessThan(idleLayer)

  await user.click(outgoing)
  expect(incoming).toHaveAttribute('aria-pressed', 'false')
  expect(outgoing).toHaveAttribute('aria-pressed', 'true')
  expect(layer(outgoing)).toBeGreaterThan(layer(incoming))
  expect(screen.queryByRole('status', { name: 'Selected condition' })).toBeNull()

  await user.click(outgoing)
  expect(outgoing).toHaveAttribute('aria-pressed', 'false')
  expect(verify).toHaveAttribute('aria-pressed', 'false')
  expect(document.querySelector('path[marker-end="url(#phase-arrow-selected)"]')).toBeNull()
  expect(document.querySelector('pre mark')).toBeNull()
})

it('highlights just the selected transition in the JSON editor', async () => {
  await page.viewport(1024, 768)
  const spec = transitionSpec()
  const rules = spec.nodes!.verify.transitions!
  rules.push({ ...rules[0]!, target: 'verify' })
  const { user, container } = renderEditor({ spec })
  const graph = screen
  const marked = () => container.querySelector('pre mark')
  const [first, second] = await graph.findAllByRole('button', { name: 'lookup_account · active = true' })
  await user.click(first!)
  expect(JSON.parse(marked()?.textContent ?? 'null')).toEqual(rules[0])
  second!.focus()
  await user.keyboard('{Enter}')
  expect(JSON.parse(marked()?.textContent ?? 'null')).toEqual(rules[1])
  await user.click(graph.getByRole('button', { name: 'Closing target' }))
  expect(marked()).toHaveTextContent('"closingTarget": "goodbye"')
  await user.click(graph.getByRole('button', { name: 'Closing target' }))
  expect(marked()).toBeNull()
  await user.click(graph.getByRole('button', { name: /^verify / }))
  expect(marked()).toHaveTextContent(/^"verify":/)
})
