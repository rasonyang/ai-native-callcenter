import { act, cleanup, screen, within } from '@testing-library/react'
import { afterEach, describe, expect, it } from 'vitest'

import i18n from '@/lib/i18n'
import type { WebhookSubscription } from '@/lib/webhooks'
import { renderApp } from '@/test/app'

const at = '2026-10-20T09:12:00Z'
const uuid = (n: number) => `0199f3a2-7c41-7d22-9b1e-${String(n).padStart(12, '0')}`

function subscription(n: number, over: Partial<WebhookSubscription> = {}): WebhookSubscription {
  return {
    subscriptionId: uuid(n),
    name: `CRM sync ${n}`,
    url: `https://hooks.example-corp.test/aicc/${n}`,
    filter: {},
    isEnabled: true,
    hasAuthToken: true,
    createdAt: at,
    updatedAt: at,
    lastDeliveredAt: null,
    failedDeliveryCount: 0,
    lastError: '',
    ...over,
  }
}

function renderWebhooks(subscriptions: WebhookSubscription[]) {
  return renderApp('/admin/webhooks', {
    handle: ({ path, method }) => {
      if (method !== 'GET') return undefined
      if (path === '/webhook-subscriptions') return { items: subscriptions }
      if (/^\/webhook-subscriptions\/[^/]+\/deliveries/.test(path)) return { items: [] }
      return undefined
    },
  })
}

const rowOf = async (name: string) => (await screen.findByText(name)).closest('tr') as HTMLElement

afterEach(async () => {
  cleanup()
  await act(async () => {
    await i18n.changeLanguage('en')
  })
})

describe('webhooks filter', () => {
  it('names the leads a subscription is narrowed to', async () => {
    renderWebhooks([subscription(1, { name: 'Sales alerts', filter: { leadIntent: ['HIGH', 'MEDIUM'] } })])
    expect(within(await rowOf('Sales alerts')).getByText('leadIntent=HIGH,MEDIUM')).toBeTruthy()
  })
})

describe('webhooks delivery health', () => {
  for (const lang of ['en', 'zh'] as const) {
    it(`shows failures and the last delivered time on a failing row and nothing on a healthy one (${lang})`, async () => {
      await i18n.changeLanguage(lang)
      const failing = subscription(1, {
        name: 'Failing CRM',
        failedDeliveryCount: 3,
        lastDeliveredAt: at,
        lastError: 'dial tcp 127.0.0.1:9111: connect: connection refused',
      })
      const healthy = subscription(2, { name: 'Healthy CRM', lastDeliveredAt: at, lastError: '' })
      const never = subscription(3, { name: 'No record CRM', failedDeliveryCount: 2 })
      renderWebhooks([healthy, failing, never])

      const formatted = new Intl.DateTimeFormat(lang, {
        month: 'short',
        day: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
      }).format(new Date(at))

      const failedRow = await rowOf('Failing CRM')
      const failingText = lang === 'zh'
        ? `3 次失败 · 上次送达 ${formatted}`
        : `3 failed · Last delivered ${formatted}`
      expect(within(failedRow).getByText(failingText)).toBeInTheDocument()

      const healthyRow = await rowOf('Healthy CRM')
      expect(within(healthyRow).queryByText(/failed|失败/)).toBeNull()
      expect(within(healthyRow).getByText('—')).toBeInTheDocument()

      const neverRow = await rowOf('No record CRM')
      const neverText = lang === 'zh' ? '2 次失败 · 无送达记录' : '2 failed · No delivery record'
      expect(within(neverRow).getByText(neverText)).toBeInTheDocument()
    })
  }
})
