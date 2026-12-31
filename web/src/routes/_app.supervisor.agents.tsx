import { useQueryClient } from '@tanstack/react-query'
import { createFileRoute } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { useEffect, useRef, useState, type ReactNode } from 'react'
import { Headphones, LogOut, Mic, PhoneCall, Search } from 'lucide-react'
import { Popover } from 'radix-ui'

import { PageHeader } from '@/components/page-header'
import { Select } from '@/components/record-dialog'
import { usePhoneChip } from '@/components/softphone-bar'
import { describeError } from '@/lib/errors'
import { requireRole } from '@/lib/guards'
import { StatusDot, StatusPill } from '@/components/status-pill'
import {
  CellText, DataTable, TBody, THead, TableFooter, TableMessage, Td, Th, Tr,
} from '@/components/table'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  latestMonitoring, useElapsedSec, useForceLogout, useMonitorCall, useMonitoring, usePresence,
  useRoster,
} from '@/lib/agent'
import type { Availability, MonitorMode, Presence, RosterEntry } from '@/lib/api'
import type { PhoneChip } from '@/lib/phone'
import { optionsUrl, usePhoneBridge, type PhoneBridge } from '@/lib/phone-bridge'
import { useStaffedQueueIds } from '@/lib/session'
import { cn, formatDuration } from '@/lib/utils'

/** Filter options, in the order the wallboard stacks them. */
const AVAILABILITIES: Availability[] = [
  'READY',
  'ON_CALL',
  'WRAP_UP',
  'NOT_READY',
  'DEVICE_UNREACHABLE',
  'LOGGED_OUT',
]

/** Live agent roster: who could take a call, and if not, why. */
export const Route = createFileRoute('/_app/supervisor/agents')({
  beforeLoad: ({ context }) => requireRole(context.user, 'SUPERVISOR'),
  component: AgentRoster,
})

function AgentRoster() {
  const { t } = useTranslation()
  const { data, isPending, isError, error } = useRoster(true)
  const [filter, setFilter] = useState('')
  const [availability, setAvailability] = useState('')
  const { data: presence } = usePresence(true)
  const phoneChip = usePhoneChip(presence)
  const block = monitorBlockOf(presence, phoneChip, usePhoneBridge())
  // The call whose row says what is wrong with the phone. It goes when the
  // phone is ready, and does not come back by itself when it fails again.
  const [explainedAt, setExplainedAt] = useState<ExplainedAt>()
  useEffect(() => {
    if (block !== 'notReady') setExplainedAt(undefined)
  }, [block])
  // One for the page: a supervisor has one phone, and only the latest press can
  // have been refused.
  const monitor = useMonitorCall()

  const all = data?.items ?? []
  const needle = filter.trim().toLowerCase()
  const rows = all.filter((row) => {
    if (availability && row.availability !== availability) return false
    if (!needle) return true
    return (
      row.displayName.toLowerCase().includes(needle) ||
      row.username.toLowerCase().includes(needle) ||
      (row.extensionNumber ?? '').includes(needle)
    )
  })
  // An empty list or their own row alone may be a queue with nobody else in it,
  // or no queue at all; only the account's queues tell.
  const isAlone = data !== undefined && all.every((row) => row.agentId === presence?.agentId)
  const { data: queueIds } = useStaffedQueueIds(isAlone)
  const hasNoQueue = isAlone && queueIds?.length === 0
  const nothingToPress = hasNoQueue
    ? t('supervisor.noQueueAssigned')
    : all.some((row) => row.isOnCall && row.currentCallId)
      ? undefined
      : t('supervisor.monitor.nobodyOnCall')
  const online = all.filter((row) => row.state !== 'LOGGED_OUT').length

  return (
    <>
      <PageHeader
        title={t('nav.agents')}
        actions={
          <>
            <div className="relative">
              <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
              <Input
                className="w-56 pl-7"
                placeholder={t('supervisor.searchAgents')}
                value={filter}
                onChange={(event) => setFilter(event.target.value)}
              />
            </div>
            <div className="w-40">
              <Select
                value={availability}
                onChange={setAvailability}
                ariaLabel={t('supervisor.status')}
                options={[
                  { value: '', label: t('supervisor.allStatuses') },
                  ...AVAILABILITIES.map((value) => ({
                    value,
                    label: t(`availability.${value}`),
                  })),
                ]}
              />
            </div>
          </>
        }
      />

      {/* Said once, before anybody clicks. The setup card never opens by
          itself on a supervisor's screens, so this line and a press on a mode
          are the ways to it. A phone nobody bound is an administrator's to fix. */}
      {block === 'noPhone' && (
        <p className="mb-3 text-xs text-muted-foreground">{t('supervisor.monitor.noPhone')}</p>
      )}
      {(block === 'setup' || block === 'notReady') && (
        <div
          data-phone-line
          className="mb-4 flex min-h-12 items-center gap-2 rounded-md border bg-card px-4 py-2"
        >
          <StatusDot color={block === 'setup' ? 'var(--state-ringing)' : phoneChip.dot} />
          <PhoneProblem isSetup={block === 'setup'} chip={phoneChip} />
        </div>
      )}

      <DataTable>
        <THead>
          <Th>{t('supervisor.status')}</Th>
          <Th>{t('supervisor.name')}</Th>
          <Th>{t('supervisor.ext')}</Th>
          {/* Two lines at most, here and under Phone, which fit the row: a
              call that begins takes room for its buttons, and no row may
              change its height for it. */}
          <Th>
            <span className="block min-w-14">{t('supervisor.timeInState')}</span>
          </Th>
          <Th>{t('supervisor.device')}</Th>
          <Th align="right">{t('supervisor.actions')}</Th>
        </THead>
        <TBody>
          {isPending && <TableMessage colSpan={6}>{t('common.loading')}</TableMessage>}
          {isError && <TableMessage colSpan={6}>{describeError(error, t)}</TableMessage>}
          {!isPending && rows.length === 0 && (
            <TableMessage colSpan={6}>
              {hasNoQueue ? nothingToPress : t('supervisor.noAgents')}
            </TableMessage>
          )}
          {rows.map((row) => (
            <AgentRow
              key={row.agentId}
              row={row}
              monitoring={{ block, phoneChip, explainedAt, setExplainedAt, monitor }}
            />
          ))}
        </TBody>
      </DataTable>

      {!isPending && all.length > 0 && (
        <div data-roster-footer className="rounded-b-md border border-t-0 bg-card">
          <TableFooter>
            <span>{t('supervisor.onlineCount', { online, total: all.length })}</span>
            {/* In the footer, which is there either way: its coming and going
                with the first and the last call moves no row. */}
            {nothingToPress && <span className="px-4 text-foreground">{nothingToPress}</span>}
            <span className="tabular">{rows.length}</span>
          </TableFooter>
        </div>
      )}
    </>
  )
}

function AgentRow({
  row,
  monitoring,
}: {
  row: RosterEntry
  monitoring: MonitoringControls
}) {
  const { t } = useTranslation()
  const elapsedSec = useElapsedSec(row.enteredAt)
  const forceLogout = useForceLogout()
  const isSignedIn = row.state !== 'LOGGED_OUT'
  const callId = row.isOnCall ? row.currentCallId : undefined

  return (
    <Tr>
      <Td>
        <StatusPill availability={row.availability} reason={row.reason} />
      </Td>
      <Td>
        <div className="flex items-baseline gap-2">
          <CellText maxWidth="max-w-64" minWidth="min-w-upto-18 xl:min-w-upto-20" className="font-medium">
            {row.displayName}
          </CellText>
          {/* Where room is short, the username gives way before the name. */}
          <div className="min-w-0 shrink-[10000]">
            <CellText
              maxWidth="max-w-40"
              minWidth="min-w-upto-4"
              className="text-xs text-muted-foreground"
            >
              {row.username}
            </CellText>
          </div>
        </div>
      </Td>
      <Td className="tabular">{row.extensionNumber ?? '—'}</Td>
      <Td className="tabular">{formatDuration(elapsedSec)}</Td>
      <Td className="text-xs">
        <span className="block min-w-10 text-muted-foreground">
          {row.state === 'LOGGED_OUT' ? (
            '—'
          ) : row.isRegistered ? (
            t('supervisor.deviceOk')
          ) : (
            // A registered phone that stopped answering keepalives looks exactly
            // like a working one to its agent, so it is called out here.
            <span style={{ color: 'var(--state-breach)' }}>{t('supervisor.deviceLost')}</span>
          )}
        </span>
      </Td>
      <Td align="right">
        <div className="flex items-center justify-end gap-1">
          {callId && (
            <>
              <MonitorButtons agentId={row.agentId} callId={callId} {...monitoring} />
              <span aria-hidden className={cn('mx-1 h-4 w-px bg-border', !isSignedIn && 'invisible')} />
            </>
          )}
          {/* An agent on a call may be signed out. The room stays, or the
              three buttons would slide to where this one was. */}
          {!isSignedIn && callId && (
            <Button variant="ghost" className="invisible px-2" aria-hidden disabled>
              <ForceLogoutLabel />
            </Button>
          )}
          {isSignedIn && (
            <Popover.Root>
              <Popover.Trigger asChild>
                <Button variant="ghost" className="px-2" title={t('supervisor.forceLogout')}>
                  <ForceLogoutLabel />
                </Button>
              </Popover.Trigger>
              <Popover.Portal>
                <Popover.Content
                  align="end"
                  sideOffset={4}
                  className="z-50 w-64 rounded-md border bg-popover p-3 text-sm shadow-md"
                >
                  <p className="mb-3 text-xs text-muted-foreground">
                    {t('supervisor.forceLogoutConfirm', { name: row.displayName })}
                  </p>
                  <div className="flex justify-end gap-2">
                    <Popover.Close asChild>
                      <Button size="sm" variant="ghost">
                        {t('common.cancel')}
                      </Button>
                    </Popover.Close>
                    <Popover.Close asChild>
                      <Button
                        size="sm"
                        variant="destructive"
                        onClick={() => forceLogout.mutate(row.agentId)}
                      >
                        {t('supervisor.forceLogout')}
                      </Button>
                    </Popover.Close>
                  </div>
                </Popover.Content>
              </Popover.Portal>
            </Popover.Root>
          )}
        </div>
      </Td>
    </Tr>
  )
}

function ForceLogoutLabel() {
  const { t } = useTranslation()
  return (
    <>
      <LogOut />
      <span className="max-xl:sr-only">{t('supervisor.forceLogout')}</span>
    </>
  )
}

/** The three ways into a call, in order of how much the agent notices. */
const MONITOR_MODES: { mode: MonitorMode; Icon: typeof Headphones }[] = [
  { mode: 'LISTEN', Icon: Headphones },
  { mode: 'WHISPER', Icon: Mic },
  { mode: 'BARGE', Icon: PhoneCall },
]

/**
 * What stands between the supervisor and listening in:
 *
 * - `noPhone`: no phone is bound to the account. Nothing here to set up.
 * - `setup`: this browser has no phone, or one without the microphone. The
 *   setup card is the way out.
 * - `notReady`: the phone is set up and something is wrong with it, or it is
 *   still connecting. The chip names it and what to do.
 */
type MonitorBlock = 'noPhone' | 'setup' | 'notReady'

/**
 * The supervisor's own phone, judged before anything is sent. The switch
 * holding a registration is not enough: another browser may have made it, and
 * a press here would ring that one.
 *
 * Nothing is said while it is not known: presence is loading or failed to
 * load, or the switch has a registration and the extension has not reported
 * since the page loaded. The server has the last word on that press.
 */
function monitorBlockOf(
  presence: Presence | null | undefined,
  chip: PhoneChip,
  { presence: extension, state }: PhoneBridge,
): MonitorBlock | undefined {
  if (presence === undefined) return undefined
  if (!presence?.extensionNumber) return 'noPhone'
  if (chip.kind === 'setup') return 'setup'
  // The chip does not look at the microphone, and without it nobody would hear
  // the supervisor.
  if (extension === 'PRESENT' && state && state.microphone !== 'GRANTED') return 'setup'
  if (chip.isReadyAllowed || (presence.isDeviceRegistered && !state && chip.kind === 'connecting')) {
    return undefined
  }
  return 'notReady'
}

/** What is wrong with the supervisor's phone, and the one thing to do about it. */
function PhoneProblem({ isSetup, chip }: { isSetup: boolean; chip: PhoneChip }) {
  const { t } = useTranslation()
  const { openOnboarding, reprovision, provisionErrorCode, extensionId } = usePhoneBridge()

  let title = provisionErrorCode === 'CONFLICT' ? t('phone.noExtension') : t(chip.labelKey)
  let text: string | undefined
  let action: ReactNode
  if (isSetup) {
    title = t('supervisor.monitor.setup')
    text = t('supervisor.monitor.setupHint')
    action = <Button onClick={openOnboarding}>{t('phone.chip.setup')}</Button>
  } else if (chip.kind === 'lost') {
    title = t('phone.lost.title')
    text = t('phone.lost.text')
    action = <Button onClick={() => window.location.reload()}>{t('phone.lost.action')}</Button>
  } else if (chip.action === 'options') {
    action = (
      <Button asChild>
        <a
          href={optionsUrl('account', extensionId) ?? undefined}
          target="_blank"
          rel="noopener noreferrer"
        >
          {t('phone.openOptions')}
        </a>
      </Button>
    )
  } else if (chip.action) {
    action = (
      <Button onClick={reprovision}>
        {t(chip.action === 'retry' ? 'phone.retry' : 'phone.reprovision')}
      </Button>
    )
  }

  return (
    <>
      <p className="min-w-0 flex-1 text-sm">
        {title}
        {text && <span className="ml-2 text-xs text-muted-foreground">{text}</span>}
      </p>
      {action}
    </>
  )
}

type ExplainedAt = { callId: string; agentId: string }

/** One of each for the page, handed to every row. */
interface MonitoringControls {
  block?: MonitorBlock
  phoneChip: PhoneChip
  explainedAt?: ExplainedAt
  setExplainedAt: (at: ExplainedAt | undefined) => void
  monitor: ReturnType<typeof useMonitorCall>
}

/**
 * Listen / whisper / barge. Rendered only while the agent is on a call: with
 * no leg to attach to there is nothing to offer, and a row of greyed icons
 * would only say so at length.
 *
 * One press is the whole gesture: the phone that rings is the supervisor's own
 * and the server knows which it is. What is running, and the way out of it, is
 * the topbar's strip. While the phone is not ready a press sends nothing and
 * leads to the fix: the setup card, or the reason at this row. The popover
 * carries that reason or a refusal, never both. Only a supervisor nobody bound
 * a phone to gets the buttons disabled, with the reason on hover.
 *
 * A press on the mode that already runs here sends nothing. Every request ends
 * the leg at the supervisor's phone first, so the second click of a double
 * click would take down the leg the first one has just started.
 */
function MonitorButtons({
  agentId,
  callId,
  block,
  phoneChip,
  explainedAt,
  setExplainedAt,
  monitor,
}: { agentId: string; callId: string } & MonitoringControls) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const { openOnboarding } = usePhoneBridge()
  const pressed = useRef<HTMLButtonElement>(null)
  // The shell reads it and keeps it current; this only looks.
  const { data: monitoring } = useMonitoring(false)
  const isHere = (it: { callId: string; agentId?: string } | null | undefined) =>
    it?.callId === callId && it.agentId === agentId
  const running =
    monitoring && monitoring.state !== 'FAILED' && isHere(monitoring) ? monitoring.mode : undefined
  const isExplained = isHere(explainedAt)

  const press = (mode: MonitorMode) => {
    if (block) {
      monitor.reset()
      if (block === 'setup') openOnboarding()
      else setExplainedAt({ callId, agentId })
      return
    }
    const latest = latestMonitoring(queryClient)
    if (!isHere(latest) || latest?.mode !== mode) monitor.mutate({ callId, mode, agentId })
    // A reason still showing goes with any press.
    else if (monitor.isError) monitor.reset()
  }

  return (
    <Popover.Root
      open={isExplained || (monitor.isError && isHere(monitor.variables))}
      onOpenChange={(open) => {
        if (open) return
        monitor.reset()
        setExplainedAt(undefined)
      }}
    >
      <Popover.Anchor asChild>
        {/* The reason sits on the group: a disabled button takes no pointer
            events, so a title of its own would never show. */}
        <span
          data-monitor-modes
          className="inline-flex gap-1"
          title={block === 'noPhone' ? t('supervisor.monitor.noPhone') : undefined}
        >
          {MONITOR_MODES.map(({ mode, Icon }) => (
            <Button
              key={mode}
              variant="ghost"
              disabled={block === 'noPhone'}
              aria-pressed={running === mode}
              // The word is the name; this is the description, and what names
              // the icon for the pointer where the word is not drawn.
              title={t(`supervisor.monitor.${mode}`)}
              className={cn('px-2', running === mode && 'bg-primary/6 text-primary hover:bg-primary/6')}
              onClick={(event) => {
                pressed.current = event.currentTarget
                press(mode)
              }}
            >
              <Icon />
              <span className="max-xl:sr-only">{t(`supervisor.monitor.label.${mode}`)}</span>
            </Button>
          ))}
        </span>
      </Popover.Anchor>
      {/* Not in a portal: Tab goes from the buttons into it. */}
      <Popover.Content
        role="alert"
        align="end"
        sideOffset={4}
        // The focus stays on the button that was pressed.
        onOpenAutoFocus={(event) => event.preventDefault()}
        // It goes back there when what had it went with the popover.
        onCloseAutoFocus={(event) => {
          event.preventDefault()
          if (document.activeElement === document.body) pressed.current?.focus()
        }}
        // A press on a mode, at any row, decides itself what shows. This comes
        // after the click and would close what the press has just opened.
        onPointerDownOutside={(event) => {
          const target = event.detail.originalEvent.target
          if (target instanceof Element && target.closest('[data-monitor-modes]')) event.preventDefault()
        }}
        // A roster that is read again may move the row, and the focus with it.
        onFocusOutside={(event) => event.preventDefault()}
        className="z-50 w-72 rounded-md border bg-popover p-3 text-left text-xs shadow-md"
      >
        {isExplained ? (
          <div className="flex flex-col items-end gap-3 [&>p]:w-full">
            <PhoneProblem isSetup={false} chip={phoneChip} />
          </div>
        ) : (
          <span style={{ color: 'var(--state-breach)' }}>{describeError(monitor.error, t)}</span>
        )}
      </Popover.Content>
    </Popover.Root>
  )
}
