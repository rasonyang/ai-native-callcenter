import { screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { Campaign, CampaignReport as Report } from '@/lib/campaigns'
import i18n from '@/lib/i18n'
import { largeReport, oneCallReport, openings, report, reportDay, TALK_BANDS } from '@/test/campaign-report'
import { installBackend, renderWithProviders } from '@/test/harness'

import { CampaignReport } from './campaign-report'

/**
 * The campaign's report tab: the server's counts in the tables they belong to,
 * what is not known in a row of its own, and the window it asks for, in days of
 * the deployment's zone and never the browser's.
 */

const CAMPAIGN_ID = '0199f3a2-7c41-7d22-9b1e-5a2f4c8d1e07'
const campaign = { id: CAMPAIGN_ID, name: 'Renewal wave 1' } as Campaign

beforeEach(() => {
  // 00:30 on 31 December in Shanghai: still the 30th in UTC.
  vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-12-30T16:30:00Z') })
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

function render(reply: (params: URLSearchParams) => unknown) {
  const api = installBackend({
    handle: ({ path, method }) => {
      const [route, search] = path.split('?')
      return method === 'GET' && route === `/campaigns/${CAMPAIGN_ID}/report`
        ? reply(new URLSearchParams(search)) : undefined
    },
  })
  const asked = () => api.requests.map((r) => r.path).filter((path) => path.includes('/report'))
    .map((path) => Object.fromEntries(new URLSearchParams(path.split('?')[1])))
  return { asked, ...renderWithProviders(<CampaignReport campaign={campaign} />) }
}

const refusal = (status: number, error: object) => new Response(JSON.stringify({ error }), {
  status, headers: { 'content-type': 'application/json' },
})

/** The text of every row of the table under heading, cell by cell. */
function table(key: string): string[][] {
  const section = screen.getByRole('heading', { name: i18n.t(`campaign.report.${key}`) }).closest('section')
  if (!section) throw new Error(`no section ${key}`)
  return within(section).getAllByRole('row').slice(1)
    .map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent ?? ''))
}

const loaded = () => screen.findByRole('heading', { name: i18n.t('campaign.report.byDay') })

/** Adds up one column of a table, its total row left out. */
const sum = (rows: string[][], column: number) => rows.slice(0, -1).reduce((n, row) => n + Number(row[column]), 0)

describe('the report tab of a campaign', () => {
  it('shows a large campaign, the latest day first, every table adding up to the days', async () => {
    const data = largeReport(CAMPAIGN_ID)
    render(() => data)
    await loaded()
    const days = table('byDay')
    expect(days).toHaveLength(31)
    expect(days[0][0]).toBe('2026-12-31')
    expect(days[29][0]).toBe('2026-12-02')
    const last = data.days[29]
    const of = (outcome: string) => String(last.attemptsByOutcome.find((r) => r.outcome === outcome)?.count)
    expect(days[0].slice(2, 6)).toEqual(['ANSWERED', 'MACHINE_ANSWERED', 'BOT_FAILED', 'OVERFLOW'].map(of))
    expect(days[0].slice(6)).toEqual(last.attemptsByLeadIntent.map((r) => String(r.count)))
    // A weekend day nobody was called on is a row of zeros, not a gap.
    expect(days.find((row) => row[0] === '2026-12-27')).toEqual(['2026-12-27', ...Array(10).fill('0')])
    for (let column = 1; column < 11; column++) expect(days[30][column]).toBe(String(sum(days, column)))

    const unanswered = table('unanswered')
    const answered = table('answered')
    const lines = table('openings')
    expect(unanswered).toHaveLength(data.unanswered.length + 1)
    expect(Number(unanswered.at(-1)?.at(-1)) + Number(answered.at(-1)?.at(-1))).toBe(sum(days, 1))
    expect(sum(unanswered, 3)).toBe(Number(unanswered.at(-1)?.at(-1)))
    expect(sum(answered, 5)).toBe(Number(answered.at(-1)?.at(-1)))
    expect(Number(lines.at(-1)?.[1])).toBe(sum(days, 2))
  })

  it('shows one call, and asks for the seven days by naming none', async () => {
    const { asked } = render(() => oneCallReport(CAMPAIGN_ID))
    await loaded()
    expect(asked()).toEqual([{}])
    expect(table('byDay')[0]).toEqual(['2026-12-31', '1', '1', ...Array(8).fill('0')])
    expect(table('unanswered')).toEqual([['None in these days.']])
    expect(table('answered')).toEqual([
      ['Person', '0–5 s', '1', '0', '0', '1'],
      ['Total', '', '1', '0', '0', '1'],
    ])
    expect(table('openings')).toEqual([
      ['Heard to the end', '0'], ['Call ended during it', '1'], ['Talked over, and the call went on', '0'],
      ['The flow has none', '0'], ['Not known', '0'], ['Total', '1'],
    ])
    expect(screen.getByText('in Asia/Shanghai time')).toBeInTheDocument()
    expect(screen.getByLabelText('First day')).toHaveValue('2026-12-25')
    expect(screen.getByLabelText('Last day')).toHaveValue('2026-12-31')
  })

  it('shows a campaign that called nobody: its days at zero, and no breakdown', async () => {
    render(() => report(CAMPAIGN_ID))
    await loaded()
    const days = table('byDay')
    expect(days).toHaveLength(8)
    expect(days.at(-1)).toEqual(['Total', ...Array(10).fill('0')])
    expect(table('unanswered')).toEqual([['None in these days.']])
    expect(table('answered')).toEqual([['None in these days.']])
    expect(table('openings')).toHaveLength(6)
  })

  it('gives what is not known a place of its own, and joins the sides of one band', async () => {
    const days = report(CAMPAIGN_ID).days
    days[6] = reportDay('2026-12-31', { ANSWERED: 9, BOT_FAILED: 2, NO_ANSWER: 6, INVALID_NUMBER: 1 })
    const data: Report = report(CAMPAIGN_ID, {
      days,
      unanswered: [
        { outcome: 'NO_ANSWER', hangupCause: 'NO_ANSWER', sipStatus: 480, count: 3 },
        { outcome: 'NO_ANSWER', hangupCause: 'NO_ANSWER', count: 2 },
        { outcome: 'NO_ANSWER', count: 1 },
        { outcome: 'INVALID_NUMBER', hangupCause: 'UNALLOCATED_NUMBER', sipStatus: 404, count: 1 },
      ],
      answered: [
        { outcome: 'ANSWERED', talkBand: TALK_BANDS[6], endedBy: 'PEER', count: 4 },
        { outcome: 'ANSWERED', talkBand: TALK_BANDS[6], endedBy: 'PLATFORM', count: 2 },
        { outcome: 'ANSWERED', talkBand: TALK_BANDS[6], count: 3 },
        { outcome: 'BOT_FAILED', talkBand: TALK_BANDS[1], count: 2 },
      ],
      openings: openings(1, 2, 0, 0, 6),
    })
    render(() => data)
    await loaded()
    expect(table('unanswered')).toEqual([
      ['No answer', 'NO_ANSWER', '480', '3'],
      ['No answer', 'NO_ANSWER', 'Not recorded', '2'],
      ['No answer', 'Not recorded', 'Not recorded', '1'],
      ['Not in service or bad number', 'Carrier: number does not exist', '404', '1'],
      ['Total', '', '', '7'],
    ])
    expect(table('answered')).toEqual([
      ['Person', '121 s or more', '4', '2', '3', '9'],
      ['Bot failed', '6–10 s', '0', '0', '2', '2'],
      ['Total', '', '4', '2', '5', '11'],
    ])
    expect(table('openings')[4]).toEqual(['Not known', '6'])
  })

  it('asks for thirty days, and for days picked by hand, in the deployment’s zone', async () => {
    const { user, asked } = render(() => report(CAMPAIGN_ID))
    await loaded()
    await user.click(screen.getByRole('button', { name: '30 days' }))
    await waitFor(() => expect(asked()).toHaveLength(2))
    // Midnight in Shanghai, whatever zone this test runs in; the end is excluded.
    expect(asked()[1]).toEqual({ from: '2026-12-01T16:00:00Z', to: '2026-12-31T16:00:00Z' })
    expect(screen.getByRole('button', { name: '30 days' })).toHaveAttribute('aria-pressed', 'true')

    const first = screen.getByLabelText('First day')
    await user.clear(first) // half typed: nothing is asked for
    await user.type(first, '2026-12-20')
    await waitFor(() => expect(asked()).toHaveLength(3))
    expect(asked()[2]).toEqual({ from: '2026-12-19T16:00:00Z', to: '2026-12-31T16:00:00Z' })
    expect(screen.getByRole('button', { name: '30 days' })).toHaveAttribute('aria-pressed', 'false')

    await user.click(screen.getByRole('checkbox', { name: 'Leave out test calls' }))
    await waitFor(() => expect(asked()).toHaveLength(4))
    expect(asked()[3]).toEqual({ from: '2026-12-19T16:00:00Z', to: '2026-12-31T16:00:00Z', isTestNumber: 'false' })
  })

  it('says why when the report cannot be read', async () => {
    render(() => refusal(404, { code: 'NOT_FOUND', message: 'no such campaign' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(i18n.t('errors.NOT_FOUND'))
    expect(screen.queryByRole('table')).not.toBeInTheDocument()
  })

  it('says what is wrong with a range the server refuses, and lets it be put right', async () => {
    const { user } = render((params) => (params.get('from')?.startsWith('2026-01')
      ? refusal(400, { code: 'VALIDATION_FAILED', message: 'too long', params: { field: 'from', rule: 'WINDOW_TOO_LONG' } })
      : report(CAMPAIGN_ID)))
    await loaded()
    const first = screen.getByLabelText('First day')
    await user.clear(first)
    await user.type(first, '2026-01-02')
    expect(await screen.findByRole('alert')).toHaveTextContent('A report covers at most 92 days.')
    await user.click(screen.getByRole('button', { name: '7 days' }))
    await loaded()
  })
})
