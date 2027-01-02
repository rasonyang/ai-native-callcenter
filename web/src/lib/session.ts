import {
  hashKey, useMutation, useQuery, useQueryClient, type Query, type QueryClient, type QueryFilters,
} from '@tanstack/react-query'

import { ApiError, api, type Identity } from './api'
import { usePhoneBridge } from './phone-bridge'

const SESSION_KEY = ['session'] as const
const SESSION_HASH = hashKey(SESSION_KEY)

/**
 * Every query but the session itself: what belongs to the signed-in user, as
 * opposed to the record of who that is. Code that sweeps the whole cache
 * (ending a session, resyncing after the event stream opens) takes this filter
 * rather than the session's key, which stays private to this file.
 */
export const ALL_BUT_SESSION = {
  predicate: (query: Query) => query.queryHash !== SESSION_HASH,
} satisfies QueryFilters

/**
 * Asks the server who is signed in. A 401 or a suspended account means nobody
 * is signed in: it resolves to null so the caller can send the reader to the
 * sign-in page. Anything else (a 5xx, a network error) is thrown, because a
 * server that is restarting has not signed anyone out.
 */
async function fetchSession(signal?: AbortSignal): Promise<Identity | null> {
  try {
    const { user } = await api.me(signal)
    return user
  } catch (error) {
    if (
      error instanceof ApiError &&
      (error.status === 401 || (error.status === 403 && error.code === 'USER_SUSPENDED'))
    ) return null
    throw error
  }
}

/**
 * How often the authenticated layout asks `/me` whether its session still
 * stands. It is the bound within which an open tab notices that its session
 * expired or was revoked: within this long the tab leaves for the sign-in page
 * and its phone is deprovisioned, with nobody touching anything. A hidden tab
 * is polled too, but the browser may throttle its timers and add up to a
 * minute. Any other request answered 401 `SESSION_EXPIRED` or 403
 * `USER_SUSPENDED` notices sooner.
 */
export const SESSION_POLL_MS = 30_000

/**
 * The current session. An expired or absent session resolves to null rather
 * than throwing, so the router can redirect instead of showing an error.
 *
 * `isPolling` asks again every `SESSION_POLL_MS`, in a background tab too: it
 * is for the authenticated layout, which holds the phone and the live data,
 * and no other caller. A poll that fails without a session-ending refusal (a
 * 5xx, the network, an abort) keeps the user it had: a server that is
 * restarting has not signed anyone out.
 */
export function useSession({
  isEnabled = true,
  isPolling = false,
}: { isEnabled?: boolean; isPolling?: boolean } = {}) {
  return useQuery({
    queryKey: SESSION_KEY,
    queryFn: () => fetchSession(),
    staleTime: 30_000,
    retry: false,
    // The layout stands the query down while it is showing a failed check: the
    // route has just asked and been refused, and the answer it is showing
    // would otherwise be asked for again the moment the layout mounted.
    enabled: isEnabled,
    refetchInterval: isPolling ? SESSION_POLL_MS : false,
    refetchIntervalInBackground: isPolling,
  })
}

/**
 * The queues the signed-in account's agent staffs, for a page that has to tell
 * a queue with nobody else in it from no queue at all. Read again at the pace
 * of the session itself: no event tells of an assignment.
 */
export function useStaffedQueueIds(isEnabled: boolean) {
  return useQuery({
    queryKey: ['staffed-queue-ids'],
    queryFn: async ({ signal }) => (await api.me(signal)).queueIds,
    enabled: isEnabled,
    refetchInterval: SESSION_POLL_MS,
  })
}

/**
 * How long a check of the session waits for `/me`. Without a bound a server
 * that accepts the connection and never answers leaves the caller waiting for
 * good: a navigation with neither a page nor an error, or a page that never
 * opens its event stream again. The abort ends it as a failure to reach the
 * server.
 */
const SESSION_CHECK_TIMEOUT_MS = 10_000

async function fetchSessionInTime(): Promise<Identity | null> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), SESSION_CHECK_TIMEOUT_MS)
  try {
    return await fetchSession(controller.signal)
  } finally {
    clearTimeout(timer)
  }
}

/**
 * The user this tab has proved signed in, if any, whatever its age. It lets
 * the layout keep its shell when a later check fails without a session-ending
 * refusal: the user is still who the server last said, and nothing has said
 * otherwise.
 */
export function cachedSession(queryClient: QueryClient): Identity | null {
  return queryClient.getQueryData<Identity | null>(SESSION_KEY) ?? null
}

/**
 * The session check a route makes before it loads, shared by the entry route
 * and the authenticated layout so the two cannot drift apart again (#324).
 *
 * A user the server confirms is kept as the session; a 401 or a suspended
 * account ends the session, the previous user's caches with it, and resolves
 * to null; any other failure is thrown, with the session left as it was.
 *
 * `reuseProvedWithinMs` lets a caller take a user proved that recently instead
 * of asking again. It is a hand-off, not a cache: past the window the server
 * is asked, so a session that expired or was revoked is still caught on the
 * next navigation. A cached null is never reused, since the server is the
 * only one who can say a session has started.
 */
export async function loadSession(
  queryClient: QueryClient,
  { reuseProvedWithinMs = 0 }: { reuseProvedWithinMs?: number } = {},
): Promise<Identity | null> {
  const cached = queryClient.getQueryState<Identity | null>(SESSION_KEY)
  if (cached?.data && Date.now() - cached.dataUpdatedAt < reuseProvedWithinMs) {
    return cached.data
  }
  const user = await fetchSessionInTime()
  if (user) rememberSession(queryClient, user)
  else clearSession(queryClient)
  return user
}

/**
 * The user a request just proved signed in, kept as the session, so the
 * layout that mounts next reads it instead of asking `/me` a second time.
 */
export function rememberSession(queryClient: QueryClient, user: Identity) {
  queryClient.setQueryData(SESSION_KEY, user)
}

/**
 * The session is over: forget the user, and with them every cache that was
 * theirs, so whoever signs in next in this tab starts from nothing.
 *
 * The session stays in the cache as null, which is what tells a mounted layout
 * to stand down. Everything else is removed, not invalidated: an invalidated
 * query keeps its data, and the next user's first render showed the previous
 * user's presence, calls and callbacks until the refetch landed (#324). Nor is
 * it reset: `resetQueries` refetches every query still observed, and when the
 * session ends under an open page (signing out, a 401 on navigation) that is
 * a burst of requests the server can only refuse. Removal happens on the next
 * tick so the layout unmounts its observers first; otherwise an observer still
 * subscribed would rebuild and refetch the query, putting the old user's data
 * back before the sign-in page mounts. A removed query is fetched again only
 * by a component that mounts after it, by then the next user's.
 */
export function clearSession(queryClient: QueryClient) {
  queryClient.setQueryData(SESSION_KEY, null)
  setTimeout(() => queryClient.removeQueries(ALL_BUT_SESSION), 0)
}

/**
 * The server answered a request 401 `SESSION_EXPIRED` or 403
 * `USER_SUSPENDED` (`onSessionExpired` in the API client): the session is
 * over, whichever request found out. Ending it is what sends a mounted layout
 * to the sign-in page and deprovisions its phone.
 *
 * Once only. A session already ended is left alone: the requests still in
 * flight when it ended are refused the same way, one after another, and the
 * sign-in page has nothing more to clear.
 */
export function endExpiredSession(queryClient: QueryClient) {
  if (queryClient.getQueryData(SESSION_KEY) === null) return
  clearSession(queryClient)
}

/**
 * The event stream was refused and the browser has given it up: ask `/auth/me`
 * whether the session is over. A 401 or a suspended account ends the session,
 * which sends the layout to the sign-in page; a check that cannot reach the
 * server (or gets a 5xx) ends nothing.
 *
 * A user it finds is not kept as the session: the answer may arrive after the
 * reader signed out, and would sign them in again.
 */
export async function isSessionOverAfterStreamClosed(queryClient: QueryClient): Promise<boolean> {
  try {
    if (await fetchSessionInTime()) return false
  } catch {
    // A failed check is not a sign-out.
    return false
  }
  endExpiredSession(queryClient)
  return true
}

export function useLogin() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ username, password }: { username: string; password: string }) =>
      api.login(username, password),
    onSuccess: ({ user }) => {
      rememberSession(queryClient, user)
    },
  })
}

/**
 * Signing out, phone included.
 *
 * The server ends the session first, and only once it has answered does the
 * extension get told to drop the credentials and the session clear here. A
 * failed sign-out therefore leaves the phone and the page as they were, so a
 * retry can still reach the extension; the bridge latches on `deprovision()`,
 * so doing it before the request would leave a blocking card unable to clear
 * itself after a failure.
 *
 * Once the extension is told, the bridge latches: from there it sends no
 * hello and mints nothing, since the bridge stays enabled until the session
 * is cleared and a hello in that window would bring the widget back onto the
 * sign-in page. (A session that ends any other way is deprovisioned by the
 * bridge itself when it stops being enabled or unmounts.)
 * Revoking the SIP session is the server's part of signing out: it signs the
 * agent out of presence first and only then revokes the session and flushes
 * the registration, so the phone disappearing is no longer news — an agent
 * who is signed out cannot be sent a call.
 *
 * The browser must not do that half itself. Revoking from here flushed the
 * registration while the agent was still READY, and the switch's
 * `sofia::unregister` arrived as a phone lost by an agent still on the queue:
 * a DEVICE_LOST in the record of every clean sign-out.
 */
export function useLogout() {
  const queryClient = useQueryClient()
  const phone = usePhoneBridge()
  return useMutation({
    mutationFn: () => api.logout(),
    onSuccess: () => {
      phone.deprovision()
      clearSession(queryClient)
    },
  })
}
