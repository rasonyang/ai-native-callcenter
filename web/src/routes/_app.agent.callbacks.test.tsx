import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import type { ReactElement } from 'react'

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

it('shows the caller name above the number only when one was given', async () => {
  const longName = '张'.repeat(80)
  installBackend({
    handle: ({ path, method }) =>
      method === 'GET' && path.startsWith('/callbacks')
        ? {
            items: [
              {
                id: '0199f3a2-7c41-7d22-9b1e-000000000001', phoneNumber: '+8613800000001', callerName: '张伟',
                message: 'named', status: 'OPEN', createdAt: '2026-10-20T09:12:00Z',
              },
              {
                id: '0199f3a2-7c41-7d22-9b1e-000000000002', phoneNumber: '+8613800000002', callerName: longName,
                message: 'long name', status: 'OPEN', createdAt: '2026-10-20T09:12:00Z',
              },
              {
                id: '0199f3a2-7c41-7d22-9b1e-000000000003', phoneNumber: '+8613800000003',
                message: 'no name', status: 'OPEN', createdAt: '2026-10-20T09:12:00Z',
              },
            ],
            total: 3,
          }
        : undefined,
  })
  renderWithProviders(<MyCallbacks />)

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
