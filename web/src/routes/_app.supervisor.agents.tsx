import { useQueryClient } from '@tanstack/react-query'
import { createFileRoute } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { useState } from 'react'
import { Headphones, LogOut, Mic, PhoneCall, Search } from 'lucide-react'
import { Popover } from 'radix-ui'

import { PageHeader } from '@/components/page-header'
import { Select } from '@/components/record-dialog'
import { PhoneChip, usePhoneChip } from '@/components/softphone-bar'
import { describeError } from '@/lib/errors'
import { requireRole } from '@/lib/guards'
import { StatusPill } from '@/components/status-pill'
import {
  DataTable, TBody, THead, TableFooter, TableMessage, Td, Th, Tr,
} from '@/components/table'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  latestMonitoring, useElapsedSec, useForceLogout, useMonitorCall, useMonitoring, usePresence,
  useRoster,
} from '@/lib/agent'
import type { Availability, MonitorMode, Presence, RosterEntry } from '@/lib/api'
import { formatDuration } from '@/lib/utils'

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
  const monitorBlock = monitorBlockOf(presence)
  const phoneChip = usePhoneChip(presence)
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

      {/* Said once, before anybody clicks. A phone that is bound
          but not registered is the supervisor's to fix, and the setup card
          never opens by itself on their screens, so the softphone bar's phone
          chip follows the line: what is wrong with the phone, and the one
          thing to do about it. A phone nobody bound is an administrator's to
          fix. */}
      {monitorBlock && (
        <div className="mb-3 flex items-center gap-2">
          <p className="text-xs text-muted-foreground">{t(`supervisor.monitor.${monitorBlock}`)}</p>
          {monitorBlock === 'phoneUnregistered' && (
            <PhoneChip chip={phoneChip} extensionNumber={presence?.extensionNumber} />
          )}
        </div>
      )}

      <DataTable>
        <THead>
          <Th>{t('supervisor.status')}</Th>
          <Th>{t('supervisor.name')}</Th>
          <Th>{t('supervisor.ext')}</Th>
          <Th>{t('supervisor.timeInState')}</Th>
          <Th>{t('supervisor.device')}</Th>
          <Th align="right">{t('supervisor.actions')}</Th>
        </THead>
        <TBody>
          {isPending && <TableMessage colSpan={6}>{t('common.loading')}</TableMessage>}
          {isError && <TableMessage colSpan={6}>{describeError(error, t)}</TableMessage>}
          {!isPending && rows.length === 0 && (
            <TableMessage colSpan={6}>{t('supervisor.noAgents')}</TableMessage>
          )}
          {rows.map((row) => (
            <AgentRow key={row.agentId} row={row} monitorBlock={monitorBlock} monitor={monitor} />
          ))}
        </TBody>
      </DataTable>

      {!isPending && all.length > 0 && (
        <div className="rounded-b-md border border-t-0 bg-card">
          <TableFooter>
            <span>{t('supervisor.onlineCount', { online, total: all.length })}</span>
            <span className="tabular">{rows.length}</span>
          </TableFooter>
        </div>
      )}
    </>
  )
}

function AgentRow({
  row,
  monitorBlock,
  monitor,
}: {
  row: RosterEntry
  monitorBlock?: MonitorBlock
  monitor: MonitorCall
}) {
  const { t } = useTranslation()
  const elapsedSec = useElapsedSec(row.enteredAt)
  const forceLogout = useForceLogout()

  return (
    <Tr>
      <Td>
        <StatusPill availability={row.availability} reason={row.reason} />
      </Td>
      <Td>
        <span className="font-medium">{row.displayName}</span>
        <span className="ml-2 text-xs text-muted-foreground">{row.username}</span>
      </Td>
      <Td className="tabular">{row.extensionNumber ?? '—'}</Td>
      <Td className="tabular">{formatDuration(elapsedSec)}</Td>
      <Td>
        {row.state === 'LOGGED_OUT' ? (
          <span className="text-xs text-muted-foreground">—</span>
        ) : row.isRegistered ? (
          <span className="text-xs text-muted-foreground">{t('supervisor.deviceOk')}</span>
        ) : (
          // A registered phone that stopped answering keepalives looks exactly
          // like a working one to its agent, so it is called out here.
          <span className="text-xs" style={{ color: 'var(--state-breach)' }}>
            {t('supervisor.deviceLost')}
          </span>
        )}
      </Td>
      <Td align="right">
        {row.isOnCall && row.currentCallId && (
          <MonitorButtons
            agentId={row.agentId}
            callId={row.currentCallId}
            block={monitorBlock}
            monitor={monitor}
          />
        )}
        {row.state !== 'LOGGED_OUT' && (
          <Popover.Root>
            <Popover.Trigger asChild>
              <Button size="icon-sm" variant="ghost" title={t('supervisor.forceLogout')}>
                <LogOut />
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
      </Td>
    </Tr>
  )
}

/** The three ways into a call, in order of how much the agent notices. */
const MONITOR_MODES: { mode: MonitorMode; Icon: typeof Headphones }[] = [
  { mode: 'LISTEN', Icon: Headphones },
  { mode: 'WHISPER', Icon: Mic },
  { mode: 'BARGE', Icon: PhoneCall },
]

/**
 * What stands between the supervisor and listening in, read from their own
 * phone: no phone bound to the account at all, or a phone the switch holds no
 * registration for. Either way the switch can only refuse a monitor call.
 */
type MonitorBlock = 'noPhone' | 'phoneUnregistered'

/**
 * The supervisor's own phone, judged before anything is clicked. Nothing is
 * said while presence is still loading (or failed to load): a warning that
 * flashes up and goes is a warning nobody trusts, and the server still has
 * the last word on the click.
 *
 * Presence alone says it. No agent identity (presence is null) is no phone,
 * and neither is an identity with no extension bound to it: presence names
 * the bound extension, signed in to the queues or not.
 */
function monitorBlockOf(presence: Presence | null | undefined): MonitorBlock | undefined {
  if (presence === undefined) return undefined
  if (presence === null) return 'noPhone'
  if (presence.isDeviceRegistered) return undefined
  if (!presence.extensionNumber) return 'noPhone'
  return 'phoneUnregistered'
}

type MonitorCall = ReturnType<typeof useMonitorCall>

/**
 * Listen / whisper / barge. Rendered only while the agent is on a call: with
 * no leg to attach to there is nothing to offer, and a row of greyed icons
 * would only say so at length.
 *
 * One press is the whole gesture: the phone that rings is the supervisor's own
 * and the server knows which it is. What is running, and the way out of it, is
 * the topbar's strip. The popover only carries a refusal. A supervisor whose
 * phone cannot ring gets the buttons disabled, with the reason (`block`) said
 * on the page and on hover.
 *
 * A press on the mode that already runs here sends nothing. Every request ends
 * the leg at the supervisor's phone first, so the second click of a double
 * click would take down the leg the first one has just started.
 */
function MonitorButtons({
  agentId,
  callId,
  block,
  monitor,
}: {
  agentId: string
  callId: string
  block?: MonitorBlock
  monitor: MonitorCall
}) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  // The shell reads it and keeps it current; this only looks.
  const { data: monitoring } = useMonitoring(false)
  const isHere = (it: { callId: string; agentId?: string } | null | undefined) =>
    it?.callId === callId && it.agentId === agentId
  const running =
    monitoring && monitoring.state !== 'FAILED' && isHere(monitoring) ? monitoring.mode : undefined

  const press = (mode: MonitorMode) => {
    const latest = latestMonitoring(queryClient)
    if (!isHere(latest) || latest?.mode !== mode) monitor.mutate({ callId, mode, agentId })
    // A reason still showing goes with any press.
    else if (monitor.isError) monitor.reset()
  }

  return (
    <Popover.Root
      open={monitor.isError && isHere(monitor.variables)}
      onOpenChange={(open) => {
        if (!open) monitor.reset()
      }}
    >
      <Popover.Anchor asChild>
        {/* The reason sits on the group: a disabled button takes no pointer
            events, so a title of its own would never show. */}
        <span
          className="inline-flex"
          title={block ? t(`supervisor.monitor.${block}`) : undefined}
        >
          {MONITOR_MODES.map(({ mode, Icon }) => (
            <Button
              key={mode}
              size="icon-sm"
              variant="ghost"
              disabled={block !== undefined}
              aria-pressed={running === mode}
              title={t(`supervisor.monitor.${mode}`)}
              onClick={() => press(mode)}
            >
              <Icon />
            </Button>
          ))}
        </span>
      </Popover.Anchor>
      <Popover.Portal>
        <Popover.Content
          role="alert"
          align="end"
          sideOffset={4}
          // The focus stays on the button that was pressed.
          onOpenAutoFocus={(event) => event.preventDefault()}
          // A roster that is read again may move the row, and the focus with it.
          onFocusOutside={(event) => event.preventDefault()}
          className="z-50 w-72 rounded-md border bg-popover p-3 text-xs shadow-md"
          style={{ color: 'var(--state-breach)' }}
        >
          {describeError(monitor.error, t)}
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  )
}
