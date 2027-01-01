import { createFileRoute } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { useState } from 'react'

import { KpiCard } from '@/components/kpi-card'
import { PageHeader } from '@/components/page-header'
import { Select } from '@/components/record-dialog'
import { DataTable, TBody, THead, TableMessage, Td, Th, Tr } from '@/components/table'
import { Button } from '@/components/ui/button'
import { describeError } from '@/lib/errors'
import { requireRole } from '@/lib/guards'
import { useQueues } from '@/lib/catalog'
import {
  formatDuration, reportDayFormat, useDailyReport, useOverview, useQueueReport, useReportZone,
} from '@/lib/ledger'
import { lastDaysIn } from '@/lib/zoned-day'

/** Aggregates over the finished-call ledger for a chosen window. */
export const Route = createFileRoute('/_app/admin/reports')({
  beforeLoad: ({ context }) => requireRole(context.user, 'ADMIN', 'SUPERVISOR'),
  component: ReportsPage,
})

type Window = 'today' | '7d' | '30d'

/** How many days a window is, today included. Today is the server's own default. */
const DAYS = { '7d': 7, '30d': 30 }

function ReportsPage() {
  const { t, i18n } = useTranslation()
  const [window, setWindow] = useState<Window>('today')
  // Days are the deployment's, whatever zone the browser is in.
  const zone = useReportZone()
  const { from, to } = window === 'today' || !zone ? {} : lastDaysIn(DAYS[window], zone)

  const overview = useOverview(from, to)
  const byQueue = useQueueReport(from, to)
  const daily = useDailyReport(from, to)
  const queues = useQueues()

  const queueName = (queueId: string | null) =>
    queues.data?.items.find((q) => q.id === queueId)?.name ?? t('reports.unknownQueue')

  const formatDay = reportDayFormat(i18n.language, { month: 'short', day: 'numeric', weekday: 'short' })
  const data = overview.data

  return (
    <>
      <PageHeader
        title={t('nav.reports')}
        description={t('reports.hint')}
        actions={
          <Select
            value={window}
            disabled={!zone}
            onChange={(next) => setWindow(next as Window)}
            options={[
              { value: 'today', label: t('reports.today') },
              { value: '7d', label: t('reports.last7') },
              { value: '30d', label: t('reports.last30') },
            ]}
          />
        }
      />

      {overview.isError && (
        <p className="mb-4 text-xs text-muted-foreground">{describeError(overview.error, t)}</p>
      )}

      <div className="mb-4 grid grid-cols-4 gap-4">
        <KpiCard
          label={t('reports.totalCalls')}
          value={data?.totalCalls ?? '—'}
          note={t('reports.inWindow')}
        />
        <KpiCard
          label={t('reports.answered')}
          value={data ? `${data.answeredCalls} / ${data.totalCalls}` : '—'}
          note={t('reports.abandonedNote', { count: data?.abandonedCalls ?? 0 })}
          tone={data && data.abandonedCalls > 0 ? '--state-breach' : undefined}
        />
        <KpiCard
          label={t('reports.contained')}
          value={
            data && data.totalCalls > 0
              ? `${Math.round((data.containedCalls / data.totalCalls) * 100)}%`
              : '—'
          }
          note={t('reports.containedNote', { count: data?.containedCalls ?? 0 })}
        />
        <KpiCard
          label={t('reports.avgBot')}
          value={data && data.avgBotSec > 0 ? formatDuration(data.avgBotSec) : '—'}
          note={t('reports.avgTalkNote', {
            talk: data && data.avgTalkSec > 0 ? formatDuration(data.avgTalkSec) : '—',
          })}
        />
      </div>

      <div className="grid grid-cols-2 items-start gap-4">
        <DataTable>
          <THead>
            <Th>{t('reports.queue')}</Th>
            <Th align="right">{t('reports.calls')}</Th>
            <Th align="right">{t('reports.answeredShort')}</Th>
            <Th align="right">
              <span title={t('reports.slaHint')}>{t('reports.sla')}</span>
            </Th>
            <Th align="right">{t('reports.avgWait')}</Th>
            <Th align="right">{t('reports.maxWait')}</Th>
          </THead>
          <TBody>
            {byQueue.isPending && <TableMessage colSpan={6}>{t('common.loading')}</TableMessage>}
            {byQueue.data?.items.length === 0 && (
              <TableMessage colSpan={6}>{t('reports.noQueueCalls')}</TableMessage>
            )}
            {byQueue.data?.items.map((row) => (
              <Tr key={row.queueId ?? 'none'}>
                <Td>{queueName(row.queueId)}</Td>
                <Td align="right" className="tabular">{row.totalCalls}</Td>
                <Td align="right" className="tabular">{row.answeredCalls}</Td>
                {/* Over every call offered — the same denominator the
                    supervisor's wallboard uses. */}
                <Td align="right" className="tabular">
                  {row.totalCalls > 0
                    ? `${Math.round((row.answeredWithinSla / row.totalCalls) * 100)}%`
                    : '—'}
                </Td>
                <Td align="right" className="tabular">{formatDuration(row.avgWaitSec)}</Td>
                <Td align="right" className="tabular">{formatDuration(row.maxWaitSec)}</Td>
              </Tr>
            ))}
          </TBody>
        </DataTable>

        <DataTable>
          <THead>
            <Th>{t('reports.day')}</Th>
            <Th align="right">{t('reports.calls')}</Th>
            <Th align="right">{t('reports.answeredShort')}</Th>
            <Th align="right">{t('reports.containedShort')}</Th>
            <Th align="right">{t('reports.abandonedShort')}</Th>
          </THead>
          <TBody>
            {daily.isPending && <TableMessage colSpan={5}>{t('common.loading')}</TableMessage>}
            {/* The period menu waits for this report's zone, so its failure must
                show and be recoverable here. */}
            {daily.isError && (
              <TableMessage colSpan={5}>
                <span className="flex items-center justify-between gap-4">
                  {describeError(daily.error, t)}
                  <Button variant="outline" size="sm" disabled={daily.isFetching} onClick={() => void daily.refetch()}>
                    {t('routeError.retry')}
                  </Button>
                </span>
              </TableMessage>
            )}
            {daily.data?.items.length === 0 && (
              <TableMessage colSpan={5}>{t('reports.noCalls')}</TableMessage>
            )}
            {daily.data?.items.map((row) => (
              <Tr key={row.day}>
                <Td>{formatDay(row.day)}</Td>
                <Td align="right" className="tabular">{row.totalCalls}</Td>
                <Td align="right" className="tabular">{row.answeredCalls}</Td>
                <Td align="right" className="tabular">{row.containedCalls}</Td>
                <Td align="right" className="tabular">{row.abandonedCalls}</Td>
              </Tr>
            ))}
          </TBody>
        </DataTable>
      </div>
    </>
  )
}
