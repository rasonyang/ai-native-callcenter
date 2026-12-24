/**
 * This file was auto-generated from docs/openapi.json (root x-scopes)
 * by scripts/gen-scopes.mjs.
 * Do not make direct changes to the file.
 */

/** A capability an API key or a session may hold. */
export type Scope =
    | 'agent:act'
    | 'agent:manage'
    | 'agent:read'
    | 'audit:read'
    | 'calls:control'
    | 'calls:create'
    | 'calls:create:ai'
    | 'calls:monitor'
    | 'calls:read:all'
    | 'calls:read:own'
    | 'calls:read:queue'
    | 'campaigns:read'
    | 'campaigns:write'
    | 'config:read'
    | 'config:write'
    | 'contacts:read'
    | 'contacts:write'
    | 'dnc:read'
    | 'dnc:write'
    | 'history:read:all'
    | 'history:read:own'
    | 'history:read:queue'
    | 'keys:manage'
    | 'quality:review'
    | 'queues:reload'
    | 'reports:read'
    | 'testnumbers:read'
    | 'testnumbers:write'
    | 'users:write'

/** The complete vocabulary, sorted by name. */
export const SCOPES: readonly Scope[] = [
    'agent:act',
    'agent:manage',
    'agent:read',
    'audit:read',
    'calls:control',
    'calls:create',
    'calls:create:ai',
    'calls:monitor',
    'calls:read:all',
    'calls:read:own',
    'calls:read:queue',
    'campaigns:read',
    'campaigns:write',
    'config:read',
    'config:write',
    'contacts:read',
    'contacts:write',
    'dnc:read',
    'dnc:write',
    'history:read:all',
    'history:read:own',
    'history:read:queue',
    'keys:manage',
    'quality:review',
    'queues:reload',
    'reports:read',
    'testnumbers:read',
    'testnumbers:write',
    'users:write',
] as const

/** What each scope means, as the contract states it. */
export const SCOPE_DESCRIPTIONS: Record<Scope, string> = {
    'agent:act': "Drive this subject's own agent presence: sign in and out, ready, not ready, wrap up.",
    'agent:manage': "Supervise other agents: read the roster and force one out. Separate from agent:act, which only ever reaches the subject's own agent identity.",
    'agent:read': "Read this subject's own agent presence and the wrap-up vocabulary.",
    'audit:read': "Read the audit trail.",
    'calls:control': "Drive a call: answer, hold, retrieve, mute, transfer, DTMF, business data, hang up, and the callbacks that promise a call.",
    'calls:create': "Place a call.",
    'calls:create:ai': "Start the bot on a number: originate the customer leg and hand whoever answers to the flow published behind the DID. Required in addition to calls:create for kind=AI_OUTBOUND, because one operation carries one scope and this route serves two kinds of call with two different answers — click-to-dial is an agent's own work, starting a bot on a number is an operations decision.",
    'calls:monitor': "Listen in on, whisper to or barge into a call in progress. Separate from calls:control because it reaches a conversation the subject is not a party to.",
    'calls:read:all': "Read every live call on the floor, and receive every call's events on the stream. Widens calls:read:queue. It does not widen calls:read:own, which an operation about the subject's own calls names.",
    'calls:read:own': "Read the live calls this subject is a party to. For a key, that is the calls of the agent named in X-AICC-Agent-ID.",
    'calls:read:queue': "Read the live calls of the queues this subject's agent staffs and of every agent staffing one of them, with the AI calls that belong to nobody, and receive their events on the stream. The same set bounds the roster, monitoring and forced sign-out. A subject that also holds calls:read:all is not narrowed. For a key, the agent is the one named in X-AICC-Agent-ID; without it the set is empty.",
    'campaigns:read': "Read AI outbound campaigns and their contact lists.",
    'campaigns:write': "Create and change campaigns, start, pause, resume and cancel them, and import contacts. Separate from config:write because starting a campaign places calls to customers.",
    'config:read': "Read the platform's configuration: extensions, queues, numbers, flows, webhook subscriptions, accounts and system health.",
    'config:write': "Change the platform's configuration, and reveal an extension's SIP password.",
    'contacts:read': "Read the customer record book.",
    'contacts:write': "Add, edit and remove customer records.",
    'dnc:read': "Read the do-not-call list.",
    'dnc:write': "Add numbers to the do-not-call list and take them off it. Separate from config:write because removing a number is what makes it dialable again, a compliance decision rather than a setting.",
    'history:read:all': "Read what happened on every call, whoever took it. Widens history:read:queue and history:read:own rather than replacing them.",
    'history:read:own': "Read what happened on this subject's own calls: CDRs, recordings, transcripts and their own day's numbers.",
    'history:read:queue': "Read what happened on the calls of the queues this subject's agent staffs and of every agent staffing one of them, and on the AI calls that belong to nobody: CDRs, exports, queue events, recordings, transcripts and quality reviews. Staffing is today's, also for an older call. Widens history:read:own. A subject that also holds history:read:all is not narrowed.",
    'keys:manage': "Create, disable and revoke API keys.",
    'quality:review': "Read and write quality reviews of recorded calls.",
    'queues:reload': "Reload and unload queues on this instance's switch. It cannot change one, and it is separate from config:write so that a front proxy need not hold that.",
    'reports:read': "Read the floor's aggregates: overview, per-queue and daily.",
    'testnumbers:read': "Read the list of test numbers.",
    'testnumbers:write': "Add numbers to the list of test numbers and take them off it. Separate from campaigns:write because every entry gives up two protections for that number, the cross-campaign frequency window and the daily dial cap, which exist for customers: a compliance decision rather than a campaign setting.",
    'users:write': "Create and edit accounts, set roles and reset passwords. Separate from config:write because it is the one path to privilege.",
}
