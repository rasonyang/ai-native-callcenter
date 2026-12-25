import { useRef } from 'react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { PageHeader } from '@/components/page-header'
import { RecordingPlayer } from '@/components/recording-player'
import { TranscribedLateHint } from '@/components/transcript-late-hint'
import { useNameThisPage } from '@/lib/breadcrumb'
import { ApiError } from '@/lib/api'
import { describeError } from '@/lib/errors'
import {
  formatDuration, recordingAudioUrl, useCDR,
  type CDR, type TranscriptLine,
} from '@/lib/ledger'

/**
 * A call the bot handed to a person, with no final row yet: the row still has
 * the bot's leg alone and says `NO_ANSWER` with no reason (#1042). The legs
 * matter: an outbound call nobody answered has no reason either. The caller
 * may be waiting, or talking to an agent, or long gone: the row stays like
 * this for good when the application was down as the call ended.
 */
export function isAwaitingResult(cdr: CDR): boolean {
  return cdr.status === 'NO_ANSWER' && !cdr.missedReason
    && cdr.legs.length === 1 && cdr.legs[0].kind === 'BOT'
}

/**
 * One finished call: its facts, its recording, and the words spoken. Both the
 * supervisor's call page and the agent's own call page render this component,
 * so the two cannot drift; who may read the call is the server's answer, and a
 * 403 names itself as not one of the reader's calls.
 */
export function CallDetail({ callId }: { callId: string }) {
  const { t, i18n } = useTranslation()
  const { data, isPending, isError, error } = useCDR(callId)

  // A finished call has no name, so the trail ends in the id it is filed
  // under — which is also what anyone quoting this page will quote.
  useNameThisPage(callId)

  if (isPending) {
    return <p className="text-xs text-muted-foreground">{t('common.loading')}</p>
  }
  if (error instanceof ApiError && error.status === 403) {
    return (
      <div role="status" className="max-w-md rounded-md border bg-card p-4 text-sm">
        <div className="font-medium">{t('cdr.notYours')}</div>
        <p className="mt-1 text-xs text-muted-foreground">{t('cdr.notYoursHint')}</p>
      </div>
    )
  }
  if (error instanceof ApiError && error.status === 404) {
    return (
      <div role="status" className="max-w-md rounded-md border bg-card p-4 text-sm">
        <div className="font-medium">{t('cdr.noRecord')}</div>
        <p className="mt-1 text-xs text-muted-foreground">{t('cdr.noRecordHint')}</p>
      </div>
    )
  }
  if (isError || !data) {
    return <p className="text-xs text-muted-foreground">{describeError(error, t)}</p>
  }

  const { cdr, transcript, recordings } = data
  const awaitingResult = isAwaitingResult(cdr)
  const startFormat = new Intl.DateTimeFormat(i18n.language, {
    dateStyle: 'medium', timeStyle: 'medium',
  })

  return (
    <>
      <PageHeader
        title={`${cdr.fromNumber || t('cdr.unknownNumber')} → ${cdr.toNumber || '—'}`}
        description={startFormat.format(new Date(cdr.startedAt))}
        actions={<CallIdItem callId={cdr.callId} />}
      />

      <div className="mb-4 grid grid-cols-[minmax(0,1fr)_360px] items-start gap-4">
        <div className="min-w-0 rounded-md border bg-card p-4">
          <h2 className="mb-3 text-xs font-medium uppercase tracking-wide text-muted-foreground">
            {t('cdr.journey')}
          </h2>
          <Journey cdr={cdr} />
          <dl className="mt-4 grid grid-cols-2 gap-x-4 gap-y-3 xl:grid-cols-3">
            <Fact label={t('cdr.did')}>
              <span className="tabular">{cdr.did || '—'}</span>
            </Fact>
            <Fact label={t('cdr.status')}>
              {awaitingResult
                ? t('cdr.awaitingResult')
                : cdr.missedReason
                  ? t(`cdr.missedReasons.${cdr.missedReason}`)
                  : t(`cdr.statuses.${cdr.status}`)}
            </Fact>
            <Fact label={t('cdr.duration')}>
              <span className="tabular">{formatDuration(cdr.totalSec)}</span>
            </Fact>
            {/* Before the final row the cause is the bot leg's, not the call's. */}
            <Fact label={t('cdr.hangupCause')}>{(!awaitingResult && cdr.hangupCause) || '—'}</Fact>
            <Fact label={t('cdr.botTime')}>
              <span className="tabular">{formatDuration(cdr.botSec)}</span>
            </Fact>
            <Fact label={t('cdr.waitTime')}>
              <span className="tabular">{formatDuration(cdr.queueWaitSec)}</span>
            </Fact>
            <Fact label={t('cdr.talkTime')}>
              <span className="tabular">{formatDuration(cdr.talkSec)}</span>
            </Fact>
            <Fact label={t('cdr.billTime')}>
              <span className="tabular">{formatDuration(cdr.billSec)}</span>
            </Fact>
          </dl>
          {cdr.userData && Object.keys(cdr.userData).length > 0 && (
            <>
              <h2 className="mb-2 mt-4 text-xs font-medium uppercase tracking-wide text-muted-foreground">
                {t('cdr.userData')}
              </h2>
              <dl className="grid grid-cols-2 gap-x-4 gap-y-2">
                {Object.entries(cdr.userData).map(([key, value]) => (
                  <Fact key={key} label={key}>
                    {typeof value === 'string' ? value : JSON.stringify(value)}
                  </Fact>
                ))}
              </dl>
            </>
          )}
        </div>

        <div className="min-w-0 rounded-md border bg-card p-4">
          <h2 className="mb-3 text-xs font-medium uppercase tracking-wide text-muted-foreground">
            {t('cdr.recording')}
          </h2>
          {recordings.length === 0 ? (
            <p className="text-xs text-muted-foreground">{t('cdr.noRecording')}</p>
          ) : (
            recordings.map((recording) => (
              <div key={recording.id} className="mb-2 last:mb-0">
                <RecordingPlayer src={recordingAudioUrl(recording.id)} durationSec={recording.durationSec} />
                <p className="mt-1 text-xs text-muted-foreground tabular wrap-anywhere">
                  {formatDuration(recording.durationSec)} ·{' '}
                  {(recording.sizeBytes / 1024 / 1024).toFixed(1)} MB · {recording.backend}
                </p>
              </div>
            ))
          )}
        </div>
      </div>

      <div className="rounded-md border bg-card p-4">
        <h2 className="mb-3 text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t('cdr.transcript')}
        </h2>
        {transcript.length === 0 ? (
          <p className="text-xs text-muted-foreground">{t('cdr.noTranscript')}</p>
        ) : (
          <ol className="space-y-2">
            {transcript.map((entry) => (
              <TranscriptRow key={entry.seq} entry={entry} startedAt={cdr.startedAt} />
            ))}
          </ol>
        )}
      </div>
    </>
  )
}

/**
 * The id the call is filed under, whole and copyable: it is the trace key in
 * the logs and the id in webhook deliveries, so it is where an analysis starts
 * (#714). It sits with the header's actions, which never shrink, so it stays
 * on one line and the title is what gives way.
 */
function CallIdItem({ callId }: { callId: string }) {
  const { t } = useTranslation()
  const shown = useRef<HTMLElement>(null)
  return (
    <>
      <span className="text-xs text-muted-foreground">{t('agent.callId')}</span>
      <code
        ref={shown}
        className="inline-flex h-7 items-center whitespace-nowrap rounded-md border bg-background px-2 font-mono text-xs tabular"
      >
        {callId}
      </code>
      <CopyButton key={callId} value={callId} target={shown} />
    </>
  )
}

function Journey({ cdr }: { cdr: CDR }) {
  const { t } = useTranslation()
  if (cdr.legs.length === 0) {
    return <p className="text-xs text-muted-foreground">—</p>
  }
  return (
    <div className="flex flex-wrap items-center gap-1.5 text-xs">
      {cdr.legs.map((leg, index) => (
        <span key={index} className="flex min-w-0 items-center gap-1.5">
          {index > 0 && <span className="text-muted-foreground/50">→</span>}
          <span className="min-w-0 rounded-full border px-2 py-0.5 wrap-anywhere">
            {t(`cdr.legs.${leg.kind}`)}
            {leg.label && <span className="ml-1 text-muted-foreground">{leg.label}</span>}
            <span className="ml-1 tabular text-muted-foreground">
              {formatDuration(leg.durationSec)}
            </span>
          </span>
        </span>
      ))}
    </div>
  )
}

function Fact({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-xs text-muted-foreground wrap-anywhere">{label}</dt>
      <dd className="text-[13px] wrap-anywhere">{children}</dd>
    </div>
  )
}

/** Seconds into the call, so the transcript reads against the recording. */
function offsetLabel(occurredAt: string, startedAt: string): string {
  const offset = (new Date(occurredAt).getTime() - new Date(startedAt).getTime()) / 1000
  return formatDuration(offset)
}

function TranscriptRow({ entry, startedAt }: { entry: TranscriptLine; startedAt: string }) {
  const { t } = useTranslation()
  const isCustomer = entry.speaker === 'CUSTOMER'

  let body: React.ReactNode
  if (entry.kind === 'TEXT') {
    const text = String(entry.content.text ?? '')
    const heard = entry.content.heard
    if (heard === 'NONE') {
      // A turn the caller heard none of reads differently from one said:
      // the words are the model's draft, never played to the leg (#579).
      body = (
        <span className="text-muted-foreground">
          {text} {t('cdr.heard.none')}
        </span>
      )
    } else if (heard === 'PARTIAL') {
      body = (
        <span>
          {text}{' '}
          <span className="text-muted-foreground">
            {t('cdr.heard.partial', { ms: entry.content.playedMs })}
          </span>
        </span>
      )
    } else {
      body = <span>{text}</span>
    }
  } else if (entry.kind === 'TOOL_CALL') {
    body = (
      <span className="text-muted-foreground">
        {t('cdr.toolCalled', { tool: String(entry.content.name ?? '') })}
      </span>
    )
  } else if (entry.kind === 'TOOL_RESULT') {
    body = (
      <span className="text-muted-foreground">
        {t('cdr.toolAnswered', { tool: String(entry.content.name ?? '') })}
      </span>
    )
  } else {
    body = <span className="text-muted-foreground">{JSON.stringify(entry.content)}</span>
  }

  return (
    <li className="flex gap-3 text-[13px]">
      <span className="w-12 shrink-0 pt-px text-right text-xs tabular text-muted-foreground">
        {offsetLabel(entry.occurredAt, startedAt)}
      </span>
      <span
        className={`w-14 shrink-0 pt-px text-xs font-medium ${
          isCustomer ? 'text-foreground' : 'text-primary'
        }`}
      >
        {t(`cdr.speakers.${entry.speaker}`)}
      </span>
      <span className="min-w-0 flex-1 wrap-anywhere">
        {body}
        {entry.content.isTranscribedLate === true && <TranscribedLateHint />}
      </span>
    </li>
  )
}
