import { screen, waitFor, within } from '@testing-library/react'
import type { ReactElement, ReactNode } from 'react'
import { afterAll, afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { VolumeTrend } from '@/components/volume-trend'
import { Route } from '@/routes/_app.admin.reports'
import { installBackend, renderWithProviders } from '@/test/harness'

const ReportsPage = Route.options.component as () => ReactElement

/**
 * The reports in days of the deployment's zone: which window is asked for, and
 * which date a row is printed under, wherever the browser is.
 */

// jsdom lays nothing out, so the chart would draw no labels; what it is given is
// the component's own work.
vi.mock('recharts', () => {
  const Nothing = () => null
  return {
    ResponsiveContainer: ({ children }: { children: ReactNode }) => children,
    LineChart: ({ data }: { data: Array<{ day: string }> }) => <p>{data.map((row) => row.day).join(' | ')}</p>,
    CartesianGrid: Nothing, Legend: Nothing, Line: Nothing, Tooltip: Nothing, XAxis: Nothing, YAxis: Nothing,
  }
})

const row = (day: string, totalCalls: number) => ({
  day: `${day}T00:00:00Z`, totalCalls, answeredCalls: totalCalls, containedCalls: 0, abandonedCalls: 0,
})

const ownZone = process.env.TZ

beforeEach(() => {
  // 00:30 on 31 December in Shanghai, 11:30 on the 30th in New York.
  vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-12-30T16:30:00Z') })
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})
afterAll(() => {
  if (ownZone === undefined) delete process.env.TZ
  else process.env.TZ = ownZone
})

function backend(timeZone: string, isDailyDown: () => boolean = () => false) {
  const api = installBackend({
    handle: ({ path, method }) => {
      const [route, search] = path.split('?')
      if (route === '/queues') return { items: [] }
      if (method !== 'GET' || !route.startsWith('/reports/')) return undefined
      if (route === '/reports/daily') {
        if (isDailyDown()) throw new TypeError('no answer')
        return { timeZone, items: search ? [row('2026-12-30', 5), row('2026-12-31', 2)] : [row('2026-12-31', 2)] }
      }
      if (route === '/reports/queues') return { items: [] }
      return {
        totalCalls: 7, answeredCalls: 7, abandonedCalls: 0, containedCalls: 0,
        avgWaitSec: 0, avgBotSec: 0, avgTalkSec: 0,
      }
    },
  })
  const asked = (route: string) => api.requests.map((r) => r.path.split('?')).filter(([path]) => path === route)
    .map(([, search]) => Object.fromEntries(new URLSearchParams(search)))
  return { asked }
}

const SEVEN_DAYS = {
  'Asia/Shanghai': { from: '2026-12-24T16:00:00Z', to: '2026-12-31T16:00:00Z' },
  'America/New_York': { from: '2026-12-24T05:00:00Z', to: '2026-12-31T05:00:00Z' },
}

describe.each(['America/Los_Angeles', 'UTC', 'Pacific/Auckland'])('the reports in a browser in %s', (browser) => {
  beforeEach(() => { process.env.TZ = browser })

  it.each(['Asia/Shanghai', 'America/New_York'] as const)('asks for the days of %s', async (zone) => {
    expect(new Intl.DateTimeFormat().resolvedOptions().timeZone).toBe(browser)
    const { asked } = backend(zone)
    const { user } = renderWithProviders(<ReportsPage />)
    // No other window can be asked for before the zone is known.
    expect(screen.getByRole('combobox')).toBeDisabled()
    expect(await screen.findByRole('cell', { name: 'Thu, Dec 31' })).toBeInTheDocument()
    // Today is the server's to say.
    for (const report of ['daily', 'overview', 'queues']) expect(asked(`/reports/${report}`)).toEqual([{}])

    await user.selectOptions(screen.getByRole('combobox'), '7d')
    const yesterday = await screen.findByRole('cell', { name: 'Wed, Dec 30' })
    expect(within(yesterday.closest('tr')!).getAllByRole('cell')[1]).toHaveTextContent('5')
    for (const report of ['daily', 'overview', 'queues']) {
      await waitFor(() => expect(asked(`/reports/${report}`)).toEqual([{}, SEVEN_DAYS[zone]]))
    }

    await user.selectOptions(screen.getByRole('combobox'), '30d')
    await waitFor(() => expect(asked('/reports/daily').at(-1)?.from).toBe(SEVEN_DAYS[zone].from.replace('12-24', '12-01')))
  })

  it('draws the volume trend over the same days', async () => {
    const { asked } = backend('Asia/Shanghai')
    renderWithProviders(<VolumeTrend days={7} />)
    expect(await screen.findByText('Dec 30 | Dec 31')).toBeInTheDocument()
    expect(asked('/reports/daily')).toEqual([{}, SEVEN_DAYS['Asia/Shanghai']])
  })
})

// A name the server's zone database has and an older browser's has not.
describe('the reports in a browser that does not know the zone', () => {
  const sevenDaysOfUtc = { from: '2026-12-24T00:00:00Z', to: '2026-12-31T00:00:00Z' }

  it('draws the volume trend over days of UTC', async () => {
    const { asked } = backend('Not/AZone')
    renderWithProviders(<VolumeTrend days={7} />)
    expect(await screen.findByText('Dec 30 | Dec 31')).toBeInTheDocument()
    expect(asked('/reports/daily')).toEqual([{}, sevenDaysOfUtc])
  })

  it('asks the Reports page for days of UTC', async () => {
    const { asked } = backend('Not/AZone')
    const { user } = renderWithProviders(<ReportsPage />)
    await screen.findByRole('cell', { name: 'Thu, Dec 31' })
    await user.selectOptions(screen.getByRole('combobox'), '7d')
    expect(await screen.findByRole('cell', { name: 'Wed, Dec 30' })).toBeInTheDocument()
    expect(asked('/reports/overview')).toEqual([{}, sevenDaysOfUtc])
  })
})

it('says that the daily report failed, and a retry frees the period menu', async () => {
  let isDown = true
  backend('Asia/Shanghai', () => isDown)
  const { user } = renderWithProviders(<ReportsPage />)
  const retry = await screen.findByRole('button', { name: 'Try again' }, { timeout: 5000 })
  expect(screen.getByRole('combobox')).toBeDisabled()
  isDown = false
  await user.click(retry)
  expect(await screen.findByRole('cell', { name: 'Thu, Dec 31' })).toBeInTheDocument()
  expect(screen.getByRole('combobox')).toBeEnabled()
  expect(screen.queryByRole('button', { name: 'Try again' })).not.toBeInTheDocument()
})
