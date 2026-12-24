// SPDX-License-Identifier: Apache-2.0

// Code generated from docs/openapi.json (root x-scopes) by scripts/gen-scopes.mjs. DO NOT EDIT.

package api

// The scope vocabulary. A scope is a capability, never a role: the names are
// `resource:action[:range]` and no single one of them is a role's alias
// (docs/design/07-naming.md §7).
//
// The values are the wire strings. They are untyped string constants so they
// drop straight into the []string the contract's request bodies use.
const (
	// ScopeAgentAct — Drive this subject's own agent presence: sign in and out, ready, not ready, wrap up.
	ScopeAgentAct = "agent:act"

	// ScopeAgentManage — Supervise other agents: read the roster and force one out. Separate from agent:act, which only ever reaches the subject's own agent identity.
	ScopeAgentManage = "agent:manage"

	// ScopeAgentRead — Read this subject's own agent presence and the wrap-up vocabulary.
	ScopeAgentRead = "agent:read"

	// ScopeAuditRead — Read the audit trail.
	ScopeAuditRead = "audit:read"

	// ScopeCallsControl — Drive a call: answer, hold, retrieve, mute, transfer, DTMF, business data, hang up, and the callbacks that promise a call.
	ScopeCallsControl = "calls:control"

	// ScopeCallsCreate — Place a call.
	ScopeCallsCreate = "calls:create"

	// ScopeCallsCreateAI — Start the bot on a number: originate the customer leg and hand whoever answers to the flow published behind the DID. Required in addition to calls:create for kind=AI_OUTBOUND, because one operation carries one scope and this route serves two kinds of call with two different answers — click-to-dial is an agent's own work, starting a bot on a number is an operations decision.
	ScopeCallsCreateAI = "calls:create:ai"

	// ScopeCallsMonitor — Listen in on, whisper to or barge into a call in progress. Separate from calls:control because it reaches a conversation the subject is not a party to.
	ScopeCallsMonitor = "calls:monitor"

	// ScopeCallsReadAll — Read every live call on the floor, and receive every call's events on the stream. Widens calls:read:queue. It does not widen calls:read:own, which an operation about the subject's own calls names.
	ScopeCallsReadAll = "calls:read:all"

	// ScopeCallsReadOwn — Read the live calls this subject is a party to. For a key, that is the calls of the agent named in X-AICC-Agent-ID.
	ScopeCallsReadOwn = "calls:read:own"

	// ScopeCallsReadQueue — Read the live calls of the queues this subject's agent staffs and of every agent staffing one of them, with the AI calls that belong to nobody, and receive their events on the stream. The same set bounds the roster, monitoring and forced sign-out. A subject that also holds calls:read:all is not narrowed. For a key, the agent is the one named in X-AICC-Agent-ID; without it the set is empty.
	ScopeCallsReadQueue = "calls:read:queue"

	// ScopeCampaignsRead — Read AI outbound campaigns and their contact lists.
	ScopeCampaignsRead = "campaigns:read"

	// ScopeCampaignsWrite — Create and change campaigns, start, pause, resume and cancel them, and import contacts. Separate from config:write because starting a campaign places calls to customers.
	ScopeCampaignsWrite = "campaigns:write"

	// ScopeConfigRead — Read the platform's configuration: extensions, queues, numbers, flows, webhook subscriptions, accounts and system health.
	ScopeConfigRead = "config:read"

	// ScopeConfigWrite — Change the platform's configuration, and reveal an extension's SIP password.
	ScopeConfigWrite = "config:write"

	// ScopeContactsRead — Read the customer record book.
	ScopeContactsRead = "contacts:read"

	// ScopeContactsWrite — Add, edit and remove customer records.
	ScopeContactsWrite = "contacts:write"

	// ScopeDncRead — Read the do-not-call list.
	ScopeDncRead = "dnc:read"

	// ScopeDncWrite — Add numbers to the do-not-call list and take them off it. Separate from config:write because removing a number is what makes it dialable again, a compliance decision rather than a setting.
	ScopeDncWrite = "dnc:write"

	// ScopeHistoryReadAll — Read what happened on every call, whoever took it. Widens history:read:queue and history:read:own rather than replacing them.
	ScopeHistoryReadAll = "history:read:all"

	// ScopeHistoryReadOwn — Read what happened on this subject's own calls: CDRs, recordings, transcripts and their own day's numbers.
	ScopeHistoryReadOwn = "history:read:own"

	// ScopeHistoryReadQueue — Read what happened on the calls of the queues this subject's agent staffs and of every agent staffing one of them, and on the AI calls that belong to nobody: CDRs, exports, queue events, recordings, transcripts and quality reviews. Staffing is today's, also for an older call. Widens history:read:own. A subject that also holds history:read:all is not narrowed.
	ScopeHistoryReadQueue = "history:read:queue"

	// ScopeKeysManage — Create, disable and revoke API keys.
	ScopeKeysManage = "keys:manage"

	// ScopeQualityReview — Read and write quality reviews of recorded calls.
	ScopeQualityReview = "quality:review"

	// ScopeQueuesReload — Reload and unload queues on this instance's switch. It cannot change one, and it is separate from config:write so that a front proxy need not hold that.
	ScopeQueuesReload = "queues:reload"

	// ScopeReportsRead — Read the floor's aggregates: overview, per-queue and daily.
	ScopeReportsRead = "reports:read"

	// ScopeTestnumbersRead — Read the list of test numbers.
	ScopeTestnumbersRead = "testnumbers:read"

	// ScopeTestnumbersWrite — Add numbers to the list of test numbers and take them off it. Separate from campaigns:write because every entry gives up two protections for that number, the cross-campaign frequency window and the daily dial cap, which exist for customers: a compliance decision rather than a campaign setting.
	ScopeTestnumbersWrite = "testnumbers:write"

	// ScopeUsersWrite — Create and edit accounts, set roles and reset passwords. Separate from config:write because it is the one path to privilege.
	ScopeUsersWrite = "users:write"
)

// AllScopes is the complete vocabulary, sorted by name.
var AllScopes = []string{
	ScopeAgentAct,
	ScopeAgentManage,
	ScopeAgentRead,
	ScopeAuditRead,
	ScopeCallsControl,
	ScopeCallsCreate,
	ScopeCallsCreateAI,
	ScopeCallsMonitor,
	ScopeCallsReadAll,
	ScopeCallsReadOwn,
	ScopeCallsReadQueue,
	ScopeCampaignsRead,
	ScopeCampaignsWrite,
	ScopeConfigRead,
	ScopeConfigWrite,
	ScopeContactsRead,
	ScopeContactsWrite,
	ScopeDncRead,
	ScopeDncWrite,
	ScopeHistoryReadAll,
	ScopeHistoryReadOwn,
	ScopeHistoryReadQueue,
	ScopeKeysManage,
	ScopeQualityReview,
	ScopeQueuesReload,
	ScopeReportsRead,
	ScopeTestnumbersRead,
	ScopeTestnumbersWrite,
	ScopeUsersWrite,
}

// ScopeDescriptions is what each scope means, as the contract states it.
var ScopeDescriptions = map[string]string{
	ScopeAgentAct:         "Drive this subject's own agent presence: sign in and out, ready, not ready, wrap up.",
	ScopeAgentManage:      "Supervise other agents: read the roster and force one out. Separate from agent:act, which only ever reaches the subject's own agent identity.",
	ScopeAgentRead:        "Read this subject's own agent presence and the wrap-up vocabulary.",
	ScopeAuditRead:        "Read the audit trail.",
	ScopeCallsControl:     "Drive a call: answer, hold, retrieve, mute, transfer, DTMF, business data, hang up, and the callbacks that promise a call.",
	ScopeCallsCreate:      "Place a call.",
	ScopeCallsCreateAI:    "Start the bot on a number: originate the customer leg and hand whoever answers to the flow published behind the DID. Required in addition to calls:create for kind=AI_OUTBOUND, because one operation carries one scope and this route serves two kinds of call with two different answers — click-to-dial is an agent's own work, starting a bot on a number is an operations decision.",
	ScopeCallsMonitor:     "Listen in on, whisper to or barge into a call in progress. Separate from calls:control because it reaches a conversation the subject is not a party to.",
	ScopeCallsReadAll:     "Read every live call on the floor, and receive every call's events on the stream. Widens calls:read:queue. It does not widen calls:read:own, which an operation about the subject's own calls names.",
	ScopeCallsReadOwn:     "Read the live calls this subject is a party to. For a key, that is the calls of the agent named in X-AICC-Agent-ID.",
	ScopeCallsReadQueue:   "Read the live calls of the queues this subject's agent staffs and of every agent staffing one of them, with the AI calls that belong to nobody, and receive their events on the stream. The same set bounds the roster, monitoring and forced sign-out. A subject that also holds calls:read:all is not narrowed. For a key, the agent is the one named in X-AICC-Agent-ID; without it the set is empty.",
	ScopeCampaignsRead:    "Read AI outbound campaigns and their contact lists.",
	ScopeCampaignsWrite:   "Create and change campaigns, start, pause, resume and cancel them, and import contacts. Separate from config:write because starting a campaign places calls to customers.",
	ScopeConfigRead:       "Read the platform's configuration: extensions, queues, numbers, flows, webhook subscriptions, accounts and system health.",
	ScopeConfigWrite:      "Change the platform's configuration, and reveal an extension's SIP password.",
	ScopeContactsRead:     "Read the customer record book.",
	ScopeContactsWrite:    "Add, edit and remove customer records.",
	ScopeDncRead:          "Read the do-not-call list.",
	ScopeDncWrite:         "Add numbers to the do-not-call list and take them off it. Separate from config:write because removing a number is what makes it dialable again, a compliance decision rather than a setting.",
	ScopeHistoryReadAll:   "Read what happened on every call, whoever took it. Widens history:read:queue and history:read:own rather than replacing them.",
	ScopeHistoryReadOwn:   "Read what happened on this subject's own calls: CDRs, recordings, transcripts and their own day's numbers.",
	ScopeHistoryReadQueue: "Read what happened on the calls of the queues this subject's agent staffs and of every agent staffing one of them, and on the AI calls that belong to nobody: CDRs, exports, queue events, recordings, transcripts and quality reviews. Staffing is today's, also for an older call. Widens history:read:own. A subject that also holds history:read:all is not narrowed.",
	ScopeKeysManage:       "Create, disable and revoke API keys.",
	ScopeQualityReview:    "Read and write quality reviews of recorded calls.",
	ScopeQueuesReload:     "Reload and unload queues on this instance's switch. It cannot change one, and it is separate from config:write so that a front proxy need not hold that.",
	ScopeReportsRead:      "Read the floor's aggregates: overview, per-queue and daily.",
	ScopeTestnumbersRead:  "Read the list of test numbers.",
	ScopeTestnumbersWrite: "Add numbers to the list of test numbers and take them off it. Separate from campaigns:write because every entry gives up two protections for that number, the cross-campaign frequency window and the daily dial cap, which exist for customers: a compliance decision rather than a campaign setting.",
	ScopeUsersWrite:       "Create and edit accounts, set roles and reset passwords. Separate from config:write because it is the one path to privilege.",
}

// IsScope reports whether name is in the vocabulary. An unknown name is
// refused rather than ignored: a key silently missing a capability fails
// later, somewhere else, for a reason nobody can see.
func IsScope(name string) bool {
	_, ok := ScopeDescriptions[name]
	return ok
}
