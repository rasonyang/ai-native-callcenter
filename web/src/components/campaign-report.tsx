import { useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { CellText, DataTable, TBody, THead, TableMessage, Td, Th, Tr } from '@/components/table'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  attemptCauseText, inOutcomeDisplayOrder, LEAD_INTENTS, useCampaignReport,
  type Campaign, type CampaignOutcome, type CampaignReport as Report,
} from '@/lib/campaigns'
import { describeError, fieldErrorText } from '@/lib/errors'
import { addDays, dayWindowIn, formatInZone, type CalendarDay } from '@/lib/zoned-day'

/** The answered outcomes a day has a column for; the others are in the Not answered table. */
const ANSWERED_COLUMNS = ['ANSWERED', 'MACHINE_ANSWERED', 'BOT_FAILED', 'OVERFLOW'] as const satisfies CampaignOutcome[]

const PRESETS = { last7: 7, last30: 30 } as const
type Preset = keyof typeof PRESETS

interface Days {
  first: CalendarDay
  last: CalendarDay
}

/**
 * Where a campaign's calls were lost, day by day (getCampaignReport): the days,
 * why calls were not answered, how long the answered ones lasted and who hung
 * up, and what became of the opening line. Every number is the server's count;
 * the screen adds up totals only. What is not known has a row or a column of
 * its own. Days are the deployment's, whatever zone the browser is in: the
 * first answer names the zone, and a chosen day is turned into instants in it.
 */
export function CampaignReport({ campaign }: { campaign: Campaign }) {
  const { t } = useTranslation()
  const [isTestCallsLeftOut, setIsTestCallsLeftOut] = useState(false)
  // The preset in use, or the days picked by hand. `asked` is the last pair
  // that was complete: a date half typed asks for nothing.
  const [preset, setPreset] = useState<Preset | undefined>('last7')
  const [picked, setPicked] = useState<Days>({ first: '', last: '' })
  const [asked, setAsked] = useState<Days>({ first: '', last: '' })
  // Kept through a refused window, whose answer names no zone.
  const [zone, setZone] = useState<string>()

  const today = zone ? formatInZone(new Date(), zone).slice(0, 10) : undefined
  const presetDays = (of: Preset): Days =>
    today ? { first: addDays(today, 1 - PRESETS[of]), last: today } : { first: '', last: '' }
  const days = preset ? presetDays(preset) : asked
  // The server's own default is the seven days, so the first read needs no zone.
  const window = !zone || preset === 'last7' ? {} : dayWindowIn(days.first, days.last, zone)
  const { data, isPending, isError, error } = useCampaignReport(campaign.id, {
    ...window,
    ...(isTestCallsLeftOut ? { isTestNumber: false } : {}),
  })
  if (data && data.timeZone !== zone) setZone(data.timeZone)

  const shown = preset ? days : picked
  const pick = (next: Partial<Days>) => {
    const range = { ...shown, ...next }
    setPreset(undefined)
    setPicked(range)
    if (range.first && range.last) setAsked(range)
    else if (preset) setAsked(shown)
  }

  return (
    <>
      <div className="mb-3 flex flex-wrap items-center gap-x-4 gap-y-2 text-sm">
        <div role="group" aria-label={t('campaign.report.range')} className="flex flex-wrap items-center gap-2">
          {(Object.keys(PRESETS) as Preset[]).map((name) => (
            <Button
              key={name}
              variant="outline"
              aria-pressed={preset === name}
              className="aria-pressed:border-foreground"
              disabled={!zone}
              onClick={() => setPreset(name)}
            >
              {t(`campaign.report.${name}`)}
            </Button>
          ))}
          <Input
            type="date"
            className="h-8 w-36 tabular"
            aria-label={t('campaign.report.firstDay')}
            disabled={!zone}
            max={shown.last || undefined}
            value={shown.first}
            onChange={(e) => pick({ first: e.target.value })}
          />
          <span className="text-muted-foreground">–</span>
          <Input
            type="date"
            className="h-8 w-36 tabular"
            aria-label={t('campaign.report.lastDay')}
            disabled={!zone}
            min={shown.first || undefined}
            value={shown.last}
            onChange={(e) => pick({ last: e.target.value })}
          />
          {zone && <span className="text-xs text-muted-foreground">{t('campaign.report.zone', { zone })}</span>}
        </div>
        <label className="flex items-center gap-2">
          <input
            type="checkbox"
            checked={isTestCallsLeftOut}
            onChange={(e) => setIsTestCallsLeftOut(e.target.checked)}
          />
          {t('campaign.summary.leaveOutTestCalls')}
        </label>
      </div>
      {isPending ? (
        <p className="text-xs text-muted-foreground">{t('common.loading')}</p>
      ) : isError || !data ? (
        <p role="alert" className="text-xs text-muted-foreground">
          {fieldErrorText(error, 'from', t) ?? describeError(error, t)}
        </p>
      ) : (
        <div className="space-y-4">
          <DaysTable report={data} />
          <div className="grid items-start gap-4 xl:grid-cols-2">
            <UnansweredTable report={data} />
            <div className="space-y-4">
              <OpeningsTable report={data} />
              <AnsweredTable report={data} />
            </div>
          </div>
        </div>
      )}
    </>
  )
}

const total = (rows: Array<{ count: number }>): number => rows.reduce((sum, row) => sum + row.count, 0)

const NUMBER = 'tabular text-xs'

/** One row a day, the latest first, and the total of each column. */
function DaysTable({ report }: { report: Report }) {
  const { t } = useTranslation()
  const rows = report.days.toReversed().map((day) => ({
    date: day.date,
    counts: [
      total(day.attemptsByOutcome),
      ...ANSWERED_COLUMNS.map((o) => day.attemptsByOutcome.find((row) => row.outcome === o)?.count ?? 0),
      ...LEAD_INTENTS.map((l) => day.attemptsByLeadIntent.find((row) => row.leadIntent === l)?.count ?? 0),
    ],
  }))
  return (
    <Section title={t('campaign.report.byDay')} note={t('campaign.report.byDayNote')}>
      <DataTable>
        <THead>
          <Th>{t('campaign.report.day')}</Th>
          <Th align="right">{t('campaign.report.attempts')}</Th>
          {ANSWERED_COLUMNS.map((o) => (
            <Th key={o} align="right">{t(`campaign.report.answeredBy.${o}`)}</Th>
          ))}
          {LEAD_INTENTS.map((l) => (
            <Th key={l} align="right">{t(`campaign.report.leads.${l}`)}</Th>
          ))}
        </THead>
        <TBody>
          {rows.map((row) => (
            <Tr key={row.date}>
              <Td className={`${NUMBER} whitespace-nowrap`}>{row.date}</Td>
              {row.counts.map((count, i) => (
                <Td key={i} align="right" className={count === 0 ? `${NUMBER} text-muted-foreground` : NUMBER}>{count}</Td>
              ))}
            </Tr>
          ))}
          <Tr className="font-medium">
            <Td className="text-xs">{t('campaign.summary.total')}</Td>
            {rows[0]?.counts.map((_, i) => (
              <Td key={i} align="right" className={NUMBER}>{rows.reduce((sum, row) => sum + row.counts[i], 0)}</Td>
            ))}
          </Tr>
        </TBody>
      </DataTable>
    </Section>
  )
}

/** Why calls were not answered: the outcome, the switch's cause and the far end's SIP status. */
function UnansweredTable({ report }: { report: Report }) {
  const { t } = useTranslation()
  const absent = <span className="text-muted-foreground">{t('campaign.report.noneRecorded')}</span>
  return (
    <Section title={t('campaign.report.unanswered')}>
      <DataTable>
        <THead>
          <Th>{t('campaign.outcome')}</Th>
          <Th>{t('campaign.report.cause')}</Th>
          <Th>{t('campaign.report.sipStatus')}</Th>
          <Th align="right">{t('campaign.report.count')}</Th>
        </THead>
        <TBody>
          {report.unanswered.length === 0 && <TableMessage colSpan={4}>{t('campaign.report.none')}</TableMessage>}
          {inOutcomeDisplayOrder(report.unanswered).map((row) => (
            <Tr key={`${row.outcome} ${row.hangupCause ?? ''} ${row.sipStatus ?? ''}`}>
              <Td className="text-xs">{t(`campaign.outcomes.${row.outcome}`)}</Td>
              <Td className="text-xs">
                {row.hangupCause === undefined ? absent : (
                  <CellText maxWidth="max-w-56" minWidth="min-w-upto-24 xl:min-w-upto-48">
                    {attemptCauseText({ hangupCause: row.hangupCause }, t)}
                  </CellText>
                )}
              </Td>
              <Td className={NUMBER}>{row.sipStatus ?? absent}</Td>
              <Td align="right" className={NUMBER}>{row.count}</Td>
            </Tr>
          ))}
          {report.unanswered.length > 0 && (
            <Tr className="font-medium">
              <Td className="text-xs">{t('campaign.summary.total')}</Td>
              <Td />
              <Td />
              <Td align="right" className={NUMBER}>{total(report.unanswered)}</Td>
            </Tr>
          )}
        </TBody>
      </DataTable>
    </Section>
  )
}

type AnsweredRow = Report['answered'][number]

/** The server sends a row for each side; a table row is one outcome and band. */
const isAlike = (a: AnsweredRow, b: AnsweredRow) =>
  a.outcome === b.outcome && a.talkBand.talkSecMin === b.talkBand.talkSecMin

/** The columns of the answered table, in order: who ended the call. */
const SIDES = ['PEER', 'PLATFORM', undefined] as const

/** How long answered calls lasted and which side hung up, a row per outcome and band that occurred. */
function AnsweredTable({ report }: { report: Report }) {
  const { t } = useTranslation()
  const heads = inOutcomeDisplayOrder(report.answered).filter((row, i, all) => all.findIndex((r) => isAlike(r, row)) === i)
  return (
    <Section title={t('campaign.report.answered')} note={t('campaign.report.answeredNote')}>
      <DataTable>
        <THead>
          <Th>{t('campaign.outcome')}</Th>
          <Th>{t('campaign.report.talkTime')}</Th>
          <Th align="right">{t('campaign.report.PEER')}</Th>
          <Th align="right">{t('campaign.report.PLATFORM')}</Th>
          <Th align="right">{t('campaign.report.unknown')}</Th>
          <Th align="right">{t('campaign.summary.total')}</Th>
        </THead>
        <TBody>
          {report.answered.length === 0 && <TableMessage colSpan={6}>{t('campaign.report.none')}</TableMessage>}
          {heads.map((head) => {
            const { outcome, talkBand } = head
            const rows = report.answered.filter((row) => isAlike(row, head))
            return (
              <Tr key={`${outcome} ${talkBand.talkSecMin}`}>
                <Td className="text-xs">
                  {t(outcome === 'ANSWERED' ? 'campaign.report.answeredBy.ANSWERED' : `campaign.outcomes.${outcome}`)}
                </Td>
                <Td className={`${NUMBER} whitespace-nowrap`}>
                  {talkBand.talkSecMax === undefined
                    ? t('campaign.report.bandOpen', { min: talkBand.talkSecMin })
                    : t('campaign.report.band', { min: talkBand.talkSecMin, max: talkBand.talkSecMax })}
                </Td>
                {SIDES.map((side) => (
                  <Td key={side ?? ''} align="right" className={NUMBER}>
                    {total(rows.filter((row) => row.endedBy === side))}
                  </Td>
                ))}
                <Td align="right" className={NUMBER}>{total(rows)}</Td>
              </Tr>
            )
          })}
          {report.answered.length > 0 && (
            <Tr className="font-medium">
              <Td className="text-xs">{t('campaign.summary.total')}</Td>
              <Td />
              {SIDES.map((side) => (
                <Td key={side ?? ''} align="right" className={NUMBER}>
                  {total(report.answered.filter((row) => row.endedBy === side))}
                </Td>
              ))}
              <Td align="right" className={NUMBER}>{total(report.answered)}</Td>
            </Tr>
          )}
        </TBody>
      </DataTable>
    </Section>
  )
}

/** What became of the opening line on the calls a person answered. */
function OpeningsTable({ report }: { report: Report }) {
  const { t } = useTranslation()
  return (
    <Section title={t('campaign.report.openings')} note={t('campaign.report.openingsNote')}>
      <DataTable>
        <THead>
          <Th>{t('campaign.report.opening')}</Th>
          <Th align="right">{t('campaign.report.count')}</Th>
        </THead>
        <TBody>
          {report.openings.map((row) => (
            <Tr key={row.botOpening ?? ''}>
              <Td className="text-xs">{t(`campaign.report.openingStates.${row.botOpening ?? 'unknown'}`)}</Td>
              <Td align="right" className={NUMBER}>{row.count}</Td>
            </Tr>
          ))}
          <Tr className="font-medium">
            <Td className="text-xs">{t('campaign.summary.total')}</Td>
            <Td align="right" className={NUMBER}>{total(report.openings)}</Td>
          </Tr>
        </TBody>
      </DataTable>
    </Section>
  )
}

function Section({ title, note, children }: { title: string; note?: string; children: ReactNode }) {
  return (
    // Narrower cell padding than a listing's: the days have eleven number columns.
    <section className="[&_td]:px-1 [&_th]:px-1 xl:[&_td]:px-2 xl:[&_th]:px-2">
      <h2 className="mb-3 text-xs font-medium uppercase tracking-wide text-muted-foreground">{title}</h2>
      {children}
      {note && <p className="mt-2 text-xs text-muted-foreground">{note}</p>}
    </section>
  )
}
