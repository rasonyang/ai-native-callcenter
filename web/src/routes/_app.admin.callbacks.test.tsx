import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactElement } from 'react'

import type { Callback } from '@/lib/ledger'
import i18n from '@/lib/i18n'
import { Route } from '@/routes/_app.admin.callbacks'
import { identityFixture, installBackend, renderWithProviders } from '@/test/harness'

/**
 * The team's callback queue: read-only, filtered by status, paged, and a claim
 * is shown by the claimant's name, never by an id.
 */

const TeamCallbacks = Route.options.component as () => ReactElement

const id = (n: number) => `0199f3a2-7c41-7d22-9b1e-${String(n).padStart(12, '0')}`
const at = '2026-10-20T09:12:00Z'

function callback(n: number, over: Partial<Callback> = {}): Callback {
  return {
    id: id(n), phoneNumber: `+86138000000${String(n).padStart(2, '0')}`, message: `message ${n}`,
    status: 'OPEN', createdAt: at, ...over,
  }
}

const KNOWN = id(900)
const GONE = id(901)

afterEach(() => vi.unstubAllGlobals())

function render(handle: (path: string) => unknown) {
  const api = installBackend({
    handle: ({ path, method }) => {
      if (method !== 'GET') return undefined
      return path.startsWith('/callbacks') ? handle(path) : undefined
    },
  })
  return { api, ...renderWithProviders(<TeamCallbacks />) }
}

const callbackRequests = (api: { requests: Array<{ path: string }> }) =>
  api.requests.filter((r) => r.path.startsWith('/callbacks')).map((r) => r.path)

describe('the team callback queue', () => {
  it('asks for the open callbacks, the first page, by default', async () => {
    const { api } = render(() => ({ items: [callback(1)], total: 1 }))
    await screen.findByText('message 1')
    expect(callbackRequests(api)[0]).toBe('/callbacks?status=OPEN&limit=50&offset=0')
  })

  it('changes the query with the filter and returns to the first page', async () => {
    const { api, user } = render((path) => {
      const offset = new URL(path, 'http://x').searchParams.get('offset')
      return { items: [callback(offset === '50' ? 2 : 1)], total: 120 }
    })
    await screen.findByText('message 1')
    await user.click(screen.getByRole('button', { name: 'Next' }))
    await screen.findByText('message 2')
    expect(callbackRequests(api).at(-1)).toBe('/callbacks?status=OPEN&limit=50&offset=50')

    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'CLAIMED' } })
    await waitFor(() =>
      expect(callbackRequests(api).at(-1)).toBe('/callbacks?status=CLAIMED&limit=50&offset=0'),
    )
    // "All" sends no status at all.
    fireEvent.change(screen.getByRole('combobox'), { target: { value: '' } })
    await waitFor(() => expect(callbackRequests(api).at(-1)).toBe('/callbacks?limit=50&offset=0'))
  })

  it('names the handler the API names, says unknown for one it cannot, and a dash for none', async () => {
    render(() => ({
      items: [
        callback(1, { status: 'CLAIMED', handledBy: KNOWN, handledByName: 'Mina Chen' }),
        callback(2, { status: 'DISMISSED', handledBy: GONE }),
        callback(3),
      ],
      total: 3,
    }))
    expect(await screen.findByText('Mina Chen')).toBeInTheDocument()
    expect(screen.getByText('Unknown user')).toBeInTheDocument()
    expect(screen.getAllByText('—')).toHaveLength(1) // the open row has no handler
    expect(document.body.textContent).not.toContain(GONE)
  })

  it('does not read the agent roster to name anybody', async () => {
    const { api } = render(() => ({ items: [callback(1)], total: 1 }))
    await screen.findByText('message 1')
    expect(api.requests.some((r) => r.path.startsWith('/agents'))).toBe(false)
  })

  it('offers no way to claim, release or close a callback', async () => {
    render(() => ({ items: [callback(1), callback(2, { status: 'CLAIMED', handledBy: KNOWN })], total: 2 }))
    await screen.findByText('message 1')
    expect(screen.queryByRole('button', { name: /claim|release|done|dismiss/i })).toBeNull()
  })

  it('says when the last attempt was and how it went', async () => {
    render(() => ({
      items: [callback(1, { status: 'CLAIMED', handledBy: KNOWN, lastAttemptAt: at, lastAttemptStatus: 'NO_ANSWER' })],
      total: 1,
    }))
    expect(await screen.findByText(/no answer/)).toBeInTheDocument()
  })

  it('shows the caller name above the number only when one was given', async () => {
    const longName = '张'.repeat(80)
    render(() => ({
      items: [
        callback(1, { callerName: '张伟' }),
        callback(2, { callerName: longName }),
        callback(3),
      ],
      total: 3,
    }))

    const namedCell = (await screen.findByText('+8613800000001')).closest('td') as HTMLElement
    const name = within(namedCell).getByText('张伟')
    const number = within(namedCell).getByText('+8613800000001')
    expect(name.compareDocumentPosition(number) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(namedCell.children).toHaveLength(2)

    const longCell = (await screen.findByText('+8613800000002')).closest('td') as HTMLElement
    const longSpan = within(longCell).getByText(longName)
    expect(longSpan.getAttribute('title')).toBe(longName)
    expect(longSpan.className).toContain('truncate')
    expect(longSpan.parentElement?.className).toContain('max-w-40')

    const plainCell = (await screen.findByText('+8613800000003')).closest('td') as HTMLElement
    expect(plainCell.children).toHaveLength(1)
    expect(plainCell.textContent).toBe('+8613800000003')
    expect(screen.getAllByRole('columnheader')).toHaveLength(5)
  })
})

describe.each([
  ['en', 'Lead intent: High', 'Lead intent: Medium', /Lead intent/],
  ['zh', '意向：高', '意向：中', /意向/],
] as const)('the lead a callback was filed for, in %s', (lang, high, medium, any) => {
  afterEach(async () => void (await i18n.changeLanguage('en')))

  it('is above the message, and absent when nobody rated the caller', async () => {
    await i18n.changeLanguage(lang)
    render(() => ({
      items: [
        callback(1, { leadIntent: 'HIGH' }), callback(2, { leadIntent: 'MEDIUM' }), callback(3),
        callback(4, { leadIntent: 'MEDIUM', message: '' }),
      ],
      total: 4,
    }))
    const cellOf = async (message: string) => (await screen.findByText(message)).closest('td') as HTMLElement
    expect((await cellOf('message 1')).textContent).toBe(`${high}message 1`)
    expect((await cellOf('message 2')).textContent).toBe(`${medium}message 2`)
    expect((await cellOf('message 3')).textContent).toBe('message 3')
    // A lead the judge alone found has no notes.
    const bare = screen.getAllByText(medium)[1].closest('td') as HTMLElement
    expect(bare.textContent).toBe(`${medium}—`)
    expect(screen.getAllByText(any)).toHaveLength(3)
  })
})

const bounce = (role: 'ADMIN' | 'SUPERVISOR' | 'AGENT') => {
  try {
    Route.options.beforeLoad?.({ context: { user: identityFixture({ role }) } } as never)
  } catch (thrown) {
    return (thrown as { options?: { to?: string } }).options?.to
  }
  return undefined
}

describe('who may open the page', () => {
  it('lets an administrator and a supervisor in', () => {
    expect(bounce('ADMIN')).toBeUndefined()
    expect(bounce('SUPERVISOR')).toBeUndefined()
  })

  it('turns an agent away to their own home', () => {
    expect(bounce('AGENT')).toBe('/agent')
  })
})
