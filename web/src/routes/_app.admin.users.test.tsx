import { screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactElement } from 'react'

import type { User } from '@/lib/users'
import { renderWithProviders } from '@/test/harness'

import { Route } from './_app.admin.users'

/**
 * The accounts screen and the call-taking account that has no phone (#268).
 * Such an agent cannot sign in; saving the account unchanged is what gives it
 * one, and the screen offers exactly that on exactly those rows.
 */

const Users = Route.options.component as () => ReactElement

const id = (n: number) => `00000000-0000-4000-8000-0000000000${n.toString().padStart(2, '0')}`

function userFixture(over: Partial<User>): User {
  return {
    userId: id(1),
    username: 'amy',
    displayName: 'Amy',
    role: 'AGENT',
    status: 'ACTIVE',
    // What an account that never chose one reads as.
    locale: 'en',
    ...over,
  }
}

const ACCOUNTS: User[] = [
  // An agent whose identity never got a phone.
  userFixture({ userId: id(1), username: 'amy', displayName: 'Amy Lin', agentId: id(11),
    callcenterName: 'agent-amy', locale: 'en' }),
  // A suspended supervisor in the same state.
  userFixture({ userId: id(2), username: 'cara', displayName: '王卡拉', role: 'SUPERVISOR',
    status: 'SUSPENDED', agentId: id(12), callcenterName: 'agent-cara', locale: 'zh' }),
  // An administrator: no phone, and none to give.
  userFixture({ userId: id(3), username: 'root', displayName: 'Root', role: 'ADMIN' }),
  // An agent who has one.
  userFixture({ userId: id(4), username: 'wei', displayName: 'Wei', agentId: id(14),
    callcenterName: 'agent-wei', extensionNumber: '1003', locale: 'zh-CN' }),
]

interface Recorded {
  method: string
  path: string
  body: unknown
}

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

/** The users endpoints, giving a phone on update the way the server does. */
function stubUsers(accounts: User[], { isPoolExhausted = false } = {}) {
  const rows = accounts.map((a) => ({ ...a }))
  const requests: Recorded[] = []
  let nextNumber = 1004
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init: RequestInit = {}) => {
      const path = String(input).replace('/api/v1', '')
      const method = init.method ?? 'GET'
      const body = typeof init.body === 'string' ? JSON.parse(init.body) : undefined
      requests.push({ method, path, body })
      if (path === '/users' && method === 'GET') return json({ items: rows })
      if (path.startsWith('/users/') && method === 'PUT') {
        if (isPoolExhausted) {
          return json({ error: { code: 'EXTENSION_POOL_EXHAUSTED', message: 'no numbers' } }, 409)
        }
        const row = rows.find((r) => r.userId === path.slice('/users/'.length))!
        Object.assign(row, body)
        if (row.role !== 'ADMIN' && !row.extensionNumber) row.extensionNumber = String(nextNumber++)
        return json(row)
      }
      return json({ items: [] })
    }),
  )
  return requests
}

afterEach(() => {
  vi.unstubAllGlobals()
})

const rowOf = (username: string) => screen.getByText(username).closest('tr') as HTMLElement

describe('assigning a phone', () => {
  it('is offered on a call-taking account with no phone, and nowhere else', async () => {
    stubUsers(ACCOUNTS)
    renderWithProviders(<Users />)
    await screen.findByText('amy')

    const offers = screen.getAllByRole('button', { name: 'Assign a phone' })
    expect(offers).toHaveLength(2)
    expect(within(rowOf('amy')).getByRole('button', { name: 'Assign a phone' })).toBeInTheDocument()
    expect(within(rowOf('cara')).getByRole('button', { name: 'Assign a phone' })).toBeInTheDocument()
    // An administrator takes no calls; an agent with a phone needs none.
    expect(within(rowOf('root')).queryByRole('button', { name: 'Assign a phone' })).not.toBeInTheDocument()
    expect(within(rowOf('wei')).queryByRole('button', { name: 'Assign a phone' })).not.toBeInTheDocument()
    expect(within(rowOf('wei')).getByText('1003')).toBeInTheDocument()
  })

  it('saves the account unchanged, and shows the phone the server gave', async () => {
    const requests = stubUsers(ACCOUNTS)
    const { user } = renderWithProviders(<Users />)
    await screen.findByText('cara')

    await user.click(within(rowOf('cara')).getByRole('button', { name: 'Assign a phone' }))

    await waitFor(() => expect(requests.some((r) => r.method === 'PUT')).toBe(true))
    const puts = requests.filter((r) => r.method !== 'GET')
    expect(puts).toEqual([
      {
        method: 'PUT',
        path: `/users/${id(2)}`,
        // Exactly what the row reads, locale included: nothing about the
        // account changes (#289).
        body: {
          username: 'cara',
          displayName: '王卡拉',
          role: 'SUPERVISOR',
          status: 'SUSPENDED',
          locale: 'zh',
        },
      },
    ])
    expect(await within(rowOf('cara')).findByText('1004')).toBeInTheDocument()
    expect(within(rowOf('cara')).queryByRole('button', { name: 'Assign a phone' })).not.toBeInTheDocument()
    // The other phoneless account is still waiting for its own.
    expect(within(rowOf('amy')).getByRole('button', { name: 'Assign a phone' })).toBeInTheDocument()
  })

  it('says so on the row when the pool has no number left', async () => {
    stubUsers(ACCOUNTS, { isPoolExhausted: true })
    const { user } = renderWithProviders(<Users />)
    await screen.findByText('amy')

    await user.click(within(rowOf('amy')).getByRole('button', { name: 'Assign a phone' }))

    expect(await within(rowOf('amy')).findByRole('alert')).toHaveTextContent(
      'There are no free extension numbers left in the pool.',
    )
    expect(within(rowOf('cara')).queryByRole('alert')).not.toBeInTheDocument()
  })
})

/**
 * #289: an update replaces the whole account, so the dialog, which has no
 * locale field, sends back the locale it read. Leaving it out cleared the
 * person's stored preference on every save.
 */
describe('editing an account', () => {
  type Typist = ReturnType<typeof renderWithProviders>['user']

  async function editAndSave(username: string, change: (dialog: HTMLElement, user: Typist) => Promise<void>) {
    const requests = stubUsers(ACCOUNTS)
    const { user } = renderWithProviders(<Users />)
    await screen.findByText(username)
    await user.click(within(rowOf(username)).getByRole('button', { name: 'Edit' }))
    const dialog = await screen.findByRole('dialog')
    await change(dialog, user)
    await user.click(within(dialog).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(requests.some((r) => r.method === 'PUT')).toBe(true))
    return requests.filter((r) => r.method !== 'GET')
  }

  it('sends back the locale it read when only the name changes', async () => {
    const puts = await editAndSave('wei', async (dialog, user) => {
      const name = within(dialog).getByLabelText(/^name$/i)
      await user.clear(name)
      await user.type(name, 'Wei (nights)')
    })
    expect(puts).toEqual([
      {
        method: 'PUT',
        path: `/users/${id(4)}`,
        body: {
          username: 'wei',
          displayName: 'Wei (nights)',
          role: 'AGENT',
          status: 'ACTIVE',
          locale: 'zh-CN',
        },
      },
    ])
  })

  it('keeps the locale when an account is suspended', async () => {
    const puts = await editAndSave('amy', async (dialog, user) => {
      await user.selectOptions(within(dialog).getByLabelText(/^status$/i), 'SUSPENDED')
    })
    expect(puts[0].body).toEqual({
      username: 'amy',
      displayName: 'Amy Lin',
      role: 'AGENT',
      status: 'SUSPENDED',
      locale: 'en',
    })
  })

  it('sends en, as read, for an account that never chose a locale', async () => {
    const puts = await editAndSave('root', async () => {})
    expect(puts[0].body).toEqual({
      username: 'root',
      displayName: 'Root',
      role: 'ADMIN',
      status: 'ACTIVE',
      locale: 'en',
    })
  })
})

/**
 * The delete of an agent identity is refused while the agent is signed in.
 * The confirmation is where the delete was asked for, so the instruction to
 * sign out first is shown there, not as the generic conflict sentence.
 */
describe('removing an agent identity', () => {
  it('shows the sign-out-first instruction when the delete is refused with 409', async () => {
    const requests: Recorded[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init: RequestInit = {}) => {
        const path = String(input).replace('/api/v1', '')
        const method = init.method ?? 'GET'
        const body = typeof init.body === 'string' ? JSON.parse(init.body) : undefined
        requests.push({ method, path, body })
        if (path === '/users' && method === 'GET') return json({ items: ACCOUNTS })
        if (path === `/agents/${id(11)}` && method === 'DELETE') {
          return json(
            {
              error: {
                code: 'CONFLICT',
                message: 'the agent is signed in; sign the agent out first, then delete',
              },
            },
            409,
          )
        }
        return json({ items: [] })
      }),
    )
    const { user } = renderWithProviders(<Users />)
    await screen.findByText('amy')

    await user.click(within(rowOf('amy')).getByTitle('Remove agent identity'))
    expect(await screen.findByText(/Remove Amy Lin as an agent/)).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Delete' }))

    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Sign the agent out first, then delete.',
    )
    expect(requests).toContainEqual({ method: 'DELETE', path: `/agents/${id(11)}`, body: undefined })
    expect(screen.getByText('amy')).toBeInTheDocument()
  })
})
