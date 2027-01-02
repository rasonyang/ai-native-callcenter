import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useCallback, useEffect, useRef, useState } from 'react'

import type { components } from '@/generated/api'

import { request } from './api'
import type { AiccEvent } from './events'
import { useEventListener, type StreamStatus } from './use-event-stream'

/**
 * The live transcript: the REST snapshot, the streamed tail, and the rule that
 * joins them without losing or duplicating a line.
 *
 * All wire types come from the generated contract.
 */

export type Speaker = components['schemas']['Speaker']

export type TranscriptLine = components['schemas']['TranscriptLine']

export type TranscriptionState = components['schemas']['TranscriptionState']

export type CallTranscript = components['schemas']['CallTranscript']

/** A rendered line. A partial has no seq: it has no place in the order yet. */
export interface Line {
  utteranceId: string
  speaker: Speaker
  kind: TranscriptLine['kind']
  text: string
  isFinal: boolean
  seq?: number
  agentId?: string
  offsetMs?: number
  isTranscribedLate?: boolean
}

export const TRANSCRIPT_KEY = (callId: string) => ['transcript', callId] as const

/** The newest final rows kept in the live tail; history loaded on demand is never trimmed. */
const WINDOW = 400

export type TranscriptPageQuery =
  | { sinceSeq?: number; limit?: number }
  | { beforeSeq: number; limit?: number }
  | { isLatestPage: true; limit?: number }

export function fetchTranscript(callId: string, options: TranscriptPageQuery = {}) {
  const query = new URLSearchParams()
  if ('isLatestPage' in options && options.isLatestPage) {
    query.set('isLatestPage', 'true')
  } else if ('beforeSeq' in options) {
    query.set('beforeSeq', String(options.beforeSeq))
  } else if ('sinceSeq' in options && options.sinceSeq !== undefined) {
    query.set('sinceSeq', String(options.sinceSeq))
  }
  query.set('limit', String(options.limit ?? 500))
  return request<CallTranscript>(`/calls/${callId}/transcript?${query}`)
}

function lineFromRow(row: TranscriptLine): Line {
  return {
    utteranceId: row.utteranceId || `seq-${row.seq}`,
    speaker: row.speaker,
    kind: row.kind,
    // A tool line's content has no text: what it holds is the tool's name and
    // its arguments or result. Reading only text rendered every tool row as
    // "requested " with nothing after it.
    text: String(row.content?.text ?? row.content?.name ?? ''),
    isFinal: true,
    seq: row.seq,
    agentId: row.agentId,
    offsetMs: row.offsetMs,
    isTranscribedLate: row.content?.isTranscribedLate === true,
  }
}

function lineFromEvent(event: AiccEvent): Line | null {
  const payload = event.payload as Record<string, unknown> | undefined
  if (!payload || typeof payload.utteranceId !== 'string') return null
  return {
    utteranceId: payload.utteranceId,
    speaker: payload.speaker as Speaker,
    kind: (payload.kind ?? 'TEXT') as TranscriptLine['kind'],
    text: String(payload.text ?? ''),
    isFinal: payload.isFinal === true,
    seq: typeof payload.seq === 'number' ? payload.seq : undefined,
    agentId: typeof payload.agentId === 'string' ? payload.agentId : undefined,
    offsetMs: typeof payload.offsetMs === 'number' ? payload.offsetMs : undefined,
    isTranscribedLate: payload.isTranscribedLate === true,
  }
}

function compareLines(a: Line, b: Line): number {
  if (a.seq === undefined && b.seq === undefined) return 0
  if (a.seq === undefined) return 1
  if (b.seq === undefined) return -1
  return a.seq - b.seq
}

/**
 * Inserts a line into an ordered array, replacing any earlier version of the
 * same utterance.
 *
 * Identity is the utteranceId, never the text: repeated text is legitimate
 * ("yes", "yes"). Finals sort by seq; a partial has none and sorts after
 * everything numbered, which is where the speaker is currently talking.
 */
export function mergeLine(lines: Line[], incoming: Line): Line[] {
  const at = lines.findIndex(
    (l) =>
      l.utteranceId === incoming.utteranceId ||
      (incoming.seq !== undefined && l.seq === incoming.seq),
  )
  const next = at === -1 ? [...lines, incoming] : lines.map((l, i) => (i === at ? incoming : l))
  next.sort(compareLines)
  return next
}

/** Batch form of `mergeLine`, sorting once instead of once per incoming row. */
function mergeLines(lines: Line[], incoming: Line[]): Line[] {
  if (incoming.length === 0) return lines
  const byId = new Map<string, Line>()
  const idBySeq = new Map<number, string>()
  const put = (line: Line) => {
    if (line.seq !== undefined) {
      const prevId = idBySeq.get(line.seq)
      if (prevId !== undefined && prevId !== line.utteranceId) {
        byId.delete(prevId)
      }
      idBySeq.set(line.seq, line.utteranceId)
    }
    byId.set(line.utteranceId, line)
  }
  for (const line of lines) put(line)
  for (const line of incoming) put(line)
  return [...byId.values()].toSorted(compareLines)
}

/**
 * Bounds the live tail to at most `WINDOW` final lines while keeping any
 * in-flight partials. Called only while the reader is following the tail and
 * has not fetched earlier history.
 */
function trimTail(lines: Line[]): Line[] {
  let finals = 0
  for (const l of lines) {
    if (l.seq !== undefined) finals++
  }
  if (finals <= WINDOW) return lines
  let drop = finals - WINDOW
  return lines.filter((l) => {
    if (l.seq !== undefined && drop > 0) {
      drop--
      return false
    }
    return true
  })
}

/** The status the panel shows, from the call, the stream and the server. */
export function statusFor(
  hasCall: boolean,
  streamStatus: StreamStatus,
  reported: TranscriptionState,
  hadCall: boolean,
): TranscriptionState {
  if (!hasCall) return hadCall ? 'ENDED' : 'IDLE'
  // A finished call stays ended whatever the stream is doing; there is no
  // more transcription to be offline for.
  if (reported === 'ENDED') return 'ENDED'
  // A stream we cannot hear is indistinguishable from transcription that has
  // stopped, and saying "transcribing" while offline would be a lie.
  if (streamStatus !== 'connected') return 'ERROR'
  // Whatever the server last said, and nothing invented in its place. The
  // server says CONNECTING when a tap is attached; before that it says IDLE,
  // and IDLE is the truth.
  return reported
}

/**
 * Follows one call's transcript.
 *
 * The order is subscribe, then snapshot, then merge, then tail. It looks
 * backwards and it is the only order without a hole: subscribing first can
 * only duplicate lines, and duplicates are removable because seq is dense,
 * while snapshotting first loses whatever arrives between the read and the
 * subscribe, and loss is not removable.
 */
export function useCallTranscript(
  callId: string | undefined,
  streamStatus: StreamStatus,
  isFollowing = true,
  isLive = true,
) {
  const [lines, setLines] = useState<Line[]>([])
  const linesRef = useRef<Line[]>(lines)
  linesRef.current = lines
  // Seeded from the snapshot the server returns and then updated by the
  // stream, so the panel never has to invent a state of its own.
  const [reported, setReported] = useState<TranscriptionState>('IDLE')
  // Whether the stream has reported a state since this call was selected. The
  // snapshot is a *past* answer — it is requested when the call id appears and
  // arrives a round trip later — so seeding from it after the stream has
  // already spoken moves the panel backwards. Observed on a live call: the
  // server published CONNECTING at tap attach and LIVE 199ms later, the
  // snapshot was taken inside that window, and it overwrote LIVE on arrival.
  // The panel then sat on "Connecting…" for the rest of the call while the
  // transcript ran normally underneath it.
  const isStateFromStream = useRef(false)
  const hadCall = useRef(false)
  // Whether the built call is over (the server said ENDED or the agent's own
  // leg ended), and whether the panel was following it live and then stopped
  // when it left the roster. Once stopped, nothing else is appended: the
  // panel keeps the lines the agent was reading.
  const isEnded = useRef(false)
  const sawLive = useRef(false)
  const stoppedFollowing = useRef(false)
  const queryClient = useQueryClient()

  // Lines that arrive before the snapshot resolves wait here rather than
  // rendering, so the merge can drop the ones the snapshot also carries.
  const buffer = useRef<Line[]>([])
  const isSnapshotted = useRef(false)
  // Once the reader asks for earlier history on this call, the window stops
  // trimming from the top so fetched history stays rendered and arriving live
  // lines never shift their reading position.
  const hasLoadedHistory = useRef(false)
  const isLoadingEarlier = useRef(false)
  const followingRef = useRef(isFollowing)
  followingRef.current = isFollowing
  // The callId this transcript was last built for. The cockpit keeps showing
  // the last call after it ends, so its id stays (or goes to undefined when
  // there is no call at all); neither may clear the panel. Only a new call,
  // with a callId of its own, replaces it.
  const builtFor = useRef<string | undefined>(undefined)

  useEffect(() => {
    if (!callId || callId === builtFor.current) return
    buffer.current = []
    isSnapshotted.current = false
    isStateFromStream.current = false
    hasLoadedHistory.current = false
    isLoadingEarlier.current = false
    isEnded.current = !isLive
    sawLive.current = isLive
    stoppedFollowing.current = false
    linesRef.current = []
    setLines([])
    if (isLive) {
      setReported('IDLE')
    } else {
      // Opened on a call that is already over (a reload): the snapshot is
      // still read, but no later stream state may change ENDED.
      isStateFromStream.current = true
      setReported('ENDED')
    }
    hadCall.current = true
    builtFor.current = callId
  }, [callId, isLive])

  // The agent's own leg ended (a hang-up or a transfer to a colleague) and
  // the call left their roster while the server may still be reporting it
  // live. Stop following it here: keep the lines already on screen, show
  // Call ended, and append nothing from whoever has the call now.
  useEffect(() => {
    if (!callId || callId !== builtFor.current) return
    if (isLive) {
      sawLive.current = true
      if (stoppedFollowing.current) {
        // The same call came back to this agent (a transfer returned, or a
        // missed delivery was offered again). Resume following it and refetch
        // the snapshot to fill whatever was said while the panel had let go.
        stoppedFollowing.current = false
        isEnded.current = false
        isStateFromStream.current = false
        buffer.current = []
        setReported('IDLE')
        void queryClient.invalidateQueries({ queryKey: TRANSCRIPT_KEY(callId), exact: true })
      }
      return
    }
    if (!sawLive.current || stoppedFollowing.current) return
    stoppedFollowing.current = true
    isEnded.current = true
    isStateFromStream.current = true
    buffer.current = []
    setReported('ENDED')
  }, [callId, isLive, queryClient])

  // What a stream said about the state holds while that stream is heard. The
  // one after a refusal replays nothing (#1263), so a change in between is only
  // in the snapshot read once it opens, and that snapshot may say so. Cleared
  // as the stream goes, not as it comes back: by then the new one may have
  // spoken. A call that is over stays over.
  useEffect(() => {
    if (streamStatus !== 'connected' && !isEnded.current) isStateFromStream.current = false
  }, [streamStatus])

  const canTrimTail = () =>
    !hasLoadedHistory.current && !isLoadingEarlier.current && followingRef.current

  useEventListener('CALL_TRANSCRIPT', (event) => {
    if (!callId || event.callId !== callId) return
    if (isEnded.current) return
    const line = lineFromEvent(event)
    if (!line) return
    if (!isSnapshotted.current) {
      buffer.current.push(line)
      return
    }
    const wasLoadingEarlier = isLoadingEarlier.current
    setLines((current) => {
      const next = mergeLine(current, line)
      return !wasLoadingEarlier && canTrimTail() ? trimTail(next) : next
    })
  })

  useEventListener('CALL_TRANSCRIPTION_STATE', (event) => {
    if (!callId || event.callId !== callId) return
    if (isEnded.current) return
    const state = (event.payload as Record<string, unknown> | undefined)?.state
    if (typeof state !== 'string') return
    isStateFromStream.current = true
    setReported(state as TranscriptionState)
  })

  // The call finished. This is the event that says so while the call keeps
  // the same callId on screen; no transcription state is published for it.
  // Once ENDED, a later STOPPED from a recogniser closing cannot move it.
  useEventListener('CALL_CDR', (event) => {
    if (!callId || event.callId !== callId) return
    isEnded.current = true
    isStateFromStream.current = true
    setReported('ENDED')
  })

  const snapshot = useQuery({
    queryKey: TRANSCRIPT_KEY(callId ?? ''),
    enabled: Boolean(callId),
    queryFn: () => fetchTranscript(callId as string, { isLatestPage: true, limit: WINDOW }),
    // The panel owns its failures: a transcript that cannot load must not
    // retry its way into looking like a broken call.
    retry: 1,
  })

  useEffect(() => {
    if (!snapshot.data) return
    // After the agent's leg ended, keep what is on screen: a refetch must not
    // append the colleague's side of a transferred call. A first snapshot is
    // accepted only when the server reports the call ENDED.
    if (stoppedFollowing.current && (isSnapshotted.current || snapshot.data.state !== 'ENDED')) return
    const rows = snapshot.data.items.map(lineFromRow)
    if (snapshot.data.state === 'ENDED') isEnded.current = true

    // A refetch, not the first read. The stream has been delivering into this
    // store ever since, and the snapshot is a *past* answer: replacing the
    // store with it drops every partial and every final the server had not
    // persisted when the page was taken. Refetches are routine — the shell
    // invalidates every query on each stream reconnect — so this is the
    // ordinary path, not an edge case. Merge in, never overwrite.
    if (isSnapshotted.current) {
      setLines((current) => {
        const next = mergeLines(current, rows)
        return canTrimTail() ? trimTail(next) : next
      })
      if (!isStateFromStream.current || snapshot.data.state === 'ENDED') {
        setReported(snapshot.data.state)
      }
      return
    }

    const highest = rows.reduce((max, l) => Math.max(max, l.seq ?? 0), 0)
    const afterSnapshot = buffer.current.filter(
      // Anything the snapshot already carries is dropped by seq; a partial has
      // no seq and is always newer than the snapshot, so it survives.
      (line) => line.seq === undefined || line.seq > highest,
    )
    const merged = mergeLines(rows, afterSnapshot)
    buffer.current = []
    isSnapshotted.current = true
    setLines(canTrimTail() ? trimTail(merged) : merged)
    // Only if the stream has not already said something newer; a finished
    // call is always ENDED, even if an older stream state arrived earlier.
    if (!isStateFromStream.current || snapshot.data.state === 'ENDED') {
      setReported(snapshot.data.state)
    }
    // `dataUpdatedAt`: a snapshot equal to the last one keeps its identity, and
    // it still has to correct a state the stream reported in between.
  }, [snapshot.data, snapshot.dataUpdatedAt, isLive])

  const loadEarlier = useCallback(async () => {
    if (!callId || isLoadingEarlier.current) return
    const oldest = linesRef.current.find((l) => l.seq !== undefined)?.seq ?? 0
    if (oldest <= 1) return
    const targetCallId = callId
    // Pause tail trimming for the duration of the fetch so a live line arriving
    // while the request is in flight cannot drop `oldest` before `seq < oldest`
    // merges in. Only this call resets the flag on settle, so a newer call's
    // state is never overwritten.
    isLoadingEarlier.current = true
    try {
      const page = await fetchTranscript(targetCallId, { beforeSeq: oldest, limit: WINDOW })
      if (builtFor.current !== targetCallId) return
      if (page.items.length === 0) return
      hasLoadedHistory.current = true
      const earlier = page.items.map(lineFromRow)
      setLines((current) => mergeLines(current, earlier))
    } finally {
      if (builtFor.current === targetCallId) {
        isLoadingEarlier.current = false
      }
    }
  }, [callId])

  const state = statusFor(Boolean(callId), streamStatus, reported, hadCall.current)
  const oldestSeq = lines.find((l) => l.seq !== undefined)?.seq

  return {
    lines,
    hasEarlier: oldestSeq !== undefined && oldestSeq > 1,
    loadEarlier,
    state,
    isLoading: snapshot.isLoading,
    isUnavailable: snapshot.isError,
  }
}
