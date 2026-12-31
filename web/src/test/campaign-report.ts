import type { CampaignOutcome, CampaignReport } from '@/lib/campaigns'
import { CAMPAIGN_OUTCOMES, LEAD_INTENTS } from '@/lib/campaigns'
import { addDays } from '@/lib/zoned-day'

/**
 * Campaign reports as the server sends them, for the report tab's tests: every
 * outcome and intent on every day, the openings' five rows with the unknown one
 * last, and only the unanswered and answered combinations that occurred.
 */

type Row<K extends keyof CampaignReport> = CampaignReport[K] extends Array<infer T> ? T : never

export const TALK_BANDS: CampaignReport['talkBands'] = [
  { talkSecMin: 0, talkSecMax: 5 }, { talkSecMin: 6, talkSecMax: 10 }, { talkSecMin: 11, talkSecMax: 20 },
  { talkSecMin: 21, talkSecMax: 30 }, { talkSecMin: 31, talkSecMax: 60 }, { talkSecMin: 61, talkSecMax: 120 },
  { talkSecMin: 121 },
]

export function reportDay(
  date: string,
  outcomes: Partial<Record<CampaignOutcome, number>> = {},
  leads: Partial<Record<(typeof LEAD_INTENTS)[number], number>> = {},
): Row<'days'> {
  return {
    date,
    attemptsByOutcome: CAMPAIGN_OUTCOMES.map((outcome) => ({ outcome, count: outcomes[outcome] ?? 0 })),
    attemptsByLeadIntent: LEAD_INTENTS.map((leadIntent) => ({ leadIntent, count: leads[leadIntent] ?? 0 })),
  }
}

/** The five openings: heard, left during, spoken over, no opening line, not known. */
export function openings(...counts: [number, number, number, number, number]): Row<'openings'>[] {
  const states = ['HEARD', 'LEFT_DURING', 'SPOKEN_OVER', 'NO_OPENING', undefined] as const
  return states.map((botOpening, i) => (botOpening ? { botOpening, count: counts[i] } : { count: counts[i] }))
}

export function report(campaignId: string, overrides: Partial<CampaignReport> = {}): CampaignReport {
  return {
    campaignId,
    from: '2026-12-24T16:00:00Z',
    to: '2026-12-31T16:00:00Z',
    timeZone: 'Asia/Shanghai',
    days: Array.from({ length: 7 }, (_, i) => reportDay(addDays('2026-12-25', i))),
    unanswered: [],
    talkBands: TALK_BANDS,
    answered: [],
    openings: openings(0, 0, 0, 0, 0),
    ...overrides,
  }
}

/** One call in the window: answered by a person who left during the opening. */
export function oneCallReport(campaignId: string): CampaignReport {
  const days = report(campaignId).days
  days[6] = reportDay('2026-12-31', { ANSWERED: 1 })
  return report(campaignId, {
    days,
    answered: [{ outcome: 'ANSWERED', talkBand: TALK_BANDS[0], endedBy: 'PEER', count: 1 }],
    openings: openings(0, 1, 0, 0, 0),
  })
}

/** Splits an outcome's total by the shares given; the last takes the rest. */
const split = (total: number, shares: number[]): number[] => {
  const parts = shares.map((s) => Math.round(total * s))
  return [...parts, total - parts.reduce((x, y) => x + y, 0)]
}

/**
 * Thirty days of a campaign that dials about 1,700 numbers a working day,
 * weekends off: every outcome, the causes a carrier sends, and calls from
 * before the opening and the side were recorded. The breakdowns add up to the
 * days.
 */
export function largeReport(campaignId: string): CampaignReport {
  // Calls a day, by outcome, on a full day.
  const daily: Array<[CampaignOutcome, number]> = [
    ['ANSWERED', 412], ['MACHINE_ANSWERED', 96], ['BOT_FAILED', 7], ['OVERFLOW', 4], ['NO_ANSWER', 688],
    ['BUSY', 214], ['REJECTED', 131], ['UNKNOWN', 5], ['TRANSIENT', 38], ['LINE_REJECTED', 12],
    ['ORIGINATE_FAILED', 3], ['INVALID_NUMBER', 74], ['DNC_SKIPPED', 9],
  ]
  const totals = new Map<CampaignOutcome, number>()
  const days = Array.from({ length: 30 }, (_, i) => {
    const date = addDays('2026-12-02', i)
    const weekday = new Date(`${date}T00:00:00Z`).getUTCDay()
    const share = weekday === 0 || weekday === 6 ? 0 : (70 + ((i * 37) % 41)) / 100
    const outcomes = Object.fromEntries(daily.map(([o, n]) => [o, Math.round(n * share)])) as Record<CampaignOutcome, number>
    for (const [o, n] of Object.entries(outcomes) as Array<[CampaignOutcome, number]>) totals.set(o, (totals.get(o) ?? 0) + n)
    const a = outcomes.ANSWERED
    return reportDay(date, outcomes, {
      HIGH: Math.round(a * 0.04), MEDIUM: Math.round(a * 0.09), LOW: Math.round(a * 0.17),
      NONE: Math.round(a * 0.38), DO_NOT_CALL: Math.round(a * 0.03),
    })
  })
  const unanswered: CampaignReport['unanswered'] = []
  const cause = (outcome: CampaignOutcome, shares: number[], rows: Array<[string?, number?]>) => {
    for (const [i, count] of split(totals.get(outcome) ?? 0, shares).entries()) {
      const [hangupCause, sipStatus] = rows[i]
      unanswered.push({ outcome, ...(hangupCause ? { hangupCause } : {}), ...(sipStatus ? { sipStatus } : {}), count })
    }
  }
  cause('NO_ANSWER', [0.61, 0.24, 0.1], [['NO_ANSWER', 480], ['NO_ANSWER'], ['NO_USER_RESPONSE', 408], ['PROGRESS_TIMEOUT']])
  cause('BUSY', [0.94], [['USER_BUSY', 486], ['USER_BUSY', 600]])
  cause('REJECTED', [0.81], [['CALL_REJECTED', 603], ['CALL_REJECTED', 403]])
  cause('UNKNOWN', [], [[]])
  cause('TRANSIENT', [0.7], [['NORMAL_TEMPORARY_FAILURE', 503], ['RECOVERY_ON_TIMER_EXPIRE', 504]])
  cause('LINE_REJECTED', [], [['CALL_REJECTED', 402]])
  cause('ORIGINATE_FAILED', [], [['GATEWAY_DOWN']])
  cause('INVALID_NUMBER', [0.88], [['UNALLOCATED_NUMBER', 404], ['INVALID_NUMBER_FORMAT', 484]])
  cause('DNC_SKIPPED', [], [['NUMBER_ON_DNC']])

  const answered: CampaignReport['answered'] = []
  const bands = (outcome: CampaignOutcome, shares: number[], peer: number) => {
    for (const [i, count] of split(totals.get(outcome) ?? 0, shares).entries()) {
      for (const [j, n] of split(count, [peer * 0.8, (1 - peer) * 0.8]).entries()) {
        const endedBy = (['PEER', 'PLATFORM', undefined] as const)[j]
        if (n > 0) answered.push({ outcome, talkBand: TALK_BANDS[i], ...(endedBy ? { endedBy } : {}), count: n })
      }
    }
  }
  bands('ANSWERED', [0.31, 0.17, 0.14, 0.09, 0.15, 0.1], 0.83)
  bands('BOT_FAILED', [0.5, 0.2, 0.3], 0.2)
  bands('OVERFLOW', [1], 0)
  bands('MACHINE_ANSWERED', [0.08, 0.22, 0.41, 0.2, 0.09], 0.3)

  const heard = split(totals.get('ANSWERED') ?? 0, [0.41, 0.24, 0.13, 0])
  return report(campaignId, {
    from: '2026-12-01T16:00:00Z', days, unanswered, answered: answered.filter((row) => row.count > 0),
    openings: openings(...(heard as [number, number, number, number, number])),
  })
}
