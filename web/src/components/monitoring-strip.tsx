import { useEffect } from 'react'
import { useTranslation } from 'react-i18next'

import { StatusDot } from '@/components/status-pill'
import { Button } from '@/components/ui/button'
import { useElapsedSec, useLeaveMonitoring, useRoster } from '@/lib/agent'
import type { Monitoring } from '@/lib/api'
import { describeError } from '@/lib/errors'
import { cn, formatDuration } from '@/lib/utils'

const DOT: Record<Monitoring['state'], string> = {
  CONNECTING: 'var(--state-ringing)',
  UP: 'var(--state-oncall)',
  FAILED: 'var(--state-breach)',
}

/** The causes with words of their own; any other reads as "could not be reached". */
const CAUSES = new Set(['USER_BUSY', 'CALL_REJECTED', 'NO_ANSWER', 'USER_NOT_REGISTERED', 'NOT_SENT'])

/**
 * What a supervisor monitors, in the topbar of every page: the mode, the
 * agent, how long, who hears them, and the button that takes them off.
 *
 * It shows the server's word and never its own guess. The strip going away
 * while the leg is up would leave a supervisor on a call they believe they
 * left, so pressing the button does not hide it: the server's answer does.
 */
export function MonitoringStrip({
  monitoring,
  onDismiss,
}: {
  monitoring: Monitoring
  /** A failure is read and put away; that is the page's own business. */
  onDismiss: () => void
}) {
  const { t } = useTranslation()
  const { mode, state, isModeChange, isInterrupted, cause } = monitoring
  const elapsedSec = useElapsedSec(monitoring.enteredAt)
  const leave = useLeaveMonitoring()
  const { data: roster } = useRoster(true)
  const name =
    roster?.items.find((row) => row.agentId === monitoring.agentId)?.displayName ??
    monitoring.agentExtensionNumber

  const isFailed = state === 'FAILED'
  const isUp = state === 'UP'

  // A refused leave is about the leg it was for. It is read and put away with
  // Escape, or gone with that leg.
  const { isError: isLeaveRefused, reset: forgetLeave } = leave
  useEffect(forgetLeave, [forgetLeave, monitoring.callId, monitoring.agentId, mode, isFailed])
  useEffect(() => {
    if (!isLeaveRefused) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') forgetLeave()
    }
    document.addEventListener('keydown', onKeyDown)
    return () => document.removeEventListener('keydown', onKeyDown)
  }, [isLeaveRefused, forgetLeave])

  const title = isFailed
    ? t(`monitoring.${isInterrupted ? 'interrupted' : 'failed'}.${mode}`)
    : isUp
      ? t(`monitoring.up.${mode}`)
      : isModeChange
        ? t(`monitoring.changing.${mode}`)
        : t('monitoring.connecting')
  const detail = isUp
    ? t(`monitoring.hears.${mode}`, { name })
    : isFailed
      ? t(`monitoring.cause.${isInterrupted ? 'LEFT' : CAUSES.has(cause ?? '') ? cause : 'UNKNOWN'}`)
      : undefined

  // What gives way, in order: who hears them (below xl it is only read out),
  // then the name down to its floor, then the breadcrumb. After a failure the
  // name goes first: the cause is the message. line-clamp rather
  // than truncate, whose text would count whole in the strip's own minimum.
  return (
    <div
      data-monitoring-strip
      className="relative flex h-10 shrink-[10000] items-center gap-2 rounded-md border bg-card pl-3 pr-1 text-sm"
    >
      <StatusDot color={DOT[state]} />
      <span role="status" className="whitespace-nowrap font-medium">
        {title}
      </span>
      <span
        className={cn('line-clamp-1 min-w-12 max-w-40 break-all', isFailed && 'shrink-[10000]')}
        title={name}
      >
        {name}
      </span>
      {isUp && (
        <span className="tabular text-muted-foreground">
          {formatDuration(elapsedSec, { padMinutes: true })}
        </span>
      )}
      {detail && (
        <span
          className={cn(
            'line-clamp-1 min-w-0 border-l pl-2 text-xs text-muted-foreground',
            isUp && 'shrink-[10000] max-xl:sr-only',
          )}
          title={detail}
        >
          {detail}
        </span>
      )}
      {isFailed ? (
        <Button variant="outline" onClick={onDismiss}>
          {t('monitoring.dismiss')}
        </Button>
      ) : (
        <Button variant="outline" disabled={leave.isPending} onClick={() => leave.mutate()}>
          {isUp || isModeChange ? t(`monitoring.stop.${mode}`) : t('common.cancel')}
        </Button>
      )}
      {isLeaveRefused && (
        <p
          role="alert"
          className="absolute right-0 top-full z-50 mt-1 w-64 rounded-md border bg-popover p-2 text-xs shadow-md"
          style={{ color: 'var(--state-breach)' }}
        >
          {t('monitoring.leaveError')} {describeError(leave.error, t)}
        </p>
      )}
    </div>
  )
}
