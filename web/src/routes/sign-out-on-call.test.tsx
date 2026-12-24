import { screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import i18n from '@/lib/i18n'
import { renderApp } from '@/test/app'
import { presenceFixture, refusal, type Backend } from '@/test/harness'

/**
 * #1006: an agent cannot sign out during a call. The softphone bar's menu and
 * the user menu say so beforehand; a 409 that arrives anyway, the call having
 * begun in between or being carried by another instance, says the same at every
 * sign-out button and leaves the page signed in with its phone.
 */

const COPY = {
  en: {
    reason: 'You cannot sign out during a call.',
    agentSignOut: 'Sign out',
    userSignOut: 'Sign out',
    failure: 'Could not sign out. Try again.',
    onCall: /on call/i,
    ready: /^ready/i,
  },
  zh: {
    reason: '通话中无法签出或退出登录。',
    agentSignOut: '签出',
    userSignOut: '退出登录',
    failure: '无法退出登录，请重试。',
    onCall: /通话中/,
    ready: /^示闲/,
  },
} as const

const LANGUAGES = ['en', 'zh'] as const

afterEach(async () => {
  await i18n.changeLanguage('en')
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  delete document.documentElement.dataset.webSipPhone
})

const onCall = () => presenceFixture({ availability: 'ON_CALL' })

/** Refuses one path as the server does during a call. */
const refuses = (path: string): Partial<Backend> => ({
  handle: (request) => (request.path === path ? refusal(409, 'AGENT_ON_CALL') : undefined),
})

async function renderCockpit(language: (typeof LANGUAGES)[number], backend: Partial<Backend> = {}) {
  await i18n.changeLanguage(language)
  const view = renderApp('/agent', backend, { role: 'AGENT' })
  await waitFor(() => expect(document.querySelector('[data-softphone-bar] button')).not.toBeNull())
  return view
}

/** The presence pill of the softphone bar, which opens its menu. */
const presencePill = (name: RegExp) =>
  within(document.querySelector<HTMLElement>('[data-softphone-bar]')!).findByRole('button', { name })

/** The avatar button, which opens the user menu. */
const avatar = () => screen.findByRole('button', { name: /^AC/ })

const posted = (backend: Backend, path: string) =>
  backend.requests.filter((r) => r.method === 'POST' && r.path === path)

/**
 * Watches what the page tells its phone from here on. The extension's own
 * record would also hold what an earlier test's page said as it unmounted.
 */
function watchPhone() {
  const spy = vi.spyOn(window, 'postMessage')
  return () => spy.mock.calls.filter(([message]) => (message as { type?: string }).type === 'deprovision')
}

describe.each(LANGUAGES)('signing out during a call (%s)', (language) => {
  const copy = COPY[language]

  it('disables the softphone bar’s item with the reason, and enables it after the call', async () => {
    const { backend, user, refetch } = await renderCockpit(language, { presence: onCall() })
    await user.click(await presencePill(copy.onCall))
    const menu = await screen.findByRole('menu')
    const item = within(menu).getByRole('menuitem', { name: copy.agentSignOut })
    expect(item).toHaveAttribute('aria-disabled', 'true')
    expect(within(menu).getByText(copy.reason)).toBeInTheDocument()

    backend.presence = presenceFixture()
    await refetch()
    await waitFor(() => expect(item).not.toHaveAttribute('aria-disabled'))
    expect(within(menu).queryByText(copy.reason)).not.toBeInTheDocument()
  })

  it('disables the user menu’s item with the reason, and enables it after the call', async () => {
    const { backend, user, refetch } = await renderCockpit(language, { presence: onCall() })
    await user.click(await avatar())
    const menu = await screen.findByRole('menu')
    const item = within(menu).getByRole('menuitem', { name: copy.userSignOut })
    expect(item).toHaveAttribute('aria-disabled', 'true')
    expect(within(menu).getByText(copy.reason)).toBeInTheDocument()

    backend.presence = presenceFixture()
    await refetch()
    await waitFor(() => expect(item).not.toHaveAttribute('aria-disabled'))
    expect(within(menu).queryByText(copy.reason)).not.toBeInTheDocument()
  })

  it('shows a refusal in the softphone bar’s menu', async () => {
    const { backend, user } = await renderCockpit(language, refuses('/agent/logout'))
    const pill = await presencePill(copy.ready)
    await user.click(pill)
    await user.click(await screen.findByRole('menuitem', { name: copy.agentSignOut }))
    const menu = await screen.findByRole('menu')
    expect(await within(menu).findByText(copy.reason)).toBeInTheDocument()
    expect(posted(backend, '/agent/logout')).toHaveLength(1)

    // Said once: the menu opened again later does not repeat it.
    await user.keyboard('{Escape}')
    await user.click(await presencePill(copy.ready))
    expect(within(await screen.findByRole('menu')).queryByText(copy.reason)).not.toBeInTheDocument()
  })

  it('shows a refusal under the user menu, and leaves the session and the phone', async () => {
    const { backend, user, router } = await renderCockpit(language, refuses('/auth/logout'))
    const deprovisioned = watchPhone()
    await user.click(await avatar())
    await user.click(await screen.findByRole('menuitem', { name: copy.userSignOut }))

    expect(await screen.findByRole('alert')).toHaveTextContent(copy.reason)
    expect(screen.queryByText(copy.failure)).not.toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/agent')
    expect(deprovisioned()).toHaveLength(0)
    expect(posted(backend, '/auth/logout')).toHaveLength(1)
  })

  it('shows a refusal on the phone setup card, and leaves the session and the phone', async () => {
    await i18n.changeLanguage(language)
    const { backend, user, router } = renderApp(
      '/agent', refuses('/auth/logout'), { role: 'AGENT', extension: { state: { microphone: 'DENIED' } } },
    )
    const card = await screen.findByRole('dialog')
    const deprovisioned = watchPhone()
    await user.click(within(card).getByRole('button', { name: copy.userSignOut }))

    expect(await within(card).findByRole('alert')).toHaveTextContent(copy.reason)
    expect(within(card).queryByText(copy.failure)).not.toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/agent')
    expect(deprovisioned()).toHaveLength(0)
    expect(posted(backend, '/auth/logout')).toHaveLength(1)
  })
})
