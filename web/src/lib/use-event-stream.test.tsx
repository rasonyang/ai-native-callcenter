import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query'
import { act, renderHook } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { identityFixture } from '@/test/harness'

import { clearSession, rememberSession, useSession } from './session'
import { useEventStream } from './use-event-stream'

/** An EventSource the test answers for: it opens, drops or is refused on demand. */
class FakeEventSource {
  static made: FakeEventSource[] = []
  readyState = 0
  private listeners = new Map<string, (() => void)[]>()

  constructor() {
    FakeEventSource.made.push(this)
  }

  addEventListener(type: string, listener: () => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener])
  }

  close() {
    this.readyState = 2
  }

  private become(readyState: number, type: string) {
    this.readyState = readyState
    for (const listener of this.listeners.get(type) ?? []) listener()
  }

  accept = () => this.become(1, 'open')
  /** The connection was lost: the browser retries this same source itself. */
  drop = () => this.become(0, 'error')
  /** The answer was not 200: the browser has given this source up for good. */
  refuse = () => this.become(2, 'error')
}

const made = () => FakeEventSource.made.length
/** The streams connected or connecting: never more than one. */
const open = () => FakeEventSource.made.filter((source) => source.readyState !== 2).length
const latest = () => FakeEventSource.made[FakeEventSource.made.length - 1]

const HOUR_MS = 3_600_000
/** The longest each wait can be, in order: what the jitter shortens. */
const LONGEST_MS = [1_000, 2_000, 4_000, 8_000, 16_000, 30_000, 30_000, 30_000]

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } })
const signedIn = () => json(200, { user: identityFixture() })
const refusal = (status: number, code: string) => () => json(status, { error: { code, message: code } })

/** How `/auth/me` answers, and how often it was asked. */
let answerMe: (signal?: AbortSignal | null) => Response | Promise<Response>
let meRequests: number

beforeEach(() => {
  vi.useFakeTimers()
  // No jitter: every wait is its longest.
  vi.spyOn(Math, 'random').mockReturnValue(1)
  FakeEventSource.made = []
  answerMe = signedIn
  meRequests = 0
  vi.stubGlobal('EventSource', FakeEventSource)
  vi.stubGlobal('fetch', vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
    meRequests++
    return answerMe(init?.signal)
  }))
})

afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))

/** The layout's use of the stream: open for as long as somebody is signed in. */
async function openPage() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  rememberSession(queryClient, identityFixture())
  const readSnapshot = vi.fn(async () => 'snapshot')
  const view = renderHook(
    () => {
      const { data: user } = useSession()
      useQuery({ queryKey: ['a-snapshot'], queryFn: readSnapshot })
      return { user, status: useEventStream(Boolean(user)).status }
    },
    {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    },
  )
  await advance(0)
  act(() => latest().accept())
  await advance(0)
  expect(view.result.current.status).toBe('connected')
  expect([made(), open()]).toEqual([1, 1])
  return { ...view, queryClient, readSnapshot }
}

/** Refuses the stream there is and lets `/auth/me` answer. */
async function refuse() {
  act(() => latest().refuse())
  await advance(0)
  expect(open()).toBe(0)
}

describe('a stream that was refused', () => {
  it('is opened again by the page, and the snapshots are read again', async () => {
    const { result, readSnapshot } = await openPage()
    const reads = readSnapshot.mock.calls.length

    await refuse()
    expect(result.current.status).toBe('reconnecting')
    await advance(HOUR_MS)
    // One attempt, still connecting: no second one beside it.
    expect([made(), open()]).toEqual([2, 1])
    expect(result.current.status).toBe('reconnecting')
    expect(readSnapshot).toHaveBeenCalledTimes(reads)

    act(() => latest().accept())
    await advance(HOUR_MS)
    expect(result.current.status).toBe('connected')
    expect(readSnapshot).toHaveBeenCalledTimes(reads + 1)
    expect([made(), open()]).toEqual([2, 1])
  })

  it.each([
    ['answers 503', refusal(503, 'STORAGE_DOWN')],
    ['cannot be reached', () => Promise.reject(new TypeError('Failed to fetch'))],
  ])('is tried until it is accepted while /auth/me %s, at growing delays that start over', async (_label, failure) => {
    const { result } = await openPage()
    answerMe = failure

    for (let round = 0; round < 2; round++) {
      for (const delay of LONGEST_MS) {
        await refuse()
        const before = made()
        await advance(delay - 1)
        expect([made(), open()]).toEqual([before, 0])
        await advance(1)
        expect([made(), open()]).toEqual([before + 1, 1])
        expect(result.current.status).toBe('reconnecting')
      }
      act(() => latest().accept())
      await advance(0)
      expect(result.current.status).toBe('connected')
      expect(open()).toBe(1)
    }
    expect(result.current.user).toMatchObject({ username: 'alice' })
  })

  it('is tried sooner by some pages than by others', async () => {
    await openPage()
    vi.mocked(Math.random).mockReturnValue(0)
    for (const delay of LONGEST_MS) {
      await refuse()
      const before = made()
      await advance(delay / 2 - 1)
      expect([made(), open()]).toEqual([before, 0])
      await advance(1)
      expect([made(), open()]).toEqual([before + 1, 1])
    }
  })

  it('is tried again when /auth/me never answers', async () => {
    await openPage()
    answerMe = (signal) =>
      new Promise((_, reject) => signal?.addEventListener('abort', () => reject(signal.reason)))
    await refuse()
    await advance(HOUR_MS)
    expect([made(), open()]).toEqual([2, 1])
  })

  // Controls: these hold without the page's own attempts too.
  it.each([
    ['401', refusal(401, 'SESSION_EXPIRED')],
    ['403 USER_SUSPENDED', refusal(403, 'USER_SUSPENDED')],
  ])('ends the session and is not tried again when /auth/me answers %s', async (_label, over) => {
    const { result } = await openPage()
    answerMe = over
    await refuse()
    expect(result.current.user).toBeNull()
    await advance(HOUR_MS)
    expect([made(), open(), meRequests]).toEqual([1, 0, 1])
    expect(result.current.status).toBe('offline')
  })
})

describe('a stream that dropped', () => {
  it('is left to the browser (control)', async () => {
    const { result } = await openPage()
    act(() => latest().drop())
    await advance(HOUR_MS)
    expect([made(), open(), meRequests]).toEqual([1, 1, 0])
    expect(result.current.status).toBe('reconnecting')

    act(() => latest().accept())
    await advance(HOUR_MS)
    expect([made(), open(), meRequests]).toEqual([1, 1, 0])
    expect(result.current.status).toBe('connected')
  })
})

describe('a page that is left while its stream is refused', () => {
  const ways = [
    ['signing out', ({ queryClient }: Awaited<ReturnType<typeof openPage>>) => act(() => clearSession(queryClient))],
    ['unmounting', ({ unmount }: Awaited<ReturnType<typeof openPage>>) => unmount()],
  ] as const

  it.each(ways)('opens nothing after %s with an attempt pending', async (_label, leave) => {
    const page = await openPage()
    await refuse()
    leave(page)
    await advance(HOUR_MS)
    expect([made(), open()]).toEqual([1, 0])
  })

  it.each(ways)('opens nothing after %s with /auth/me in flight', async (_label, leave) => {
    const page = await openPage()
    let answer = (_: Response) => {}
    answerMe = () => new Promise((resolve) => { answer = resolve })
    await refuse()
    expect(meRequests).toBe(1)
    leave(page)
    await advance(0)
    // Asked while the session stood, answered after it was left.
    answer(signedIn())
    await advance(HOUR_MS)
    expect([made(), open()]).toEqual([1, 0])
  })

  it.each(ways)('closes the attempt under way on %s', async (_label, leave) => {
    const page = await openPage()
    await refuse()
    await advance(1_000)
    expect([made(), open()]).toEqual([2, 1])
    leave(page)
    await advance(HOUR_MS)
    expect([made(), open()]).toEqual([2, 0])
  })
})
