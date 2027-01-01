import { Link, createFileRoute } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { useEffect, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { flushSync } from 'react-dom'
import { useMutation } from '@tanstack/react-query'
import {
  ArrowRightLeft, Copy, Grid3x3, Mic, MicOff, Pause, Phone, PhoneOff, PhoneOutgoing,
  Play, Timer,
} from 'lucide-react'
import { Popover } from 'radix-ui'

import { Keypad } from '@/components/keypad'
import { LiveTranscriptBoundary } from '@/components/live-transcript'
import { Select } from '@/components/record-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { copyText, selectContents } from '@/lib/clipboard'
import { describeError } from '@/lib/errors'
import { requireRole } from '@/lib/guards'
import {
  conversationStartedAt, myParty, otherParty, useCallActions, useCurrentWrapUp, useElapsedSec,
  useIsWrapUpPending, useMyCalls, usePresence, usePresenceActions, useWaitingCalls, useWrapUpGrace,
} from '@/lib/agent'
import {
  ApiError, callApi, type CallSnapshot, type CurrentWrapUp, type SseWrapUpDraftPayload, type StaffedQueue, type WaitingCall,
} from '@/lib/api'
import { useContactFor } from '@/lib/contacts'
import {
  useCallbacks, useDispositions, useMyCDRs, useMyDay, type CDR, type WrapUp,
} from '@/lib/ledger'
import { useEventListener, useStreamStatus } from '@/lib/use-event-stream'
import { cn, formatDuration } from '@/lib/utils'

/**
 * Agent cockpit: the call and the work waiting on the left, the caller in the
 * middle, presence and wrap-up on the right.
 *
 * Every panel is fed by an endpoint that exists. The live transcript is the
 * centre column's third card: it carries both phases of one conversation,
 * because to the agent reading it that is what it is.
 */
export const Route = createFileRoute('/_app/agent/')({
  beforeLoad: ({ context }) => requireRole(context.user, 'AGENT'),
  component: AgentCockpit,
})

function AgentCockpit() {
  const streamStatus = useStreamStatus()
  const { data: presence } = usePresence(true)
  const signedIn = Boolean(presence && presence.state !== 'LOGGED_OUT')
  const { data: calls } = useMyCalls(signedIn)
  const call = calls?.items?.[0]
  const lastCall = useLastCall(signedIn, call)

  return (
    // From xl the cockpit is three columns that fill the page's height. Below
    // it the two side columns (320 + 280) leave the middle one about 124px at
    // 1024, too narrow for the caller card, so the right column's cards move
    // under the middle column's: two columns, the second about 420px, and the
    // page scrolls instead of fitting the viewport. DOM order stays left,
    // middle, right, so focus order is the visual order in both layouts.
    <div className="grid min-h-0 grid-cols-[320px_minmax(0,1fr)] grid-rows-[auto_1fr] items-start gap-4 xl:flex xl:h-full xl:items-stretch">
      <div className="row-span-2 flex w-[320px] shrink-0 flex-col gap-4">
        {call ? <CallPanel call={call} /> : signedIn ? <DialCard /> : null}
        <QueueCard signedIn={signedIn} />
        <CallbacksCard />
      </div>

      <div className="flex min-w-0 flex-col gap-4 xl:flex-1">
        <CallerCard call={call} lastCall={lastCall} />
        <LiveTranscriptBoundary
          callId={call?.callId ?? lastCall.callId}
          isLive={Boolean(call)}
          myAgentId={presence?.agentId}
          streamStatus={streamStatus}
          className="h-64 xl:h-auto xl:min-h-0 xl:flex-1"
        />
      </div>

      <div className="flex min-w-0 flex-col gap-4 xl:w-[280px] xl:shrink-0">
        <WrapUpCard call={call} lastCall={lastCall} />
        <TodayCard />
      </div>
    </div>
  )
}

/**
 * The call this cockpit is about when no call is live: the one that just
 * ended. The agent is still working it — reading the customer back, writing
 * the note — and a screen that emptied itself the moment the caller hung up
 * would take that away mid-sentence.
 *
 * Two sources, because neither alone covers it. The number is remembered here
 * the instant the live call disappears, so nothing flickers in the second
 * before the ledger row exists; the ledger is what survives a reload, and what
 * carries the disposition already filed.
 */
function useLastCall(signedIn: boolean, call?: CallSnapshot): LastCall {
  const { data } = useMyCDRs({ limit: 1 })
  const { data: presence } = usePresence(signedIn)
  const [remembered, setRemembered] = useState<{ callId: string; number?: string }>()

  // What the card shows for the call while it is up: the other side's number,
  // or — before the far end exists — the one the agent is dialling.
  const liveNumber = call
    ? otherParty(call, presence?.agentId)?.number
      ?? myParty(call, presence?.agentId)?.otherNumber
    : undefined

  useEffect(() => {
    // The call itself, not only one that names a number. An outbound call the
    // agent gives up on while it is still dialling has no other party yet, and
    // a cockpit that only remembered calls with a number fell back to the call
    // before it: the previous customer's number, and the previous call's id,
    // at the moment the agent started writing up the call they had just made.
    if (call) setRemembered({ callId: call.callId, number: liveNumber })
  }, [call, liveNumber])

  if (!signedIn) return {}

  const finished = data?.items?.[0]
  // The remembered call wins only while it is the newer of the two: once the
  // ledger has caught up it knows more — the wrap-up filed against it.
  if (remembered && remembered.callId !== finished?.callId) {
    return { callId: remembered.callId, number: remembered.number }
  }
  if (!finished) return {}
  return {
    callId: finished.callId,
    number: ledgerNumber(finished, presence?.extensionNumber),
    wrapUp: finished.wrapUp,
  }
}

/**
 * The other end of a finished call as the ledger names it. Its columns are
 * the call's own sides, not the agent's: on a call between two extensions
 * the agent can be either end, so compare its extension to name the other
 * one rather than picking a column by call type alone.
 */
function ledgerNumber(cdr: CDR, agentExtension?: string): string {
  if (cdr.callType === 'OUTBOUND') return cdr.toNumber
  if (cdr.callType === 'INTERNAL' && agentExtension) {
    if (cdr.fromNumber === agentExtension) return cdr.toNumber
    if (cdr.toNumber === agentExtension) return cdr.fromNumber
  }
  return cdr.fromNumber
}

/** The call the cockpit falls back to, and whatever is known about it. */
interface LastCall {
  callId?: string
  number?: string
  wrapUp?: WrapUp
}

// --- Left column -----------------------------------------------------------

/** Ringing shows who is calling; established shows the timer and the controls. */
function CallPanel({ call }: { call: CallSnapshot }) {
  const { t } = useTranslation()
  // Who "I" am has to come from the session, not from the call. On a call
  // between two extensions both parties carry an agentId, and taking the first
  // one showed the callee their caller's leg: the panel read CALLING OUT and
  // Dialling on a screen whose owner was the one being rung.
  const { data: presence } = usePresence(true)
  const mine = myParty(call, presence?.agentId)
  const actions = useCallActions({ surface: 'card', callId: call.callId, leg: mine })
  const other = otherParty(call, mine?.agentId)
  const elapsedSec = useElapsedSec(conversationStartedAt(call, presence?.agentId))

  // Being rung and ringing somebody are opposite situations that share a
  // state name only by accident: RINGING is a call delivered to this agent,
  // DIALING is the leg they placed. Treating both as "incoming" offered an
  // Accept button for a call the agent had just dialled themselves.
  const isOffered = mine?.state === 'RINGING'
  const isDialing = mine?.state === 'DIALING'
  const isUnanswered = isOffered || isDialing
  const isHeld = mine?.state === 'HELD'
  const isMuted = Boolean(mine?.isMuted)
  // One extension calling another is two people on a line, not a call being
  // handled: nowhere to pass it to and no queue to put it back into. The
  // server refuses hold, retrieve and transfer on it, so the keys are dark
  // rather than offering something that comes back as an error.
  const isInternal = call.callType === 'INTERNAL'

  return (
    <Card
      title={
        isOffered ? t('call.incoming') : isDialing ? t('call.outgoing') : t('agent.activeCall')
      }
      aside={<CallBadges call={call} />}
    >
      <div className="tabular text-base font-semibold">
        {/* While a placed call is still dialling there is no other party yet
            — the switch has not raised that leg — but the number being called
            is known: it rides the agent's own leg. */}
        {other?.number ?? mine?.otherNumber ?? t('call.unknownNumber')}
      </div>
      <div className="tabular mt-1 text-sm text-muted-foreground">
        {isUnanswered
          ? t(`partyStates.${mine?.state ?? 'RINGING'}`)
          : isHeld
            ? `${t('partyStates.HELD')} · ${formatDuration(elapsedSec, { padMinutes: true })}`
            : formatDuration(elapsedSec, { padMinutes: true })}
      </div>

      {isOffered ? (
        <div className="mt-3 flex gap-2">
          <Button
            className="flex-1 text-white hover:opacity-90"
            style={{ backgroundColor: 'var(--state-available)' }}
            disabled={actions.isAnswering}
            onClick={() => actions.answer.mutate(call.callId)}
          >
            <Phone />
            {actions.isAnswering ? t('call.answering') : t('call.accept')}
          </Button>
          <Button
            variant="outline"
            className="flex-1"
            onClick={() => actions.hangup.mutate(call.callId)}
          >
            {t('call.decline')}
          </Button>
        </div>
      ) : isDialing ? (
        // Nothing to accept on a call this agent placed; the only thing they
        // can do before the other side picks up is give up on it.
        <div className="mt-3">
          <Button
            variant="outline"
            className="w-full"
            onClick={() => actions.hangup.mutate(call.callId)}
          >
            {t('call.hangup')}
          </Button>
        </div>
      ) : (
        // Five controls in a 3×2 grid, hang up spanning the row it shares with
        // the keypad. A sixth cell held a disabled Conference button for a
        // while, tooltipped with the reason; the owner's answer was that the
        // product does not want conferencing at all, and a control for a
        // feature nobody is waiting for is just a dead key on the panel.
        <div
          role="group"
          aria-label={t('call.controls')}
          className="mt-3 grid grid-cols-3 gap-1.5"
        >
          <CallActionButton
            label={isMuted ? t('call.unmute') : t('call.mute')}
            active={isMuted}
            onClick={() =>
              isMuted ? actions.unmute.mutate(call.callId) : actions.mute.mutate(call.callId)
            }
          >
            {isMuted ? <MicOff /> : <Mic />}
          </CallActionButton>
          <CallActionButton
            label={isHeld ? t('call.retrieve') : t('call.hold')}
            active={isHeld}
            disabled={isInternal}
            onClick={() =>
              isHeld ? actions.retrieve.mutate(call.callId) : actions.hold.mutate(call.callId)
            }
          >
            {isHeld ? <Play /> : <Pause />}
          </CallActionButton>
          <TransferButton
            disabled={isInternal}
            onTransfer={(destination) =>
              actions.transfer.mutate({ callId: call.callId, destination })
            }
          />
          <DTMFButton callId={call.callId} />
          <Button
            variant="destructive"
            className="col-span-2 w-full"
            title={t('call.hangup')}
            aria-label={t('call.hangup')}
            onClick={() => actions.hangup.mutate(call.callId)}
          >
            <PhoneOff />
          </Button>
        </div>
      )}
      {actions.controlError && (
        <p role="alert" className="mt-2 text-xs" style={{ color: 'var(--state-breach)' }}>
          {describeError(actions.controlError, t)}
        </p>
      )}
    </Card>
  )
}

/** One cell of the control grid: an outlined icon button that fills its column. */
function CallActionButton({
  label,
  title,
  active,
  disabled,
  onClick,
  children,
}: {
  label: string
  title?: string
  active?: boolean
  disabled?: boolean
  onClick?: () => void
  children: ReactNode
}) {
  return (
    <Button
      variant="outline"
      aria-label={label}
      title={title ?? label}
      disabled={disabled}
      className={cn('w-full', active && 'border-primary/30 bg-primary/6 text-primary')}
      onClick={onClick}
    >
      {children}
    </Button>
  )
}

/**
 * The in-call pad. Every key is a tone on its way to the far end the moment it
 * is pressed — this is how an agent walks a caller's connection through an
 * external IVR. Composing a number here would mean nothing: the call is up.
 */
function DTMFButton({ callId }: { callId: string }) {
  const { t } = useTranslation()
  const { sendDtmf } = useCallActions()
  const [sent, setSent] = useState('')

  return (
    <Popover.Root onOpenChange={(open) => open && setSent('')}>
      <Popover.Trigger asChild>
        <Button
          variant="outline"
          className="w-full"
          title={t('call.dtmf')}
          aria-label={t('agent.keypad')}
        >
          <Grid3x3 />
        </Button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content
          align="start"
          sideOffset={6}
          className="z-50 w-44 rounded-md border bg-popover p-3 shadow-md"
        >
          <div className="flex flex-col gap-2">
            <Keypad
              onDigit={(digit) => {
                sendDtmf.mutate({ callId, digits: digit })
                setSent((current) => current + digit)
              }}
            />
            <p className="tabular min-h-4 text-xs text-muted-foreground">
              {sent ? t('call.dtmfSent', { digits: sent }) : t('call.dtmfHint')}
            </p>
          </div>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  )
}

/**
 * Transfer sends the far end to a queue extension or a number. The request is
 * the panel's, which shows its refusal: the popover is closed by then.
 */
function TransferButton({
  disabled,
  onTransfer,
}: {
  disabled?: boolean
  onTransfer: (destination: string) => void
}) {
  const { t } = useTranslation()
  const [destination, setDestination] = useState('')
  const [open, setOpen] = useState(false)

  const send = () => {
    const target = destination.trim()
    if (!target) return
    onTransfer(target)
    setDestination('')
    setOpen(false)
  }

  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger asChild>
        <Button
          variant="outline"
          className="w-full"
          disabled={disabled}
          title={t('call.transfer')}
          aria-label={t('call.transfer')}
        >
          <ArrowRightLeft />
        </Button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content
          align="start"
          sideOffset={6}
          className="z-50 rounded-md border bg-popover p-2 shadow-md"
        >
          <form
            className="flex items-center gap-2"
            onSubmit={(event) => {
              event.preventDefault()
              send()
            }}
          >
            <Input
              autoFocus
              className="tabular h-8 w-32"
              value={destination}
              placeholder={t('call.transferTo')}
              aria-label={t('call.transferTo')}
              onChange={(event) => setDestination(event.target.value)}
            />
            <Button type="submit" size="sm">
              {t('call.transfer')}
            </Button>
          </form>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  )
}

/** Click-to-dial: the agent's own phone answers first, then the customer rings. */
function DialCard() {
  const { t } = useTranslation()
  const [destination, setDestination] = useState('')
  const dial = useMutation({ mutationFn: callApi.dial })
  const isWrapUpPending = useIsWrapUpPending()

  const place = () => {
    const number = destination.trim()
    if (number) dial.mutate(number, { onSuccess: () => setDestination('') })
  }

  return (
    <Card title={t('agent.dialOut')}>
      <div className="flex gap-2">
        <Input
          className="tabular h-8"
          placeholder={t('agent.dialPlaceholder')}
          value={destination}
          inputMode="tel"
          disabled={isWrapUpPending}
          onChange={(event) => setDestination(event.target.value.replace(/[^0-9*#+]/g, ''))}
          onKeyDown={(event) => event.key === 'Enter' && place()}
        />
        <KeypadButton
          disabled={isWrapUpPending}
          onDigit={(digit) => setDestination((current) => current + digit)}
        />
        <Button
          disabled={isWrapUpPending || !destination.trim() || dial.isPending}
          title={isWrapUpPending ? t('agent.wrapUpBlocks') : undefined}
          onClick={place}
        >
          <PhoneOutgoing />
          {t('agent.dial')}
        </Button>
      </div>
      {isWrapUpPending && (
        <p className="mt-2 text-xs text-muted-foreground">{t('agent.wrapUpBlocks')}</p>
      )}
      {dial.isError && (
        <p className="mt-2 text-xs" style={{ color: 'var(--state-breach)' }}>
          {describeError(dial.error, t)}
        </p>
      )}
      {dial.isSuccess && (
        <p className="mt-2 text-xs text-muted-foreground">{t('agent.dialPlaced')}</p>
      )}
    </Card>
  )
}

/**
 * The keypad composes a number before dialling. It does not send DTMF into a
 * live call.
 */
function KeypadButton({
  onDigit,
  disabled,
}: {
  onDigit: (digit: string) => void
  disabled?: boolean
}) {
  const { t } = useTranslation()
  return (
    <Popover.Root>
      <Popover.Trigger asChild>
        <Button
          variant="outline"
          size="icon"
          disabled={disabled}
          title={t('agent.keypad')}
          aria-label={t('agent.keypad')}
        >
          <Grid3x3 />
        </Button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content
          align="end"
          sideOffset={6}
          className="z-50 w-44 rounded-md border bg-popover p-3 shadow-md"
        >
          <Keypad onDigit={onDigit} />
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  )
}

/**
 * The lines the agent is working: one row per queue they staff, with how many
 * callers are in it and how long the one at the front has waited.
 *
 * The queues are listed even when nobody is waiting, because a zero is an
 * answer. Listing only the waiting callers made a quiet line and no line at
 * all render identically — an agent who had never been staffed anywhere read
 * the same "nobody is waiting in your queues" as one whose queue was simply
 * idle, and only found out when a call never came.
 *
 * The wait turns red past the queue's own SLA threshold rather than past a
 * number invented here — a queue that promises twenty seconds and one that
 * promises two minutes are not breached at the same moment.
 */
function QueueCard({ signedIn }: { signedIn: boolean }) {
  const { t } = useTranslation()
  const { data, isPending } = useWaitingCalls(signedIn)
  const waiting = data?.items ?? []
  const queues = data?.queues ?? []

  return (
    <Card
      title={t('agent.myQueue')}
      aside={<span className="tabular">{t('agent.waitingCount', { count: waiting.length })}</span>}
      className="min-h-0 flex-1"
      bodyClassName="min-h-0 flex-1 overflow-y-auto"
    >
      {!signedIn ? (
        <Empty text={t('agent.signInPrompt')} />
      ) : isPending ? (
        <Empty text={t('common.loading')} />
      ) : queues.length === 0 ? (
        <Empty text={t('agent.noQueuesStaffed')} />
      ) : (
        <ul aria-label={t('agent.myQueue')} className="-mx-4 divide-y">
          {queues.map((queue) => (
            <QueueRow
              key={queue.queueId}
              queue={queue}
              waiting={waiting.filter((call) => call.queueId === queue.queueId)}
            />
          ))}
        </ul>
      )}
    </Card>
  )
}

function QueueRow({ queue, waiting }: { queue: StaffedQueue; waiting: WaitingCall[] }) {
  const { t } = useTranslation()
  // The front of the line is the longest wait; the list arrives in that order, so
  // it is the first of this queue's. That is who the queue serves next, but for a
  // caller who got their old place back: their wait counts from the resume, while
  // the queue keeps their old place.
  const front = waiting[0]
  const waitedSec = useElapsedSec(front?.joinedAt)
  const isBreached = queue.slaThresholdSec > 0 && waitedSec > queue.slaThresholdSec

  return (
    <li className="flex h-9 items-center gap-2 px-4">
      <span className="min-w-0 flex-1 truncate text-sm">
        {queue.displayName || queue.name}
      </span>
      {front ? (
        <span
          className="tabular w-12 shrink-0 text-right text-sm"
          style={isBreached ? { color: 'var(--state-breach)' } : undefined}
          title={t('agent.longestWait')}
        >
          {formatDuration(waitedSec, { padMinutes: true })}
        </span>
      ) : (
        <span className="w-12 shrink-0" />
      )}
      <span className="tabular w-6 shrink-0 text-right text-sm">{waiting.length}</span>
    </li>
  )
}

/** The promises waiting to be kept: the agent's real inbound work list. */
function CallbacksCard() {
  const { t } = useTranslation()
  const { data, isPending } = useCallbacks('OPEN')
  const items = data?.items ?? []

  return (
    <Card
      title={t('nav.callbacks')}
      aside={
        <>
          <span className="tabular">{t('agent.openCount', { count: data?.total ?? items.length })}</span>
          <Link to="/agent/callbacks" className="hover:text-primary">
            {t('common.viewAll')}
          </Link>
        </>
      }
      className="min-h-0 flex-1"
      bodyClassName="min-h-0 flex-1 overflow-y-auto"
    >
      {isPending ? (
        <Empty text={t('common.loading')} />
      ) : items.length === 0 ? (
        <Empty text={t('callbacks.empty')} />
      ) : (
        <ul className="-mx-4 divide-y">
          {items.map((callback) => (
            <li key={callback.id} className="flex h-9 items-center gap-2 px-4">
              <span className="tabular min-w-0 flex-1 truncate text-sm">
                {callback.phoneNumber}
              </span>
              <span className="truncate text-xs text-muted-foreground">{callback.message}</span>
            </li>
          ))}
        </ul>
      )}
    </Card>
  )
}

// --- Centre column ---------------------------------------------------------

/**
 * Who is on the phone: the contact behind the number where one is known, the
 * number itself where it is not, plus whatever the flow collected.
 */
function CallerCard({ call, lastCall }: { call?: CallSnapshot; lastCall: LastCall }) {
  const { t, i18n } = useTranslation()
  const { data: presence } = usePresence(true)
  const other = call ? otherParty(call, presence?.agentId) : undefined
  const mine = call ? myParty(call, presence?.agentId) : undefined
  const number = other?.number ?? mine?.otherNumber ?? lastCall.number
  const { contact } = useContactFor(number)
  // The live call's id while there is one, the call just finished afterwards:
  // the agent quoting it into a ticket is usually doing that during wrap-up,
  // after the caller has gone. It changes when the next call arrives, which is
  // exactly when it should stop being the one on screen.
  const callID = call?.callId ?? lastCall.callId

  // The id keeps the card up on its own: a call from a number the network
  // withheld has nothing else to show, and the agent is still writing it up —
  // and the id is what goes into the ticket.
  if (!call && !number && !callID) {
    return (
      <Card title={t('agent.contact')}>
        <Empty text={t('agent.noContact')} />
      </Card>
    )
  }

  const userData = Object.entries(call?.userData ?? {})
  const lastContactAt = contact?.lastCallAt
  const dateFormat = new Intl.DateTimeFormat(i18n.language, {
    year: 'numeric', month: 'short', day: 'numeric',
  })
  const callerName = contact?.name || number || t('call.unknownNumber')
  // The heading carries the name where there is one, so everything else the
  // agent might read out loud lines up beneath it.
  const subline = [
    contact ? number : undefined,
    contact?.company || undefined,
    other?.otherNumber ? t('agent.dialled', { number: other.otherNumber }) : undefined,
  ].filter((part): part is string => Boolean(part))

  return (
    <section data-caller-card className="rounded-md border bg-card p-4">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0 flex-1">
          {/* Wraps: tags and call badges drop under the name instead of
              running under the clock. A name longer than the row is cut and
              carries its whole value in the title. */}
          <div data-caller-name-row className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <span
              title={callerName}
              className={cn('min-w-0 max-w-full truncate text-lg font-semibold', !contact && 'tabular')}
            >
              {callerName}
            </span>
            {contact?.tags.map((tag) => (
              <Badge key={tag} className="max-w-full">
                <span title={tag} className="truncate">{tag}</span>
              </Badge>
            ))}
            {call && <CallBadges call={call} />}
          </div>
          {subline.length > 0 && (
            <div className="tabular mt-0.5 break-words text-sm text-muted-foreground">
              {subline.join(' · ')}
            </div>
          )}
          {callID && <CallID callID={callID} />}
        </div>
        {/* On a call the useful clock is when it started; afterwards it is
            when this customer was last spoken to, which is the number an
            agent reads before ringing them back. */}
        {call ? (
          <div data-caller-clock className="shrink-0 text-right">
            <div className="text-xs text-muted-foreground">{t('agent.started')}</div>
            <div className="tabular text-sm">{formatClock(call.createdAt)}</div>
          </div>
        ) : lastContactAt ? (
          <div data-caller-clock className="shrink-0 text-right">
            <div className="text-xs text-muted-foreground">{t('agent.lastContact')}</div>
            <div className="tabular text-sm">{dateFormat.format(new Date(lastContactAt))}</div>
          </div>
        ) : null}
      </div>

      {contact?.notes && (
        <p className="mt-3 break-words border-t pt-3 text-sm text-muted-foreground">{contact.notes}</p>
      )}

      {userData.length > 0 && (
        <dl className="mt-3 grid grid-cols-[repeat(2,minmax(0,1fr))] gap-x-4 gap-y-1 border-t pt-3">
          {userData.map(([key, value]) => (
            <div key={key} className="flex min-w-0 items-baseline justify-between gap-2">
              <dt title={key} className="max-w-[50%] truncate text-xs text-muted-foreground">{key}</dt>
              <dd title={String(value)} className="tabular min-w-0 truncate text-sm">{String(value)}</dd>
            </div>
          ))}
        </dl>
      )}
    </section>
  )
}

/**
 * The call's own id, short enough to sit on one line and copied in full.
 *
 * What reaches the clipboard and the tooltip is the whole uuid; the ellipsis
 * is a rendering of it and nothing else ever reads the shortened form. An
 * agent pasting an id into a ticket that silently lost sixteen characters
 * would be quoting a call nobody can find.
 *
 * The confirmation is inline rather than a toast: this codebase has no toast
 * layer, and the one it does have for copied credentials — the label changing
 * where the click happened — says the same thing without a second system. It
 * appears only after a write that succeeded. A refused copy (the clipboard
 * needs a secure context, and this page is often served over plain HTTP) says
 * so and shows the whole id selected beneath the button, so Ctrl/Cmd+C
 * finishes the job; it stays until the next attempt or the next call, rather
 * than vanishing with the selection while the agent reaches for the keys.
 */
function CallID({ callID }: { callID: string }) {
  const { t } = useTranslation()
  const [outcome, setOutcome] = useState<'idle' | 'copied' | 'failed'>('idle')
  const wholeID = useRef<HTMLElement>(null)
  // The id a copy that settles late is checked against: an answer about the
  // last call says nothing about this one.
  const current = useRef(callID)

  // A new call is a new id, so an outcome left over from the last one would be
  // claiming something about this one.
  useEffect(() => {
    current.current = callID
    setOutcome('idle')
  }, [callID])

  useEffect(() => {
    if (outcome !== 'copied') return
    const timer = setTimeout(() => setOutcome('idle'), 2_000)
    return () => clearTimeout(timer)
  }, [outcome])

  return (
    <>
      <button
        type="button"
        title={callID}
        aria-label={t('agent.copyCallId')}
        className="mt-1 flex max-w-full flex-wrap items-center gap-x-1.5 text-xs text-muted-foreground hover:text-foreground"
        onClick={async () => {
          const copying = callID
          const isCopied = await copyText(copying)
          if (current.current !== copying) return
          if (isCopied) {
            setOutcome('copied')
            return
          }
          // Rendered first, so the selection is made on what the agent sees.
          flushSync(() => setOutcome('failed'))
          selectContents(wholeID.current)
        }}
      >
        <span>
          {outcome === 'copied'
            ? t('agent.callIdCopied')
            : outcome === 'failed'
              ? t('agent.callIdCopyFailed')
              : t('agent.callId')}
        </span>
        <span className="tabular">{shortenID(callID)}</span>
        <Copy className="size-3 shrink-0" aria-hidden="true" />
      </button>
      {outcome === 'failed' && (
        <code ref={wholeID} className="mt-1 block select-all break-all font-mono text-xs">
          {callID}
        </code>
      )}
    </>
  )
}

/**
 * A uuid as `xxxxxxxx-xxxx…xxxx`: the first two groups, which is where v7's
 * timestamp lives and what makes two ids from the same shift tell apart, and
 * the last four characters for a spot check against the full value.
 *
 * Anything that is not the shape this expects is left alone rather than cut
 * blindly, so a malformed id reads as wrong instead of reading as fine.
 */
function shortenID(id: string): string {
  return /^[0-9a-f]{8}-[0-9a-f]{4}-/i.test(id) ? `${id.slice(0, 13)}…${id.slice(-4)}` : id
}

/** Call type, language and queue — the badges that fit beside a heading. */
function CallBadges({ call }: { call: CallSnapshot }) {
  const { t } = useTranslation()
  return (
    <>
      <Badge>{t(`callTypes.${call.callType}`)}</Badge>
      {call.queue?.name && <Badge>{call.queue.name}</Badge>}
      {call.language && <Badge>{call.language}</Badge>}
    </>
  )
}

// --- Right column ----------------------------------------------------------

/**
 * After-call work: what the platform filed on the agent's behalf, and the
 * button that says they looked at it.
 *
 * The record exists before this card renders — opened the moment the call
 * ended, with the ordinary disposition already chosen — so the common call is
 * one press. Anything else the agent has to say, they say by changing it. It
 * lives on the server, which is why reloading the page does not lose the note
 * or let anybody past the confirmation.
 *
 * The note follows the call rather than the state: an agent types it while
 * they are still talking, because that is when they know what to write. The
 * disposition waits for the hangup — it is the outcome, and a call in progress
 * does not have one yet. After Done the card shows what was filed, read-only.
 */
function WrapUpCard({ call, lastCall }: { call?: CallSnapshot; lastCall: LastCall }) {
  const { t } = useTranslation()
  const { data: presence } = usePresence(true)
  const signedIn = Boolean(presence && presence.state !== 'LOGGED_OUT')
  const { wrapUp } = usePresenceActions()
  const { data: vocabulary } = useDispositions()
  const { data: latest } = useCurrentWrapUp(signedIn)
  // What the agent has typed, kept by the call it is about: a note about one
  // customer must never ride along onto another call's record.
  const [drafts, setDrafts] = useState<Record<string, { note?: string; dispositionCode?: string }>>({})
  // The calls that were up, as the page last saw them, and the last of them
  // until the page stops waiting for its after-call work.
  const [seen, setSeen] = useState<Record<string, CallSnapshot>>({})
  const [lastLiveID, setLastLiveID] = useState<string>()
  useEffect(() => {
    if (!call) return
    setSeen((all) => ({ ...all, [call.callId]: call }))
    setLastLiveID(call.callId)
  }, [call])
  // The last live call when a filing was accepted: only a note is waited for.
  const [settledCallID, setSettledCallID] = useState<string>()
  // The last AI draft the stream delivered. It is only used while its call is
  // the one being wrapped up, so a draft for another call is simply never read.
  const [streamedDraft, setStreamedDraft] = useState<AiDraft | undefined>()
  useEventListener('AGENT_WRAP_UP_DRAFTED', (event) => {
    const payload = event.payload as unknown as SseWrapUpDraftPayload | undefined
    const callId = payload?.callId ?? event.callId
    if (!callId) return
    setStreamedDraft({
      callId,
      dispositionCode: payload?.dispositionCode || undefined,
      note: payload?.note ?? '',
    })
  })

  const inWrapUp = presence?.availability === 'WRAP_UP'
  const elapsedSec = useElapsedSec(presence?.enteredAt)
  const dispositions = vocabulary?.items ?? []

  const activeCallID = call?.callId ?? presence?.wrapUpCallId

  // The sheet stays in front of the agent until they confirm it. Between the
  // caller hanging up and presence saying "after-call work" there is a moment
  // where the platform names no call at all — a live gap of about a second —
  // and a form that emptied itself in it would take the note they were
  // halfway through writing. A call that gets no record has nothing to wait
  // for, and its sheet goes with it. Nor is the wait for ever: beginning the
  // work can fail on the server.
  const lastLive = lastLiveID ? seen[lastLiveID] : undefined
  const awaitedCallID =
    lastLive &&
    getsWrapUp(lastLive, presence?.agentId) &&
    (lastLive.callId !== settledCallID || drafts[lastLive.callId]?.note !== undefined)
      ? lastLive.callId
      : undefined
  const pendingCallID = latest && !latest.isConfirmed ? latest.callId : undefined
  const isAwaiting =
    !call && awaitedCallID !== presence?.wrapUpCallId && awaitedCallID !== pendingCallID
  useWrapUpGrace(isAwaiting ? awaitedCallID : undefined, () => setLastLiveID(undefined))
  const heldCallID = activeCallID ?? awaitedCallID
  // A note that has no sheet and was not filed stays in front of the agent until
  // they dismiss it: its call got no record, or another call has ended since.
  // One typed on a call that owes no after-call work went with its sheet.
  const unfiledCallID = heldCallID
    ? undefined
    : Object.keys(drafts).find((callId) =>
        drafts[callId].note &&
        callId !== pendingCallID &&
        !(wrapUp.isPending && wrapUp.variables.callId === callId) &&
        (!seen[callId] || getsWrapUp(seen[callId], presence?.agentId)))
  const sheetCallID = heldCallID ?? (unfiledCallID ? undefined : pendingCallID)

  // Fileable means *this* sheet's call is finished, not that some call is.
  // An agent can be on a new call while the last one is still unconfirmed — a
  // direct call reaches them in after-call work — and confirming then would
  // put this conversation's note on the previous conversation. For the same
  // reason the new call's sheet starts blank: the previous record, confirmed
  // or not, and its AI draft are never read into it (see `open` below).
  // Presence names the call only during after-call work; for an agent who has
  // moved on, the unconfirmed record does.
  const isFileable =
    !call && (sheetCallID === presence?.wrapUpCallId || sheetCallID === pendingCallID)

  // The server answers with the agent's most recent record, confirmed or not,
  // and in a request of its own: during a new call, and for a moment after it,
  // that is the previous call's. The sheet only ever works from the record of
  // its own call, and is blank until that one arrives. `latest` stays available
  // to the read-only view of what was filed.
  const open = latest?.callId === sheetCallID ? latest : undefined

  // What is being filed is what the sheet shows until the answer, which removes
  // the draft: nothing typed or drafted by the AI meanwhile would be in it.
  const isFiling = wrapUp.isPending && wrapUp.variables.callId === sheetCallID
  const isRefusedHere = wrapUp.isError && wrapUp.variables.callId === sheetCallID

  const draft = (sheetCallID && drafts[sheetCallID]) || {}
  const setDraft = (changed: typeof draft) => {
    if (sheetCallID) setDrafts((all) => ({ ...all, [sheetCallID]: { ...all[sheetCallID], ...changed } }))
  }
  const dropDraft = (dropped: string | undefined) =>
    setDrafts((all) => Object.fromEntries(Object.entries(all).filter(([callId]) => callId !== dropped)))
  // The record can have been filed though the answer to Done was an error. Once
  // it reads as filed with what was typed, nothing is left of that call to file.
  // Dropped rather than hidden: `latest` moves on to the next call's record.
  // While presence still names the call, its sheet is the agent's to file again,
  // and until Done is answered the sheet stays as it is.
  useEffect(() => {
    if (!latest?.isConfirmed || latest.callId === activeCallID) return
    const typed = drafts[latest.callId]
    if (typed?.note !== undefined && typed.note.trim() !== latest.note) return
    if (typed) dropDraft(latest.callId)
    if (latest.callId === lastLiveID && !wrapUp.isPending) setSettledCallID(latest.callId)
  }, [latest, activeCallID, drafts, lastLiveID, wrapUp.isPending])
  const showForm = Boolean(sheetCallID)

  // What was filed: the confirmed record for this call if there is one, then
  // the ledger's answer for the last one, which is what survives a reload.
  const filed = !showForm ? (latest?.isConfirmed ? latest : lastCall.wrapUp) : undefined

  // The record is the starting point; the draft is only what the agent has
  // changed since. That way a reload shows the disposition already chosen and
  // whatever note was saved, and nothing here has to remember it.
  //
  // The AI's draft sits between the two: a field the agent has not touched
  // shows the draft, a field they have touched keeps their value. The draft
  // never overwrites typing; it is offered back instead.
  const aiDraft = aiDraftFor(open, streamedDraft)
  const entered = isFiling ? wrapUp.variables : draft
  const prefill = isFiling ? undefined : aiDraft
  const dispositionCode = entered.dispositionCode ?? prefill?.dispositionCode ?? open?.dispositionCode ?? ''
  const note = entered.note ?? (prefill?.note || open?.note) ?? ''
  const isDispositionAI = Boolean(aiDraft?.dispositionCode) && dispositionCode === aiDraft?.dispositionCode
  const isNoteAI = Boolean(aiDraft?.note) && note === aiDraft?.note
  const isDraftOffered =
    Boolean(aiDraft) &&
    ((Boolean(aiDraft?.note) && !isNoteAI) || (Boolean(aiDraft?.dispositionCode) && !isDispositionAI))
  const useDraft = () => {
    if (!aiDraft) return
    setDraft({
      ...(aiDraft.dispositionCode && isFileable ? { dispositionCode: aiDraft.dispositionCode } : {}),
      ...(aiDraft.note ? { note: aiDraft.note } : {}),
    })
  }

  const complete = () => {
    // The sheet stops being the agent's the moment the server takes it: what
    // they changed is now on the record, and the card reads that back. By then
    // the agent can be on the next call, whose sheet is none of this filing's.
    //
    // Without the record only what they entered is sent: a field left out keeps
    // what is on it, and an empty note would clear one the page never showed.
    const filedCallID = sheetCallID
    // Done is only offered with no call up, so the last live call has ended,
    // filed or not: once this is accepted, nothing is left to wait for but a
    // note typed on another call, before the answer or while it is awaited.
    const endedCallID = lastLiveID
    // Even with nothing changed there is a draft from here on, until the call is
    // filed or its note dismissed: a refusal is news on another sheet that long.
    setDraft({})
    wrapUp.mutate({ callId: sheetCallID, ...(open ? { dispositionCode, note } : draft) }, {
      onSuccess: () => {
        dropDraft(filedCallID)
        setSettledCallID(endedCallID)
      },
    })
  }

  return (
    <Card
      title={t('agent.wrapUp')}
      aside={
        inWrapUp ? (
          <span className="tabular flex items-center gap-1 text-sm">
            <Timer className="size-3.5" style={{ color: 'var(--state-acw)' }} />
            {formatDuration(elapsedSec, { padMinutes: true })}
          </span>
        ) : undefined
      }
    >
      {unfiledCallID ? (
        <div className="flex flex-col gap-2">
          <p className="text-xs" style={{ color: 'var(--state-breach)' }}>
            {t(unfiledCallID === lastCall.callId ? 'agent.wrapUpNotOpened' : 'agent.previousNotFiled')}
          </p>
          <p className="max-h-64 select-text overflow-y-auto whitespace-pre-wrap break-words text-sm">
            {drafts[unfiledCallID].note}
          </p>
          <Button variant="outline" className="w-full" onClick={() => dropDraft(unfiledCallID)}>
            {t('agent.dismissNote')}
          </Button>
        </div>
      ) : filed ? (
        <FiledWrapUp wrapUp={filed} />
      ) : !showForm ? (
        <Empty text={t('agent.wrapUpIdle')} />
      ) : (
        <div className="flex flex-col gap-2">
          {(isDispositionAI || isNoteAI || isDraftOffered) && (
            <div className="flex h-7 items-center justify-between gap-2">
              {isDispositionAI || isNoteAI ? <Badge>{t('agent.aiDraft')}</Badge> : <span />}
              {isDraftOffered && (
                <Button variant="ghost" size="sm" disabled={isFiling} onClick={useDraft}>
                  {t('agent.useAiDraft')}
                </Button>
              )}
            </div>
          )}
          <Select
            ariaLabel={t('agent.disposition')}
            value={dispositionCode}
            disabled={!isFileable || isFiling}
            onChange={(next) => setDraft({ dispositionCode: next })}
            options={[
              // Only where the platform has not chosen for us: with a record
              // open there is always a disposition, and an empty first option
              // would invite the agent to unset it.
              ...(dispositionCode ? [] : [{ value: '', label: t('agent.chooseDisposition') }]),
              ...dispositions.map((d) => ({ value: d.code, label: d.label })),
            ]}
          />
          <textarea
            className="min-h-16 w-full rounded-md border bg-card p-2 text-sm outline-none placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-2 focus-visible:ring-ring/30"
            placeholder={t('agent.wrapUpNote')}
            aria-label={t('agent.wrapUpNote')}
            value={note}
            maxLength={4000}
            readOnly={isFiling}
            onChange={(event) => setDraft({ note: event.target.value })}
          />
          <Button
            className="w-full"
            disabled={!isFileable || wrapUp.isPending}
            onClick={complete}
          >
            {t('agent.done')}
          </Button>
          {!isFileable && <p className="text-xs text-muted-foreground">{t('agent.wrapUpDuringCall')}</p>}
          {wrapUp.isError && (isRefusedHere || drafts[wrapUp.variables.callId ?? '']) && (
            <p className="text-xs" style={{ color: 'var(--state-breach)' }}>
              {isRefusedHere ||
              (wrapUp.error instanceof ApiError && wrapUp.error.code === 'WRAP_UP_CALL_MISMATCH')
                ? describeError(wrapUp.error, t)
                : t('agent.previousNotFiled')}
            </p>
          )}
        </div>
      )}
    </Card>
  )
}

/**
 * Whether the platform opens an after-call record for a call the agent leaves,
 * going by the page's last look at it: both ends of a customer's call answered.
 * The agent's own answer says nothing on a call they placed, where their phone
 * picks itself up. The server decides; this only says whether to wait for it.
 */
function getsWrapUp(call: CallSnapshot, agentId: string | undefined): boolean {
  const answered = call.parties.filter((p) => p.answeredAt)
  return (
    call.callType !== 'INTERNAL' &&
    answered.some((p) => p.agentId === agentId) &&
    answered.some((p) => p.agentId !== agentId)
  )
}

/** An AI draft of the record, from the stream or from the record itself. */
interface AiDraft {
  callId: string
  dispositionCode?: string
  note: string
}

/**
 * The draft for the call being wrapped up, if there is one. The record carries
 * it too (a reload, a missed event), so the stream only makes it arrive sooner.
 * Until the record is there the sheet is blank, and a draft is not shown either.
 * Nor is it over a record already filed: that holds what the agent filed.
 */
function aiDraftFor(
  open: CurrentWrapUp | null | undefined,
  streamed: AiDraft | undefined,
): AiDraft | undefined {
  if (!open || open.isConfirmed) return undefined
  if (streamed?.callId === open.callId) return streamed
  if (open.draftGeneratedAt) {
    return {
      callId: open.callId,
      dispositionCode: open.draftDispositionCode || undefined,
      note: open.draftNote ?? '',
    }
  }
  return undefined
}

/** What the agent filed for the last call. Finished work, so it is read. */
function FiledWrapUp({ wrapUp }: { wrapUp: { dispositionLabel: string; note: string } }) {
  const { t } = useTranslation()
  return (
    <div className="flex flex-col gap-2">
      <Row label={t('agent.disposition')}>
        <Badge>{wrapUp.dispositionLabel}</Badge>
      </Row>
      <p className="text-sm text-muted-foreground">
        {wrapUp.note || t('agent.wrapUpNoNote')}
      </p>
    </div>
  )
}

/**
 * The agent's own day.
 *
 * Handle time is talk plus after-call work; occupancy is that against the time
 * signed in. Both come from the server, which has the ledger and the presence
 * history to derive them from.
 */
function TodayCard() {
  const { t } = useTranslation()
  const { data: presence } = usePresence(true)
  const signedIn = Boolean(presence && presence.state !== 'LOGGED_OUT')
  const { data: today, isPending } = useMyDay(signedIn)

  if (!signedIn) {
    return (
      <Card title={t('agent.today')}>
        <Empty text={t('agent.signInPrompt')} />
      </Card>
    )
  }

  return (
    <Card title={t('agent.today')}>
      {isPending || !today ? (
        <Empty text={t('common.loading')} />
      ) : (
        <dl className="divide-y">
          <Row label={t('agent.callsHandled')}>
            <span className="tabular font-semibold">{today.callsHandled}</span>
          </Row>
          <Row label={t('agent.aht')}>
            <span className="tabular font-semibold">{formatDuration(today.avgHandleSec)}</span>
          </Row>
          <Row label={t('agent.acwAvg')}>
            <span className="tabular font-semibold">{formatDuration(today.avgWrapUpSec)}</span>
          </Row>
          <Row label={t('agent.occupancy')}>
            <span className="tabular font-semibold">{today.occupancyPct}%</span>
          </Row>
          {/* How much of the day's after-call work somebody actually looked
              at. The platform files a record for every call that owes after-call
              work, so the denominator is those calls, not the agent's
              diligence. */}
          <Row label={t('agent.wrapUpsConfirmed')}>
            <span className="tabular font-semibold">
              {today.confirmedPct}%
              <span className="ml-1 font-normal text-muted-foreground">
                {t('agent.ofOpened', { confirmed: today.wrapUpsConfirmed, opened: today.wrapUpsOpened })}
              </span>
            </span>
          </Row>
        </dl>
      )}
    </Card>
  )
}

// --- Shared ----------------------------------------------------------------

function Card({
  title,
  aside,
  children,
  className,
  bodyClassName,
}: {
  title: string
  aside?: ReactNode
  children: ReactNode
  className?: string
  bodyClassName?: string
}) {
  return (
    <section className={cn('flex flex-col rounded-md border bg-card p-4', className)}>
      <div className="mb-3 flex shrink-0 items-center justify-between gap-2">
        <h2 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {title}
        </h2>
        {/* Secondary information sits at the end of the title line, in the
            same recessive ink as the title itself. */}
        <span className="flex items-center gap-1.5 text-xs text-muted-foreground">{aside}</span>
      </div>
      <div className={bodyClassName}>{children}</div>
    </section>
  )
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex h-8 items-center justify-between gap-2">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="text-sm">{children}</dd>
    </div>
  )
}

function Empty({ text }: { text: string }) {
  return <p className="text-xs text-muted-foreground">{text}</p>
}

function formatClock(iso: string): string {
  return new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
}
