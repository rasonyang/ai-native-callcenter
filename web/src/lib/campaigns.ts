import { keepPreviousData, useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import type { TFunction } from 'i18next'

import type { components } from '@/generated/api'

import { ApiError, request, type ErrorCode } from './api'

/**
 * AI outbound campaigns: wire types, REST calls, the pure rules the screens
 * share (field locks, the activity sentence, the error mapping) and the cache
 * update the event stream drives. Every type comes from the generated
 * contract.
 */

export type Campaign = components['schemas']['Campaign']
export type CampaignWrite = components['schemas']['CampaignWrite']
export type CampaignPatch = components['schemas']['CampaignPatch']
export type CampaignRetryPolicyWrite = components['schemas']['CampaignRetryPolicyWrite']
export type CampaignSettings = components['schemas']['CampaignSettings']
export type CampaignStatus = components['schemas']['CampaignStatus']
export type CampaignPauseReason = components['schemas']['CampaignPauseReason']
export type CampaignActivity = components['schemas']['CampaignActivity']
export type CampaignContactCounts = components['schemas']['CampaignContactCounts']
export type CampaignCallingWindow = components['schemas']['CampaignCallingWindow']
export type CampaignTimeRange = components['schemas']['CampaignTimeRange']
export type CampaignRetryPolicy = components['schemas']['CampaignRetryPolicy']
export type CampaignRetryOutcome = components['schemas']['CampaignRetryOutcome']
export type CampaignContact = components['schemas']['CampaignContact']
export type CampaignContactStatus = components['schemas']['CampaignContactStatus']
export type CampaignLeadIntent = components['schemas']['CampaignLeadIntent']
export type CampaignOutcome = components['schemas']['CampaignOutcome']
export type CampaignAttempt = components['schemas']['CampaignAttempt']
export type CampaignOutcomeSummary = components['schemas']['CampaignOutcomeSummary']
export type CampaignReport = components['schemas']['CampaignReport']
export type CampaignOutcomeCount = components['schemas']['CampaignOutcomeCount']
export type CampaignLeadIntentCount = components['schemas']['CampaignLeadIntentCount']
export type CampaignCallbackStatusCount = components['schemas']['CampaignCallbackStatusCount']
export type CampaignOptOutCounts = components['schemas']['CampaignOptOutCounts']
export type CampaignContactRow = components['schemas']['CampaignContactRow']
export type CampaignImportResult = components['schemas']['CampaignImportResult']
export type CampaignImportRowResult = components['schemas']['CampaignImportRowResult']
export type CampaignImportRowCode = components['schemas']['CampaignImportRowCode']
export type Weekday = components['schemas']['Weekday']
export type SseCampaignUpdatedPayload = components['schemas']['SseCampaignUpdatedPayload']

export const CAMPAIGN_STATUSES: CampaignStatus[] = [
  'DRAFT', 'RUNNING', 'PAUSED', 'COMPLETED', 'CANCELLED',
]
export const CONTACT_STATUSES: CampaignContactStatus[] = [
  'ACTIVE', 'DONE', 'EXHAUSTED', 'INVALID_NUMBER', 'DNC',
]
export const LEAD_INTENTS: CampaignLeadIntent[] = ['HIGH', 'MEDIUM', 'LOW', 'NONE', 'DO_NOT_CALL']

/** The leads a campaign may file a callback for, in the contract's order. */
export type CallbackLeadIntent = components['schemas']['CampaignCallbackLeadIntent']
export const CALLBACK_LEAD_INTENTS: CallbackLeadIntent[] = ['HIGH', 'MEDIUM']
/**
 * Every outcome, in the contract's order, which is the order the outcome
 * summary's lists come in. MACHINE_ANSWERED (an answered, billed call the
 * platform marked as answered by a machine) is last: it was appended, so the
 * twelve before it kept their positions.
 */
export const CAMPAIGN_OUTCOMES: CampaignOutcome[] = [
  'ANSWERED', 'BOT_FAILED', 'OVERFLOW', 'NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN', 'TRANSIENT',
  'LINE_REJECTED', 'ORIGINATE_FAILED', 'INVALID_NUMBER', 'DNC_SKIPPED', 'MACHINE_ANSWERED',
]
/**
 * The order the console draws outcome counts in: the answered ones first,
 * with a machine's right after a customer's (an answered call shown apart),
 * then the rest in the contract's order.
 */
const ANSWERED_FIRST: CampaignOutcome[] = ['ANSWERED', 'MACHINE_ANSWERED', 'BOT_FAILED', 'OVERFLOW']
export const OUTCOME_DISPLAY_ORDER: CampaignOutcome[] = [
  ...ANSWERED_FIRST, ...CAMPAIGN_OUTCOMES.filter((o) => !ANSWERED_FIRST.includes(o)),
]
/**
 * Outcome rows in OUTCOME_DISPLAY_ORDER, whatever order they came in. A value
 * the console does not know yet keeps its place after the known ones.
 */
export function inOutcomeDisplayOrder<T extends { outcome: CampaignOutcome }>(rows: readonly T[]): T[] {
  const rank = (o: CampaignOutcome) => {
    const i = OUTCOME_DISPLAY_ORDER.indexOf(o)
    return i < 0 ? OUTCOME_DISPLAY_ORDER.length : i
  }
  return rows.toSorted((a, b) => rank(a.outcome) - rank(b.outcome))
}
export const WEEKDAYS: Weekday[] = ['MON', 'TUE', 'WED', 'THU', 'FRI', 'SAT', 'SUN']
/**
 * The outcomes a campaign may choose to dial again, in the contract's order.
 * MACHINE_ANSWERED, last, is the one answered outcome among them, and the
 * deployment's default policy does not list it: a redial is billed again.
 */
export const RETRY_OUTCOMES: CampaignRetryOutcome[] = [
  'NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN', 'TRANSIENT', 'LINE_REJECTED', 'ORIGINATE_FAILED',
  'MACHINE_ANSWERED',
]
/**
 * The outcomes whose retry waits on intervalSec, in the contract's order
 * (MACHINE_ANSWERED last); the others use the backoff.
 */
export const INTERVAL_OUTCOMES = ['NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN', 'MACHINE_ANSWERED'] as const
export type IntervalOutcome = (typeof INTERVAL_OUTCOMES)[number]

/** The most contacts the import operation takes in one request. */
export const IMPORT_CHUNK_SIZE = 5000

// --- REST -----------------------------------------------------------------

function query(params: Record<string, string | number | boolean | undefined>): string {
  const search = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== '') search.set(key, String(value))
  }
  const encoded = search.toString()
  return encoded ? `?${encoded}` : ''
}

export interface CampaignFilter {
  status?: CampaignStatus
  limit?: number
  offset?: number
}

export interface ContactFilter {
  status?: CampaignContactStatus
  leadIntent?: CampaignLeadIntent
  lastOutcome?: CampaignOutcome
  /** Absent: all; false leaves test-number contacts out; true keeps only them. */
  isTestNumber?: boolean
  /**
   * One whole number, as typed: the server completes a national number with
   * the campaign's country code and matches it exactly.
   */
  phoneNumber?: string
  limit?: number
  offset?: number
}

/** Which contacts a list shows, without the page: what a tab and its export share. */
export type ContactQuery = Omit<ContactFilter, 'limit' | 'offset'>

export interface AttemptFilter {
  contactId?: string
  outcome?: CampaignOutcome
  isTestNumber?: boolean
  /** As ContactFilter.phoneNumber: every call to that number. */
  phoneNumber?: string
  limit?: number
  offset?: number
}

/** isTestNumber=false leaves test calls out of every count (absent: all). */
export interface SummaryFilter {
  isTestNumber?: boolean
}

/** The report's window, two RFC 3339 instants; without them, the last seven days. */
export interface ReportFilter extends SummaryFilter {
  from?: string
  to?: string
}

export const campaignApi = {
  list: (filter: CampaignFilter) =>
    request<components['schemas']['CampaignList']>(`/campaigns${query({ ...filter })}`),
  get: (id: string) => request<Campaign>(`/campaigns/${id}`),
  settings: () => request<CampaignSettings>('/campaigns/settings'),
  create: (body: CampaignWrite) =>
    request<Campaign>('/campaigns', { method: 'POST', body: JSON.stringify(body) }),
  update: (id: string, body: CampaignPatch) =>
    request<Campaign>(`/campaigns/${id}`, { method: 'PATCH', body: JSON.stringify(body) }),
  remove: (id: string) => request<void>(`/campaigns/${id}`, { method: 'DELETE' }),
  start: (id: string) => request<Campaign>(`/campaigns/${id}/start`, { method: 'POST' }),
  pause: (id: string) => request<Campaign>(`/campaigns/${id}/pause`, { method: 'POST' }),
  resume: (id: string) => request<Campaign>(`/campaigns/${id}/resume`, { method: 'POST' }),
  cancel: (id: string) => request<Campaign>(`/campaigns/${id}/cancel`, { method: 'POST' }),
  contacts: (id: string, filter: ContactFilter, signal?: AbortSignal) =>
    request<components['schemas']['CampaignContactList']>(
      `/campaigns/${id}/contacts${query({ ...filter })}`,
      { signal },
    ),
  importContacts: (id: string, contacts: CampaignContactRow[]) =>
    request<CampaignImportResult>(`/campaigns/${id}/contacts`, {
      method: 'POST',
      body: JSON.stringify({ contacts }),
    }),
  attempts: (id: string, filter: AttemptFilter) =>
    request<components['schemas']['CampaignAttemptList']>(
      `/campaigns/${id}/attempts${query({ ...filter })}`,
    ),
  outcomeSummary: (id: string, filter: SummaryFilter = {}) =>
    request<CampaignOutcomeSummary>(`/campaigns/${id}/outcome-summary${query({ ...filter })}`),
  report: (id: string, filter: ReportFilter = {}) =>
    request<CampaignReport>(`/campaigns/${id}/report${query({ ...filter })}`),
}

// --- Cache keys and queries -------------------------------------------------

const LIST_KEY = ['campaigns', 'list'] as const
export const campaignKey = (id: string) => ['campaigns', 'detail', id] as const
const contactsKey = (id: string) => ['campaigns', 'contacts', id] as const
const attemptsKey = (id: string) => ['campaigns', 'attempts', id] as const
const outcomeSummaryKey = (id: string) => ['campaigns', 'outcome-summary', id] as const

export function useCampaigns(filter: CampaignFilter) {
  return useQuery({
    queryKey: [...LIST_KEY, filter],
    queryFn: () => campaignApi.list(filter),
  })
}

/**
 * The largest page GET /campaigns serves (the contract's `limit` maximum); a
 * larger limit is refused with 400.
 */
export const CAMPAIGN_PAGE_MAX = 200

/**
 * Every campaign, read page by page at the bound. Each page starts where the
 * rows already read end, and the walk stops at the total the server reports
 * or at an empty page, so a list that shrinks under it cannot loop.
 */
export async function listEveryCampaign(
  list: (filter: CampaignFilter) => Promise<components['schemas']['CampaignList']> = campaignApi.list,
): Promise<components['schemas']['CampaignList']> {
  const items: Campaign[] = []
  let total = 0
  for (;;) {
    // One page at a time: the next offset is where this page ends.
    // eslint-disable-next-line no-await-in-loop
    const page = await list({ limit: CAMPAIGN_PAGE_MAX, offset: items.length })
    total = page.total
    if (page.items.length === 0) break
    items.push(...page.items)
    if (items.length >= total) break
  }
  return { items, total }
}

/**
 * All campaigns, for a choice list that must offer each one. It lives under
 * the list key, so a CAMPAIGN_UPDATED event patches and refetches it like any
 * other list.
 */
export function useAllCampaigns() {
  return useQuery({
    queryKey: [...LIST_KEY, 'all'],
    queryFn: () => listEveryCampaign(),
  })
}

const SETTINGS_KEY = ['campaigns', 'settings'] as const

/**
 * The deployment's campaign rules: outer calling hours, defaults and limits.
 * They move only with the server's configuration, so they are kept for ten
 * minutes. The form works without them (no pre-validation, no placeholders).
 */
export function useCampaignSettings() {
  return useQuery({
    queryKey: SETTINGS_KEY,
    queryFn: campaignApi.settings,
    staleTime: 10 * 60_000,
  })
}

export function useCampaign(id: string) {
  return useQuery({ queryKey: campaignKey(id), queryFn: () => campaignApi.get(id) })
}

/**
 * A search by number the server refused (400: not a phone number) is refused
 * again, so it is not retried, and the refusal reaches the search box at once.
 * A failure of the server is tried once more, as every other query is.
 */
const searchRetry = (failures: number, error: unknown) =>
  failures < 1 && !(error instanceof ApiError && error.status < 500)

export function useCampaignContacts(id: string, filter: ContactFilter) {
  return useQuery({
    queryKey: [...contactsKey(id), filter],
    queryFn: () => campaignApi.contacts(id, filter),
    ...(filter.phoneNumber ? { retry: searchRetry } : {}),
  })
}

export function useCampaignAttempts(id: string, filter: AttemptFilter) {
  return useQuery({
    queryKey: [...attemptsKey(id), filter],
    queryFn: () => campaignApi.attempts(id, filter),
    ...(filter.phoneNumber ? { retry: searchRetry } : {}),
  })
}

/**
 * What the campaign's calls came to. Counted by the server on every read, so
 * it is fetched only while it is on screen and refetched when the campaign's
 * counters move (applyCampaignUpdated).
 */
export function useCampaignOutcomeSummary(id: string, filter: SummaryFilter = {}) {
  return useQuery({
    queryKey: [...outcomeSummaryKey(id), filter],
    queryFn: () => campaignApi.outcomeSummary(id, filter),
    // Toggling the filter keeps the old counts on screen until the new ones arrive.
    placeholderData: keepPreviousData,
  })
}

/** How often a report on screen is read again. */
const REPORT_REFRESH_MS = 60_000

/**
 * Where the campaign's calls were lost over a window. The server counts the
 * window's attempts on every read, so a running campaign's counters, which move
 * every second, do not refetch it (applyCampaignUpdated leaves its key alone):
 * it is read when opened or asked for another window, and once a minute while
 * it is on screen.
 */
export function useCampaignReport(id: string, filter: ReportFilter) {
  return useQuery({
    queryKey: ['campaigns', 'report', id, filter],
    queryFn: () => campaignApi.report(id, filter),
    placeholderData: keepPreviousData,
    refetchInterval: REPORT_REFRESH_MS,
  })
}

/** Writes that change one campaign, each refreshing what it moved. */
export function useCampaignMutations() {
  const queryClient = useQueryClient()
  const store = (campaign: Campaign) => {
    queryClient.setQueryData(campaignKey(campaign.id), campaign)
    // Every cached list, mounted or not: the list page is not on screen while a
    // campaign is being created, and must not open on a copy without it.
    void queryClient.invalidateQueries({ queryKey: LIST_KEY, refetchType: 'all' })
  }
  return {
    create: useMutation({ mutationFn: campaignApi.create, onSuccess: store }),
    update: useMutation({
      mutationFn: ({ id, body }: { id: string; body: CampaignPatch }) =>
        campaignApi.update(id, body),
      onSuccess: store,
    }),
    remove: useMutation({
      mutationFn: campaignApi.remove,
      onSuccess: (_data, id) => {
        queryClient.removeQueries({ queryKey: campaignKey(id) })
        void queryClient.invalidateQueries({ queryKey: LIST_KEY })
      },
    }),
    start: useMutation({ mutationFn: campaignApi.start, onSuccess: store }),
    pause: useMutation({ mutationFn: campaignApi.pause, onSuccess: store }),
    resume: useMutation({ mutationFn: campaignApi.resume, onSuccess: store }),
    cancel: useMutation({ mutationFn: campaignApi.cancel, onSuccess: store }),
  }
}

export function useInvalidateContacts() {
  const queryClient = useQueryClient()
  return (id: string) => {
    void queryClient.invalidateQueries({ queryKey: contactsKey(id) })
    void queryClient.invalidateQueries({ queryKey: campaignKey(id) })
    void queryClient.invalidateQueries({ queryKey: LIST_KEY })
  }
}

// --- Live updates -------------------------------------------------------------

/**
 * Applies a CAMPAIGN_UPDATED payload to every cached copy of that campaign.
 *
 * The payload carries the fields that move (status, pause reason, activity,
 * next dial time, in-flight, counters) and not the ones an operator edits, so
 * it is merged over the cached record rather than replacing it. A field the
 * payload leaves out is absent on the campaign too (activity outside RUNNING,
 * pauseReason outside PAUSED), so it is cleared, not kept.
 *
 * The lists are refetched only when the event changes what they would show: a
 * campaign no cache holds yet is new, and one whose status changed may now
 * belong to a different filter. Nothing else is refetched on the list, so a
 * busy campaign costs no request.
 */
export function applyCampaignUpdated(
  queryClient: QueryClient,
  payload: SseCampaignUpdatedPayload,
): void {
  const merge = (campaign: Campaign): Campaign => ({
    ...campaign,
    status: payload.status,
    pauseReason: payload.pauseReason,
    activity: payload.activity,
    nextDialAt: payload.nextDialAt,
    inFlight: payload.inFlight,
    contacts: payload.contacts,
  })

  let isListed = false
  let hasStatusChanged = false
  queryClient.setQueriesData<components['schemas']['CampaignList']>(
    { queryKey: LIST_KEY },
    (list) => {
      if (!list) return list
      let touched = false
      const items = list.items.map((item) => {
        if (item.id !== payload.campaignId) return item
        touched = true
        if (item.status !== payload.status) hasStatusChanged = true
        return merge(item)
      })
      if (touched) isListed = true
      return touched ? { ...list, items } : list
    },
  )

  const detail = queryClient.getQueryData<Campaign>(campaignKey(payload.campaignId))
  if (detail) {
    if (detail.status !== payload.status) hasStatusChanged = true
    queryClient.setQueryData(campaignKey(payload.campaignId), merge(detail))
  }

  if (hasStatusChanged || (!isListed && !detail)) {
    void queryClient.invalidateQueries({ queryKey: LIST_KEY })
  }
  // The counters moved, so a contacts or attempts table, or the outcome
  // summary, that is on screen is behind. Only a mounted query refetches; the
  // rest wait until opened.
  void queryClient.invalidateQueries({ queryKey: contactsKey(payload.campaignId) })
  void queryClient.invalidateQueries({ queryKey: attemptsKey(payload.campaignId) })
  void queryClient.invalidateQueries({ queryKey: outcomeSummaryKey(payload.campaignId) })
}

/** Reads the payload out of a stream envelope, or undefined when it is not one. */
export function campaignPayloadOf(event: {
  payload?: Record<string, unknown>
}): SseCampaignUpdatedPayload | undefined {
  const payload = event.payload
  if (!payload || typeof payload.campaignId !== 'string' || typeof payload.status !== 'string') {
    return undefined
  }
  return payload as unknown as SseCampaignUpdatedPayload
}

// --- Field locks --------------------------------------------------------------

export type CampaignField =
  | 'name' | 'didId' | 'timeZone' | 'callingWindow' | 'maxConcurrent' | 'ringTimeoutSec'
  | 'retryPolicy' | 'defaultCountryCode' | 'followUpQueueId' | 'callbackLeadIntents'

export const CAMPAIGN_FIELDS: CampaignField[] = [
  'name', 'didId', 'timeZone', 'callingWindow', 'maxConcurrent', 'ringTimeoutSec',
  'retryPolicy', 'defaultCountryCode', 'followUpQueueId', 'callbackLeadIntents',
]

/** What may still change in RUNNING and PAUSED (docs/design/10-campaigns.md section 14). */
const LIVE_EDITABLE: ReadonlySet<CampaignField> = new Set([
  'maxConcurrent', 'callingWindow', 'retryPolicy', 'callbackLeadIntents',
])

/**
 * Whether a field may be edited in this status, exactly as the API decides it:
 * every field in DRAFT, four in RUNNING and PAUSED, none once finished.
 */
export function isFieldEditable(status: CampaignStatus | undefined, field: CampaignField): boolean {
  if (status === undefined || status === 'DRAFT') return true
  if (status === 'RUNNING' || status === 'PAUSED') return LIVE_EDITABLE.has(field)
  return false
}

/**
 * Whether an attempt's call can have a CDR. A number skipped for the
 * do-not-call list or refused as invalid never reached the switch.
 * ORIGINATE_FAILED may or may not have a placement-failure record, so it keeps
 * its link and the call page copes with either.
 */
export function hasCallRecord(outcome: CampaignOutcome | undefined): boolean {
  return outcome !== 'DNC_SKIPPED' && outcome !== 'INVALID_NUMBER'
}

/**
 * Causes the attempts table says in plain words: the carrier's refusals of a number, the
 * platform's own, and a line that does not accept the trunk's credentials.
 */
const PLAIN_CAUSES = new Set([
  'UNALLOCATED_NUMBER', 'INVALID_NUMBER_FORMAT', 'NUMBER_CHANGED', 'INVALID_NUMBER', 'LINE_AUTH_FAILED',
])

/**
 * An attempt's hangup cause as the attempts table shows it. A number refusal
 * (UNALLOCATED_NUMBER, INVALID_NUMBER_FORMAT, NUMBER_CHANGED from the carrier,
 * INVALID_NUMBER from the platform before dialling) and a line whose
 * authentication failed (LINE_AUTH_FAILED) read in plain words, who refused and
 * why, with the SIP status in brackets when the switch reported
 * one. Any other cause is shown as it is, with the far end's final SIP status
 * after it when there is one (CALL_REJECTED · 402), so that a line's refusal
 * and a callee's 603 read apart under the same cause. A dash when the attempt
 * has neither.
 */
export function attemptCauseText(
  attempt: Pick<CampaignAttempt, 'hangupCause' | 'sipStatus'>,
  t: TFunction,
): string {
  const cause = attempt.hangupCause || '—'
  if (PLAIN_CAUSES.has(cause)) {
    if (attempt.sipStatus === undefined) return t(`campaign.causeText.${cause}`)
    return t(`campaign.causeText.${cause}_WITH_STATUS`, { status: attempt.sipStatus })
  }
  if (attempt.sipStatus === undefined) return cause
  return t('campaign.hangupCauseWithStatus', { cause, status: attempt.sipStatus })
}

/**
 * Whether a contact's last outcome says its last call certainly took place,
 * so the call page has a record to show. Stricter than hasCallRecord: a lead
 * row links only to a call that rang, and ORIGINATE_FAILED (perhaps no record)
 * and UNKNOWN (reconciled because no record was found) do not promise one.
 */
export function isPlacedCall(outcome: CampaignOutcome | undefined): boolean {
  return outcome !== undefined && hasCallRecord(outcome) &&
    outcome !== 'ORIGINATE_FAILED' && outcome !== 'UNKNOWN'
}

export function isFinished(status: CampaignStatus): boolean {
  return status === 'COMPLETED' || status === 'CANCELLED'
}

/** Which lifecycle actions a status offers. */
export function actionsFor(status: CampaignStatus): {
  start: boolean; pause: boolean; resume: boolean; cancel: boolean; remove: boolean
} {
  return {
    start: status === 'DRAFT',
    pause: status === 'RUNNING',
    resume: status === 'PAUSED',
    cancel: status === 'RUNNING' || status === 'PAUSED',
    remove: status === 'DRAFT',
  }
}

// --- The form ---------------------------------------------------------------

/** Form state: numbers stay text until they are sent. */
export interface CampaignForm {
  name: string
  didId: string
  timeZone: string
  days: Weekday[]
  ranges: CampaignTimeRange[]
  maxConcurrent: string
  ringTimeoutSec: string
  defaultCountryCode: string
  followUpQueueId: string
  callbackLeadIntents: CallbackLeadIntent[]
  /** Create only: leave the retry policy to the deployment's defaults. */
  isDefaultRetry: boolean
  maxAttempts: string
  maxSystemRetries: string
  retryOutcomes: CampaignRetryOutcome[]
  /** Minutes, as the operator thinks of them; sent as seconds. */
  intervalMin: Record<IntervalOutcome, string>
  backoffBaseSec: string
  backoffFactor: string
  backoffCapSec: string
}

export const DEFAULT_WINDOW: CampaignCallingWindow = {
  days: [...WEEKDAYS],
  ranges: [{ start: '09:00', end: '18:00' }],
}

/**
 * The zone a new campaign starts in: the browser's own when the list of zones
 * the browser can name holds it, else UTC. A name outside that list would be
 * offered nowhere and is the kind of value the server rejects.
 */
export function defaultTimeZone(): string {
  const own = Intl.DateTimeFormat().resolvedOptions().timeZone
  let known: string[] = []
  try {
    known = Intl.supportedValuesOf('timeZone')
  } catch {
    return own || 'UTC'
  }
  return own && known.includes(own) ? own : 'UTC'
}

const minutesOf = (sec: number | undefined) => (sec === undefined ? '' : String(sec / 60))

export function retryFields(policy: CampaignRetryPolicy): Pick<
  CampaignForm,
  'maxAttempts' | 'maxSystemRetries' | 'retryOutcomes' | 'intervalMin' | 'backoffBaseSec' | 'backoffFactor' | 'backoffCapSec'
> {
  const interval = policy.intervalSec as Partial<Record<IntervalOutcome, number>>
  return {
    maxAttempts: String(policy.maxAttempts),
    maxSystemRetries: String(policy.maxSystemRetries),
    retryOutcomes: [...policy.retryOutcomes],
    intervalMin: {
      NO_ANSWER: minutesOf(interval.NO_ANSWER),
      BUSY: minutesOf(interval.BUSY),
      REJECTED: minutesOf(interval.REJECTED),
      UNKNOWN: minutesOf(interval.UNKNOWN),
      // A policy stored before the outcome existed has no interval for it:
      // left blank, it is not sent, and the server waits its own default.
      MACHINE_ANSWERED: minutesOf(interval.MACHINE_ANSWERED),
    },
    backoffBaseSec: String(policy.transientBackoff.baseSec),
    backoffFactor: String(policy.transientBackoff.factor),
    backoffCapSec: String(policy.transientBackoff.capSec),
  }
}

/** Retry inputs before the operator asks to edit: the policy comes from the settings then. */
const EMPTY_RETRY_FIELDS: ReturnType<typeof retryFields> = {
  maxAttempts: '',
  maxSystemRetries: '',
  retryOutcomes: [],
  intervalMin: { NO_ANSWER: '', BUSY: '', REJECTED: '', UNKNOWN: '', MACHINE_ANSWERED: '' },
  backoffBaseSec: '',
  backoffFactor: '',
  backoffCapSec: '',
}

/** What a campaign created without the field files for (the contract's default). */
const DEFAULT_CALLBACK_LEAD_INTENTS: CallbackLeadIntent[] = ['HIGH']

export function blankForm(timeZone: string): CampaignForm {
  return {
    name: '',
    didId: '',
    timeZone,
    days: [...DEFAULT_WINDOW.days],
    ranges: DEFAULT_WINDOW.ranges.map((r) => ({ start: r.start, end: r.end })),
    maxConcurrent: '',
    ringTimeoutSec: '',
    defaultCountryCode: '',
    followUpQueueId: '',
    callbackLeadIntents: [...DEFAULT_CALLBACK_LEAD_INTENTS],
    isDefaultRetry: true,
    ...EMPTY_RETRY_FIELDS,
  }
}

export function formFrom(campaign: Campaign): CampaignForm {
  return {
    name: campaign.name,
    didId: campaign.didId,
    timeZone: campaign.timeZone,
    days: [...campaign.callingWindow.days],
    ranges: campaign.callingWindow.ranges.map((r) => ({ ...r })),
    maxConcurrent: String(campaign.maxConcurrent),
    ringTimeoutSec: String(campaign.ringTimeoutSec),
    defaultCountryCode: campaign.defaultCountryCode ?? '',
    followUpQueueId: campaign.followUpQueueId ?? '',
    callbackLeadIntents: [...campaign.callbackLeadIntents],
    isDefaultRetry: false,
    ...retryFields(campaign.retryPolicy),
  }
}

const intOrUndefined = (text: string): number | undefined => {
  const trimmed = text.trim()
  if (trimmed === '') return undefined
  const value = Number(trimmed)
  return Number.isFinite(value) ? Math.round(value) : undefined
}

function retryPolicyOf(form: CampaignForm): CampaignRetryPolicyWrite {
  const intervalSec: Partial<Record<IntervalOutcome, number>> = {}
  for (const outcome of INTERVAL_OUTCOMES) {
    const minutes = intOrUndefinedFloat(form.intervalMin[outcome])
    if (minutes !== undefined) intervalSec[outcome] = Math.round(minutes * 60)
  }
  return {
    maxAttempts: intOrUndefined(form.maxAttempts),
    maxSystemRetries: intOrUndefined(form.maxSystemRetries),
    retryOutcomes: RETRY_OUTCOMES.filter((o) => form.retryOutcomes.includes(o)),
    intervalSec,
    transientBackoff: {
      baseSec: intOrUndefined(form.backoffBaseSec),
      factor: intOrUndefined(form.backoffFactor),
      capSec: intOrUndefined(form.backoffCapSec),
    },
  }
}

function intOrUndefinedFloat(text: string): number | undefined {
  const trimmed = text.trim()
  if (trimmed === '') return undefined
  const value = Number(trimmed)
  return Number.isFinite(value) ? value : undefined
}

export const windowOf = (form: CampaignForm): CampaignCallingWindow => ({
  days: WEEKDAYS.filter((d) => form.days.includes(d)),
  ranges: form.ranges.map((r) => ({ start: r.start, end: r.end })),
})

/** The chosen intents in the contract's order, whichever was ticked first. */
const callbackLeadIntentsOf = (form: CampaignForm): CallbackLeadIntent[] =>
  CALLBACK_LEAD_INTENTS.filter((i) => form.callbackLeadIntents.includes(i))

/** The create body: required fields always, optional ones only when filled. */
export function createBodyOf(form: CampaignForm): CampaignWrite {
  const body: CampaignWrite = {
    name: form.name.trim(),
    didId: form.didId,
    timeZone: form.timeZone.trim(),
    callingWindow: windowOf(form),
  }
  const maxConcurrent = intOrUndefined(form.maxConcurrent)
  if (maxConcurrent !== undefined) body.maxConcurrent = maxConcurrent
  const ring = intOrUndefined(form.ringTimeoutSec)
  if (ring !== undefined) body.ringTimeoutSec = ring
  if (form.defaultCountryCode.trim() !== '') body.defaultCountryCode = form.defaultCountryCode.trim()
  if (form.followUpQueueId !== '') body.followUpQueueId = form.followUpQueueId
  const callbackLeadIntents = callbackLeadIntentsOf(form)
  if (!sameJSON(callbackLeadIntents, DEFAULT_CALLBACK_LEAD_INTENTS)) body.callbackLeadIntents = callbackLeadIntents
  if (!form.isDefaultRetry) body.retryPolicy = retryPolicyOf(form)
  return body
}

const sameJSON = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b)

/**
 * The PATCH body: only the fields that differ from the stored campaign AND that
 * the status lets change. A locked field is never sent, so an untouched form
 * cannot trip CAMPAIGN_FIELD_LOCKED, and a field the operator did not edit is
 * never rewritten. The two clearable fields go as null.
 */
export function patchOf(original: Campaign, form: CampaignForm): CampaignPatch {
  const patch: CampaignPatch = {}
  const can = (field: CampaignField) => isFieldEditable(original.status, field)

  if (can('name') && form.name.trim() !== original.name) patch.name = form.name.trim()
  if (can('didId') && form.didId !== original.didId) patch.didId = form.didId
  if (can('timeZone') && form.timeZone.trim() !== original.timeZone) {
    patch.timeZone = form.timeZone.trim()
  }
  if (can('callingWindow') && !sameJSON(windowOf(form), {
    days: original.callingWindow.days,
    ranges: original.callingWindow.ranges.map((r) => ({ start: r.start, end: r.end })),
  })) {
    patch.callingWindow = windowOf(form)
  }
  const maxConcurrent = intOrUndefined(form.maxConcurrent)
  if (can('maxConcurrent') && maxConcurrent !== undefined && maxConcurrent !== original.maxConcurrent) {
    patch.maxConcurrent = maxConcurrent
  }
  const ring = intOrUndefined(form.ringTimeoutSec)
  if (can('ringTimeoutSec') && ring !== undefined && ring !== original.ringTimeoutSec) {
    patch.ringTimeoutSec = ring
  }
  if (can('retryPolicy')) {
    const next = retryPolicyOf(form)
    const stored = retryPolicyOf(formFrom(original))
    if (!sameJSON(next, stored)) patch.retryPolicy = next
  }
  if (can('defaultCountryCode') && form.defaultCountryCode.trim() !== (original.defaultCountryCode ?? '')) {
    patch.defaultCountryCode = form.defaultCountryCode.trim() === '' ? null : form.defaultCountryCode.trim()
  }
  if (can('followUpQueueId') && form.followUpQueueId !== (original.followUpQueueId ?? '')) {
    patch.followUpQueueId = form.followUpQueueId === '' ? null : form.followUpQueueId
  }
  if (can('callbackLeadIntents') && !sameJSON(callbackLeadIntentsOf(form), original.callbackLeadIntents)) {
    patch.callbackLeadIntents = callbackLeadIntentsOf(form)
  }
  return patch
}

// --- Pre-validation -----------------------------------------------------------

const MINUTES_PER_DAY = 24 * 60

interface Minutes {
  start: number
  end: number
}

function parseClock(text: string): number | undefined {
  const match = /^(\d{2}):(\d{2})$/.exec(text)
  if (!match) return undefined
  const hours = Number(match[1])
  const minutes = Number(match[2])
  return hours > 23 || minutes > 59 ? undefined : hours * 60 + minutes
}

/**
 * A range as minutes since midnight, read the way the server reads it
 * (dayrange.New): "24:00" and "00:00" as an end mean the end of the day, an end
 * before the start crosses midnight, equal ends are no range. Undefined for
 * text that is not a range, which the server answers itself.
 */
export function parseRange(range: CampaignTimeRange): Minutes | undefined {
  const start = parseClock(range.start.trim())
  if (start === undefined) return undefined
  const endText = range.end.trim()
  let end = endText === '24:00' ? MINUTES_PER_DAY : parseClock(endText)
  if (end === undefined) return undefined
  if (end === 0 && start !== 0) end = MINUTES_PER_DAY
  return start === end ? undefined : { start, end }
}

/** The range split at midnight into pieces that each sit inside one day. */
function pieces(r: Minutes): Array<[number, number]> {
  return r.end < r.start ? [[r.start, MINUTES_PER_DAY], [0, r.end]] : [[r.start, r.end]]
}

/**
 * Whether every minute of `range` lies inside `outer`, both possibly crossing
 * midnight (dayrange.Range.Within): 22:00-02:00 is inside 20:00-04:00, and
 * 08:00-23:00 is not inside 20:00-04:00 even though both ends are, because a
 * same-day range never spans the gap.
 */
export function isRangeWithin(range: Minutes, outer: Minutes): boolean {
  const outerPieces = pieces(outer)
  return pieces(range).every(([from, to]) =>
    outerPieces.some(([oFrom, oTo]) => oFrom <= from && to <= oTo),
  )
}

/** Indexes of the window ranges that parse and lie outside the outer hours. */
export function rangesOutsideHours(
  ranges: CampaignTimeRange[],
  outerHours: CampaignTimeRange | undefined,
): number[] {
  const outer = outerHours ? parseRange(outerHours) : undefined
  if (!outer) return []
  const outside: number[] = []
  ranges.forEach((r, index) => {
    const parsed = parseRange(r)
    if (parsed && !isRangeWithin(parsed, outer)) outside.push(index)
  })
  return outside
}

export interface FormProblems {
  /** Indexes of ranges outside the deployment's calling hours. */
  outsideRanges: number[]
  maxConcurrent?: boolean
  ringTimeoutSec?: boolean
  /** No lead is chosen to file a callback for. */
  callbackLeadIntents?: boolean
}

const isOutside = (text: string, limit: { min: number; max: number }): boolean => {
  const value = intOrUndefined(text)
  return value !== undefined && (value < limit.min || value > limit.max)
}

/**
 * What the form refuses before the request: no callback lead chosen, and what
 * the settings rule out. Only a field the
 * operator can change AND has changed from the stored campaign is judged, as
 * the server judges only what a write carries. Without settings nothing else is
 * judged; the server's 422 remains the backstop for every rule.
 */
export function formProblems(
  form: CampaignForm,
  settings: CampaignSettings | undefined,
  original?: Campaign,
): FormProblems {
  const problems: FormProblems = { outsideRanges: [] }
  const can = (field: CampaignField) => isFieldEditable(original?.status, field)
  if (can('callbackLeadIntents') && form.callbackLeadIntents.length === 0) problems.callbackLeadIntents = true
  if (!settings) return problems
  if (can('callingWindow') && (!original || !sameJSON(windowOf(form).ranges, original.callingWindow.ranges.map((r) => ({ start: r.start, end: r.end }))))) {
    problems.outsideRanges = rangesOutsideHours(form.ranges, settings.outboundHours)
  }
  if (can('maxConcurrent') && form.maxConcurrent !== String(original?.maxConcurrent ?? '')
    && isOutside(form.maxConcurrent, settings.limits.maxConcurrent)) {
    problems.maxConcurrent = true
  }
  if (can('ringTimeoutSec') && form.ringTimeoutSec !== String(original?.ringTimeoutSec ?? '')
    && isOutside(form.ringTimeoutSec, settings.limits.ringTimeoutSec)) {
    problems.ringTimeoutSec = true
  }
  return problems
}

export const hasProblems = (p: FormProblems): boolean =>
  p.outsideRanges.length > 0 || Boolean(p.maxConcurrent) || Boolean(p.ringTimeoutSec)
  || Boolean(p.callbackLeadIntents)

// --- Words ---------------------------------------------------------------------

/**
 * "tomorrow 09:00", "today 14:30" or "Mon, Oct 19, 09:00" for an instant, as
 * read on the wall clocks of the campaign's own zone: the calling window is
 * written there, so "waiting for calling hours (tomorrow 09:00)" must agree
 * with it. The zone is named only when it is not the reader's own.
 */
export function describeWhen(
  at: string | Date,
  options: { timeZone: string; now?: Date; locale: string; viewerTimeZone?: string },
  t: TFunction,
): string {
  const { timeZone, locale } = options
  const now = options.now ?? new Date()
  const date = typeof at === 'string' ? new Date(at) : at
  const dayOf = (d: Date) => {
    const parts = new Intl.DateTimeFormat('en-CA', {
      timeZone, year: 'numeric', month: '2-digit', day: '2-digit',
    }).formatToParts(d)
    const get = (type: string) => Number(parts.find((p) => p.type === type)?.value)
    return Date.UTC(get('year'), get('month') - 1, get('day')) / 86_400_000
  }
  const time = new Intl.DateTimeFormat(locale, {
    timeZone, hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
  }).format(date)
  const diff = dayOf(date) - dayOf(now)

  let when: string
  if (diff === 0) when = t('campaign.when.today', { time })
  else if (diff === 1) when = t('campaign.when.tomorrow', { time })
  else {
    when = new Intl.DateTimeFormat(locale, {
      timeZone, weekday: 'short', month: 'short', day: 'numeric',
      hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
    }).format(date)
  }
  const viewer = options.viewerTimeZone ?? Intl.DateTimeFormat().resolvedOptions().timeZone
  return viewer === timeZone ? when : `${when} ${timeZone}`
}

export interface StateWords {
  /** "Running", "Paused", ... */
  status: string
  /** "waiting for calling hours (tomorrow 09:00)", when the dialer says why it is idle. */
  activity?: string
  /** Why a campaign is paused: a breaker pause needs a person. */
  pause?: string
  /** True when the pause came from a breaker and needs a person to resume. */
  isBreakerPause: boolean
  /** The one-line form, "Running · waiting for calling hours (tomorrow 09:00)". */
  line: string
}

/**
 * The sentence a campaign's state reads as (docs/design/10-campaigns.md
 * section 4.1): status, then what the dialer is doing about it.
 */
export function describeState(
  campaign: Pick<Campaign, 'status' | 'pauseReason' | 'activity' | 'nextDialAt' | 'timeZone'>,
  t: TFunction,
  options: { locale: string; now?: Date; viewerTimeZone?: string },
): StateWords {
  const status = t(`campaign.statuses.${campaign.status}`)
  let activity: string | undefined
  if (campaign.status === 'RUNNING' && campaign.activity) {
    const when = campaign.nextDialAt
      ? describeWhen(campaign.nextDialAt, { ...options, timeZone: campaign.timeZone }, t)
      : undefined
    activity = when
      ? t(`campaign.activitiesWhen.${campaign.activity}`, { when })
      : t(`campaign.activities.${campaign.activity}`)
  }
  const pause =
    campaign.status === 'PAUSED' && campaign.pauseReason
      ? t(`campaign.pauseReasons.${campaign.pauseReason}`)
      : undefined
  const isBreakerPause =
    campaign.status === 'PAUSED' &&
    (campaign.pauseReason === 'TRUNK_FAILURE' ||
      campaign.pauseReason === 'PROVIDER_FAILURE' ||
      campaign.pauseReason === 'OUTBOUND_NOT_CONFIGURED' ||
      campaign.pauseReason === 'CARRIER_REFUSED_NUMBERS')
  const detail = activity ?? pause
  return { status, activity, pause, isBreakerPause, line: detail ? `${status} · ${detail}` : status }
}

// --- Errors --------------------------------------------------------------------

/** The form field each campaign refusal belongs on; the rest show above the buttons. */
const ERROR_FIELD: Partial<Record<ErrorCode, string>> = {
  CAMPAIGN_FLOW_HAS_TRANSFER: 'didId',
  CAMPAIGN_DID_NOT_OUTBOUND: 'didId',
  CAMPAIGN_RING_TIMEOUT_TOO_LONG: 'ringTimeoutSec',
  CAMPAIGN_WINDOW_OUTSIDE_LIMIT: 'callingWindow',
}

/**
 * The text a refusal shows under one input, or undefined when it is not about
 * that input. `field` is the wire name; a nested rule ("callingWindow.days")
 * belongs to its parent field.
 */
export function campaignFieldError(error: unknown, field: string, t: TFunction): string | undefined {
  if (!(error instanceof ApiError)) return undefined
  const owner = ERROR_FIELD[error.code]
  if (owner) return owner === field ? t(`errors.${error.code}`) : undefined
  if (error.code !== 'VALIDATION_FAILED') return undefined
  const named = typeof error.params.field === 'string' ? error.params.field : ''
  const root = named.split(/[.[]/)[0]
  if (root !== field || typeof error.params.rule !== 'string') return undefined
  return t(`errors.rules.${error.params.rule}`, { defaultValue: t('errors.VALIDATION_FAILED') })
}

/** True when this refusal has a field to sit under, so it is not repeated at the bottom. */
export function isFieldBound(error: unknown): boolean {
  if (!(error instanceof ApiError)) return false
  if (ERROR_FIELD[error.code]) return true
  return error.code === 'VALIDATION_FAILED' && typeof error.params.field === 'string'
}
