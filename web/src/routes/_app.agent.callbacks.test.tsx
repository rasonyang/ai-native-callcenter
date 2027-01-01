import { fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactElement } from 'react'

import i18n from '@/lib/i18n'
import { Route } from '@/routes/_app.agent.callbacks'
import { installBackend, renderWithProviders } from '@/test/harness'

/** The agent's queue pages like the team's: every callback is reachable. */

const MyCallbacks = Route.options.component as () => ReactElement

afterEach(() => vi.unstubAllGlobals())

it('pages the queue and starts over when the filter changes', async () => {
  const api = installBackend({
    handle: ({ path, method }) =>
      method === 'GET' && path.startsWith('/callbacks')
        ? {
            items: [{
              id: '0199f3a2-7c41-7d22-9b1e-000000000001', phoneNumber: '+8613800000001',
              message: 'a row', status: 'OPEN', createdAt: '2026-10-20T09:12:00Z',
            }],
            total: 120,
          }
        : undefined,
  })
  const { user } = renderWithProviders(<MyCallbacks />)
  const last = () => api.requests.findLast((r) => r.path.startsWith('/callbacks'))?.path

  await screen.findByText('a row')
  expect(last()).toBe('/callbacks?limit=50&offset=0')
  await user.click(screen.getByRole('button', { name: 'Next' }))
  await waitFor(() => expect(last()).toBe('/callbacks?limit=50&offset=50'))

  fireEvent.change(screen.getByRole('combobox'), { target: { value: 'DONE' } })
  await waitFor(() => expect(last()).toBe('/callbacks?status=DONE&limit=50&offset=0'))
})

describe.each([
  ['en', 'Lead intent: High', 'Lead intent: Medium', /Lead intent/],
  ['zh', '意向：高', '意向：中', /意向/],
] as const)('the lead a callback was filed for, in %s', (lang, high, medium, any) => {
  afterEach(async () => void (await i18n.changeLanguage('en')))

  it('is above the message, and absent when nobody rated the caller', async () => {
    await i18n.changeLanguage(lang)
    const row = (n: number, over: object = {}) => ({
      id: `0199f3a2-7c41-7d22-9b1e-00000000000${n}`, phoneNumber: `+861380000000${n}`, message: `message ${n}`,
      status: 'OPEN', createdAt: '2026-10-20T09:12:00Z', ...over,
    })
    installBackend({
      handle: ({ path, method }) =>
        method === 'GET' && path.startsWith('/callbacks')
          ? {
              items: [
                row(1, { leadIntent: 'HIGH' }), row(2, { leadIntent: 'MEDIUM' }), row(3),
                row(4, { leadIntent: 'MEDIUM', message: '' }),
              ],
              total: 4,
            }
          : undefined,
    })
    renderWithProviders(<MyCallbacks />)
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
