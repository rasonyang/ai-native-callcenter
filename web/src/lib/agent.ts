import { skipToken, useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'

import { CDRS_KEY, type Disposition } from './ledger'
import {
  ApiError,
  agentApi,
  callApi,
  type Availability,
  type CallSnapshot,
  type CurrentWrapUp,
  type MonitorRequest,
  type Monitoring,
  type NotReadyReason,
  type WrapUpRequest,
} from './api'

export const PRESENCE_KEY = ['agent', 'presence'] as const
export const ROSTER_KEY = ['agents', 'roster'] as const

/** Semantic colour token for a state. Colour appears only as a dot or pill. */
export const AVAILABILITY_COLOR: Record<Availability, string> = {
  READY: 'var(--state-available)',
  ON_CALL: 'var(--state-oncall)',
  WRAP_UP: 'var(--state-acw)',
  NOT_READY: 'var(--state-aux)',
  DEVICE_UNREACHABLE: 'var(--state-breach)',
  LOGGED_OUT: 'var(--state-offline)',
}

/** The reasons an agent may choose. LOGIN, SYSTEM and SUPERVISOR are set for
 *  them, never by them, so they are not offered here. */
export const SELECTABLE_REASONS: NotReadyReason[] = ['BREAK', 'LUNCH', 'TRAINING']

/**
 * The signed-in account's own presence, or null for an account with no agent
 * identity. Whether it is null is what decides whether the account has a
 * phone, whatever its role.
 */
export function usePresence(enabled: boolean) {
  return useQuery({
    queryKey: PRESENCE_KEY,
    enabled,
    retry: false,
    staleTime: 5_000,
    queryFn: async () => {
      try {
        return await agentApi.presence()
      } catch (error) {
        // An account with no agent identity (an administrator)
        // is not an error: it just has no phone.
        if (error instanceof ApiError && error.status === 403) return null
        throw error
      }
    },
  })
}

export function usePresenceActions() {
  const queryClient = useQueryClient()
  const onSuccess = (presence: unknown) => {
    queryClient.setQueryData(PRESENCE_KEY, presence)
    void queryClient.invalidateQueries({ queryKey: ROSTER_KEY })
  }

  return {
    signIn: useMutation({ mutationFn: agentApi.login, onSuccess }),
    signOut: useMutation({ mutationFn: agentApi.logout, onSuccess }),
    ready: useMutation({ mutationFn: agentApi.ready, onSuccess }),
    notReady: useMutation({ mutationFn: agentApi.notReady, onSuccess }),
    /**
     * Completing after-call work also writes to the ledger, so the agent's own
     * call list shows the disposition they just filed.
     */
    wrapUp: useMutation({
      mutationFn: (body: WrapUpRequest) => agentApi.wrapUp(body),
      onMutate: () => queryClient.getQueryState(PRESENCE_KEY)?.dataUpdateCount,
      onSuccess: (presence, body, readsBefore) => {
        // The answer carries presence as it was when the filing was taken. What
        // was read since Done is newer, so a late answer must not replace it.
        if (queryClient.getQueryState(PRESENCE_KEY)?.dataUpdateCount === readsBefore) {
          queryClient.setQueryData(PRESENCE_KEY, presence)
        }
        void queryClient.invalidateQueries({ queryKey: PRESENCE_KEY })
        void queryClient.invalidateQueries({ queryKey: ROSTER_KEY })
        // Filed from here on, whatever becomes of the read below: a record that
        // still looks open is a sheet whose Done would overwrite this filing.
        const vocabulary = queryClient.getQueryData<{ items: Disposition[] }>(['dispositions'])
        queryClient.setQueryData<CurrentWrapUp | null>(WRAP_UP_KEY, (record) => {
          if (!record || record.callId !== body.callId) return record
          const dispositionCode = body.dispositionCode || record.dispositionCode
          return {
            ...record,
            dispositionCode,
            dispositionLabel:
              vocabulary?.items.find((d) => d.code === dispositionCode)?.label ?? record.dispositionLabel,
            note: body.note?.trim() ?? record.note,
            isConfirmed: true,
          }
        })
        void queryClient.invalidateQueries({ queryKey: WRAP_UP_KEY })
        void queryClient.invalidateQueries({ queryKey: CDRS_KEY })
      },
      onError: (error) => {
        // The reads run even when the card that filed is gone. The filing can be
        // on the record all the same: the answer was lost, or a later step failed.
        void queryClient.invalidateQueries({ queryKey: WRAP_UP_KEY })
        // Another call has ended since, and the page has not heard of it.
        if (error instanceof ApiError && error.code === 'WRAP_UP_CALL_MISMATCH') {
          void queryClient.invalidateQueries({ queryKey: PRESENCE_KEY })
        }
      },
    }),
  }
}

export function useRoster(enabled: boolean) {
  return useQuery({
    queryKey: ROSTER_KEY,
    enabled,
    queryFn: agentApi.roster,
    staleTime: 5_000,
  })
}

const MONITOR_KEY = ['calls', 'monitor'] as const

/** The presses that a later Stop took back. One still waiting is not sent. */
const withdrawn = new WeakSet<object>()

/**
 * Listen to, whisper into or join an agent's call. The phone it rings is the
 * supervisor's own, resolved by the server — there is nothing to ask and
 * nothing to remember. A second call ends the leg the first one raised, which
 * is how a mode is changed.
 *
 * The request counts as pending until the state it began has been read: the
 * 202 is back within the span of a double click, and the event may not be.
 * Requests go out one after the other, so that the last press is the one that
 * holds.
 */
export function useMonitorCall() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationKey: MONITOR_KEY,
    scope: { id: 'monitor' },
    mutationFn: async (press: { callId: string } & MonitorRequest) => {
      if (withdrawn.has(press)) return
      const { callId, ...body } = press
      await callApi.monitor(callId, body)
    },
    onSuccess: () => queryClient.invalidateQueries({ queryKey: MONITORING_KEY }),
  })
}

export const MONITORING_KEY = ['agent', 'monitoring'] as const

/** How often a leg shown as up or connecting is asked about, which has the
 *  server check it on the switch: a lost hangup sends no event. So is one the
 *  switch did not confirm, which may have come up after all. */
const MONITORING_POLL_MS = 30_000

/** What this account monitors, or null. Its events update it in place. */
export function useMonitoring(enabled: boolean) {
  return useQuery({
    queryKey: MONITORING_KEY,
    enabled,
    retry: false,
    refetchInterval: ({ state }) =>
      state.data && (state.data.state !== 'FAILED' || state.data.cause === 'NOT_SENT')
        ? MONITORING_POLL_MS
        : false,
    queryFn: async () => (await callApi.monitoring()) ?? null,
  })
}

/**
 * What this account asked for last while that request is out, otherwise what is
 * connecting or up. Read from the caches at the press and not from the last
 * render, which two clicks in a row can both be ahead of.
 */
export function latestMonitoring(queryClient: QueryClient) {
  const asked = queryClient
    .getMutationCache()
    .findAll({ mutationKey: MONITOR_KEY, status: 'pending' })
    .map((press) => press.state.variables as { callId: string } & MonitorRequest)
    .filter((press) => !withdrawn.has(press))
    .at(-1)
  if (asked) return asked
  const monitoring = queryClient.getQueryData<Monitoring | null>(MONITORING_KEY)
  return monitoring?.state === 'FAILED' ? undefined : monitoring
}

/** Takes this account off the call it monitors, and back every press before it. */
export function useLeaveMonitoring() {
  const queryClient = useQueryClient()
  return useMutation({
    onMutate: () => {
      for (const press of queryClient.getMutationCache().findAll({ mutationKey: MONITOR_KEY, status: 'pending' })) {
        withdrawn.add(press.state.variables as object)
      }
    },
    mutationFn: callApi.leaveMonitoring,
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: MONITORING_KEY }),
  })
}

export function useForceLogout() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: agentApi.forceLogout,
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: ROSTER_KEY }),
  })
}

/**
 * Seconds elapsed since a timestamp, ticking on each whole second of it, so
 * that two clocks of one timestamp change together.
 *
 * Durations are derived in the browser from the server's timestamp rather than
 * counted by the server, so a slow or reconnecting stream never makes a timer
 * drift or jump.
 */
export function useElapsedSec(since: string | undefined): number {
  const [now, setNow] = useState(() => Date.now())

  useEffect(() => {
    if (!since) return
    const start = new Date(since).getTime()
    let id: ReturnType<typeof setTimeout>
    const tick = () => {
      setNow(Date.now())
      id = setTimeout(tick, 1_000 - ((Date.now() - start) % 1_000))
    }
    tick()
    return () => clearTimeout(id)
  }, [since])

  if (!since) return 0
  return Math.max(0, Math.floor((now - new Date(since).getTime()) / 1000))
}

export const CALLS_KEY = ['calls', 'mine'] as const

export function useMyCalls(enabled: boolean) {
  return useQuery({
    queryKey: CALLS_KEY,
    enabled,
    retry: false,
    staleTime: 2_000,
    queryFn: async () => {
      try {
        return await callApi.mine()
      } catch (error) {
        if (error instanceof ApiError && error.status === 403) return { items: [], queues: [] }
        throw error
      }
    },
  })
}

export const WRAP_UP_KEY = ['agent', 'wrapUp'] as const

export function useCurrentWrapUp(enabled: boolean) {
  return useQuery({
    queryKey: WRAP_UP_KEY,
    enabled,
    retry: false,
    staleTime: 2_000,
    queryFn: async () => {
      try {
        return (await agentApi.currentWrapUp()) ?? null
      } catch (error) {
        if (error instanceof ApiError && error.status === 403) return null
        throw error
      }
    },
  })
}

/**
 * How long the page waits for after-call work to begin once a call has ended.
 * It begins about a second later. The server gives up after 5 s
 * (`afterCallWorkTimeout`), and what it opens before that must still be found.
 */
const WRAP_UP_GRACE_MS = 8_000

/**
 * Bounds the wait for after-call work on a call that has ended. A failure to
 * begin it is never reported, so after the grace presence and the open record
 * are read again and `onAsked` runs: what they name now is the answer. A read
 * that fails or never ran is none: it is repeated after another grace.
 */
export function useWrapUpGrace(callId: string | undefined, onAsked: () => void) {
  const queryClient = useQueryClient()
  const ref = useRef(onAsked)
  ref.current = onAsked

  useEffect(() => {
    if (!callId) return
    const keys = [PRESENCE_KEY, WRAP_UP_KEY]
    let isOver = false
    let id: ReturnType<typeof setTimeout>
    const ask = async () => {
      await Promise.all(keys.map((queryKey) => queryClient.refetchQueries({ queryKey })))
      if (isOver) return
      // Offline a read is put off, and the refetch resolves without it.
      const isUnread = keys.some((key) => {
        const read = queryClient.getQueryState(key)
        return read?.status === 'error' || read?.fetchStatus === 'paused'
      })
      if (isUnread) id = setTimeout(ask, WRAP_UP_GRACE_MS)
      else ref.current()
    }
    id = setTimeout(ask, WRAP_UP_GRACE_MS)
    return () => {
      isOver = true
      clearTimeout(id)
    }
  }, [callId, queryClient])
}

/**
 * Whether after-call work is waiting on this agent — the last call's record
 * still standing on the defaults nobody confirmed.
 *
 * Read from the server rather than kept in a screen, so a reload does not lose
 * it and the cockpit and the softphone bar cannot disagree about it.
 */
export function useIsWrapUpPending(): boolean {
  const { data } = useCurrentWrapUp(true)
  return Boolean(data && !data.isConfirmed)
}

export const WAITING_KEY = ['calls', 'waiting'] as const

/**
 * The callers waiting in the queues this agent staffs.
 *
 * Refetched on the queue events rather than polled: the list moves whenever
 * somebody joins, is answered or gives up, and nothing else moves it.
 */
export function useWaitingCalls(enabled: boolean) {
  return useQuery({
    queryKey: WAITING_KEY,
    enabled,
    retry: false,
    staleTime: 2_000,
    queryFn: async () => {
      try {
        return await callApi.waiting()
      } catch (error) {
        // A reader with no queue view of their own still gets the shape the
        // card expects: no queues, nobody waiting.
        if (error instanceof ApiError && error.status === 403) {
          return { items: [], queues: [] }
        }
        throw error
      }
    },
  })
}

const CONTROL_REFUSAL_KEY = ['callControlRefusal'] as const

/** A set of call controls. The name outlives a mount, so a refusal is still
 *  there when the agent leaves the page and comes back. */
type ControlSurface = 'bar' | 'card'

type CallParty = CallSnapshot['parties'][number]

/** The agent's leg as it was at a press. */
interface PressedLeg {
  partyId: string
  state: CallParty['state']
  isMuted: boolean
}

/** The last press of a call control, when it was refused. */
interface ControlRefusal {
  error: Error
  /** The call and the agent's leg of it that the press was made on. */
  callId: string
  leg: PressedLeg | undefined
  pressedOn: ControlSurface | undefined
}

/**
 * What an agent can do to a call. A caller that shows the controls passes the
 * call on screen, the agent's own leg of it and which controls it is; one that
 * only sends tones passes nothing. Every offer is a new leg, of a new call or
 * of the same call offered again.
 */
export function useCallActions({ surface, callId, leg }: {
  surface?: ControlSurface
  callId?: string
  leg?: CallParty
} = {}) {
  const queryClient = useQueryClient()
  // Call state is authoritative on the switch, so an action refetches rather
  // than guessing what the switch will do next.
  const settle = () => void queryClient.invalidateQueries({ queryKey: CALLS_KEY })

  // One refusal for the whole page, because the bar and the cockpit control the
  // same call: a press on either replaces what the last one said, and only the
  // one that was pressed shows it. Nothing fetches it.
  const { data: refusal } = useQuery<ControlRefusal | null>({
    queryKey: CONTROL_REFUSAL_KEY,
    queryFn: skipToken,
  })
  const control = {
    // The leg is taken at the press: by the time the answer is back the screen
    // may be on another call, or the leg in another state.
    onMutate: (): PressedLeg | undefined => {
      queryClient.setQueryData<ControlRefusal | null>(CONTROL_REFUSAL_KEY, null)
      return leg && { partyId: leg.partyId, state: leg.state, isMuted: Boolean(leg.isMuted) }
    },
    onError: (error: Error, pressedCallId: string, pressedLeg: PressedLeg | undefined) => {
      const refused: ControlRefusal = {
        error, callId: pressedCallId, leg: pressedLeg, pressedOn: surface,
      }
      queryClient.setQueryData<ControlRefusal | null>(CONTROL_REFUSAL_KEY, refused)
    },
    onSettled: settle,
  }
  const isOnPressedLeg =
    refusal != null && refusal.callId === callId && refusal.leg?.partyId === leg?.partyId
  const hasLegChanged =
    isOnPressedLeg &&
    (refusal.leg?.state !== leg?.state || refusal.leg?.isMuted !== (leg && Boolean(leg.isMuted)))
  // Dropped and not only hidden, or it would return with the leg's old state.
  // Either surface drops it: the one that was pressed may be off the screen.
  useEffect(() => {
    if (hasLegChanged) queryClient.setQueryData<ControlRefusal | null>(CONTROL_REFUSAL_KEY, null)
  }, [hasLegChanged, queryClient])

  // A changed `mutationKey` resets the mutation, so a press counts only for the
  // offer it was made on.
  const answer = useMutation<void, Error, string, PressedLeg | undefined>({
    mutationKey: ['calls', 'answer', leg?.partyId],
    mutationFn: callApi.answer,
    ...control,
  })
  const isRefusalShown = isOnPressedLeg && !hasLegChanged && refusal.pressedOn === surface

  return {
    /** Why the last answer, mute, unmute, hold, retrieve, transfer or hang-up
     *  pressed on this surface was refused, until the next press or until the
     *  leg is no longer as it was at the press. */
    controlError: isRefusalShown ? refusal.error : undefined,
    answer,
    // Answering is not instant: the phone gathers ICE before it picks up, which
    // takes seconds after the request has succeeded. Saying so beats a button
    // that looks like it did nothing.
    isAnswering: answer.isPending || answer.isSuccess,
    hold: useMutation<void, Error, string, PressedLeg | undefined>({ mutationFn: callApi.hold, ...control }),
    retrieve: useMutation<void, Error, string, PressedLeg | undefined>({ mutationFn: callApi.retrieve, ...control }),
    hangup: useMutation<void, Error, string, PressedLeg | undefined>({ mutationFn: callApi.hangup, ...control }),
    transfer: useMutation<void, Error, { callId: string; destination: string }, PressedLeg | undefined>({
      mutationFn: ({ callId, destination }) => callApi.transfer(callId, destination),
      ...control,
      onError: (error, pressed, pressedLeg) =>
        control.onError(error, pressed.callId, pressedLeg),
    }),
    mute: useMutation<void, Error, string, PressedLeg | undefined>({ mutationFn: callApi.mute, ...control }),
    unmute: useMutation<void, Error, string, PressedLeg | undefined>({ mutationFn: callApi.unmute, ...control }),
    // Tones change nothing about the call, so this one does not resettle the
    // snapshot — a refetch per keypress would be noise.
    sendDtmf: useMutation({
      mutationFn: ({ callId, digits }: { callId: string; digits: string }) =>
        callApi.sendDtmf(callId, digits),
    }),
  }
}

/** The agent's own leg of a call, which is the one they can control. */
export function myParty(call: CallSnapshot, agentId: string | undefined) {
  return call.parties.find((p) => p.agentId && p.agentId === agentId && p.state !== 'RELEASED')
}

export function otherParty(call: CallSnapshot, agentId: string | undefined) {
  return call.parties.find((p) => !p.agentId || p.agentId !== agentId)
}

/**
 * When the agent's conversation on a call began: the first answer among the
 * other parties, or the agent's own when that is later. The call clock counts
 * from here, wherever it is shown.
 *
 * The agent's own answer alone is too early on a call placed from the page:
 * their phone answers by itself, before the callee's has rung. The first
 * other answer rather than that of whoever is on the line now, so the clock
 * does not jump when a colleague takes over from the bot.
 */
export function conversationStartedAt(call: CallSnapshot, agentId: string | undefined) {
  const own = myParty(call, agentId)?.answeredAt
  if (!own) return undefined
  const others = call.parties
    .filter((p) => p.agentId !== agentId)
    .flatMap((p) => (p.answeredAt ? [Date.parse(p.answeredAt)] : []))
  const first = others.length > 0 ? Math.min(...others) : 0
  return new Date(Math.max(Date.parse(own), first)).toISOString()
}
