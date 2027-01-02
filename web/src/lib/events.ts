/**
 * Event stream types and the single EventSource that feeds the whole app.
 *
 * Scope is decided by the server from the session identity; the client only
 * ever narrows. A stream that drops is reconnected, and resumed with
 * Last-Event-ID, by the browser's own EventSource implementation; one that is
 * refused is not, and `useEventStream` opens a new one. The envelope and
 * event-name vocabulary come from the generated contract; stable per-type
 * payloads are the Sse*Payload schemas there.
 */
import type { components } from '@/generated/api'

export type CallType = components['schemas']['CallType']

export type EventType = components['schemas']['SseEventType']

export type AiccEvent = components['schemas']['SseEvent']

export type EventHandler = (event: AiccEvent) => void

/**
 * Opens the stream and dispatches to handlers registered per type.
 *
 * A SYSTEM_RESET means the server does not hold the resume point, because it is
 * too old or another process issued it: the caller must refetch its snapshots
 * before trusting incremental state again.
 */
export function connectEvents(handlers: {
  onEvent?: EventHandler
  onReset?: () => void
  onOpen?: () => void
  onError?: () => void
  /** The stream was refused: the browser will not retry it. */
  onClosed?: () => void
}): () => void {
  const source = new EventSource('/api/v1/events', { withCredentials: true })

  if (handlers.onOpen) source.addEventListener('open', handlers.onOpen)
  if (handlers.onError || handlers.onClosed) {
    source.addEventListener('error', () => {
      handlers.onError?.()
      // EventSource.CLOSED (2): the answer was not 200 (401 SESSION_EXPIRED,
      // 503 STORAGE_DOWN, a proxy's 502) and the browser will not retry. A
      // dropped stream is CONNECTING (0) and reconnects on its own.
      if (source.readyState === 2) handlers.onClosed?.()
    })
  }

  source.addEventListener('message', (message) => {
    // Named events arrive with their own listener; this is the fallback.
    dispatch(message)
  })

  const dispatch = (message: MessageEvent<string>) => {
    let event: AiccEvent
    try {
      event = JSON.parse(message.data) as AiccEvent
    } catch {
      return
    }
    if (event.type === 'SYSTEM_RESET') handlers.onReset?.()
    handlers.onEvent?.(event)
  }

  // EventSource delivers by event name, so every known type needs a listener.
  const types: EventType[] = [
    'PARTY_DIALING', 'PARTY_RINGING', 'PARTY_ESTABLISHED', 'PARTY_HELD',
    'PARTY_RETRIEVED', 'PARTY_RELEASED', 'PARTY_CHANGED', 'PARTY_DTMF',
    'CALL_USER_DATA', 'CALL_RECORDING_STARTED', 'CALL_RECORDING_STOPPED', 'CALL_CDR',
    'CALL_TRANSCRIPT', 'CALL_TRANSCRIPTION_STATE',
    'QUEUE_JOINED', 'QUEUE_LEFT', 'QUEUE_COUNT', 'QUEUE_AGENT_OFFERED',
    'AGENT_LOGGED_IN', 'AGENT_LOGGED_OUT', 'AGENT_READY', 'AGENT_NOT_READY',
    'AGENT_AVAILABILITY', 'AGENT_WRAP_UP_DRAFTED', 'AGENT_MONITORING_CHANGED',
    'DEVICE_REGISTERED', 'DEVICE_UNREGISTERED',
    'DEVICE_REACHABLE', 'DEVICE_UNREACHABLE', 'BOT_SESSION_STARTED',
    'CALLBACK_CREATED',
    'CALLBACK_UPDATED', 'CAMPAIGN_UPDATED', 'SYSTEM_LINK', 'SYSTEM_RESET',
  ]
  for (const type of types) source.addEventListener(type, dispatch)

  return () => source.close()
}
