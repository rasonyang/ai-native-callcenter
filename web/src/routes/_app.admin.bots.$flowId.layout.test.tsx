import { act, screen, waitFor, within } from '@testing-library/react'
import { cdp, page, userEvent } from '@vitest/browser/context'
import { describe, expect, it } from 'vitest'

import { globalEntries, locateTransition, type FlowDetail, type FlowRevisionDetail, type FlowSpec } from '@/lib/flows'
import i18n from '@/lib/i18n'
import { renderApp } from '@/test/app'
import {
  asciiRun, chineseRun, digits, longUrl, maxLengthOf, mixedNote, nestedJson, words,
} from '@/test/hostile'
import { expectLayout, LANGUAGES, layoutTest, restoreLanguage, settle } from '@/test/layout'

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
 * separate screen below: keeping it out of the others lets them guard what
 * they are about (the opened spec, the other tabs).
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
  // description.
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

const bundledFlows = Object.values(import.meta.glob<FlowSpec>('../../../internal/seed/flows/*.json', {
  eager: true, import: 'default',
}))

const overlaps = (a: DOMRect, b: DOMRect) =>
  a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom
const contains = (rect: DOMRect, { x, y }: DOMPoint) =>
  x > rect.left && x < rect.right && y > rect.top && y < rect.bottom
const formatRect = (r: DOMRect) => [r.x, r.y, r.width, r.height].map(Math.round).join(', ')

function labelLayout(graph: HTMLElement) {
  const cards = [...graph.querySelectorAll('[data-flow-phase]')].map((node) => node.getBoundingClientRect())
  const labels = [...graph.querySelectorAll<HTMLButtonElement>('[data-flow-label]')]
  const rectangles = labels.map((node) => node.getBoundingClientRect())
  const routes = [...graph.querySelectorAll<SVGPathElement>('[data-flow-route]')]
  const paths = new Map(routes.map((route) => {
    const length = route.getTotalLength()
    const matrix = route.getScreenCTM()!
    const points = Array.from({ length: Math.ceil(length) + 1 }, (_, step) => route
      .getPointAtLength(Math.min(step, length)).matrixTransform(matrix))
    return [route.dataset.flowRoute, points]
  }))
  expect(labels.length).toBeGreaterThan(0)
  expect(labels).toHaveLength(routes.length)

  return labels.map((label, index) => {
    const rect = rectangles[index]
    const key = label.dataset.flowLabel
    const name = label.textContent
    const conflict = rectangles.findIndex((other, j) => j > index && overlaps(rect, other))
    const card = cards.find((bounds) => overlaps(rect, bounds))
    if (card) throw new Error(`${name} (${formatRect(rect)}) overlaps a phase (${formatRect(card)})`)
    if (conflict >= 0) {
      throw new Error(`${name} (${formatRect(rect)}) overlaps ${labels[conflict].textContent} (${formatRect(rectangles[conflict])})`)
    }
    for (const [route, points] of paths) {
      if (route !== key) expect(points.some((point) => contains(rect, point)), `${name} overlaps route ${route}`).toBe(false)
    }
    const leader = graph.querySelector<SVGLineElement>(`[data-label-leader="${key}"] line`)
    if (!leader) expect(paths.get(key)?.some((point) => contains(rect, point)), `${name} is detached`).toBe(true)
    return {
      name,
      position: [label.style.left, label.style.top],
      leader: leader && ['x1', 'y1', 'x2', 'y2'].map((attr) => leader.getAttribute(attr)),
      leaderLength: leader?.getTotalLength() ?? 0,
    }
  })
}

describe('condition labels in the bundled flows', () => {
  for (const spec of bundledFlows) {
    it.each(LANGUAGES)(`${spec.id} keeps labels clear and stable while zooming (%s)`, async (lang) => {
      await page.viewport(1280, 800)
      await i18n.changeLanguage(lang)
      const { user } = renderEditor({ spec })
      const graph = await screen.findByRole('region', { name: i18n.t('bots.graph.label') })
      const zoomIn = screen.getByRole('button', { name: i18n.t('bots.graph.zoomIn') })
      const zoomOut = screen.getByRole('button', { name: i18n.t('bots.graph.zoomOut') })
      await settle()
      const before = labelLayout(graph)
      if (spec.id === 'novanet_support' || spec.id === 'campaign_lead_followup') {
        const name = spec.id === 'novanet_support' ? /hangup · ok = 1/ : i18n.t('bots.closingTarget')
        const target = before.find((label) => typeof name === 'string' ? label.name === name : name.test(label.name ?? ''))
        expect(target?.leaderLength, `${name} should stay near its route`).toBeLessThan(120)
      }
      const phase = graph.querySelector('[data-flow-phase]')!
      const width = phase.getBoundingClientRect().width
      for (const [button, steps] of [[zoomOut, 2], [zoomIn, 7]] as const) {
        for (let step = 0; step < steps; step++) {
          // eslint-disable-next-line no-await-in-loop -- Each click changes the scale for the next.
          await user.click(button)
          // eslint-disable-next-line no-await-in-loop -- Check the positions at every settled scale.
          await settle()
          expect(labelLayout(graph)).toEqual(before)
        }
      }
      expect(phase.getBoundingClientRect().width).toBeGreaterThan(width)
    })
  }

  it('fades a dotted leader with its route when a different rule is selected', async () => {
    const spec = bundledFlows.find((flow) => flow.id === 'plan_change')!
    await i18n.changeLanguage('en')
    const { user } = renderEditor({ spec })
    const graph = await screen.findByRole('region', { name: 'Flow preview' })
    await settle()
    const leader = graph.querySelector<SVGGElement>('[data-label-leader]')!
    const index = leader.dataset.labelLeader
    const route = graph.querySelector(`[data-flow-route="${index}"]`)!
    const other = graph.querySelector<HTMLButtonElement>(`[data-flow-label]:not([data-flow-label="${index}"])`)!
    expect(leader).not.toHaveAttribute('opacity')
    await user.click(other)
    expect(other).toHaveAttribute('aria-pressed', 'true')
    expect(route).toHaveAttribute('opacity', '0.23')
    expect(leader).toHaveAttribute('opacity', '0.23')
    await user.click(other)
    expect(leader).not.toHaveAttribute('opacity')
  })
})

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

// A fictional returns flow, long enough that its later rules are below the
// editor's first screen.
const OPEN_RULE = { tool: 'check_eligibility', condition: { slot: 'result.eligible', op: 'EQ', value: '1' }, target: 'refund' }
const CLOSED_RULE = { tool: 'check_eligibility', condition: { slot: 'result.eligible', op: 'EQ', value: '0' }, target: 'handoff' }
const GLOBAL_RULE = { tool: 'escalate', target: 'handoff' }

const lines = (what: string) => ({
  en: `${what} Keep it short, confirm the order number and never promise a date. Ask one question at a time.`,
  zh: `${what} 请简短回答，确认订单号，不要承诺日期，一次只问一个问题。`,
})

function returnsSpec(): FlowSpec {
  const filler = (name: string, next: string): NonNullable<FlowSpec['nodes']>[string] => ({
    instruction: lines(`Handle the ${name} step.`),
    announce: lines(`One moment for the ${name} step.`),
    tools: ['find_order'],
    transitions: [{ on: 'NO_INPUT', target: next }],
  })
  return {
    id: 'parcel_returns',
    specVersion: 'v2',
    initialNode: 'intake',
    global: {
      persona: { en: 'You are the returns assistant.', zh: '你是退货助手。' },
      rules: { en: ['Be brief.'], zh: ['请简短回答。'] },
      transitions: [GLOBAL_RULE],
      fallbackTarget: 'handoff',
      closingTarget: 'farewell',
    },
    nodes: {
      intake: filler('intake', 'identify'),
      identify: filler('identify', 'collect'),
      collect: filler('collect', 'decide'),
      decide: {
        instruction: lines('Decide whether the parcel can be returned.'),
        tools: ['check_eligibility'],
        transitions: [OPEN_RULE, CLOSED_RULE],
      },
      refund: filler('refund', 'farewell'),
      handoff: filler('handoff', 'farewell'),
      farewell: { instruction: 'Close the call.', isTerminal: true },
    },
    tools: {
      find_order: {
        kind: 'http',
        description: { en: 'Finds an order.', zh: '查询订单。' },
        parameters: { properties: { orderNo: { type: 'string', description: 'The order number.' } }, required: ['orderNo'] },
        http: { method: 'GET', path: '/orders/{args.orderNo}', result: { found: '$.found' } },
      },
    },
  }
}

const LINE = 20
const PAD_TOP = 12

// Real clicks (Playwright checks that the target is what is on top at the
// point it clicks), wrapped in act like the CDP input above.
const real = (action: () => Promise<void>) => act(async () => {
  await action()
})
const graph = () => screen.getByRole('region', { name: 'Flow preview' })
const label = (name: string | RegExp) => within(graph()).getByRole('button', { name })
const phase = (id: string) => within(graph()).getByRole('button', { name: new RegExp(`^${id}\\b`) })
const editor = () => screen.getByRole('textbox', { name: i18n.t('bots.specEditor') }) as HTMLTextAreaElement
const pause = (ms: number) => act(async () => { await new Promise((resolve) => setTimeout(resolve, ms)) })
const marked = () => document.querySelector('pre mark')
const markedRule = () => JSON.parse(marked()?.textContent ?? 'null')
const lineOf = (offset: number) => editor().value.slice(0, offset).split('\n').length
/** Whether the first line of the highlighted text is inside the editor's visible band. */
const isInView = (line: number) => {
  const top = PAD_TOP + (line - 1) * LINE
  const area = editor()
  return top >= area.scrollTop && top + LINE <= area.scrollTop + area.clientHeight
}

describe('bot editor, a connector reveals its rule in the JSON editor', () => {
  const start = async (spec: FlowSpec = returnsSpec()) => {
    await page.viewport(1024, 768)
    renderEditor({ spec })
    await screen.findByRole('region', { name: 'Flow preview' })
    await act(async () => {
      await settle()
    })
    await pause(300)
  }
  /** A real click inside the editor on `line` (1-based), well to the right of the indent. */
  const clickLine = (line: number) => real(() => userEvent.click(editor(), {
    position: { x: editor().clientWidth - 30, y: PAD_TOP + (line - 1) * LINE + LINE / 2 - editor().scrollTop },
  }))
  const openRule = () => label(/^check_eligibility · eligible = 1$/)

  it('shows the tool and the condition on a connector, so the two branches out of a phase differ', async () => {
    await start()
    expect(openRule()).toBeVisible()
    expect(label(/^check_eligibility · eligible = 0$/)).toBeVisible()
    expect(label('Any phase · escalate')).toBeVisible()
  })

  it('reveals exactly the rule of a clicked label and clears on a second click', async () => {
    await start()
    await real(() => userEvent.click(openRule()))
    expect(markedRule()).toEqual(OPEN_RULE)
    await real(() => userEvent.click(label(/^check_eligibility · eligible = 0$/)))
    expect(markedRule()).toEqual(CLOSED_RULE)
    await real(() => userEvent.click(label(/^check_eligibility · eligible = 0$/)))
    expect(marked()).toBeNull()
  })

  it('reveals the rule of a clicked arrow line, not only of its label', async () => {
    await start()
    // A curved arrow, a third of the way along (the label sits at its middle),
    // clicked with the mouse at the screen position of that point.
    const hit = [...graph().querySelectorAll<SVGPathElement>('path.cursor-pointer')].find((path) => {
      const box = path.getBBox()
      return box.width > 20 && box.height > 20
    })!
    await act(async () => {
      hit.scrollIntoView({ block: 'center' })
      await settle()
    })
    const box = hit.getBBox()
    const rect = hit.getBoundingClientRect()
    const point = hit.getPointAtLength(hit.getTotalLength() / 3)
    // The test page sits in a scaled iframe: CDP wants top-level coordinates.
    const frame = window.frameElement!.getBoundingClientRect()
    const factor = frame.width / window.innerWidth
    const x = Math.round(frame.left + (rect.left + (point.x - box.x) * (rect.width / box.width)) * factor)
    const y = Math.round(frame.top + (rect.top + (point.y - box.y) * (rect.height / box.height)) * factor)
    const session = cdp() as unknown as { send: (method: string, params: object) => Promise<unknown> }
    await act(async () => {
      await session.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', buttons: 1, clickCount: 1 })
      await session.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount: 1 })
    })
    expect(marked()).not.toBeNull()
    expect(within(graph()).getAllByRole('button', { pressed: true })).toHaveLength(1)
  })

  it('reveals a global rule and the fallback and closing targets', async () => {
    await start()
    await real(() => userEvent.click(label('Any phase · escalate')))
    expect(markedRule()).toEqual(GLOBAL_RULE)
    await real(() => userEvent.click(label('Fallback phase')))
    expect(marked()).toHaveTextContent('"fallbackTarget": "handoff"')
    await real(() => userEvent.click(label('Closing target')))
    expect(marked()).toHaveTextContent('"closingTarget": "farewell"')
  })

  it('scrolls the revealed rule into view', async () => {
    await start()
    const [begin] = locateTransition(editor().value, ['nodes', 'decide', 'transitions', 0])!
    expect(lineOf(begin)).toBeGreaterThan(40)
    expect(editor().scrollTop).toBe(0)
    await real(() => userEvent.click(openRule()))
    expect(isInView(lineOf(begin))).toBe(true)
    expect(editor().scrollTop).toBeGreaterThan(0)
  })

  it('keeps the rule selected, and in view, when the caret is placed inside it', async () => {
    await start()
    await real(() => userEvent.click(openRule()))
    const before = { scrollTop: editor().scrollTop, text: marked()!.textContent }
    const [begin, end] = locateTransition(editor().value, ['nodes', 'decide', 'transitions', 0])!
    const line = lineOf(begin) + 2 // the condition, inside the object
    expect(isInView(line)).toBe(true)
    await clickLine(line)
    expect(editor().selectionStart).toBeGreaterThan(begin)
    expect(editor().selectionStart).toBeLessThan(end)
    expect(marked()?.textContent).toBe(before.text)
    expect(editor().scrollTop).toBe(before.scrollTop)
    expect(openRule()).toHaveAttribute('aria-pressed', 'true')
    expect(isInView(line)).toBe(true)
  })

  it('selects the phase around a caret placed outside the rule', async () => {
    await start()
    await real(() => userEvent.click(openRule()))
    const [begin] = locateTransition(editor().value, ['nodes', 'decide', 'transitions', 0])!
    // `"transitions": [`, the line above the rule, is in view and in the phase.
    await clickLine(lineOf(begin) - 1)
    await waitFor(() => expect(marked()?.textContent).toMatch(/^"decide":/))
    expect(openRule()).toHaveAttribute('aria-pressed', 'false')
  })

  it('clears the selection on an edit and does not move the editor', async () => {
    await start()
    await real(() => userEvent.click(openRule()))
    const [begin] = locateTransition(editor().value, ['nodes', 'decide', 'transitions', 0])!
    await clickLine(lineOf(begin) + 2)
    const scrollTop = editor().scrollTop
    await real(() => userEvent.keyboard(' '))
    await waitFor(() => expect(marked()).toBeNull())
    await pause(400)
    expect(marked()).toBeNull()
    expect(editor().scrollTop).toBe(scrollTop)
    expect(openRule()).toHaveAttribute('aria-pressed', 'false')
  })

  it('does nothing harmful on a click while the text is not valid JSON', async () => {
    await start()
    await real(() => userEvent.fill(editor(), '{"nodes": {'))
    await pause(400)
    const labels = within(graph()).getAllByRole('button').length
    await real(() => userEvent.click(openRule()))
    expect(marked()).toBeNull()
    expect(within(graph()).getAllByRole('button')).toHaveLength(labels)
    expect(editor().value).toBe('{"nodes": {')
  })

  it('finds the rule in text that was reformatted by hand', async () => {
    await start()
    await real(() => userEvent.fill(editor(), JSON.stringify(returnsSpec())))
    await pause(400)
    await real(() => userEvent.click(openRule()))
    await waitFor(() => expect(markedRule()).toEqual(OPEN_RULE))
  })

  it('selects a phase on a click just inside its bottom edge, not a transition', async () => {
    await start()
    const box = phase('identify').getBoundingClientRect()
    await real(() => userEvent.click(phase('identify'), { position: { x: box.width / 2, y: box.height - 4 } }))
    expect(marked()).toHaveTextContent(/^"identify":/)
    await real(() => userEvent.click(phase('identify')))
    expect(marked()).toHaveTextContent(/^"identify":/)
  })

  it('draws the arrows of a selected phase under the phase boxes, over the others', async () => {
    await start()
    await real(() => userEvent.click(phase('decide')))
    const svgs = [...graph().querySelectorAll('svg')].filter((svg) => svg.parentElement?.classList.contains('relative'))
    expect(svgs).toHaveLength(2)
    const box = phase('decide')
    expect(svgs[0].compareDocumentPosition(svgs[1]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(svgs[1].compareDocumentPosition(box) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    for (const element of [svgs[0], svgs[1], box]) expect(getComputedStyle(element).zIndex).toBe('auto')
    // Incoming and outgoing arrows are emphasised; the words of the rest stay readable.
    expect(svgs[1].querySelectorAll('path[marker-end]')).toHaveLength(3)
    expect(getComputedStyle(label('Closing target')).opacity).toBe('1')
  })

  it('reaches a phase before any label when Tab leaves the editor', async () => {
    await start()
    editor().focus()
    // Twenty Tab presses cover everything before the graph and its first stop.
    const stops: string[] = []
    const press = async (left: number): Promise<void> => {
      if (left === 0) return
      await real(() => userEvent.tab())
      const active = document.activeElement as HTMLElement
      if (graph().contains(active) && active !== graph()) stops.push(active.textContent ?? '')
      if (stops.length === 0) await press(left - 1)
    }
    await press(25)
    const reached = stops
    expect(reached[0]).toMatch(/^intake/)
  })

  it('reveals a rule on Enter and Space from the keyboard', async () => {
    await start()
    openRule().focus()
    await real(() => userEvent.keyboard('{Enter}'))
    expect(markedRule()).toEqual(OPEN_RULE)
    await real(() => userEvent.keyboard(' '))
    expect(marked()).toBeNull()
  })

  it('selects a connector inside the full window too', async () => {
    await start()
    await real(() => userEvent.click(screen.getByRole('button', { name: 'Full screen' })))
    const dialog = await screen.findByRole('dialog', { name: 'Flow preview' })
    await real(() => userEvent.click(within(dialog).getByRole('button', { name: /^check_eligibility · eligible = 0$/ })))
    expect(markedRule()).toEqual(CLOSED_RULE)
  })
})

const previewRule = (target: string, value: string) => ({
  target, tool: 'check_status', on: 'TOOL_RESULT',
  condition: { slot: 'result.decision', op: 'EQ', value },
})

function crowdedPreview(): FlowSpec {
  const sources = Array.from({ length: 6 }, (_, i) => 'source_' + i)
  return {
    id: 'crowded_preview', specVersion: 'v2', initialNode: 'start',
    global: {
      transitions: ['cancel', 'transfer', 'finish'].map((value) => previewRule('end', value)),
      fallbackTarget: 'end', closingTarget: 'end',
    },
    nodes: {
      start: { transitions: sources.map((id) => previewRule(id, id)) },
      ...Object.fromEntries(sources.map((id, i) => [id, { transitions: [
        previewRule('end', 'CONFIRMED'),
        ...(i === 0 ? [previewRule('end', 'DECLINED')] : []),
        ...(i === 1 ? [previewRule('start', 'TRY_AGAIN')] : []),
        ...(i === 2 ? [previewRule(id, 'NO_ANSWER')] : []),
      ] }])),
      end: { isTerminal: true },
    },
  }
}

const aligned = new Set([
  'greet/remind', 'remind/promised', 'welcome/manage', 'manage/done_confirm',
  'greet/finish_advisor', 'welcome/repair_report', 'repair_report/repair_report_multi',
  'identity/confirm', 'confirm/submitted',
])

function trace(path: SVGGeometryElement) {
  const length = path.getTotalLength()
  return Array.from({ length: Math.ceil(length) + 1 }, (_, i) => path.getPointAtLength(Math.min(i, length)))
}

// At one-pixel intervals a crossing puts a pair of samples within one
// pixel, even if the crossing falls in a gap of a dashed global arrow.
function nearPath(points: DOMPoint[]) {
  const rows = new Map<number, number[]>()
  for (const [index, point] of points.entries()) {
    const y = Math.floor(point.y)
    if (!rows.has(y)) rows.set(y, [])
    rows.get(y)!.push(index)
  }
  return (p: DOMPoint, next?: DOMPoint) => {
    const y = Math.floor(p.y)
    for (let row = y - 1; row <= y + 1; row++) {
      for (const i of rows.get(row) ?? []) {
        const q = points[i]!
        if (Math.hypot(p.x - q.x, p.y - q.y) > 1) continue
        if (!next) return true
        // A shallow crossing can keep samples close for many pixels. Only
        // count a shared segment when both ends lie on the same line.
        const end = points[i + 1]
        if (!end) continue
        const dx = next.x - p.x
        const dy = next.y - p.y
        const onLine = (r: DOMPoint) => Math.abs(dx * (r.y - p.y) - dy * (r.x - p.x)) < 0.001
        if (onLine(q) && onLine(end)) return true
      }
    }
    return false
  }
}

function planWithReturn(target: string) {
  const spec = structuredClone(bundledFlows.find((flow) => flow.id === 'plan_change')!)
  spec.id += '_return_' + target
  spec.nodes!.confirm!.transitions!.push(previewRule(target, 'RETRY'))
  return spec
}

function returnFlow(id: string, initialNode: string, links: Record<string, string[]>): FlowSpec {
  return {
    id, initialNode, specVersion: 'v2',
    nodes: Object.fromEntries(Object.entries(links).map(([from, targets]) => [from, {
      transitions: targets.map((target) => previewRule(target, 'RETRY_' + target)),
    }])),
  }
}

function sharedEntryFlow(kind: 'return' | 'loop' | 'initial', count: number) {
  const spec = returnFlow(`shared_${kind}_${count}`, 'a', kind === 'return'
    ? { a: ['b'], b: ['c'], c: ['b'] }
    : kind === 'loop' ? { a: ['b'], b: ['b'] } : { a: ['b'], b: ['a'] })
  const target = kind === 'initial' ? 'a' : 'b'
  spec.global = { transitions: Array.from({ length: count }, (_, i) => previewRule(target, 'GLOBAL_' + i)) }
  return spec
}

function detourChain(count: number) {
  const links: Record<string, string[]> = {}
  for (let i = 0; i < count; i++) {
    links['p' + i] = [i === count - 1 ? 'end' : 'p' + (i + 1)]
    if (i % 2 === 0) links['p' + i]!.push(i === 0 ? 'end' : 'p' + (i - 1))
    if (i > 0 && i % 2 === 0) links['p' + i]!.push('end')
  }
  links.end = []
  const spec = returnFlow('detour_chain_' + count, 'p0', links)
  spec.global = { transitions: [previewRule('end', 'GLOBAL_END')], fallbackTarget: 'end' }
  return spec
}

// p0 leads to p1, p1 to p2, and so on, and `returning` phases also go back to p0.
function returnChain(id: string, count: number, returning: number, isReturnFirst = false) {
  const links: Record<string, string[]> = {}
  for (let i = 0; i < count; i++) {
    const forward = i < count - 1 ? ['p' + (i + 1)] : []
    const back = i > 0 && i <= returning ? ['p0'] : []
    links['p' + i] = isReturnFirst ? [...back, ...forward] : [...forward, ...back]
  }
  return returnFlow(id, 'p0', links)
}

// Five topics, each with a confirm phase. The first `loops` of both also repeat.
function topicMenu(loops: number) {
  const topics = [1, 2, 3, 4, 5]
  return returnFlow('topic_menu_' + loops, 'menu', {
    menu: topics.map((i) => 't' + i),
    ...Object.fromEntries(topics.map((i) => ['t' + i, ['c' + i, 'menu', ...(i <= loops ? ['t' + i] : [])]])),
    ...Object.fromEntries(topics.map((i) => ['c' + i, ['done', ...(i <= loops ? ['c' + i] : [])]])),
    done: topics.map((i) => 'c' + i),
  })
}

// Read every straight leg exactly, including L commands following a curve.
// Curves still advance the cursor so their final straight leg is not skipped.
function straightRuns(route: SVGPathElement) {
  const runs: { axis: 'x' | 'y'; lane: number; start: number; end: number }[] = []
  let x = 0
  let y = 0
  for (const match of route.getAttribute('d')!.matchAll(/([MLC])([^MLC]*)/g)) {
    const values = match[2]!.match(/-?\d+(?:\.\d+)?/g)!.map(Number)
    const nextX = values.at(-2)!
    const nextY = values.at(-1)!
    if (match[1] === 'L') {
      if (nextX === x) runs.push({ axis: 'x', lane: x, start: Math.min(y, nextY), end: Math.max(y, nextY) })
      if (nextY === y) runs.push({ axis: 'y', lane: y, start: Math.min(x, nextX), end: Math.max(x, nextX) })
    }
    x = nextX
    y = nextY
  }
  return runs
}

describe('preview connectors', () => {
  it('reads both axes and the straight leg following a curve', () => {
    const path = document.createElementNS('http://www.w3.org/2000/svg', 'path')
    path.setAttribute('d', 'M 10 20 L 10 100 L 110 100 C 120 100, 130 110, 130 120 L 130 200')
    expect(straightRuns(path)).toEqual([
      { axis: 'x', lane: 10, start: 20, end: 100 },
      { axis: 'y', lane: 100, start: 10, end: 110 },
      { axis: 'x', lane: 130, start: 120, end: 200 },
    ])
  })

  const cycle = { verify: ['confirm'], confirm: ['verify'] }
  const examples = [
    crowdedPreview(), planWithReturn('verify'), planWithReturn('identity'),
    returnFlow('cross_column_cycle', 's', { s: ['a', 'b'], a: ['b'], b: ['a'] }),
    returnFlow('returns', 'start', {
      start: ['ask'], ask: ['confirm', 'start'], confirm: ['done', 'start', 'ask'], done: ['start'],
    }),
    returnFlow('last_loop', 'start', { start: ['a', 'b'], a: ['b'], b: ['b'] }),
    returnFlow('empty_initial', '', cycle), returnFlow('unknown_initial', 'missing', cycle),
  ]
  const sharedEntries = [
    ...[1, 2, 3].map((n) => sharedEntryFlow('return', n)), sharedEntryFlow('loop', 2),
    ...[1, 2].map((n) => sharedEntryFlow('initial', n)),
  ]
  const chains = [4, 6, 10].map(detourChain)
  // Every connector of these can be drawn without a crossing (#1175).
  const nested = [
    returnChain('returns_2', 3, 2), returnFlow('loop_and_return', 'a', { a: ['b', 'a'], b: ['a'] }),
    returnChain('returns_4_of_6', 6, 4),
    ...[11, 12, 16, 20].map((n) => returnChain('returns_' + n, n + 1, n)),
    returnChain('returns_left_26', 27, 26, true),
    returnFlow('same_pair_twice', 'a', { a: ['b'], b: ['c', 'a', 'a'], c: [] }),
    returnFlow('unreached_returns', 'a', { a: [], b: ['a'], c: ['a'] }),
    returnFlow('two_rows_to_one_phase', 'a', { a: ['b', 'c'], b: ['d'], d: ['e', 'c'], e: ['c'], c: [] }),
    returnFlow('unreached_loop', 'a', { a: ['a'], b: ['c', 'a'], c: [] }),
    returnFlow('lowered_loop', 'a', { a: ['c', 'b'], b: ['c'], c: ['d'], d: ['d'] }),
    returnFlow('lowered_arrivals', 'p0', { p0: ['p3', 'p1'], p1: ['p3', 'p2'], p2: ['p3'], p3: ['p4'], p4: [] }),
  ]
  const crowded = [topicMenu(5), topicMenu(4), returnFlow('exits_both_ways', 'p0', {
    p0: ['p4', 'p1'], p1: ['p2', 'p0'], p2: ['p3', 'p4', 'p5'], p3: ['p4', 'p3'], p4: ['p5'], p5: ['p5'],
  })]
  for (const spec of [...bundledFlows, ...examples, ...sharedEntries, ...chains, ...nested, ...crowded]) {
    it.each(LANGUAGES)(`${spec.id} routes around cards (%s)`, async (lang) => {
      await page.viewport(1280, 800)
      await i18n.changeLanguage(lang)
      renderEditor({ spec })
      const preview = await screen.findByRole('region', { name: i18n.t('bots.graph.label') })
      await settle()
      const cards = new Map([...preview.querySelectorAll<HTMLElement>('[data-flow-phase]')].map((el) =>
        [el.dataset.flowPhase!, new DOMRect(el.offsetLeft, el.offsetTop, el.offsetWidth, el.offsetHeight)]))
      const edges = [
        ...Object.entries(spec.nodes!).flatMap(([from, node]) => (node.transitions ?? [])
          .filter((rule) => rule.target && cards.has(rule.target)).map((rule) => ({ from, to: rule.target! }))),
        ...globalEntries(spec).map(({ to }) => ({ from: '', to })),
      ]
      const routes = [...preview.querySelectorAll<SVGPathElement>('[data-flow-route]')]
      expect(routes).toHaveLength(edges.length)
      for (let i = 0; i < routes.length; i++) {
        for (let j = i + 1; j < routes.length; j++) {
          for (const a of straightRuns(routes[i]!)) {
            for (const b of straightRuns(routes[j]!)) {
              if (a.axis === b.axis && Math.min(a.end, b.end) - Math.max(a.start, b.start) > 50) {
                expect.soft(Math.abs(a.lane - b.lane), `routes ${i}/${j} parallel lanes`).toBeGreaterThanOrEqual(6)
              }
            }
          }
        }
      }
      const paths = routes.map(trace)
      const near = paths.map(nearPath)
      if (spec.id === 'cross_column_cycle') {
        const crossings = paths.reduce((count, points, i) => count + near.slice(i + 1)
          .filter((touches) => points.some((p) => touches(p))).length, 0)
        expect(crossings, 'cross-column cycle must not add crossings over the base').toBeLessThanOrEqual(1)
      }
      const board = routes[0]!.ownerSVGElement!
      const width = board.width.baseVal.value
      const height = board.height.baseVal.value
      const ends = new Set<string>()
      for (const route of routes) {
        const key = route.dataset.flowRoute!
        const { from, to } = edges[Number(key)]
        const name = from + '/' + to
        const points = paths[Number(key)]!
        expect.soft(points.every((p) => p.x >= 0 && p.x <= width && p.y >= 0 && p.y <= height),
          name + ' inside board').toBe(true)
        for (let i = Number(key) + 1; i < paths.length; i++) {
          const touches = near[i]!
          const shared = points.some((p, j) => j + 1 < points.length && touches(p, points[j + 1]))
          expect.soft(shared, name + ' shares a run with ' + i).toBe(false)
          if ([...bundledFlows, ...sharedEntries, ...nested].includes(spec)) {
            expect.soft(points.some((p) => touches(p)), name + ' crosses route ' + i).toBe(false)
          }
        }
        const end = points.at(-1)!
        const target = cards.get(to)!
        expect.soft(end.x, name).toBeGreaterThan(target.left)
        expect.soft(end.x, name).toBeLessThan(target.right)
        expect.soft(Math.abs(end.y - target.top), name).toBeLessThanOrEqual(1.1)
        ends.add(end.x.toFixed(2) + ',' + end.y.toFixed(2))
        for (const [id, rect] of cards) {
          expect.soft(points.some((p) => contains(rect, p)), name + ' behind ' + id).toBe(false)
        }
        if (bundledFlows.includes(spec) && aligned.has(name)) {
          expect.soft(route.getAttribute('d'), name).toMatch(/^M (\S+) \S+ L \1 \S+$/)
        }
        const leader = preview.querySelector<SVGLineElement>(`[data-label-leader="${key}"] line`)
        if (!leader) continue
        const anchor = leader.getPointAtLength(0)
        expect.soft(points.some((p) => Math.hypot(p.x - anchor.x, p.y - anchor.y) < 1), name).toBe(true)
        if (spec.id === 'novanet_support' || spec.id === 'campaign_lead_followup') {
          expect.soft(leader.getTotalLength(), name).toBeLessThan(120)
          const line = trace(leader)
          for (const [i, touches] of near.entries()) {
            if (i !== Number(key)) expect.soft(line.some((p) => touches(p)), name + ' leader crosses ' + i).toBe(false)
          }
        }
      }
      expect(ends.size).toBe(edges.length)
      labelLayout(preview)
    })
  }

  it.each(LANGUAGES)('updates the ten-phase preview while editing JSON (%s)', async (lang) => {
    await i18n.changeLanguage(lang)
    const spec = detourChain(10)
    renderEditor({ spec })
    await screen.findByRole('region', { name: i18n.t('bots.graph.label') })
    await settle()
    spec.nodes!.p0!.transitions![0]!.condition!.value = 'EDITED_DECISION'
    await real(() => userEvent.fill(editor(), JSON.stringify(spec, null, 2)))
    await waitFor(() => expect(screen.getByRole('button', { name: /EDITED_DECISION/ })).toBeVisible())
    expect(JSON.parse(editor().value)).toEqual(spec)
  })

  it('highlights the selected leader with its arrow', async () => {
    await i18n.changeLanguage('en')
    const { user } = renderEditor({ spec: bundledFlows.find((flow) => flow.id === 'plan_change')! })
    const preview = await screen.findByRole('region', { name: 'Flow preview' })
    await settle()
    const leader = preview.querySelector<SVGGElement>('[data-label-leader]')!
    const key = leader.dataset.labelLeader
    const color = () => getComputedStyle(leader.querySelector('line')!).stroke
    const normal = color()
    await user.click(preview.querySelector<HTMLButtonElement>(`[data-flow-label="${key}"]`)!)
    const arrow = preview.querySelector(`[data-flow-route="${key}"]`)!
    expect(color()).toBe(getComputedStyle(arrow).stroke)
    expect(color()).not.toBe(normal)
    expect(getComputedStyle(leader.querySelector('circle')!).fill).toBe(color())
  })
})
