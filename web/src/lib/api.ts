/**
 * REST client. All wire types come from the generated contract
 * (web/src/generated/api.ts, from docs/openapi.json); this module only
 * re-exports them under their established names.
 */
import type { components } from '@/generated/api'

/** Machine-readable error codes; the UI renders errors.<CODE>. */
export type ErrorCode = components['schemas']['ErrorCode']

export type Role = components['schemas']['Role']

export type Identity = components['schemas']['Identity']

export type ApiErrorBody = components['schemas']['Error']

/** Error carrying the translatable code and its interpolation params. */
export class ApiError extends Error {
  readonly code: ErrorCode
  readonly params: Record<string, unknown>
  readonly status: number

  constructor(status: number, body: ApiErrorBody) {
    super(body.message)
    this.name = 'ApiError'
    this.status = status
    this.code = body.code
    this.params = body.params ?? {}
  }
}

/**
 * A request that never got an answer: the connection was refused or dropped
 * before a response arrived. `fetch` reports that as a bare TypeError, which
 * is also what most rendering bugs throw, so it is given its own type here,
 * where the two cannot be confused.
 */
export class NetworkError extends Error {
  constructor(cause: unknown) {
    super(cause instanceof Error ? cause.message : String(cause), { cause })
    this.name = 'NetworkError'
  }
}

const BASE = '/api/v1'

/** Mutations must carry this header; see docs/design/04-api-sse.md §2. */
const CSRF_HEADER = 'X-AICC-Csrf'

/** Sends one request with the session's credentials; the answer is not read yet. */
async function send(path: string, init: RequestInit): Promise<Response> {
  const method = init.method ?? 'GET'
  const headers = new Headers(init.headers)
  if (init.body !== undefined) headers.set('Content-Type', 'application/json')
  if (method !== 'GET' && method !== 'HEAD') headers.set(CSRF_HEADER, '1')

  try {
    return await fetch(`${BASE}${path}`, {
      ...init,
      method,
      headers,
      credentials: 'same-origin',
    })
  } catch (error) {
    // An abort is the caller's own doing (a cancelled query, a timeout) and
    // stays what it is; anything else means the server was not reached.
    if (error instanceof DOMException && error.name === 'AbortError') throw error
    throw new NetworkError(error)
  }
}

/** Who is told that the server has ended this tab's session; see `onSessionExpired`. */
let sessionExpired: (() => void) | null = null

/**
 * Names what happens when any request is answered 401 `SESSION_EXPIRED` or
 * 403 `USER_SUSPENDED`: the session expired, was revoked or the account was
 * suspended, and whatever the request was, the person behind it is no longer
 * signed in. Every request passes through this module, queries, mutations and
 * direct calls alike, so this is the one place that sees them all.
 * `INVALID_CREDENTIALS`, the sign-in form's wrong password, is not a session
 * ending and is not reported.
 *
 * The application wires it to ending the session (`endExpiredSession`); one
 * handler at a time, the latest wins.
 */
export function onSessionExpired(handler: (() => void) | null) {
  sessionExpired = handler
}

/**
 * The refusal a failed answer carries, from its error envelope. A refusal that
 * says the session is over is reported before it is returned.
 */
function refusalOf(response: Response, payload: unknown): ApiError {
  const body = (payload as { error?: ApiErrorBody } | null)?.error
  const error = new ApiError(response.status, body ?? { code: 'INTERNAL', message: response.statusText })
  if (
    (error.status === 401 && error.code === 'SESSION_EXPIRED') ||
    (error.status === 403 && error.code === 'USER_SUSPENDED')
  ) sessionExpired?.()
  return error
}

export async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const response = await send(path, init)

  if (response.status === 204) return undefined as T

  const text = await response.text()
  // A proxy in front of a restarting server answers 502 or 503 with an HTML
  // page. That is the server failing, not a body to parse: it becomes the same
  // ApiError any other refusal is, so callers tell "unreachable" by status.
  let payload: unknown = null
  try {
    payload = text ? JSON.parse(text) : null
  } catch (error) {
    if (response.ok) throw error
  }

  if (!response.ok) throw refusalOf(response, payload)
  return payload as T
}

/** A file the server made, and the name it gave the file, if it named one. */
export interface ServerFile {
  blob: Blob
  fileName?: string
}

/**
 * Fetches a file the server makes (an export), with the same credentials as
 * any request. A refusal is the usual error envelope and is thrown as the
 * same ApiError, so an error body is never handed over as the file.
 */
export async function requestFile(path: string, init: RequestInit = {}): Promise<ServerFile> {
  const response = await send(path, init)
  if (!response.ok) {
    const text = await response.text()
    let payload: unknown = null
    try {
      payload = text ? JSON.parse(text) : null
    } catch {
      // An HTML error page from a proxy: the status says it all.
    }
    throw refusalOf(response, payload)
  }
  return {
    blob: await response.blob(),
    fileName: fileNameOf(response.headers.get('Content-Disposition')),
  }
}

/**
 * The file name in a Content-Disposition header: the RFC 5987 `filename*`
 * form when present, else the plain `filename`. Only the last path segment is
 * kept, so a name can never point somewhere else.
 */
export function fileNameOf(header: string | null): string | undefined {
  if (!header) return undefined
  let name: string | undefined
  const extended = /filename\*\s*=\s*(?:UTF-8|utf-8)''([^;]+)/.exec(header)
  if (extended) {
    try {
      name = decodeURIComponent(extended[1].trim())
    } catch {
      name = undefined
    }
  }
  if (!name) {
    const plain = /filename\s*=\s*(?:"((?:[^"\\]|\\.)*)"|([^;\s]+))/.exec(header)
    name = plain ? (plain[1]?.replace(/\\(.)/g, '$1') ?? plain[2]) : undefined
  }
  const base = name?.split(/[/\\]/).pop()?.trim()
  return base || undefined
}

/**
 * The SPA signs in with a session cookie, so `/auth/me` always answers a
 * person: an API key's answer has `user: null` and never reaches this app.
 */
type SessionMe = Omit<components['schemas']['MeResponse'], 'user'> & { user: Identity }

export const api = {
  login: (username: string, password: string) =>
    request<{ user: Identity }>('/auth/login', {
      method: 'POST',
      body: JSON.stringify({ username, password }),
    }),

  logout: () => request<void>('/auth/logout', { method: 'POST' }),

  me: (signal?: AbortSignal) => request<SessionMe>('/auth/me', { signal }),

  /** Stream counters and the trunks the switch holds, read never written. */
  health: () => request<components['schemas']['SystemHealth']>('/system/health'),
}

// --- Agents ---------------------------------------------------------------

export type AgentState = components['schemas']['AgentState']

export type NotReadyReason = components['schemas']['NotReadyReason']

/** The single word that answers "could this agent take a call, and if not, why". */
export type Availability = components['schemas']['Availability']

export type Presence = components['schemas']['Presence']

/**
 * The credentials one agent's phone registers with. The platform mints them
 * and the browser hands them straight to the extension — nobody types a SIP
 * password into a handset, and nothing here keeps a copy.
 */
export type SipSession = components['schemas']['SipSession']

/**
 * What the server knows about an agent's live phone session, without the
 * credential: the extension it is for and when it stops being accepted.
 */
export type SipSessionInfo = components['schemas']['SipSessionInfo']

export type RosterEntry = components['schemas']['RosterEntry']
export type MonitorMode = components['schemas']['MonitorMode']
export type MonitorRequest = components['schemas']['MonitorRequest']

/** What an agent confirms for the call they just finished. */
export type WrapUpRequest = components['schemas']['WrapUpRequest']

/**
 * The after-call record waiting on this agent. The platform opened it when the
 * call ended, so it exists before the agent has touched anything — and it
 * survives a page reload, which is how a reopened cockpit knows there is still
 * work to confirm.
 */
export type CurrentWrapUp = components['schemas']['CurrentWrapUp']
export type SseWrapUpDraftPayload = components['schemas']['SseWrapUpDraftPayload']

export const agentApi = {
  presence: () => request<Presence>('/agent/presence'),

  /**
   * Signs in at the extension bound to this agent in configuration. The
   * request names no extension; the contract refuses a body that does.
   */
  login: () => request<Presence>('/agent/login', { method: 'POST' }),

  logout: () => request<Presence>('/agent/logout', { method: 'POST' }),

  ready: () => request<Presence>('/agent/ready', { method: 'POST' }),

  notReady: (reason: NotReadyReason) =>
    request<Presence>('/agent/not-ready', {
      method: 'POST',
      body: JSON.stringify({ reason }),
    }),

  /**
   * The record waiting to be confirmed, or undefined when there is none (the
   * server answers 204).
   */
  currentWrapUp: () => request<CurrentWrapUp | undefined>('/agent/wrap-up'),

  /**
   * Confirms after-call work, applying whatever the agent changed against the
   * call the server says it was for. The call is never named here: the
   * platform knows which one the agent just finished.
   */
  wrapUp: (body: WrapUpRequest) =>
    request<Presence>('/agent/wrap-up', { method: 'POST', body: JSON.stringify(body) }),

  /**
   * Mints the credentials this agent's phone registers with.
   *
   * One session per agent: a second call replaces the first and flushes the
   * registration the previous one held. The expiry follows the web session's,
   * so there is nothing to refresh on a timer — asking again before the person
   * signs out returns the same expiry.
   *
   * There is no revoke here on purpose. `DELETE /agent/sip-session` exists in
   * the contract, but signing out is what ends a phone's session and the
   * server does that itself, after signing the agent out of presence —
   * flushing the registration from the browser first reported a phone lost by
   * an agent who was still READY.
   */
  createSipSession: () => request<SipSession>('/agent/sip-session', { method: 'POST' }),

  /**
   * The agent's live phone session, or a 404 NOT_FOUND refusal when the
   * server holds none (its answer carries no credential). A session the
   * server dropped or an administrator's password reset revoked reads as
   * none; so does a deployment that issues no phone credentials.
   */
  getSipSession: () => request<SipSessionInfo>('/agent/sip-session'),

  roster: () => request<{ items: RosterEntry[] }>('/agents'),

  forceLogout: (agentId: string) =>
    request<Presence>(`/agents/${agentId}/force-logout`, { method: 'POST' }),
}

// --- Calls ----------------------------------------------------------------

export type PartyState = components['schemas']['PartyState']
export type CallType = components['schemas']['CallType']

export type PartySnapshot = components['schemas']['PartySnapshot']

export type CallSnapshot = components['schemas']['CallSnapshot']

/** A caller waiting in a queue this agent staffs. */
export type WaitingCall = components['schemas']['WaitingCall']

/** A queue the reader works, listed whether or not anybody is waiting in it. */
export type StaffedQueue = components['schemas']['StaffedQueue']

export const callApi = {
  mine: () => request<components['schemas']['CallList']>('/calls/mine'),
  waiting: () => request<components['schemas']['WaitingCallList']>('/calls/waiting'),
  /**
   * Click-to-dial. The agent's own phone is raised first, so no extension is
   * named: the server uses the one they signed in at, and an agent may name
   * no other.
   */
  dial: (destination: string) =>
    request<components['schemas']['CreateCallResponse']>('/calls', {
      method: 'POST',
      body: JSON.stringify({ kind: 'AGENT_OUTBOUND', to: destination }),
    }),
  /**
   * The same dial, made to keep a callback: the call is noted on the callback
   * before the phone rings and its outcome is copied back when it ends.
   */
  dialForCallback: (callbackId: string, destination: string) =>
    request<components['schemas']['CreateCallResponse']>('/calls', {
      method: 'POST',
      body: JSON.stringify({ kind: 'AGENT_OUTBOUND', to: destination, callbackId }),
    }),
  answer: (callId: string) => request<void>(`/calls/${callId}/answer`, { method: 'POST' }),
  hold: (callId: string) => request<void>(`/calls/${callId}/hold`, { method: 'POST' }),
  retrieve: (callId: string) => request<void>(`/calls/${callId}/retrieve`, { method: 'POST' }),
  hangup: (callId: string) => request<void>(`/calls/${callId}/hangup`, { method: 'POST' }),
  transfer: (callId: string, destination: string) =>
    request<void>(`/calls/${callId}/transfer`, {
      method: 'POST',
      body: JSON.stringify({ destination }),
    }),
  mute: (callId: string) => request<void>(`/calls/${callId}/mute`, { method: 'POST' }),
  unmute: (callId: string) => request<void>(`/calls/${callId}/unmute`, { method: 'POST' }),
  sendDtmf: (callId: string, digits: string) =>
    request<void>(`/calls/${callId}/dtmf`, {
      method: 'POST',
      body: JSON.stringify({ digits }),
    }),
  /**
   * Supervision: raise the supervisor's phone against an agent's leg. The
   * agent is named because an internal call carries two; the phone is named
   * unless the supervisor is signed in as an agent.
   */
  monitor: (callId: string, body: MonitorRequest) =>
    request<void>(`/calls/${callId}/monitor`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
}
